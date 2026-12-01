package egress

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
)

// Features are what the gateway's hello must list, one per prerequisite
// (docs/design/egress.md, 4.6). With any missing, the Registrar adds no
// session, and every relay answers 503 gateway_unavailable.
var Features = []string{"admin", "session_sockets", "deny_bounds", "body_shares", "own_addrs"}

const (
	callTimeout = 2 * time.Second
	maxReply    = 64 << 10 // one reply line, as agentbox's resolver client reads (internal/dial/dial.go)
	backoffMin  = 50 * time.Millisecond
	backoffMax  = 2 * time.Second
	flushWait   = time.Second
	ownPrefix   = "wp-" // the sessions a sync may revoke: tests' wpt-* are not warmpoold's
)

var (
	never      = make(chan struct{}) // the Ready of a name the Registrar does not want
	errTooLong = errors.New("an admin reply over 64 KiB")
	errTimeout = errors.New("an admin call timed out")
)

// Registrar keeps agent-gateway's wp-* sessions equal to the wanted ones,
// over one admin connection (docs/design/egress.md, 4.1). The wanted map,
// name to key, is its only state: after every connect it syncs the gateway
// to that map, so a gateway restart or a lost revoke heals by itself.
type Registrar struct {
	// Admin is the gateway's admin socket, DIR/admin.sock.
	Admin string
	// GatewayUID is the uid that must answer the dial, never 0.
	GatewayUID uint32
	// Peer returns a Unix connection's peer uid; nil means SO_PEERCRED.
	Peer func(*net.UnixConn) (uint32, error)
	// Required lists the features hello must name; nil means Features.
	Required []string

	once sync.Once
	kick chan struct{}

	mu      sync.Mutex
	want    map[string]*wanted
	queue   bool // this connection's sync has begun: Add and Revoke queue calls
	ops     []op
	status  Status
	lastLog string

	timeout time.Duration // one call's limit; changed by tests only
}

type wanted struct {
	key   string
	ready chan struct{} // closed at the gateway's ack
	acked bool
}

// op is one queued call: the add of w, or a revoke when w is nil.
type op struct {
	name string
	w    *wanted
}

// Status is the gateway as the Registrar last saw it.
type Status struct {
	Connected bool     `json:"connected"`
	Version   string   `json:"version,omitempty"`
	Features  []string `json:"features,omitempty"`
	TestHosts int      `json:"test_hosts,omitempty"`
	Error     string   `json:"error,omitempty"` // why it is not connected
}

// reply is any admin reply; each op fills its own fields.
type reply struct {
	OK        bool     `json:"ok"`
	Error     string   `json:"error"`
	Proto     int      `json:"proto"`
	Version   string   `json:"version"`
	Features  []string `json:"features"`
	TestHosts int      `json:"test_hosts"`
	Sessions  []struct {
		Name string `json:"name"`
	} `json:"sessions"`
}

func (r *Registrar) init() {
	r.once.Do(func() {
		r.kick = make(chan struct{}, 1)
		r.want = map[string]*wanted{}
		if r.timeout == 0 {
			r.timeout = callTimeout
		}
	})
}

// Add wants session name with key, queues its add and returns at once.
// Call it before the session's endpoint is armed, so no connection waits
// on a name the Registrar does not know yet.
func (r *Registrar) Add(name, key string) {
	r.init()
	w := &wanted{key: key, ready: make(chan struct{})}
	r.mu.Lock()
	r.want[name] = w
	if r.queue {
		r.ops = append(r.ops, op{name: name, w: w})
	}
	r.mu.Unlock()
	r.wake()
}

// Revoke drops session name, queues its revoke and returns at once. A name
// it does not want, such as a pool VM's that was never claimed, sends
// nothing.
func (r *Registrar) Revoke(name string) {
	r.init()
	r.mu.Lock()
	_, ok := r.want[name]
	delete(r.want, name)
	if ok && r.queue {
		r.ops = append(r.ops, op{name: name})
	}
	r.mu.Unlock()
	if ok {
		r.wake()
	}
}

