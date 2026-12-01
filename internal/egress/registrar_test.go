package egress

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAdmin answers as agent-gateway's admin socket does (agent-gateway#15:
// one JSON object per line each way) and records each call as "op name".
type fakeAdmin struct {
	t    *testing.T
	path string

	mu        sync.Mutex
	l         net.Listener
	conns     []net.Conn
	sessions  map[string]string // name to key
	calls     []string
	features  []string
	testHosts int
	delay     map[string]time.Duration // the next reply to an op waits this long, once
	pad       int                      // bytes added to hello's version
	refuseAdd string                   // if set, every add is refused with this text
}

func newAdmin(t *testing.T) *fakeAdmin {
	a := &fakeAdmin{t: t, path: filepath.Join(shortDir(t), "admin.sock"),
		sessions: map[string]string{}, features: Features, delay: map[string]time.Duration{}}
	a.up()
	t.Cleanup(a.down)
	return a
}

func (a *fakeAdmin) up() {
	l, err := net.Listen("unix", a.path)
	if err != nil {
		a.t.Fatal(err)
	}
	a.mu.Lock()
	a.l = l
	a.mu.Unlock()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			a.mu.Lock()
			a.conns = append(a.conns, c)
			a.mu.Unlock()
			go a.serve(c)
		}
	}()
}

// down closes the socket and every connection, as a gateway that stopped.
func (a *fakeAdmin) down() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.l != nil {
		a.l.Close()
		a.l = nil
	}
	for _, c := range a.conns {
		c.Close()
	}
	a.conns = nil
}

func (a *fakeAdmin) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct{ Op, Name, Key string }
		if json.Unmarshal(line, &req) != nil {
			return
		}
		a.mu.Lock()
		a.calls = append(a.calls, strings.TrimSpace(req.Op+" "+req.Name))
		rep := map[string]any{"ok": true}
		switch req.Op {
		case "hello":
			rep["proto"], rep["features"], rep["test_hosts"] = 1, a.features, a.testHosts
			rep["version"] = "test" + strings.Repeat("x", a.pad)
		case "session.add":
			k, ok := a.sessions[req.Name]
			switch {
			case a.refuseAdd != "":
				rep = map[string]any{"ok": false, "error": a.refuseAdd}
			case ok && k != req.Key:
				rep = map[string]any{"ok": false, "error": "session " + req.Name + ": the name is taken"}
			default:
				a.sessions[req.Name] = req.Key
			}
		case "session.revoke":
			delete(a.sessions, req.Name)
		case "session.list":
			list := []map[string]string{}
			for _, n := range slices.Sorted(maps.Keys(a.sessions)) {
				list = append(list, map[string]string{"name": n})
			}
			rep["sessions"] = list
		default:
			rep = map[string]any{"ok": false, "error": "unknown op"}
		}
		d := a.delay[req.Op]
		delete(a.delay, req.Op)
		a.mu.Unlock()
		time.Sleep(d)
		b, _ := json.Marshal(rep)
		if _, err := c.Write(append(b, '\n')); err != nil {
			return
		}
	}
}

func (a *fakeAdmin) log() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.calls)
}

func (a *fakeAdmin) key(name string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k, ok := a.sessions[name]
	return k, ok
}

