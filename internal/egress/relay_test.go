package egress

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const gwUID = 4242

// fakeGateway serves dir/s/<name>/{proxy,gw}.sock with handle and counts
// the connections it accepted.
type fakeGateway struct {
	accepted atomic.Int64
	lns      []net.Listener
}

func newGateway(t *testing.T, dir, name string, handle func(net.Conn)) *fakeGateway {
	t.Helper()
	g := &fakeGateway{}
	sd := filepath.Join(dir, "s", name)
	if err := os.MkdirAll(sd, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, k := range []Kind{Proxy, API} {
		l, err := net.Listen("unix", filepath.Join(sd, k.socket()))
		if err != nil {
			t.Fatal(err)
		}
		g.lns = append(g.lns, l)
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				g.accepted.Add(1)
				go func() { defer c.Close(); handle(c) }()
			}
		}()
	}
	t.Cleanup(func() {
		for _, l := range g.lns {
			l.Close()
		}
	})
	return g
}

// shortDir is a temp dir short enough for Unix socket paths (macOS: 104 bytes).
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "warmpool-eg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func closedCh() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

func testRelay(dir string) *Relay {
	return &Relay{
		Dir:        dir,
		GatewayUID: gwUID,
		Ready:      func(string) <-chan struct{} { return closedCh() },
		Peer:       func(*net.UnixConn) (uint32, error) { return gwUID, nil },
	}
}

// serve starts session name relaying a loopback listener as kind k and
// returns the listener's address.
func serve(t *testing.T, r *Relay, name string, k Kind) (*Session, string) {
	t.Helper()
	s, err := r.NewSession(name)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.Serve(l, k)
	t.Cleanup(s.Close)
	return s, l.Addr().String()
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func TestCopyBothWays(t *testing.T) {
	dir := shortDir(t)
	reply := randBytes(1 << 20)
	got := make(chan [32]byte, 1)
	newGateway(t, dir, "wp-copy", func(c net.Conn) {
		b, err := io.ReadAll(c) // until the guest's half-close arrives as EOF
		if err != nil {
			t.Error(err)
		}
		got <- sha256.Sum256(b)
		c.Write(reply)
	})
	_, addr := serve(t, testRelay(dir), "wp-copy", Proxy)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sent := randBytes(1 << 20)
	go func() { c.Write(sent); c.(*net.TCPConn).CloseWrite() }()
	back, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("guest read: %v (want a clean EOF)", err)
	}
	if <-got != sha256.Sum256(sent) {
		t.Fatal("the gateway got other bytes")
	}
	if !bytes.Equal(back, reply) {
		t.Fatalf("the guest got %d bytes, not the reply", len(back))
	}
}

// failConn is a gateway connection whose reads fail.
type failConn struct{ *net.UnixConn }

func (failConn) Read([]byte) (int, error) { return 0, errors.New("gateway broke") }

func TestGatewayErrorResetsGuest(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	client, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	guest, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	a, b, err := unixPair()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	copyBoth(guest, failConn{a})
	if _, err := client.Read(make([]byte, 1)); !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("guest read after a gateway error: %v, want ECONNRESET", err)
	}
}

func unixPair() (*net.UnixConn, *net.UnixConn, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, err
	}
	conn := func(fd int) *net.UnixConn {
		f := os.NewFile(uintptr(fd), "pair")
		defer f.Close()
		c, _ := net.FileConn(f)
		return c.(*net.UnixConn)
	}
	return conn(fds[0]), conn(fds[1]), nil
}

func TestCloseLeavesNothing(t *testing.T) {
	dir := shortDir(t)
	hold := make(chan struct{})
	defer close(hold)
	newGateway(t, dir, "wp-close", func(c net.Conn) { <-hold })
	r := testRelay(dir)
	s, addr := serve(t, r, "wp-close", API)
	var clients []net.Conn
	for range 3 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		clients = append(clients, c)
	}
	waitFor(t, "3 relays and their gateway sockets", func() bool { return s.tracked() == 6 })
	s.Close()
	if n := s.tracked(); n != 0 {
		t.Fatalf("%d sockets tracked after Close", n)
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("relay goroutines left after Close")
	}
	for _, c := range clients {
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, syscall.ECONNRESET) {
			t.Fatalf("guest read after Close: %v, want ECONNRESET", err)
		}
	}
	if _, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		t.Fatal("the endpoint still accepts after Close")
	}
	if st := r.Stats(); st.Armed != 0 || st.Open != 0 {
		t.Fatalf("stats after Close: %+v", st)
	}
}

