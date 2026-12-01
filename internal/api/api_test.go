package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
	"github.com/dbabi/warmpool/internal/pool"
	"github.com/dbabi/warmpool/internal/service"
	"github.com/dbabi/warmpool/internal/vm"
)

type fakeSvc struct {
	mu       sync.Mutex
	sessions map[string]*service.Session
	files    map[string][]byte
	lastMode service.Mode
	lastPut  *uint32
	lastExec service.ExecRequest
}

// withEgress is a Service with the optional egress stats.
type withEgress struct{ *fakeSvc }

func (withEgress) Egress() any { return map[string]bool{"connected": false} }

func newFakeSvc() *fakeSvc {
	return &fakeSvc{sessions: map[string]*service.Session{}, files: map[string][]byte{}}
}

func (f *fakeSvc) Create(_ context.Context, t string, m service.Mode) (*service.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t == "missing" {
		return nil, service.ErrNoTemplate
	}
	f.lastMode = m
	s := &service.Session{ID: "s1", Template: t, Source: service.SourceWarm, Created: time.Unix(0, 0)}
	f.sessions[s.ID] = s
	return s, nil
}
func (f *fakeSvc) Get(id string) (*service.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sessions[id]; ok {
		return s, nil
	}
	return nil, service.ErrNotFound
}
func (f *fakeSvc) List() []*service.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*service.Session
	for _, s := range f.sessions {
		out = append(out, s)
	}
	return out
}
func (f *fakeSvc) Exec(_ context.Context, id string, r service.ExecRequest) (*service.ExecResult, error) {
	if _, err := f.Get(id); err != nil {
		return nil, err
	}
	if len(r.Argv) == 0 {
		return nil, service.ErrBadRequest
	}
	f.mu.Lock()
	f.lastExec = r
	f.mu.Unlock()
	return &service.ExecResult{ExitCode: 7, Stdout: strings.Join(r.Argv, " ") + r.Stdin, Stderr: r.Stdin}, nil
}
func (f *fakeSvc) PutFile(_ context.Context, id, p string, d []byte, mode *uint32) error {
	if _, err := f.Get(id); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[p] = d
	f.lastPut = mode
	return nil
}
func (f *fakeSvc) GetFile(_ context.Context, id, p string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.files[p]
	if !ok {
		return nil, &agentproto.RemoteError{Op: agentproto.OpGet, Msg: "open " + p + ": no such file"}
	}
	return d, nil
}
func (f *fakeSvc) Snapshot(context.Context, string, string) error { return nil }
func (f *fakeSvc) Destroy(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sessions[id]; !ok {
		return service.ErrNotFound
	}
	delete(f.sessions, id)
	return nil
}
func (f *fakeSvc) PoolStats() pool.Stats { return pool.Stats{Target: 2, Ready: 1} }
func (f *fakeSvc) VMs() service.VMStats  { return service.VMStats{Budget: 23, Free: 20, Waiting: 1} }
func (f *fakeSvc) PoolsStats() map[string]pool.Stats {
	return map[string]pool.Stats{"base": {Target: 2, Ready: 1}, "alt": {Target: 3, Ready: 3}}
}