// Ready returns a channel that is closed once the gateway has acknowledged
// name's add. When the admin connection drops, an open one replaces it.
func (r *Registrar) Ready(name string) <-chan struct{} {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	if w := r.want[name]; w != nil {
		return w.ready
	}
	return never
}

// Status returns the gateway as last seen.
func (r *Registrar) Status() Status {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.status
	s.Features = slices.Clone(s.Features)
	return s
}

func (r *Registrar) wake() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Run keeps the gateway in sync until ctx ends; then, if connected, it
// sends the queued revokes for at most 1 s. A failed dial, hello or call
// drops the connection, and every Ready is replaced by an open one. It
// connects again after a backoff from 50 ms to 2 s.
func (r *Registrar) Run(ctx context.Context) {
	r.init()
	back := backoffMin
	for {
		synced, err := r.session(ctx)
		if ctx.Err() != nil {
			return
		}
		r.drop(err)
		if synced {
			back = backoffMin
		}
		if !sleepCtx(ctx, back) {
			return
		}
		back = min(2*back, backoffMax)
	}
}

// session runs one admin connection: the dial, hello, the sync, then the
// queued calls until one fails or ctx ends. synced reports that the sync
// was done.
func (r *Registrar) session(ctx context.Context) (synced bool, err error) {
	c, err := r.dial(ctx)
	if err != nil {
		return false, err
	}
	defer c.Close()
	// One reader per connection, so an idle Registrar still sees the
	// gateway close it (a restart) and syncs again at once.
	done := make(chan struct{})
	defer close(done)
	lines, dead := make(chan []byte), make(chan error, 1)
	go func() {
		br := bufio.NewReaderSize(c, maxReply)
		for {
			line, err := br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				err = errTooLong
			}
			if err != nil {
				dead <- err
				return
			}
			select {
			case lines <- bytes.Clone(line):
			case <-done:
				return
			}
		}
	}()
	// At shutdown the queued revokes get one second; then the connection
	// closes, which ends any call still waiting.
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(flushWait, func() { c.Close() }) })
	defer stop()
	call := func(req map[string]any) (reply, error) {
		b, _ := json.Marshal(req)
		c.SetWriteDeadline(time.Now().Add(r.timeout))
		if _, err := c.Write(append(b, '\n')); err != nil {
			return reply{}, err
		}
		t := time.NewTimer(r.timeout)
		defer t.Stop()
		select {
		case line := <-lines:
			var rep reply
			if json.Unmarshal(line, &rep) != nil {
				return reply{}, errors.New("an admin reply that is not JSON")
			}
			return rep, nil
		case err := <-dead:
			return reply{}, err
		case <-t.C:
			return reply{}, errTimeout
		}
	}

	hello, err := call(map[string]any{"op": "hello"})
	if err != nil {
		return false, err
	}
	if !hello.OK {
		return false, fmt.Errorf("the gateway refused hello: %s", hello.Error)
	}
	if hello.Proto != 1 {
		return false, fmt.Errorf("the gateway speaks admin proto %d, want 1", hello.Proto)
	}
	if miss := missing(r.required(), hello.Features); len(miss) > 0 {
		return false, fmt.Errorf("the gateway lacks %s", strings.Join(miss, ", "))
	}
	// Queue calls from here on, and sync to the map as it is now: a call
	// made during the sync is sent after it, in order.
	r.mu.Lock()
	r.queue, r.ops = true, nil
	snap := maps.Clone(r.want)
	r.mu.Unlock()
	list, err := call(map[string]any{"op": "session.list"})
	if err != nil {
		return false, err
	}
	if !list.OK {
		return false, fmt.Errorf("the gateway refused session.list: %s", list.Error)
	}
	for _, s := range list.Sessions {
		if strings.HasPrefix(s.Name, ownPrefix) && snap[s.Name] == nil {
			if err := r.do(call, op{name: s.Name}); err != nil {
				return false, err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(snap)) {
		if err := r.do(call, op{name: name, w: snap[name]}); err != nil {
			return false, err
		}
	}
	r.connected(hello)

	for {
		r.mu.Lock()
		var o op
		ok := len(r.ops) > 0
		if ok {
			o, r.ops = r.ops[0], r.ops[1:]
		}
		r.mu.Unlock()
		switch {
		case ok && (ctx.Err() == nil || o.w == nil): // at shutdown only revokes go out
			if err := r.do(call, o); err != nil {
				return true, err
			}
		case ok:
		case ctx.Err() != nil:
			return true, nil
		default:
			select {
			case <-r.kick:
			case <-ctx.Done():
			case err := <-dead:
				return true, err
			}
		}
	}
}

// do sends one add or revoke. A refusal concerns one session, so it is
// logged and does not drop the connection.
func (r *Registrar) do(call func(map[string]any) (reply, error), o op) error {
	if o.w == nil {
		rep, err := call(map[string]any{"op": "session.revoke", "name": o.name})
		if err == nil && !rep.OK {
			log.Printf("egress %s: the gateway refused the revoke: %s", o.name, rep.Error)
		}
		return err
	}
	rep, err := call(map[string]any{"op": "session.add", "name": o.name, "key": o.w.key})
	if err != nil {
		return err
	}
	if !rep.OK {
		// The gateway never quotes a value; this log must not either.
		log.Printf("egress %s: the gateway refused the add: %s", o.name, strings.ReplaceAll(rep.Error, o.w.key, "[key]"))
		return nil
	}
	r.mu.Lock()
	if r.want[o.name] == o.w && !o.w.acked {
		o.w.acked = true
		close(o.w.ready)
	}
	r.mu.Unlock()
	return nil
}

func (r *Registrar) dial(ctx context.Context) (*net.UnixConn, error) {
	d := net.Dialer{Timeout: r.timeout}
	nc, err := d.DialContext(ctx, "unix", r.Admin)
	if err != nil {
		return nil, err
	}
	uc := nc.(*net.UnixConn)
	peer := r.Peer
	if peer == nil {
		peer = peerUID
	}
	// As in the relay's dial: the path proves nothing, the listener's uid does.
	uid, err := peer(uc)
	if err != nil || uid == 0 || uid != r.GatewayUID {
		uc.Close()
		return nil, fmt.Errorf("ALERT: %s answered by uid %d (want %d): %v", r.Admin, uid, r.GatewayUID, err)
	}
	return uc, nil
}

// drop ends a connection's state: no calls queue until the next sync, and
// every acknowledged session waits for its next ack.
func (r *Registrar) drop(err error) {
	r.mu.Lock()
	r.queue, r.ops = false, nil
	for _, w := range r.want {
		if w.acked {
			w.acked, w.ready = false, make(chan struct{})
		}
	}
	r.status = Status{Error: err.Error()}
	r.mu.Unlock()
	r.note("egress: gateway: " + err.Error())
}

func (r *Registrar) connected(h reply) {
	r.mu.Lock()
	r.status = Status{Connected: true, Version: h.Version, Features: h.Features, TestHosts: h.TestHosts}
	r.mu.Unlock()
	msg := fmt.Sprintf("egress: gateway %s connected", h.Version)
	if h.TestHosts > 0 {
		msg += fmt.Sprintf("; warning: it has %d unsafe_test_hosts, which skip its address checks", h.TestHosts)
	}
	r.note(msg)
}

// note logs msg unless it repeats the last line, so a gateway that stays
// down logs once, not once per retry.
func (r *Registrar) note(msg string) {
	r.mu.Lock()
	same := msg == r.lastLog
	r.lastLog = msg
	r.mu.Unlock()
	if !same {
		log.Print(msg)
	}
}

func (r *Registrar) required() []string {
	if r.Required != nil {
		return r.Required
	}
	return Features
}

func missing(want, have []string) []string {
	var out []string
	for _, f := range want {
		if !slices.Contains(have, f) {
			out = append(out, f)
		}
	}
	return out
}
