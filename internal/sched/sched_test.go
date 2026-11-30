package sched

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
)

// fakeHost is a warmpoold stand-in: its stats, templates and the calls it got.
type fakeHost struct {
	mu        sync.Mutex
	ready     map[string]int
	free      int
	templates []string
	down      bool
	calls     []string // "METHOD path"
	srv       *httptest.Server
}

func newFakeHost(t *testing.T, templates ...string) *fakeHost {
	f := &fakeHost{ready: map[string]int{}, templates: templates}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeHost) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
	if f.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/v1/stats":
		pools := map[string]any{}
		for t, n := range f.ready {
			pools[t] = map[string]int{"ready": n}
		}
		json.NewEncoder(w).Encode(map[string]any{"pools": pools, "vms": map[string]int{"free": f.free}})
	case r.URL.Path == "/v1/templates": // warmpoold's shape: []vm.Template
		var ts []map[string]any
		for _, t := range f.templates {
			ts = append(ts, map[string]any{"name": t, "vcpus": 1, "mem_mib": 256, "source": "boot"})
		}
		json.NewEncoder(w).Encode(ts)
	case r.Method == "POST" && r.URL.Path == "/v1/sessions":
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":"s1","template":"alt","source":"warm"}`+"\n")
	case r.Method == "GET" && r.URL.Path == "/v1/sessions":
		io.WriteString(w, `[{"id":"s1"},{"id":"s2"}]`+"\n")
	case r.Method == "DELETE":
		w.WriteHeader(http.StatusNoContent)
	default:
		io.WriteString(w, `{"exit_code":0,"stdout":"ok"}`+"\n")
	}
}

func (f *fakeHost) set(ready map[string]int, free int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ready, f.free = ready, free
}

func (f *fakeHost) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func newSched(t *testing.T, hosts map[string]*fakeHost) *Scheduler {
	t.Helper()
	var hs []Host
	for _, name := range []string{"a", "b", "c"} {
		if f := hosts[name]; f != nil {
			hs = append(hs, Host{Name: name, URL: f.srv.URL})
		}
	}
	s, err := New(http.DefaultClient, "base", hs)
	if err != nil {
		t.Fatal(err)
	}
	s.PollOnce(context.Background())
	return s
}

func pick(t *testing.T, s *Scheduler, template string) string {
	t.Helper()
	h, err := s.Pick(template)
	if err != nil {
		t.Fatal(err)
	}
	return h.Name
}

func TestPickPrefersAReadyPoolVM(t *testing.T) {
	a, b := newFakeHost(t, "base", "alt"), newFakeHost(t, "base", "alt")
	a.set(map[string]int{"alt": 1}, 2)
	b.set(map[string]int{"base": 4}, 10)
	s := newSched(t, map[string]*fakeHost{"a": a, "b": b})
	if got := pick(t, s, "alt"); got != "a" {
		t.Fatalf("picked %s, want a: its pool for alt has a ready VM", got)
	}
	// That VM is counted as taken until the next poll: b has more free units.
	if got := pick(t, s, "alt"); got != "b" {
		t.Fatalf("second pick %s, want b", got)
	}
	if got := pick(t, s, ""); got != "b" {
		t.Fatalf("an empty template is base: picked %s, want b (ready base VMs)", got)
	}
}

func TestPickMostFreeThenLeastRecent(t *testing.T) {
	a, b := newFakeHost(t, "base"), newFakeHost(t, "base")
	a.set(nil, 3)
	b.set(nil, 5)
	s := newSched(t, map[string]*fakeHost{"a": a, "b": b})
	var got []string
	for range 6 {
		got = append(got, pick(t, s, "base"))
	}
	// b while it has more free units (5, 4), then turns: 3 vs 3, 2 vs 2, ...
	if strings.Join(got, "") != "bbabab" {
		t.Fatalf("picks %v, want b b a b a b", got)
	}
}

func TestPickSkipsHostsThatAreDownOrLackTheTemplate(t *testing.T) {
	a, b := newFakeHost(t, "base", "alt"), newFakeHost(t, "base")
	a.set(nil, 1)
	b.set(nil, 9)
	s := newSched(t, map[string]*fakeHost{"a": a, "b": b})
	if got := pick(t, s, "alt"); got != "a" {
		t.Fatalf("picked %s; b has no alt", got)
	}
	a.mu.Lock()
	a.down = true
	a.mu.Unlock()
	s.PollOnce(context.Background())
	s.PollOnce(context.Background())
	if got := pick(t, s, "alt"); got != "a" {
		t.Fatalf("a went down after 2 failed polls (picked %s); want 3", got)
	}
	s.PollOnce(context.Background())
	if _, err := s.Pick("alt"); !errors.Is(err, ErrNoHost) {
		t.Fatalf("with a down: %v, want ErrNoHost", err)
	}
	a.mu.Lock()
	a.down = false
	a.mu.Unlock()
	s.PollOnce(context.Background())
	if got := pick(t, s, "alt"); got != "a" {
		t.Fatalf("a is back: picked %s", got)
	}
}

