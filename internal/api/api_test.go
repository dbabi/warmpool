package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
	"github.com/dbabi/warmpool/internal/pool"
	"github.com/dbabi/warmpool/internal/service"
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
	return &service.ExecResult{ExitCode: 7, Stdout: strings.Join(r.Argv, " ")}, nil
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

func TestWriteErrTimeout(t *testing.T) {
	rec := httptest.NewRecorder()
	writeErr(rec, errors.Join(errors.New("x"), context.DeadlineExceeded))
	if rec.Code != 504 {
		t.Fatal(rec.Code)
	}
}
