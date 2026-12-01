// Package egress relays a session's brokered egress: two TCP endpoints on
// 172.16.0.1 inside the session's netns, whose connections are copied byte
// for byte to that session's Unix sockets on agent-gateway. warmpoold parses
// nothing and holds no key; the gateway applies all policy
// (docs/design/egress.md).
package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// Ports of the two endpoints, on 172.16.0.1 in each session's netns.
const (
	ProxyPort = 18151 // agent-gateway's CONNECT proxy
	APIPort   = 18152 // agent-gateway's model API
)

// Kind is the endpoint a connection arrived on.
type Kind int

const (
	Proxy Kind = iota
	API
)

func (k Kind) socket() string {
	if k == Proxy {
		return "proxy.sock"
	}
	return "gw.sock"
}

// Limits caps one session's endpoints.
type Limits struct {
	ProxyConns int     // open proxy connections; npm keeps up to 15 tunnels per registry
	APIConns   int     // open model-API connections
	Rate       float64 // new connections per second, both endpoints together
	Burst      int
}

// DefaultLimits are the design's per-session caps (docs/design/egress.md, 4.1).
var DefaultLimits = Limits{ProxyConns: 64, APIConns: 16, Rate: 32, Burst: 64}

// Caps across all sessions.
const (
	maxRelayed  = 512 // relayed connections
	maxRefusing = 64  // refusals being answered; past it a refused connection is just closed
	readyWait   = 2 * time.Second
	dialTimeout = 2 * time.Second
	logEvery    = 10 * time.Second
)

// Relay is what all sessions share: the gateway they dial and the caps
// across sessions.
type Relay struct {
	// Dir is agent-gateway's dir. A session's sockets are
	// Dir/s/<name>/proxy.sock and Dir/s/<name>/gw.sock.
	Dir string
	// GatewayUID is the uid that must answer a dial: the gateway's, never 0.
	GatewayUID uint32
	// Ready returns a channel that is closed once the gateway has
	// acknowledged the session's add. A new channel replaces it when the
	// admin connection drops.
	Ready func(name string) <-chan struct{}
	// Peer returns a Unix connection's peer uid; nil means SO_PEERCRED.
	Peer   func(*net.UnixConn) (uint32, error)
	Limits Limits

	once     sync.Once
	relayed  chan struct{}
	refusing chan struct{}
	mu       sync.Mutex
	refused  map[string]int64
	armed    int           // sessions not closed
	waits    int64         // connections that waited for Ready
	waitMax  time.Duration // the longest of those waits

	// readyWait and the bucket's clock are changed by tests only.
	readyWait time.Duration
	now       func() time.Time
	sleep     func(context.Context, time.Duration) bool
}

func (r *Relay) init() {
	r.once.Do(func() {
		r.relayed = make(chan struct{}, maxRelayed)
		r.refusing = make(chan struct{}, maxRefusing)
		r.refused = map[string]int64{}
		if r.Limits == (Limits{}) {
			r.Limits = DefaultLimits
		}
		if r.readyWait == 0 {
			r.readyWait = readyWait
		}
		if r.now == nil {
			r.now = time.Now
		}
		if r.sleep == nil {
			r.sleep = sleepCtx
		}
	})
}

// Refused returns the refusals so far, by reason.
func (r *Relay) Refused() map[string]int64 {
	r.init()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]int64, len(r.refused))
	for k, v := range r.refused {
		out[k] = v
	}
	return out
}

// Stats is the relay as /v1/stats shows it.
type Stats struct {
	Armed        int              `json:"armed"` // sessions armed and not closed
	Open         int              `json:"open"`  // relayed connections
	Refused      map[string]int64 `json:"refused"`
	ReadyWaits   int64            `json:"ready_waits"` // connections that arrived before the gateway's ack
	ReadyWaitMax time.Duration    `json:"ready_wait_max_ns"`
}

// Stats returns the relay's counts.
func (r *Relay) Stats() Stats {
	r.init()
	refused := r.Refused()
	r.mu.Lock()
	defer r.mu.Unlock()
	return Stats{Armed: r.armed, Open: len(r.relayed), Refused: refused, ReadyWaits: r.waits, ReadyWaitMax: r.waitMax}
}

