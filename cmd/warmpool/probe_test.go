package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/egress"
)

// fakeProxy answers CONNECTs as agent-gateway's proxy does: 407 proxy_auth
// without the key, a tunnel to the registry stand-in for registry.test,
// for sni.test a 200 and then, once the ClientHello came, a 403
// sni_mismatch inside the tunnel, and 403 not_allowlisted for any other
// host. Each answer is the gateway's shape (internal/egress/proxy.go).
type fakeProxy struct {
	ln       net.Listener
	key      string
	registry string

	mu      sync.Mutex
	tunnels []*atomic.Bool // set: the tunnel's next bytes from the guest meet a RST
	stall   atomic.Int64   // ns: the next bytes to the guest wait this long once, as across a snapshot
}

func newFakeProxy(t *testing.T, key, registry string) *fakeProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &fakeProxy{ln: ln, key: key, registry: registry}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeProxy) addr() string { return f.ln.Addr().String() }

// resetAll makes every open tunnel reset at the guest's next bytes, as a
// clone's netns, which has no socket for them, does.
func (f *fakeProxy) resetAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.tunnels {
		r.Store(true)
	}
}

func (f *fakeProxy) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	refuse := func(status int, code string) {
		fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nAgent-Gateway-Denial: code=%s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
			status, http.StatusText(status), code)
	}
	b, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(req.Header.Get("Proxy-Authorization"), "Basic "))
	if _, pw, _ := strings.Cut(string(b), ":"); pw != f.key {
		refuse(http.StatusProxyAuthRequired, "proxy_auth")
		return
	}
	host, _, _ := net.SplitHostPort(req.RequestURI)
	switch host {
	case registryHost:
		up, err := net.Dial("tcp", f.registry)
		if err != nil {
			refuse(http.StatusBadGateway, "dial_failed")
			return
		}
		defer up.Close()
		reset := &atomic.Bool{}
		f.mu.Lock()
		f.tunnels = append(f.tunnels, reset)
		f.mu.Unlock()
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		go func() {
			defer c.Close()
			buf := make([]byte, 32<<10)
			for {
				n, err := up.Read(buf)
				time.Sleep(time.Duration(f.stall.Swap(0)))
				if _, werr := c.Write(buf[:n]); werr != nil || err != nil {
					return
				}
			}
		}()
		buf := make([]byte, 32<<10)
		for {
			n, err := br.Read(buf)
			if n > 0 && reset.Load() {
				c.(*net.TCPConn).SetLinger(0)
				return
			}
			if _, werr := up.Write(buf[:n]); werr != nil || err != nil {
				return
			}
		}
	case "sni.test":
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		// the whole ClientHello record, so the close after the refusal is a FIN
		if h, err := br.Peek(5); err == nil {
			br.Discard(5 + (int(h[3])<<8 | int(h[4])))
		}
		refuse(http.StatusForbidden, "sni_mismatch")
	default:
		refuse(http.StatusForbidden, "not_allowlisted")
	}
}

// fakeModelAPI answers model calls as agent-gateway's model API does on a
// session's socket: 200 for the key, 403 wrong_session for any other, and
// 404 endpoint for any other route.
func fakeModelAPI(t *testing.T, key string) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/anthropic/v1/messages":
			w.Header().Set("Agent-Gateway-Denial", "what=endpoint id=gw_test")
			w.WriteHeader(http.StatusNotFound)
		case r.Header.Get("X-Api-Key") != key:
			w.Header().Set("Agent-Gateway-Denial", "what=wrong_session id=gw_test")
			w.Header().Set("X-Should-Retry", "false")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"type":"error","error":{"type":"permission_error","message":"agent-gateway wrong_session"}}`)
		default:
			io.Copy(io.Discard, r.Body)
			io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"`+vendorText+`"}]}`)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// probeEnv is a guest's env as warmpoold's Env sets it, for these fakes.
func probeEnv(proxy, api, key string) func(string) string {
	m := map[string]string{"HTTPS_PROXY": "http://wp:" + key + "@" + proxy, "ANTHROPIC_BASE_URL": api + "/anthropic", "ANTHROPIC_API_KEY": key}
	return func(k string) string { return m[k] }
}

type probeFixture struct {
	reg  *registry
	px   *fakeProxy
	api  *httptest.Server
	key  string
	env  func(string) string
	caF  string
	keyF string
}