func (s *Session) tracked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestConnCapAnswers503(t *testing.T) {
	dir := shortDir(t)
	hold := make(chan struct{})
	defer close(hold)
	newGateway(t, dir, "wp-cap", func(c net.Conn) { <-hold })
	r := testRelay(dir)
	s, addr := serve(t, r, "wp-cap", Proxy)
	for i := range DefaultLimits.ProxyConns {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("conn %d: %v", i, err)
		}
		defer c.Close()
	}
	waitFor(t, "64 relayed", func() bool { return s.tracked() == 2*DefaultLimits.ProxyConns })
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(c)
	if err != nil && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatal(err)
	}
	if want := refusal("conns"); !bytes.Equal(got, want) {
		t.Fatalf("65th connection got %q, want %q", got, want)
	}
	if r.Refused()["conns"] != 1 {
		t.Fatalf("refusals %v", r.Refused())
	}
}

func TestRefusalPoolFullClosesWithoutAnswer(t *testing.T) {
	dir := shortDir(t)
	r := testRelay(dir)
	r.init()
	for range maxRefusing {
		r.refusing <- struct{}{}
	}
	r.Limits = Limits{ProxyConns: 0, APIConns: 0, Rate: 100, Burst: 100}
	_, addr := serve(t, r, "wp-full", Proxy)
	c, err := net.Dial("tcp", addr)
	if errors.Is(err, syscall.ECONNRESET) {
		return // the RST beat connect() (macOS): closed with no answer
	}
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, _ := io.ReadAll(c)
	if len(got) != 0 {
		t.Fatalf("got %q, want no answer", got)
	}
}

func TestAnswerDrainIsBounded(t *testing.T) {
	pair := func() (net.Conn, net.Conn) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		client, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		server, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		return client, server
	}
	// A client that keeps sending: the drain stops at 1 MiB.
	client, server := pair()
	go func() { client.Write(make([]byte, 3<<20)) }()
	if n := answer(server, refusal("conns")); n != 1<<20 {
		t.Fatalf("drained %d bytes, want 1 MiB", n)
	}
	abort(server)
	client.Close()
	// A client that sends nothing and stays: the drain stops after 1 s.
	client, server = pair()
	defer client.Close()
	start := time.Now()
	answer(server, refusal("conns"))
	if d := time.Since(start); d < 900*time.Millisecond || d > 3*time.Second {
		t.Fatalf("drain took %v, want about 1 s", d)
	}
	abort(server)
}

func TestBucketWaitsPastTheRate(t *testing.T) {
	now := time.Unix(1000, 0)
	var slept []time.Duration
	b := &bucket{rate: 32, burst: 64, tokens: 64, now: func() time.Time { return now },
		sleep: func(_ context.Context, d time.Duration) bool { slept = append(slept, d); now = now.Add(d); return true }}
	for i := range 64 {
		if !b.wait(context.Background()) || len(slept) != 0 {
			t.Fatalf("token %d of the burst waited", i)
		}
	}
	b.wait(context.Background())
	if len(slept) != 1 || slept[0] < 31*time.Millisecond || slept[0] > 32*time.Millisecond {
		t.Fatalf("the 65th waited %v, want 1/32 s", slept)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b.sleep = sleepCtx
	if b.wait(ctx) {
		t.Fatal("wait succeeded after its context ended")
	}
}

func TestReadyGate(t *testing.T) {
	dir := shortDir(t)
	g := newGateway(t, dir, "wp-ready", func(c net.Conn) { c.Write([]byte("hi")) })
	r := testRelay(dir)
	r.init()
	r.readyWait = 200 * time.Millisecond
	var mu sync.Mutex
	ready := make(chan struct{})
	r.Ready = func(string) <-chan struct{} { mu.Lock(); defer mu.Unlock(); return ready }
	_, addr := serve(t, r, "wp-ready", API)

	// No ack: no dial, and a 503 after the wait.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got, _ := io.ReadAll(c)
	c.Close()
	if !bytes.Equal(got, refusal("gateway_unavailable")) || time.Since(start) < 150*time.Millisecond {
		t.Fatalf("got %q after %v", got, time.Since(start))
	}
	if n := g.accepted.Load(); n != 0 {
		t.Fatalf("the gateway was dialed %d times before the ack", n)
	}

	// An ack during the wait lets the connection through.
	c, err = net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	time.Sleep(50 * time.Millisecond)
	close(ready)
	buf := make([]byte, 2)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hi" {
		t.Fatalf("after the ack: %q, %v", buf, err)
	}

	// Both connections waited; a third, after the ack, does not.
	c3, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c3.Close()
	if _, err := io.ReadFull(c3, buf); err != nil {
		t.Fatal(err)
	}
	st := r.Stats()
	if st.Armed != 1 || st.Open != 2 || st.ReadyWaits != 2 || st.ReadyWaitMax < 150*time.Millisecond || st.Refused["gateway_unavailable"] != 1 {
		t.Fatalf("stats %+v", st)
	}
}