func (r *Relay) waited(d time.Duration) {
	r.mu.Lock()
	r.waits++
	r.waitMax = max(r.waitMax, d)
	r.mu.Unlock()
}

func (r *Relay) count(reason string) {
	r.mu.Lock()
	r.refused[reason]++
	r.mu.Unlock()
}

var validName = regexp.MustCompile(`^[a-z0-9-]{1,48}$`)

// Session relays one session's connections. warmpoold names it from the VM
// id; nothing in it comes from guest bytes.
type Session struct {
	r      *Relay
	name   string
	ctx    context.Context
	cancel context.CancelFunc
	bucket *bucket

	mu        sync.Mutex
	closed    bool
	lns       []net.Listener
	open      [2]int
	conns     map[net.Conn]struct{} // every tracked socket, guest and gateway side
	lastLog   time.Time             // last refusal line
	skipped   int                   // refusals left out of the log since then
	lastAlert time.Time             // last ALERT line: a limiter of its own, so refusals cannot hide one
	wg        sync.WaitGroup
}

// NewSession returns the relay for session name.
func (r *Relay) NewSession(name string) (*Session, error) {
	r.init()
	if !validName.MatchString(name) {
		return nil, fmt.Errorf("egress: bad session name %q", name)
	}
	if r.GatewayUID == 0 {
		return nil, errors.New("egress: the gateway's uid must not be 0")
	}
	if r.Ready == nil {
		return nil, errors.New("egress: no Ready")
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.armed++
	r.mu.Unlock()
	return &Session{
		r: r, name: name, ctx: ctx, cancel: cancel,
		bucket: &bucket{rate: r.Limits.Rate, burst: float64(r.Limits.Burst), tokens: float64(r.Limits.Burst), now: r.now, sleep: r.sleep},
		conns:  map[net.Conn]struct{}{},
	}, nil
}

// Serve relays connections accepted on l until l or the session closes.
// The session owns l from here on.
func (s *Session) Serve(l net.Listener, k Kind) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		l.Close()
		return
	}
	s.lns = append(s.lns, l)
	s.wg.Add(1)
	s.mu.Unlock()
	go s.accept(l, k)
}

// Close stops both endpoints, which resets connections not yet accepted,
// closes every tracked socket abortively (the guest is gone, so a FIN would
// only leave an orphan socket), and waits at most 1 s for the relays.
func (s *Session) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	lns := s.lns
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	s.r.mu.Lock()
	s.r.armed--
	s.r.mu.Unlock()
	s.cancel()
	for _, l := range lns {
		l.Close()
	}
	for _, c := range conns {
		abort(c)
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		log.Printf("egress %s: relays still running 1 s after Close", s.name)
	}
}

func (s *Session) accept(l net.Listener, k Kind) {
	defer s.wg.Done()
	for {
		// Over the rate, wait for a token: the kernel's backlog holds
		// further SYNs inside the session's netns.
		if !s.bucket.wait(s.ctx) {
			return
		}
		c, err := l.Accept()
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// EMFILE and the like: back off instead of spinning.
			if !s.r.sleep(s.ctx, 50*time.Millisecond) {
				return
			}
			continue
		}
		s.handle(c, k)
	}
}

func (s *Session) limit(k Kind) int {
	if k == Proxy {
		return s.r.Limits.ProxyConns
	}
	return s.r.Limits.APIConns
}

// handle starts relaying c, or refuses it over a cap.
func (s *Session) handle(c net.Conn, k Kind) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		abort(c)
		return
	}
	if s.open[k] >= s.limit(k) {
		s.mu.Unlock()
		s.refuse(c, "conns")
		return
	}
	select {
	case s.r.relayed <- struct{}{}:
	default:
		s.mu.Unlock()
		s.refuse(c, "conns")
		return
	}
	s.open[k]++
	s.conns[c] = struct{}{}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			s.open[k]--
			delete(s.conns, c)
			s.mu.Unlock()
			<-s.r.relayed
			s.wg.Done()
		}()
		s.relay(c, k)
	}()
}

