package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
	lastPut  uint32
}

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
	return &service.ExecResult{ExitCode: 7, Stdout: strings.Join(r.Argv, " ") + r.Stdin, Stderr: r.Stdin}, nil
}
func (f *fakeSvc) PutFile(_ context.Context, id, p string, d []byte, mode uint32) error {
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
	if rec := do(t, h, "PUT", "/v1/sessions/s1/files?path=/x&mode=600", "data!"); rec.Code != 204 || f.lastPut != 0o600 {
		t.Fatalf("put: %d %s mode %o", rec.Code, rec.Body, f.lastPut)
	}
	if rec := do(t, h, "GET", "/v1/sessions/s1/files?path=/x", ""); rec.Code != 200 || rec.Body.String() != "data!" {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	if rec := do(t, h, "POST", "/v1/sessions/s1/snapshot", `{"template":"t1"}`); rec.Code != 201 {
		t.Fatalf("snapshot: %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/v1/stats", ""); !strings.Contains(rec.Body.String(), `"ready":1`) {
		t.Fatalf("stats: %s", rec.Body)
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
	// Exec stdin is bounded by MaxJSON, not by the smaller MaxFile.
	body := func(n int) string { return `{"argv":["cat"],"stdin":"` + strings.Repeat("a", n) + `"}` }
	if rec := do(t, h, "POST", "/v1/sessions/s1/exec", body(MaxFile+1)); rec.Code != http.StatusOK {
		t.Fatalf("stdin over MaxFile: %d %.200s", rec.Code, rec.Body)
	}
	rec := do(t, h, "POST", "/v1/sessions/s1/exec", body(MaxJSON))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("body over MaxJSON: %d %.200s", rec.Code, rec.Body)
	}
}

func TestMaxJSONFitsAgentMessage(t *testing.T) {
	// An exec body of MaxJSON that is all stdin still fits one agent
	// message once stdin is base64.
	req := &agentproto.Request{Op: agentproto.OpExec, Argv: []string{"cat"}, Stdin: make([]byte, MaxJSON)}
	if err := agentproto.Write(io.Discard, req); err != nil {
		t.Fatal(err)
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
		{fmt.Errorf("restore: %w", vm.ErrNoSlots), 503},
		{fmt.Errorf("obtain: %w", pool.ErrClosed), 503},
		{errors.New("other"), 500},
	} {
		rec := httptest.NewRecorder()
		writeErr(rec, c.err)
		if rec.Code != c.code {
			t.Errorf("%v: got %d want %d", c.err, rec.Code, c.code)
		}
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
	// The string fields still carry the text, with U+FFFD for bad bytes.
	if res.Stderr != "\ufffd\ufffdA\ufffd" {
		t.Fatalf("stderr: %q", res.Stderr)
	}
	// Valid UTF-8 output gets no _b64 fields.
	rec = do(t, h, "POST", "/v1/sessions/s1/exec", `{"argv":["echo"],"stdin":"h\u00e9"}`)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "_b64") || !strings.Contains(rec.Body.String(), `"stderr":"hé"`) {
		t.Fatalf("text exec: %d %s", rec.Code, rec.Body)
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