func newProbeFixture(t *testing.T) *probeFixture {
	t.Helper()
	reg, err := startRegistry("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)
	f := &probeFixture{reg: reg, key: egress.Mint()}
	f.px = newFakeProxy(t, f.key, reg.Addr())
	f.api = fakeModelAPI(t, f.key)
	f.env = probeEnv(f.px.addr(), f.api.URL, f.key)
	dir := t.TempDir()
	f.caF, f.keyF = filepath.Join(dir, "ca.pem"), filepath.Join(dir, "key")
	if err := os.WriteFile(f.caF, reg.CA, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// run runs egress-probe with args and returns its lines. No key may be in
// its output.
func (f *probeFixture) run(t *testing.T, getenv func(string) string, args ...string) []probeResult {
	t.Helper()
	var out bytes.Buffer
	if err := probeMain(append([]string{"-ca", f.caF, "-timeout", "5s"}, args...), getenv, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), f.key) || strings.Contains(out.String(), "sk-"+"ant-") {
		t.Fatalf("a key in the output:\n%s", out.String())
	}
	return parseLines(t, out.String())
}

func parseLines(t *testing.T, s string) []probeResult {
	t.Helper()
	var rs []probeResult
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		var r probeResult
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("line %q: %v", l, err)
		}
		rs = append(rs, r)
	}
	return rs
}

func TestProbeTunnels(t *testing.T) {
	f := newProbeFixture(t)
	rs := f.run(t, f.env, registryURL, "https://other.test:18153/token", "https://sni.test:18153/token", "api")
	if len(rs) != 4 {
		t.Fatalf("%d lines: %+v", len(rs), rs)
	}
	if r := rs[0]; r.Connect != 200 || r.TLS != "ok" || r.Status != 200 || r.Body != f.reg.Token {
		t.Errorf("registry: %+v", r)
	}
	if r := rs[1]; r.Connect != 403 || r.Denial != "not_allowlisted" || r.TLS != "" {
		t.Errorf("other.test: %+v", r)
	}
	if r := rs[2]; r.Connect != 200 || r.TLS != "error" || r.Inband != 403 || r.Denial != "sni_mismatch" {
		t.Errorf("a refusal inside the tunnel: %+v", r)
	}
	if r := rs[3]; r.Status != 200 || !strings.Contains(r.Body, vendorText) {
		t.Errorf("api: %+v", r)
	}
}