func do(t *testing.T, h http.Handler, method, url, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://localhost"+url, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAPIFlow(t *testing.T) {
	f := newFakeSvc()
	h := Handler(f, func() any { return []string{"base"} })
	if rec := do(t, h, "POST", "/v1/sessions", ""); rec.Code != 201 || !strings.Contains(rec.Body.String(), `"source":"warm"`) {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/v1/sessions", `{"mode":"cold"}`); rec.Code != 201 || f.lastMode != service.ModeCold {
		t.Fatalf("create cold: %d %s", rec.Code, rec.Body)
	}
	rec := do(t, h, "POST", "/v1/sessions/s1/exec", `{"argv":["echo","hi"]}`)
	var res service.ExecResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != 200 || res.ExitCode != 7 || res.Stdout != "echo hi" {
		t.Fatalf("exec: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "PUT", "/v1/sessions/s1/files?path=/x&mode=600", "data!"); rec.Code != 204 || f.lastPut == nil || *f.lastPut != 0o600 {
		t.Fatalf("put: %d %s mode %v", rec.Code, rec.Body, f.lastPut)
	}
	// mode=0 is a real mode; no mode reaches the service as nil.
	if rec := do(t, h, "PUT", "/v1/sessions/s1/files?path=/z&mode=0", "z"); rec.Code != 204 || f.lastPut == nil || *f.lastPut != 0 {
		t.Fatalf("put mode=0: %d mode %v", rec.Code, f.lastPut)
	}
	if rec := do(t, h, "PUT", "/v1/sessions/s1/files?path=/y", "y"); rec.Code != 204 || f.lastPut != nil {
		t.Fatalf("put without mode: %d mode %v", rec.Code, f.lastPut)
	}
	if rec := do(t, h, "GET", "/v1/sessions/s1/files?path=/x", ""); rec.Code != 200 || rec.Body.String() != "data!" {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/v1/sessions/s1/snapshot", `{"template":"t1"}`); rec.Code != 201 {
		t.Fatalf("snapshot: %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/v1/stats", ""); !strings.Contains(rec.Body.String(), `"pool":{"target":2,"ready":1,`) ||
		!strings.Contains(rec.Body.String(), `"alt":{"target":3,"ready":3,`) || strings.Contains(rec.Body.String(), `"egress"`) {
		t.Fatalf("stats: %s", rec.Body)
	}
	eh := Handler(withEgress{f}, func() any { return nil })
	if rec := do(t, eh, "GET", "/v1/stats", ""); !strings.Contains(rec.Body.String(), `"egress":{"connected":false}`) {
		t.Fatalf("stats with egress: %s", rec.Body)
	}
	if rec := do(t, h, "GET", "/v1/templates", ""); rec.Body.String() != "[\"base\"]\n" {
		t.Fatalf("templates: %s", rec.Body)
	}
	if rec := do(t, h, "DELETE", "/v1/sessions/s1", ""); rec.Code != 204 {
		t.Fatalf("delete: %d", rec.Code)
	}
	if rec := do(t, h, "DELETE", "/v1/sessions/s1", ""); rec.Code != 404 {
		t.Fatalf("delete again: %d", rec.Code)
	}
}

func TestAPIErrors(t *testing.T) {
	f := newFakeSvc()
	h := Handler(f, func() any { return nil })
	cases := []struct {
		method, url, body string
		code              int
	}{
		{"POST", "/v1/sessions", `{"template":"missing"}`, 404},
		{"POST", "/v1/sessions", `{"bogus":1}`, 400},
		{"POST", "/v1/sessions", `not json`, 400},
		{"POST", "/v1/sessions/none/exec", `{"argv":["x"]}`, 404},
		{"GET", "/v1/sessions/none", ``, 404},
		{"GET", "/v1/sessions/s1/files?path=/missing", ``, 400},
		{"PUT", "/v1/sessions/s1/files?path=/x&mode=999", ``, 400},
		{"PATCH", "/v1/sessions", ``, 405},
		{"POST", "/v1/sessions/s1/exec", `{"argv":["x"],"stdin":"a","stdin_b64":"YQ=="}`, 400},
		{"POST", "/v1/sessions/s1/exec", "{\"argv\":[\"x\"],\"stdin\":\"\xff\"}", 400}, // not UTF-8
		{"POST", "/v1/sessions/s1/snapshot", `{"template":"Bad"}`, 400},
		{"POST", "/v1/sessions/s1/snapshot", `{"template":""}`, 400},
		{"POST", "/v1/sessions/s1/snapshot", `{"template":"../x"}`, 400},
	}
	for _, c := range cases {
		if rec := do(t, h, c.method, c.url, c.body); rec.Code != c.code {
			t.Errorf("%s %s: got %d want %d (%s)", c.method, c.url, rec.Code, c.code, rec.Body)
		}
	}
}

func TestRejectsForeignHost(t *testing.T) {
	h := Handler(newFakeSvc(), func() any { return nil })
	req := httptest.NewRequest("GET", "http://evil.example:18150/healthz", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("foreign host: %d", rec.Code)
	}
	for _, host := range []string{"localhost:18150", "127.0.0.1:18150", "[::1]:18150", "warmpool"} {
		req := httptest.NewRequest("GET", "http://"+host+"/healthz", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Errorf("%s: %d", host, rec.Code)
		}
	}
}

func TestUploadLimit(t *testing.T) {
	f := newFakeSvc()
	f.sessions["s1"] = &service.Session{ID: "s1"}
	h := Handler(f, func() any { return nil })
	req := httptest.NewRequest("PUT", "http://localhost/v1/sessions/s1/files?path=/big", io.LimitReader(zeros{}, MaxFile+1))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d", rec.Code)
	}
	req = httptest.NewRequest("PUT", "http://localhost/v1/sessions/s1/files?path=/max", io.LimitReader(zeros{}, MaxFile))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || len(f.files["/max"]) != MaxFile {
		t.Fatalf("MaxFile upload: %d, %d bytes", rec.Code, len(f.files["/max"]))
	}
}

func TestExecBodyLimit(t *testing.T) {
	f := newFakeSvc()
	f.sessions["s1"] = &service.Session{ID: "s1"}
	h := Handler(f, func() any { return nil })
	body := func(n int) string { return `{"argv":["cat"],"stdin":"` + strings.Repeat("a", n) + `"}` }
	if rec := do(t, h, "POST", "/v1/sessions/s1/exec", body(MaxJSON-100)); rec.Code != http.StatusOK {
		t.Fatalf("body under MaxJSON: %d %.200s", rec.Code, rec.Body)
	}
	rec := do(t, h, "POST", "/v1/sessions/s1/exec", body(MaxJSON))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("body over MaxJSON: %d %.200s", rec.Code, rec.Body)
	}
}

