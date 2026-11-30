// Package sched places sessions on several warmpoold hosts and routes each
// later call to the host that has the session (#42; DECISIONS.md, "Several
// hosts"). It serves the same session API as warmpoold.
package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Host is one warmpoold, reached at URL (https://10.0.0.5:18153).
type Host struct {
	Name string
	URL  string
}

var validHost = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// Scheduler is safe for concurrent use.
type Scheduler struct {
	client   *http.Client // with the scheduler's client certificate
	template string       // what an empty template means: every host's -template
	hosts    []*host
	every    time.Duration // stats poll interval
	now      func() time.Time
	mu       sync.Mutex // guards each host's state
}

type host struct {
	Host
	up        bool
	fails     int
	templates map[string]bool
	ready     map[string]int // pool VMs ready, by template
	free      int            // free VM units (#8 budget)
	picked    time.Time      // last chosen
}

// hostStats is what the scheduler reads of a host's GET /v1/stats.
type hostStats struct {
	Pools map[string]struct {
		Ready int `json:"ready"`
	} `json:"pools"`
	VMs struct {
		Free int `json:"free"`
	} `json:"vms"`
}

// New returns a scheduler over hosts. Host names must be unique, 1-32 of
// a-z, 0-9 and -: a session id is "<host>.<id>".
func New(client *http.Client, defaultTemplate string, hosts []Host) (*Scheduler, error) {
	s := &Scheduler{client: client, template: defaultTemplate, every: time.Second, now: time.Now}
	seen := map[string]bool{}
	for _, h := range hosts {
		if !validHost.MatchString(h.Name) || seen[h.Name] {
			return nil, fmt.Errorf("sched: bad or repeated host name %q", h.Name)
		}
		seen[h.Name] = true
		s.hosts = append(s.hosts, &host{Host: h})
	}
	if len(s.hosts) == 0 {
		return nil, errors.New("sched: no hosts")
	}
	return s, nil
}

// Run polls every host until ctx ends.
func (s *Scheduler) Run(ctx context.Context) {
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		s.PollOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// PollOnce reads every host's stats and templates. A host that fails three
// polls in a row is down until one succeeds.
func (s *Scheduler) PollOnce(ctx context.Context) {
	var wg sync.WaitGroup
	for _, h := range s.hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var st hostStats
			var tmpls []struct { // warmpoold sends []vm.Template
				Name string `json:"name"`
			}
			err := s.getJSON(ctx, h, "/v1/stats", &st)
			if err == nil {
				err = s.getJSON(ctx, h, "/v1/templates", &tmpls)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if err != nil {
				if h.fails++; h.fails >= 3 && h.up {
					h.up = false
					log.Printf("sched: host %s down: %v", h.Name, err)
				}
				return
			}
			if !h.up {
				log.Printf("sched: host %s up", h.Name)
			}
			h.up, h.fails, h.free = true, 0, st.VMs.Free
			h.ready = map[string]int{}
			for name, p := range st.Pools {
				h.ready[name] = p.Ready
			}
			h.templates = map[string]bool{}
			for _, t := range tmpls {
				h.templates[t.Name] = true
			}
		}()
	}
	wg.Wait()
}

func (s *Scheduler) getJSON(ctx context.Context, h *host, path string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", h.URL+path, nil)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", path, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

// ErrNoHost means no up host has the template.
var ErrNoHost = errors.New("sched: no host is up with that template")

// Pick chooses a host for a create of template: first one whose pool for
// it has a ready VM, else the most free VM units; ties go to the host
// chosen least recently.
func (s *Scheduler) Pick(template string) (*Host, error) {
	if template == "" {
		template = s.template
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var cands []*host
	for _, h := range s.hosts {
		if h.up && h.templates[template] {
			cands = append(cands, h)
		}
	}
	if len(cands) == 0 {
		return nil, fmt.Errorf("%w: %q", ErrNoHost, template)
	}
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if wa, wb := a.ready[template] > 0, b.ready[template] > 0; wa != wb {
			return wa
		}
		if a.free != b.free {
			return a.free > b.free
		}
		return a.picked.Before(b.picked)
	})
	h := cands[0]
	h.picked = s.now()
	// Until the next poll, count what this create takes.
	if h.ready[template] > 0 {
		h.ready[template]--
	} else if h.free > 0 {
		h.free--
	}
	return &h.Host, nil
}

func (s *Scheduler) byName(name string) *host {
	for _, h := range s.hosts {
		if h.Name == name {
			return h
		}
	}
	return nil
}

// Handler serves the session API: creates go to the host Pick chooses,
// every other session call to the host named in its id.
func (s *Scheduler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("POST /v1/sessions", s.create)
	mux.HandleFunc("GET /v1/sessions", s.list)
	mux.HandleFunc("GET /v1/stats", func(w http.ResponseWriter, r *http.Request) { s.fanOut(w, r, "/v1/stats") })
	mux.HandleFunc("GET /v1/templates", func(w http.ResponseWriter, r *http.Request) { s.fanOut(w, r, "/v1/templates") })
	mux.HandleFunc("/v1/sessions/{id}", s.route)
	mux.HandleFunc("/v1/sessions/{id}/{op}", s.route)
	return mux
}

func (s *Scheduler) create(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "body too large or unreadable", http.StatusRequestEntityTooLarge)
		return
	}
	var req struct {
		Template string `json:"template"`
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
	}
	h, err := s.Pick(req.Template)
	if err != nil {
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	s.forward(w, r, h, "/v1/sessions", body)
}