// track adds a gateway-side socket, or reports false once the session closed.
func (s *Session) track(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *Session) untrack(c net.Conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

var errPeer = errors.New("egress: the gateway socket's peer is not the gateway")

// relay waits for the gateway's ack, dials the session's socket and copies
// both ways. A dial that fails waits for the next ack and tries once more,
// all within one readyWait.
func (s *Session) relay(c net.Conn, k Kind) {
	deadline := time.NewTimer(s.r.readyWait)
	defer deadline.Stop()
	var up *net.UnixConn
	for try := 0; try < 2 && up == nil; try++ {
		if try > 0 {
			// A gateway that restarted is re-added by the Registrar, which
			// then hands out a new channel: pause, then wait for that ack.
			select {
			case <-deadline.C:
				s.refuseNow(c, "gateway_unavailable")
				return
			case <-s.ctx.Done():
				abort(c)
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
		ready := s.r.Ready(s.name)
		select {
		case <-ready:
		default:
			start := time.Now()
			select {
			case <-ready:
				s.r.waited(time.Since(start))
			case <-deadline.C:
				s.r.waited(time.Since(start))
				s.refuseNow(c, "gateway_unavailable")
				return
			case <-s.ctx.Done():
				abort(c)
				return
			}
		}
		var err error
		if up, err = s.dial(k); errors.Is(err, errPeer) {
			s.refuseNow(c, "peer")
			return
		}
	}
	if up == nil {
		s.refuseNow(c, "gateway_unavailable")
		return
	}
	if !s.track(up) {
		up.Close()
		abort(c)
		return
	}
	defer s.untrack(up)
	copyBoth(c, up)
}

func (s *Session) dial(k Kind) (*net.UnixConn, error) {
	d := net.Dialer{Timeout: dialTimeout}
	nc, err := d.DialContext(s.ctx, "unix", filepath.Join(s.r.Dir, "s", s.name, k.socket()))
	if err != nil {
		return nil, err
	}
	uc := nc.(*net.UnixConn)
	peer := s.r.Peer
	if peer == nil {
		peer = peerUID
	}
	// connect(2) follows symlinks, and root passes any socket mode, so the
	// path alone proves nothing: whoever called listen() must be the gateway.
	uid, err := peer(uc)
	if err != nil || uid == 0 || uid != s.r.GatewayUID {
		uc.Close()
		s.alert(fmt.Sprintf("ALERT: %s answered by uid %d (want %d): %v", k.socket(), uid, s.r.GatewayUID, err))
		return nil, errPeer
	}
	return uc, nil
}

// refusal is the fixed answer for a refused connection.
func refusal(reason string) []byte {
	body := `{"error":"` + reason + `"}`
	return []byte("HTTP/1.1 503 Service Unavailable\r\nX-Warmpool-Denial: " + reason +
		"\r\nContent-Type: application/json\r\nContent-Length: " + fmt.Sprint(len(body)) +
		"\r\nConnection: close\r\n\r\n" + body)
}

// refuse answers a connection that was never relayed with a 503 in the
// background and closes it; it stays tracked until then, so Close can abort
// it. Past maxRefusing answers in flight, c is closed with no answer.
func (s *Session) refuse(c net.Conn, reason string) {
	s.r.count(reason)
	s.note(reason)
	select {
	case s.r.refusing <- struct{}{}:
	default:
		abort(c)
		return
	}
	if !s.track(c) {
		<-s.r.refusing
		abort(c)
		return
	}
	s.wg.Add(1) // the caller runs under s.wg, so the count is not 0 here
	go func() {
		defer func() { s.untrack(c); <-s.r.refusing; s.wg.Done() }()
		answer(c, refusal(reason))
		abort(c)
	}()
}

// refuseNow is refuse for a relayed connection, which its relay already
// tracks: it answers in the caller's goroutine.
func (s *Session) refuseNow(c net.Conn, reason string) {
	s.r.count(reason)
	s.note(reason)
	select {
	case s.r.refusing <- struct{}{}:
		answer(c, refusal(reason))
		<-s.r.refusing
	default:
	}
	abort(c)
}

// answer writes resp to a connection whose request is still unread, then
// drains its input for at most 1 s or 1 MiB, so the client's write does not
// fail before it reads the answer. It returns the bytes drained. From
// agentbox internal/broker/conn.go (Apache-2.0, same owner).
func answer(c net.Conn, resp []byte) int64 {
	c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write(resp); err != nil {
		return 0
	}
	closeWrite(c)
	c.SetReadDeadline(time.Now().Add(time.Second))
	n, _ := io.Copy(io.Discard, io.LimitReader(c, 1<<20))
	return n
}

// note logs a refusal at most once per session per logEvery: a guest that
// is refused in a loop must not fill warmpoold's log.
func (s *Session) note(reason string) {
	s.mu.Lock()
	now := s.r.now()
	if !s.lastLog.IsZero() && now.Sub(s.lastLog) < logEvery {
		s.skipped++
		s.mu.Unlock()
		return
	}
	n := s.skipped
	s.lastLog, s.skipped = now, 0
	s.mu.Unlock()
	if n > 0 {
		log.Printf("egress %s: refused a connection: %s (%d more refusals not logged in the last %v)", s.name, reason, n, logEvery)
		return
	}
	log.Printf("egress %s: refused a connection: %s", s.name, reason)
}

// alert logs a sign of a compromised gateway, at most once per logEvery
// per session, on a limiter that refusals do not share.
func (s *Session) alert(msg string) {
	s.mu.Lock()
	now := s.r.now()
	if !s.lastAlert.IsZero() && now.Sub(s.lastAlert) < logEvery {
		s.mu.Unlock()
		return
	}
	s.lastAlert = now
	s.mu.Unlock()
	log.Printf("egress %s: %s", s.name, msg)
}

// copyBoth copies guest to up and back until both directions end. An EOF
// half-closes the other side, so a guest that finished sending still gets
// its answer; an error on either side closes both at once. The guest side
// gets a graceful close only after its own FIN came, with a short user
// timeout so a dead guest leaves no lasting orphan socket; any other end is
// abortive. Adapted from agent-gateway internal/egress/proxy.go, tunnel
// (Apache-2.0, same owner).
func copyBoth(guest, up net.Conn) {
	type result struct {
		fromGuest bool
		err       error
	}
	done := make(chan result, 2)
	go func() { done <- result{true, pipe(up, guest)} }()
	go func() { done <- result{false, pipe(guest, up)} }()
	clean, guestFIN := true, false
	for range 2 {
		r := <-done
		switch {
		case r.err != nil && clean:
			clean = false
			abort(guest)
			up.Close()
		case r.err == nil && r.fromGuest:
			guestFIN = true
		}
	}
	if clean && guestFIN {
		closeGraceful(guest)
	} else {
		abort(guest)
	}
	up.Close()
}

// pipe copies src to dst. At src's EOF it half-closes dst and returns nil.
func pipe(dst, src net.Conn) error {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if errors.Is(err, io.EOF) {
			closeWrite(dst)
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
}

// abort closes c with a RST for TCP (SO_LINGER 0), freeing the socket at once.
func abort(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		tc.SetLinger(0)
	}
	c.Close()
}

// closeGraceful closes a TCP connection whose peer already sent its FIN.
// The socket may linger in LAST_ACK until the guest acks our FIN; the user
// timeout bounds that at 5 s if the guest is gone.
func closeGraceful(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		setUserTimeout(tc, 5*time.Second)
	}
	c.Close()
}

// bucket is a token bucket with an injectable clock.
type bucket struct {
	mu     sync.Mutex
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
	sleep  func(context.Context, time.Duration) bool
}

// wait takes one token, sleeping for it if none is left. It reports false
// once ctx ends.
func (b *bucket) wait(ctx context.Context) bool {
	for {
		b.mu.Lock()
		now := b.now()
		if !b.last.IsZero() {
			b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
		}
		b.last = now
		if b.tokens >= 1 {
			b.tokens--
			b.mu.Unlock()
			return ctx.Err() == nil
		}
		need := time.Duration((1 - b.tokens) / b.rate * float64(time.Second))
		b.mu.Unlock()
		if !b.sleep(ctx, need) {
			return false
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