func (a *fakeAdmin) set(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

func registrar(a *fakeAdmin) *Registrar {
	return &Registrar{Admin: a.path, GatewayUID: gwUID, Peer: func(*net.UnixConn) (uint32, error) { return gwUID, nil }}
}

// run starts r and returns a stop that waits for Run to return.
func run(t *testing.T, r *Registrar) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func onlyHellos(t *testing.T, a *fakeAdmin) {
	t.Helper()
	for _, c := range a.log() {
		if c != "hello" {
			t.Fatalf("calls %q: want only hellos", a.log())
		}
	}
}

func TestRegistrarCallsKeepTheirOrder(t *testing.T) {
	a := newAdmin(t)
	r := registrar(a)
	run(t, r)
	waitFor(t, "the sync", func() bool { return r.Status().Connected })
	kb := Mint()
	r.Revoke("wp-never") // never added, so no call
	r.Add("wp-a", Mint())
	r.Add("wp-b", kb)
	r.Revoke("wp-a")
	r.Revoke("wp-a")
	r.Add("wp-c", Mint())
	waitFor(t, "the add of wp-c", func() bool { return isClosed(r.Ready("wp-c")) })
	want := []string{"hello", "session.list", "session.add wp-a", "session.add wp-b", "session.revoke wp-a", "session.add wp-c"}
	if got := a.log(); !slices.Equal(got, want) {
		t.Fatalf("calls %q, want %q", got, want)
	}
	if isClosed(r.Ready("wp-a")) {
		t.Error("a revoked session is ready")
	}
	if k, _ := a.key("wp-b"); k != kb {
		t.Error("the gateway holds another key for wp-b")
	}
	if s := r.Status(); s.Version != "test" || !slices.Equal(s.Features, Features) {
		t.Errorf("status %+v", s)
	}
}

func TestRegistrarSyncsAfterEachConnect(t *testing.T) {
	a := newAdmin(t)
	keep := Mint()
	a.set(func() { a.sessions["wp-old"], a.sessions["wpt-keep"] = Mint(), keep })
	r := registrar(a)
	k1 := Mint()
	r.Add("wp-1", k1) // before Run: the first sync adds it
	run(t, r)
	waitFor(t, "the first ack", func() bool { return isClosed(r.Ready("wp-1")) })
	check := func(stale string) {
		t.Helper()
		if _, ok := a.key(stale); ok {
			t.Errorf("%s is still there: a sync revokes unknown wp-* sessions", stale)
		}
		if k, _ := a.key("wpt-keep"); k != keep {
			t.Error("the sync revoked a wpt-* session")
		}
		if k, _ := a.key("wp-1"); k != k1 {
			t.Error("wp-1 is not there with its key")
		}
	}
	check("wp-old")

	// The gateway stops: Ready resets, and stays open while it is down.
	a.down()
	waitFor(t, "Ready to reset", func() bool { return !isClosed(r.Ready("wp-1")) })
	time.Sleep(200 * time.Millisecond) // a few failed reconnects
	if isClosed(r.Ready("wp-1")) || r.Status().Connected {
		t.Fatalf("ready or connected with no gateway: %+v", r.Status())
	}
	// It comes back with other sessions than warmpoold wants.
	a.set(func() { a.sessions = map[string]string{"wp-stale": Mint(), "wpt-keep": keep} })
	a.up()
	waitFor(t, "the re-add", func() bool { return isClosed(r.Ready("wp-1")) })
	check("wp-stale")
}

func TestRegistrarAddsNothingWithoutAFeature(t *testing.T) {
	a := newAdmin(t)
	a.set(func() { a.features = []string{"admin", "session_sockets", "deny_bounds", "body_shares"} })
	r := registrar(a)
	r.Add("wp-1", Mint())
	run(t, r)
	waitFor(t, "the refusal", func() bool { return r.Status().Error == "the gateway lacks own_addrs" })
	onlyHellos(t, a)
	if isClosed(r.Ready("wp-1")) {
		t.Error("ready on a gateway that lacks a feature")
	}
}

func TestRegistrarReconnectsAfterASlowCall(t *testing.T) {
	a := newAdmin(t)
	a.set(func() { a.delay["session.list"] = 300 * time.Millisecond })
	r := registrar(a)
	r.timeout = 100 * time.Millisecond
	r.Add("wp-1", Mint())
	run(t, r)
	waitFor(t, "the ack", func() bool { return isClosed(r.Ready("wp-1")) })
	hellos := 0
	for _, c := range a.log() {
		if c == "hello" {
			hellos++
		}
	}
	if hellos < 2 {
		t.Fatalf("calls %q: want a reconnect after the slow call", a.log())
	}
}

func TestRegistrarRefusesAReplyOver64KiB(t *testing.T) {
	a := newAdmin(t)
	a.set(func() { a.pad = 60 << 10 })
	r := registrar(a)
	stop := run(t, r)
	waitFor(t, "a 60 KiB hello", func() bool { return r.Status().Connected })
	stop()

	a = newAdmin(t)
	a.set(func() { a.pad = 64 << 10 })
	r = registrar(a)
	r.Add("wp-1", Mint())
	run(t, r)
	waitFor(t, "the refusal", func() bool { return r.Status().Error == errTooLong.Error() })
	onlyHellos(t, a)
}

func TestRegistrarChecksThePeer(t *testing.T) {
	a := newAdmin(t)
	for _, peer := range []func(*net.UnixConn) (uint32, error){
		func(*net.UnixConn) (uint32, error) { return 0, nil },
		func(*net.UnixConn) (uint32, error) { return gwUID + 1, nil },
		func(*net.UnixConn) (uint32, error) { return gwUID, errors.New("no SO_PEERCRED") },
	} {
		r := registrar(a)
		r.Peer = peer
		r.Add("wp-1", Mint())
		stop := run(t, r)
		waitFor(t, "the ALERT", func() bool { return strings.HasPrefix(r.Status().Error, "ALERT: ") })
		stop()
	}
	if got := a.log(); len(got) != 0 {
		t.Fatalf("calls %q: want none to a refused peer", got)
	}
}

func TestRegistrarFlushesRevokesAtStop(t *testing.T) {
	a := newAdmin(t)
	r := registrar(a)
	stop := run(t, r)
	r.Add("wp-1", Mint())
	waitFor(t, "the ack", func() bool { return isClosed(r.Ready("wp-1")) })
	r.Revoke("wp-1")
	stop()
	if _, ok := a.key("wp-1"); ok {
		t.Fatalf("calls %q: the queued revoke was not sent at stop", a.log())
	}

	// A gateway that hangs holds the stop for at most the flush's second.
	a = newAdmin(t)
	r = registrar(a)
	stop = run(t, r)
	r.Add("wp-2", Mint())
	waitFor(t, "the ack", func() bool { return isClosed(r.Ready("wp-2")) })
	a.set(func() { a.delay["session.revoke"] = 5 * time.Second })
	r.Revoke("wp-2")
	start := time.Now()
	stop()
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("stop took %v with a hung gateway, want about 1 s", d)
	}
}

func TestRegistrarLogs(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	a := newAdmin(t)
	k := Mint()
	// A gateway that breaks its own rule and quotes the key.
	a.set(func() { a.testHosts, a.refuseAdd = 2, "session wp-1: value 0 ("+k+") is refused" })
	r := registrar(a)
	r.Add("wp-1", k)
	stop := run(t, r)
	waitFor(t, "the add", func() bool { return slices.Contains(a.log(), "session.add wp-1") })
	stop()
	out := buf.String()
	if strings.Contains(out, k) {
		t.Fatalf("the log holds the key:\n%s", out)
	}
	for _, want := range []string{"2 unsafe_test_hosts", "egress wp-1: the gateway refused the add: session wp-1: value 0 ([key]) is refused"} {
		if !strings.Contains(out, want) {
			t.Errorf("log:\n%s\nwant %q", out, want)
		}
	}
	if isClosed(r.Ready("wp-1")) {
		t.Error("a refused add is ready")
	}
}