func TestPeerCheck(t *testing.T) {
	for _, tc := range []struct {
		uid  uint32
		err  error
		pass bool
	}{{0, nil, false}, {1234, nil, false}, {gwUID, errors.New("no creds"), false}, {gwUID, nil, true}} {
		dir := shortDir(t)
		newGateway(t, dir, "wp-peer", func(c net.Conn) { c.Write([]byte("ok")) })
		r := testRelay(dir)
		r.Peer = func(*net.UnixConn) (uint32, error) { return tc.uid, tc.err }
		_, addr := serve(t, r, "wp-peer", Proxy)
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		got := make([]byte, 2)
		_, rerr := io.ReadFull(c, got)
		c.Close()
		if tc.pass {
			if rerr != nil || string(got) != "ok" {
				t.Errorf("uid %d: %q %v, want the gateway's bytes", tc.uid, got, rerr)
			}
			continue
		}
		if !bytes.HasPrefix(refusal("peer"), got) || r.Refused()["peer"] != 1 {
			t.Errorf("uid %d (%v): got %q, refusals %v; want a 503 and a count", tc.uid, tc.err, got, r.Refused())
		}
	}
}

func TestNewSessionRefusesBadNamesAndRootGateway(t *testing.T) {
	r := testRelay("/nonexistent")
	for _, name := range []string{"", "../x", "WP-1", "a/b", string(make([]byte, 49))} {
		if _, err := r.NewSession(name); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	r.GatewayUID = 0
	if _, err := r.NewSession("wp-1"); err == nil {
		t.Error("a gateway uid of 0 accepted")
	}
}

func TestCheckDir(t *testing.T) {
	uid := uint32(os.Getuid())
	ok := t.TempDir()
	if err := os.Chmod(ok, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CheckDir(ok, uid); err != nil {
		t.Fatalf("a good dir refused: %v", err)
	}
	if err := CheckDir(ok, uid+1); err == nil {
		t.Error("a dir owned by another uid accepted")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(ok, link); err != nil {
		t.Fatal(err)
	}
	if err := CheckDir(link, uid); err == nil {
		t.Error("a symlink accepted")
	}
	for _, mode := range []os.FileMode{0o720, 0o702, 0o777} {
		d := t.TempDir()
		if err := os.Chmod(d, mode); err != nil {
			t.Fatal(err)
		}
		if err := CheckDir(d, uid); err == nil {
			t.Errorf("mode %v accepted", mode)
		}
	}
}

// Refusals in a loop cannot hide an ALERT: each has its own limiter (#49).
func TestRefusalsDoNotHideAnAlert(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	r := testRelay("/nonexistent")
	s, err := r.NewSession("wp-alert")
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		s.note("conns")
	}
	s.alert("ALERT: proxy.sock answered by uid 0")
	s.note("conns")
	out := buf.String()
	if strings.Count(out, "refused a connection") != 1 || !strings.Contains(out, "ALERT") {
		t.Fatalf("log:\n%s\nwant one refusal line and the ALERT", out)
	}
}

func TestCheckDirRefusesASymlinkWithATrailingSlash(t *testing.T) {
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(d, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link + "/", link + "/."} {
		if err := CheckDir(p, uint32(os.Getuid())); err == nil {
			t.Errorf("%s accepted", p)
		}
	}
}