// counter counts the bytes written to it.
type counter int

func (c *counter) Write(p []byte) (int, error) { *c += counter(len(p)); return len(p), nil }

func TestMaxJSONFitsAgentMessage(t *testing.T) {
	// Any exec body the API accepts makes an agent message that fits
	// agentproto.MaxMessage: stdin grows 4/3 (base64), other strings at
	// most 2x (U+2028 is escaped in 6 bytes; <, > and & stay 1).
	f := newFakeSvc()
	f.sessions["s1"] = &service.Session{ID: "s1"}
	h := Handler(f, func() any { return nil })
	fill := func(prefix, s, suffix string) string {
		return prefix + strings.Repeat(s, (MaxJSON-len(prefix)-len(suffix))/len(s)) + suffix
	}
	for name, body := range map[string]string{
		"stdin":     fill(`{"argv":["cat"],"stdin":"`, "a", `"}`),
		"stdin_b64": fill(`{"argv":["cat"],"stdin_b64":"`, "YWFh", `"}`),
		"argv":      fill(`{"argv":["`, "\u2028", `"]}`),
		"env":       fill(`{"argv":["x"],"env":["`, `<&>`, `"]}`),
		"dir":       fill(`{"argv":["x"],"dir":"`, "\u2029", `"}`),
	} {
		if rec := do(t, h, "POST", "/v1/sessions/s1/exec", body); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %.200s", name, rec.Code, rec.Body)
		}
		r := f.lastExec // as service.Exec sends it
		var n counter
		req := &agentproto.Request{Op: agentproto.OpExec, Argv: r.Argv, Env: r.Env, Dir: r.Dir, Stdin: []byte(r.Stdin),
			TimeoutMS: int(service.MaxExecTimeout / time.Millisecond)}
		if err := agentproto.Write(&n, req); err != nil || n > 2*MaxJSON+100 {
			t.Fatalf("%s: %d-byte agent message for a %d-byte body: %v", name, n, len(body), err)
		}
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestCheckLoopback(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:18150", "[::1]:18150"} {
		if err := CheckLoopback(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"0.0.0.0:18150", ":18150", "192.168.1.2:18150", "localhost:1"} {
		if err := CheckLoopback(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestWriteErrCodes(t *testing.T) {
	for _, c := range []struct {
		err  error
		code int
	}{
		{errors.Join(errors.New("x"), context.DeadlineExceeded), 504},
		{fmt.Errorf("session busy: %w", context.Canceled), 499},
		{fmt.Errorf("restore: %w", vm.ErrNoSlots), 503},
		{service.ErrTooMany, 503},
		{service.ErrShuttingDown, 503},
		{fmt.Errorf("obtain: %w", pool.ErrClosed), 503},
		{errors.New("other"), 500},
	} {
		var logged bytes.Buffer
		log.SetOutput(&logged)
		rec := httptest.NewRecorder()
		writeErr(rec, c.err)
		log.SetOutput(os.Stderr)
		if rec.Code != c.code {
			t.Errorf("%v: got %d want %d", c.err, rec.Code, c.code)
		}
		full := errors.Is(c.err, service.ErrTooMany) || errors.Is(c.err, vm.ErrNoSlots)
		if ra := rec.Header().Get("Retry-After"); (ra == "1") != full {
			t.Errorf("%v: Retry-After %q", c.err, ra)
		}
		// Only internal errors are logged; a client that left is not one.
		if (logged.Len() > 0) != (c.code == 500) {
			t.Errorf("%v: logged %q", c.err, logged.String())
		}
	}
}

func TestUseB64(t *testing.T) {
	// UTF-8 up to textMax stays text, however escaping grows it: ANSI
	// colour, compact JSON, seq output, TSV, even NULs.
	for _, s := range []string{
		"", "hello world\n", "\x1b[31mFAIL\x1b[0m\n", `["a","b","c"]` + "\n", "1\n2\n3\n4\n5\n6\n7\n8\n9\n",
		"a\tb\tc\n1\t2\t3\n", strings.Repeat("\x00", textMax),
	} {
		if useB64(s) {
			t.Errorf("%.40q: UTF-8 up to textMax must go as text", s)
		}
	}
	// Over textMax, base64 exactly when writeJSON's escaping makes the text
	// over twice as large ("\x00aa" is exactly twice).
	for _, p := range []string{
		"hello\n", "h\u00e9 \u2603", "\x1b[31mred\x1b[0m\n", "a && b <c>", "tab\tsep\r\n", `"q" \ `,
		"\x00", "\x00a", "\x00aa", "\x00aaa", "\x01\x02ab", "\"", "\u2028", "x\u2029y",
	} {
		s := strings.Repeat(p, textMax/len(p)+1)
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(s)
		text, b64 := b.Len()-len(`""`+"\n"), base64.StdEncoding.EncodedLen(len(s))
		if want := text > 2*b64; useB64(s) != want {
			t.Errorf("%q x %d: useB64 %v, but JSON text is %d bytes and base64 %d", p, len(s)/len(p), !want, text, b64)
		}
	}
	if !useB64("ok\xff") {
		t.Error("bytes that are not UTF-8 must go as base64")
	}
}

func TestExecBinaryIO(t *testing.T) {
	f := newFakeSvc()
	f.sessions["s1"] = &service.Session{ID: "s1"}
	h := Handler(f, func() any { return nil })
	raw := "\xff\xfeA\x80"
	body, _ := json.Marshal(map[string]any{"argv": []string{"cat"}, "stdin_b64": []byte(raw)})
	rec := do(t, h, "POST", "/v1/sessions/s1/exec", string(body))
	var res struct {
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		StdoutB64 []byte `json:"stdout_b64"`
		StderrB64 []byte `json:"stderr_b64"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || rec.Code != 200 {
		t.Fatalf("exec: %d %s %v", rec.Code, rec.Body, err)
	}
	if string(res.StdoutB64) != "cat"+raw || string(res.StderrB64) != raw {
		t.Fatalf("b64 fields: %q %q", res.StdoutB64, res.StderrB64)
	}
	// A stream goes once: as base64, its text field is empty.
	if res.Stdout != "" || res.Stderr != "" {
		t.Fatalf("text fields of base64 streams: %q %q", res.Stdout, res.Stderr)
	}
	// Valid UTF-8 output gets no _b64 fields, even with escapes (ANSI
	// colour, quotes), and <, > and & stay as is.
	rec = do(t, h, "POST", "/v1/sessions/s1/exec", `{"argv":["echo"],"stdin":"h\u00e9 <&> \u001b[31m[\"x\"]\u001b[0m\n"}`)
	res.Stderr, res.StderrB64 = "", nil
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || rec.Code != 200 || strings.Contains(rec.Body.String(), "_b64") ||
		!strings.Contains(rec.Body.String(), "<&>") || res.Stderr != "hé <&> \x1b[31m[\"x\"]\x1b[0m\n" {
		t.Fatalf("text exec: %d %s %v", rec.Code, rec.Body, err)
	}
	// Base64 also carries large output that JSON text would blow up (a NUL
	// is 6 bytes as JSON text).
	nuls := strings.Repeat("\x00", textMax+1)
	body, _ = json.Marshal(map[string]any{"argv": []string{"x"}, "stdin": nuls})
	rec = do(t, h, "POST", "/v1/sessions/s1/exec", string(body))
	res.Stderr, res.StderrB64 = "", nil
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || string(res.StderrB64) != nuls || res.Stderr != "" {
		t.Fatalf("NUL output: %d %.200s %v", rec.Code, rec.Body, err)
	}
}

func TestRejectsCrossSiteRequests(t *testing.T) {
	f := newFakeSvc()
	h := Handler(f, func() any { return nil })
	for _, hdr := range []map[string]string{
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Site": "same-site"},
		{"Origin": "http://evil.example"},
		{"Origin": "null"},
	} {
		// What fetch(..., {method: "POST", mode: "no-cors", body: "{}"})
		// sends: no preflight, a text/plain body, Host 127.0.0.1.
		req := httptest.NewRequest("POST", "http://127.0.0.1:18150/v1/sessions", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%v: got %d", hdr, rec.Code)
		}
	}
	if n := len(f.List()); n != 0 {
		t.Fatalf("cross-site requests created %d sessions", n)
	}
	// curl and the Go client send neither header.
	if rec := do(t, h, "POST", "/v1/sessions", "{}"); rec.Code != 201 {
		t.Fatalf("plain client: %d %s", rec.Code, rec.Body)
	}
}

// pipeListener is an in-memory net.Listener: dial hands Accept the other
// end of a net.Pipe, so Serve can be tested without a socket.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "unix"} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	c, s := net.Pipe()
	select {
	case l.conns <- s:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// failListener fails every Accept.
type failListener struct{}

func (failListener) Accept() (net.Conn, error) { return nil, errors.New("accept failed") }
func (failListener) Close() error              { return nil }
func (failListener) Addr() net.Addr            { return &net.UnixAddr{Name: "fail", Net: "unix"} }

func TestServeWaitsForInflightRequests(t *testing.T) {
	l := newPipeListener()
	started, release := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, h, l) }()
	hc := &http.Client{Transport: &http.Transport{DialContext: l.dial}}
	got := make(chan string, 1)
	go func() {
		resp, err := hc.Get("http://localhost/")
		if err != nil {
			got <- err.Error()
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		got <- string(b)
	}()
	<-started
	cancel()
	select {
	case err := <-served:
		t.Fatalf("Serve returned with a request in flight: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case <-l.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("listener still open after ctx ended")
	}
	close(release)
	if s := <-got; s != "done" {
		t.Fatalf("response: %q", s)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

func TestServeStopsAllListenersWhenOneFails(t *testing.T) {
	ok := newPipeListener()
	served := make(chan error, 1)
	go func() { served <- Serve(context.Background(), http.NotFoundHandler(), ok, failListener{}) }()
	var err error
	select {
	case err = <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve kept running after a listener failed")
	}
	if err == nil || !strings.Contains(err.Error(), "accept failed") {
		t.Fatalf("got %v", err)
	}
	select {
	case <-ok.closed:
	default:
		t.Fatal("healthy listener left open")
	}
}

func TestLoneSurrogate(t *testing.T) {
	for in, want := range map[string]bool{
		`{"a":"x"}`:                    false,
		`{"a":"\udcff"}`:               true,  // low, alone
		`{"a":"\ud83d"}`:               true,  // high, alone
		`{"a":"\ud83dx"}`:              true,  // high, then text
		`{"a":"\ud83d\u0041"}`:         true,  // high, then an escaped non-surrogate
		`{"a":"\ud83d\ude00"}`:         false, // an escaped valid pair (U+1F600)
		`{"a":"\ufffd"}`:               false, // an escaped U+FFFD is fine
		"{\"a\":\"\U0001F600\ufffd\"}": false, // the same as raw UTF-8
		`{"a":"\\udcff"}`:              false, // an escaped backslash, then text
		`{"a":"\\\udcff"}`:             true,  // an escaped backslash, then an escape
		`{"\udcff":1}`:                 true,  // keys are strings too
		`{"a":"\"\udcff"}`:             true,  // after an escaped quote, still in the string
		`{"a":"x"} \udcff`:             false, // outside any string: not ours to judge
		`{"a":"\u12"}`:                 false, // malformed: left to the decoder
		`{"a":["ok","\uD800\uDC00"]}`:  false, // upper-case hex, a valid pair
	} {
		if got := loneSurrogate([]byte(in)); got != want {
			t.Errorf("loneSurrogate(%s) = %v, want %v", in, got, want)
		}
	}
}

func TestPathsAndArgsMustBeUTF8(t *testing.T) {
	f := newFakeSvc()
	f.sessions["s1"] = &service.Session{ID: "s1"}
	f.files["/a\xff"] = []byte("other")
	h := Handler(f, func() any { return nil })
	if rec := do(t, h, "PUT", "/v1/sessions/s1/files?path=/a%FF", "x"); rec.Code != 400 || !strings.Contains(rec.Body.String(), "must be UTF-8") {
		t.Fatalf("PUT non-UTF-8 path: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "GET", "/v1/sessions/s1/files?path=/a%FF", ""); rec.Code != 400 {
		t.Fatalf("GET non-UTF-8 path: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{
		`{"argv":["touch","/tmp/\udcff"]}`,
		`{"argv":["env"],"env":["X=\udcfe"]}`,
		`{"argv":["pwd"],"dir":"/tmp/\ud800"}`,
		`{"argv":["cat"],"stdin":"\udcff"}`,
	} {
		if rec := do(t, h, "POST", "/v1/sessions/s1/exec", body); rec.Code != 400 {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	for body, want := range map[string]string{
		`{"argv":["echo","\ud83d\ude00"]}`: "echo \U0001F600",
		`{"argv":["echo","\ufffd"]}`:       "echo \ufffd",
		`{"argv":["echo","\\udcff"]}`:      `echo \udcff`,
	} {
		rec := do(t, h, "POST", "/v1/sessions/s1/exec", body)
		var res service.ExecResult
		_ = json.Unmarshal(rec.Body.Bytes(), &res)
		if rec.Code != 200 || res.Stdout != want {
			t.Errorf("%s: %d %q, want %q", body, rec.Code, res.Stdout, want)
		}
	}
}