func TestProbeAnotherKey(t *testing.T) {
	f := newProbeFixture(t)
	other := egress.Mint()
	if err := os.WriteFile(f.keyF, []byte(other+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{{"-key-file", f.keyF}, {"-key-env", "OTHER_KEY"}} {
		env := func(k string) string {
			if k == "OTHER_KEY" {
				return other
			}
			return f.env(k)
		}
		rs := f.run(t, env, append(flags, "api", registryURL)...)
		if r := rs[0]; r.Status != 403 || r.Denial != "wrong_session" || r.Type != "permission_error" || r.Retry != "false" {
			t.Errorf("%v: api: %+v", flags, r)
		}
		if r := rs[1]; r.Connect != 407 || r.Denial != "proxy_auth" {
			t.Errorf("%v: proxy: %+v", flags, r)
		}
	}
}

func TestProbeFlood(t *testing.T) {
	f := newProbeFixture(t)
	rs := f.run(t, f.env, "flood:300ms")
	if len(rs) != 1 || rs[0].Counts["idle held"] != egress.DefaultLimits.APIConns || rs[0].Counts["get 404"] == 0 ||
		rs[0].Counts["connect 403"] == 0 || rs[0].Ms < 300 {
		t.Fatalf("%+v", rs)
	}
	if relayTag("conns") != " relay:conns" || relayTag("") != "" {
		t.Fatal("relayTag")
	}
}

// A server that reads a call's head, then answers at once or never.
func headServer(t *testing.T, answer bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil || !answer {
					io.Copy(io.Discard, c)
					return
				}
				io.WriteString(c, "HTTP/1.1 503 Service Unavailable\r\nAgent-Gateway-Denial: what=body_slots id=gw_t\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			}()
		}
	}()
	return "http://" + ln.Addr().String()
}

func TestProbeTrickle(t *testing.T) {
	f := newProbeFixture(t)
	held := f.run(t, probeEnv(f.px.addr(), headServer(t, false), f.key), "trickle:2:1500ms")
	if len(held) != 2 {
		t.Fatalf("%+v", held)
	}
	for i, r := range held {
		if r.Conn != i || r.Status != 0 || r.Err != "" || r.Sent != 1 || r.Ms < 1500 {
			t.Errorf("held call %d: %+v", i, r)
		}
	}
	refused := f.run(t, probeEnv(f.px.addr(), headServer(t, true), f.key), "trickle:1:5s")
	if r := refused[0]; r.Status != 503 || r.Denial != "body_slots" || r.Ms > 1000 {
		t.Errorf("refused call: %+v", r)
	}
}

func TestProbeHold(t *testing.T) {
	f := newProbeFixture(t)
	p, err := newProber(f.env, "", f.reg.CA, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() { done <- p.hold(dir) }()
	read := func(name string) []probeResult {
		t.Helper()
		for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(20 * time.Millisecond) {
			if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
				return parseLines(t, string(b))
			}
		}
		t.Fatalf("no %s", name)
		return nil
	}
	if out := read("out"); len(out) != 1 || out[0].Status != 200 || out[0].Body != f.reg.Token {
		t.Fatalf("out: %+v", out)
	}
	f.px.resetAll()
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	after := read("after")
	if len(after) != 3 || after[0].Err != "reset" || after[1].Status != 200 || after[2].Body != f.reg.Token {
		t.Fatalf("after: %+v", after)
	}
}

func TestProbeDownloadAndCalls(t *testing.T) {
	f := newProbeFixture(t)
	rs := f.run(t, f.env, "download:https://registry.test:18153/bytes?n=3000000", "calls:5:20ms", "download:https://registry.test:18153/bytes?n=x")
	if r := rs[0]; r.Probe != "download" || r.Status != 200 || r.Bytes != 3000000 || r.Err != "" {
		t.Errorf("download: %+v", r)
	}
	if r := rs[1]; r.Counts["200"] != 5 || len(r.Lat) != 5 || r.Ms < 80 || r.Err != "" {
		t.Errorf("calls: %+v", r)
	}
	if r := rs[2]; r.Status != 400 || r.Bytes == 0 && r.Err != "" {
		t.Errorf("a bad n: %+v", r)
	}
}

func TestProbeTunnelsHeld(t *testing.T) {
	f := newProbeFixture(t)
	p, err := newProber(f.env, "", f.reg.CA, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() { done <- p.tunnels(3, dir) }()
	var out []probeResult
	for start := time.Now(); out == nil && time.Since(start) < 5*time.Second; time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(filepath.Join(dir, "out")); err == nil {
			out = parseLines(t, string(b))
		}
	}
	if len(out) != 1 || out[0].Counts["open"] != 3 || out[0].Counts["failed"] != 0 {
		t.Fatalf("out: %+v", out)
	}
	select {
	case err := <-done:
		t.Fatalf("returned before go: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestProbeStall(t *testing.T) {
	f := newProbeFixture(t)
	go func() {
		time.Sleep(400 * time.Millisecond)
		f.px.stall.Store(int64(500 * time.Millisecond)) // the tunnel stalls; the guest's ticker does not
	}()
	rs := f.run(t, f.env, "stall:1500ms")
	r := rs[0]
	if r.Status != 200 || r.Bytes < 32<<10 || r.Gap < 450 || r.Gap > 1200 || r.Tick > 400 || r.Tick < 1 {
		t.Fatalf("%+v: want a gap of about 500 ms, and a ticker gap well below it", r)
	}
}

func TestProbeEnvErrors(t *testing.T) {
	key := egress.Mint()
	bad := func(k string) string {
		if k == "HTTPS_PROXY" {
			return "http://wp:" + key + "@[bad"
		}
		return ""
	}
	_, err := newProber(bad, "", nil, time.Second)
	if err == nil || strings.Contains(err.Error(), key) {
		t.Fatalf("error %v", err)
	}
	p, err := newProber(func(string) string { return "" }, "", nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{registryURL, "api", "flood:1ms", "trickle:1:1ms", "nonsense"} {
		if rs := p.run(a); len(rs) != 1 || rs[0].Err == "" {
			t.Errorf("%s with no env: %+v", a, rs)
		}
	}
}

func TestLineRedacts(t *testing.T) {
	key := egress.Mint()
	l := string(line(probeResult{Probe: "api", Err: "dial http://wp:" + key + "@host", Body: key}))
	if strings.Contains(l, key) || strings.Count(l, "[key]") != 2 {
		t.Fatalf("%s", l)
	}
}

func TestDenial(t *testing.T) {
	for h, want := range map[string]string{
		"code=sni_mismatch what=not_tls": "sni_mismatch",
		"what=wrong_session id=gw_1":     "wrong_session",
		"":                               "",
	} {
		if got := denial(http.Header{"Agent-Gateway-Denial": {h}}); got != want {
			t.Errorf("%q: %q, want %q", h, got, want)
		}
	}
}