// route forwards a call on session "<host>.<id>" to that host as <id>.
func (s *Scheduler) route(w http.ResponseWriter, r *http.Request) {
	name, id, ok := strings.Cut(r.PathValue("id"), ".")
	h := s.byName(name)
	if !ok || h == nil || id == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	path := "/v1/sessions/" + id
	if op := r.PathValue("op"); op != "" {
		path += "/" + op
	}
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		http.Error(w, "body too large or unreadable", http.StatusRequestEntityTooLarge)
		return
	}
	s.forward(w, r, &h.Host, path, body)
}

// forward sends the request to h and copies the answer back, renaming the
// session it describes "<host>.<id>".
func (s *Scheduler) forward(w http.ResponseWriter, r *http.Request, h *Host, path string, body []byte) {
	req, err := http.NewRequestWithContext(r.Context(), r.Method, h.URL+path, bytes.NewReader(body))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "host " + h.Name + ": " + err.Error()})
		return
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "host " + h.Name + ": " + err.Error()})
		return
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		out = renameSessions(out, h.Name)
	}
	for _, k := range []string{"Content-Type", "Retry-After"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	w.Write(out)
}

// renameSessions prefixes the id of a session object, or of each session
// in a list, with the host's name. Other JSON passes unchanged.
func renameSessions(b []byte, host string) []byte {
	var one map[string]json.RawMessage
	if json.Unmarshal(b, &one) == nil {
		if rename(one, host) {
			if out, err := json.Marshal(one); err == nil {
				return append(out, '\n')
			}
		}
		return b
	}
	var many []map[string]json.RawMessage
	if json.Unmarshal(b, &many) == nil {
		for _, m := range many {
			rename(m, host)
		}
		if out, err := json.Marshal(many); err == nil {
			return append(out, '\n')
		}
	}
	return b
}

func rename(m map[string]json.RawMessage, host string) bool {
	raw, ok := m["id"]
	if !ok {
		return false
	}
	var id string
	if json.Unmarshal(raw, &id) != nil {
		return false
	}
	m["id"], _ = json.Marshal(host + "." + id)
	return true
}

func (s *Scheduler) list(w http.ResponseWriter, r *http.Request) {
	replies := s.each(r.Context(), "/v1/sessions")
	all := []json.RawMessage{}
	for _, h := range s.hosts {
		var sessions []map[string]json.RawMessage
		if json.Unmarshal(replies[h.Name], &sessions) != nil {
			continue // a host that is down or did not answer lists nothing
		}
		for _, m := range sessions {
			rename(m, h.Name)
			b, _ := json.Marshal(m)
			all = append(all, b)
		}
	}
	writeJSON(w, http.StatusOK, all)
}

// fanOut answers with each answering host's reply, by host name.
func (s *Scheduler) fanOut(w http.ResponseWriter, r *http.Request, path string) {
	writeJSON(w, http.StatusOK, s.each(r.Context(), path))
}

// each GETs path from every up host at once, so a slow host costs one
// timeout, not one per host. Hosts the poller marked down are skipped.
func (s *Scheduler) each(ctx context.Context, path string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, h := range s.hosts {
		s.mu.Lock()
		up := h.up
		s.mu.Unlock()
		if !up {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var v json.RawMessage
			if err := s.getJSON(ctx, h, path, &v); err == nil {
				mu.Lock()
				out[h.Name] = v
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return out
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