func TestRoutesByHostInTheSessionID(t *testing.T) {
	a, b := newFakeHost(t, "base", "alt"), newFakeHost(t, "base")
	a.set(map[string]int{"alt": 1}, 1)
	b.set(nil, 1)
	s := newSched(t, map[string]*fakeHost{"a": a, "b": b})
	h := s.Handler()
	do := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	rec := do("POST", "/v1/sessions", `{"template":"alt"}`)
	var sess struct{ ID string }
	if json.Unmarshal(rec.Body.Bytes(), &sess); rec.Code != http.StatusCreated || sess.ID != "a.s1" {
		t.Fatalf("create: %d %s, want 201 with id a.s1", rec.Code, rec.Body)
	}
	if rec := do("POST", "/v1/sessions/a.s1/exec", `{"argv":["true"]}`); rec.Code != 200 {
		t.Fatalf("exec: %d %s", rec.Code, rec.Body)
	}
	if rec := do("GET", "/v1/sessions/b.s9/files?path=/etc/hostname", ""); rec.Code != 200 {
		t.Fatalf("get file: %d", rec.Code)
	}
	if rec := do("DELETE", "/v1/sessions/b.s9", ""); rec.Code != http.StatusNoContent {
		t.Fatalf("destroy: %d", rec.Code)
	}
	for _, bad := range []string{"/v1/sessions/c.s1", "/v1/sessions/s1", "/v1/sessions/a."} {
		if rec := do("GET", bad, ""); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", bad, rec.Code)
		}
	}
	callsA, callsB := strings.Join(a.got(), " | "), strings.Join(b.got(), " | ")
	if !strings.Contains(callsA, "POST /v1/sessions/s1/exec") || strings.Contains(callsA, "s9") {
		t.Fatalf("host a got: %s", callsA)
	}
	if !strings.Contains(callsB, "GET /v1/sessions/s9/files?path=/etc/hostname") || !strings.Contains(callsB, "DELETE /v1/sessions/s9") {
		t.Fatalf("host b got: %s", callsB)
	}
	rec = do("GET", "/v1/sessions", "")
	var list []struct{ ID string }
	json.Unmarshal(rec.Body.Bytes(), &list)
	var ids []string
	for _, x := range list {
		ids = append(ids, x.ID)
	}
	if strings.Join(ids, ",") != "a.s1,a.s2,b.s1,b.s2" {
		t.Fatalf("list: %v", ids)
	}
}

func TestNoHostIs503WithRetryAfter(t *testing.T) {
	a := newFakeHost(t, "base")
	s := newSched(t, map[string]*fakeHost{"a": a})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/v1/sessions", strings.NewReader(`{"template":"nope"}`)))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("%d %q", rec.Code, rec.Header().Get("Retry-After"))
	}
}

func TestNewRefusesBadHostNames(t *testing.T) {
	for _, hs := range [][]Host{nil, {{Name: "a.b", URL: "https://x"}}, {{Name: "A", URL: "https://x"}}, {{Name: "a", URL: "https://x"}, {Name: "a", URL: "https://y"}}} {
		if _, err := New(http.DefaultClient, "base", hs); err == nil {
			t.Errorf("%v accepted", hs)
		}
	}
}

func TestEachSkipsDownHostsAndRunsAtOnce(t *testing.T) {
	a, b := newFakeHost(t, "base"), newFakeHost(t, "base")
	s := newSched(t, map[string]*fakeHost{"a": a, "b": b})
	b.mu.Lock()
	b.down = true
	b.mu.Unlock()
	for range 3 {
		s.PollOnce(context.Background())
	}
	got := s.each(context.Background(), "/v1/stats")
	if _, ok := got["a"]; !ok || len(got) != 1 {
		t.Fatalf("each: %v, want a's reply only", got)
	}
	before := len(b.got())
	s.each(context.Background(), "/v1/stats")
	if len(b.got()) != before {
		t.Fatal("a host marked down was still asked")
	}
}
