// Package api is warmpoold's HTTP interface. It is served on a Unix socket
// (default) or on 127.0.0.1 only.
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
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/dbabi/warmpool/internal/agentproto"
	"github.com/dbabi/warmpool/internal/pool"
	"github.com/dbabi/warmpool/internal/service"
	"github.com/dbabi/warmpool/internal/vm"
)

// Service is what the API needs from service.Service.
type Service interface {
	Create(ctx context.Context, template string, mode service.Mode) (*service.Session, error)
	Get(id string) (*service.Session, error)
	List() []*service.Session
	Exec(ctx context.Context, id string, r service.ExecRequest) (*service.ExecResult, error)
	PutFile(ctx context.Context, id, path string, data []byte, mode *uint32) error
	GetFile(ctx context.Context, id, path string) ([]byte, error)
	Snapshot(ctx context.Context, id, template string) error
	Destroy(id string) error
	PoolStats() pool.Stats
	PoolsStats() map[string]pool.Stats
	VMs() service.VMStats
}

// EgressStats is an optional Service method: with it, /v1/stats has an
// "egress" block.
type EgressStats interface{ Egress() any }

// TemplateLister lists templates for GET /v1/templates.
type TemplateLister func() any

// MaxFile caps a file upload or download. The API enforces it on uploads;
// the guest agent refuses to read a larger file.
const MaxFile = 16 << 20

// MaxJSON caps a JSON request body, so exec stdin can be up to 16 MiB as
// text (12 MiB as stdin_b64). On the way to the agent stdin grows 4/3
// (base64) and other strings at most 2x (U+2028 is escaped in 6 bytes), so
// an accepted body fits in agentproto.MaxMessage. The guest's memory sets
// the size (DECISIONS.md, "Guest memory").
const MaxJSON = 16 << 20

// Handler returns the API mux. A request's Host must be a loopback name or
// one of hosts (the mutual TLS listener's address, #8).
func Handler(s Service, templates TemplateLister, hosts ...string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /v1/stats", func(w http.ResponseWriter, _ *http.Request) {
		// "pool" is the default template's, as before; "pools" has every template's.
		st := map[string]any{"pool": s.PoolStats(), "pools": s.PoolsStats(), "vms": s.VMs(), "sessions": len(s.List())}
		if e, ok := s.(EgressStats); ok {
			st["egress"] = e.Egress()
		}
		writeJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("GET /v1/templates", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, templates())
	})
	mux.HandleFunc("GET /v1/sessions", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.List())
	})
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Template string       `json:"template"`
			Mode     service.Mode `json:"mode"`
		}
		if !readJSON(w, r, &req, true) {
			return
		}
		sess, err := s.Create(r.Context(), req.Template, req.Mode)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, sess)
	})
	mux.HandleFunc("GET /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		sess, err := s.Get(r.PathValue("id"))
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, sess)
	})
	mux.HandleFunc("DELETE /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		if err := s.Destroy(r.PathValue("id")); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/sessions/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		var req execRequest
		if !readJSON(w, r, &req, false) {
			return
		}
		if len(req.StdinB64) > 0 {
			if req.Stdin != "" {
				writeErr(w, fmt.Errorf("%w: both stdin and stdin_b64", service.ErrBadRequest))
				return
			}
			req.Stdin = string(req.StdinB64)
		}
		res, err := s.Exec(r.Context(), r.PathValue("id"), req.ExecRequest)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, newExecResponse(res))
	})
	mux.HandleFunc("PUT /v1/sessions/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		path, ok := utf8Path(w, r)
		if !ok {
			return
		}
		// No mode: the agent keeps an existing regular file's mode, else 0644.
		// mode=0 is a real mode (0000).
		var mode *uint32
		if m := r.URL.Query().Get("mode"); m != "" {
			v, err := strconv.ParseUint(m, 8, 32)
			if err != nil || v > 0o777 {
				writeErr(w, service.ErrBadRequest)
				return
			}
			u := uint32(v)
			mode = &u
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxFile))
		if err != nil {
			http.Error(w, "body too large or unreadable", http.StatusRequestEntityTooLarge)
			return
		}
		if err := s.PutFile(r.Context(), r.PathValue("id"), path, data, mode); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/sessions/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		path, ok := utf8Path(w, r)
		if !ok {
			return
		}
		data, err := s.GetFile(r.Context(), r.PathValue("id"), path)
		if err != nil {
			writeErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("POST /v1/sessions/{id}/snapshot", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Template string `json:"template"`
		}
		if !readJSON(w, r, &req, false) {
			return
		}
		if !vm.ValidName(req.Template) {
			writeErr(w, fmt.Errorf("%w: template name %q: want 1-48 of a-z, 0-9 and -", service.ErrBadRequest, req.Template))
			return
		}
		if err := s.Snapshot(r.Context(), r.PathValue("id"), req.Template); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"template": req.Template})
	})
	// A web page can send a cross-site POST without a CORS preflight (a
	// text/plain or form body), and the Host check passes it when the page
	// targets 127.0.0.1 directly. CrossOriginProtection rejects it by
	// Sec-Fetch-Site or Origin; curl and the Go client send neither header.
	return Protect(mux, hosts...)
}

// Protect wraps h in the API's request checks: a loopback Host (or one of
// hosts), and no cross-site browser request. warmpool-scheduler uses it too.
func Protect(h http.Handler, hosts ...string) http.Handler {
	return localOnly(http.NewCrossOriginProtection().Handler(h), hosts...)
}

// execRequest is service.ExecRequest on the wire. A JSON string carries
// only UTF-8 text, so stdin that is not UTF-8 goes in stdin_b64 (base64)
// instead of stdin.
type execRequest struct {
	service.ExecRequest
	StdinB64 []byte `json:"stdin_b64"`
}

// execResponse is service.ExecResult on the wire. encoding/json replaces
// bytes that are not UTF-8 with U+FFFD, so a stream that has any goes in
// stdout_b64 or stderr_b64 (base64, exact bytes) instead, with "" as its
// text. So does a large stream that JSON text would blow up: JSON escapes
// a control byte as 6 (\u0000), and 8 MiB of NULs would be 48 MiB.
type execResponse struct {
	*service.ExecResult
	StdoutB64 []byte `json:"stdout_b64,omitempty"`
	StderrB64 []byte `json:"stderr_b64,omitempty"`
}

func newExecResponse(r *service.ExecResult) execResponse {
	cp := *r
	out := execResponse{ExecResult: &cp}
	if useB64(cp.Stdout) {
		out.StdoutB64, cp.Stdout = []byte(cp.Stdout), ""
	}
	if useB64(cp.Stderr) {
		out.StderrB64, cp.Stderr = []byte(cp.Stderr), ""
	}
	return out
}

// textMax is the largest UTF-8 stream that always goes as text. Escaping
// ANSI colour, JSON or tab-separated output costs little, and clients that
// read only stdout (jq -r .stdout) keep it.
const textMax = 64 << 10

// useB64 reports whether s must or should travel as base64: it is not
// UTF-8, or it is over textMax and as a JSON string (writeJSON's escaping)
// it is over twice its base64.
func useB64(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	if len(s) <= textMax {
		return false
	}
	n := 0
	for _, c := range s {
		switch {
		case c == '"' || c == '\\' || c == '\b' || c == '\f' || c == '\n' || c == '\r' || c == '\t':
			n += 2
		case c < 0x20 || c == '\u2028' || c == '\u2029':
			n += 6
		default:
			n += utf8.RuneLen(c)
		}
	}
	return n > 2*base64.StdEncoding.EncodedLen(len(s))
}

// localOnly rejects requests whose Host is not a loopback name or one of
// extra, so a web page cannot reach a TCP listener through DNS rebinding.
func localOnly(h http.Handler, extra ...string) http.Handler {
	allowed := map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true, "warmpool": true}
	for _, e := range extra {
		allowed[e] = true
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if hh, _, err := net.SplitHostPort(host); err == nil {
			host = hh
		}
		if !allowed[host] {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// utf8Rule is the 400 text for bytes a JSON string cannot carry.
const utf8Rule = "path, argv, env, dir and stdin must be UTF-8, with no lone surrogate escapes (\\udc00-\\udfff without a pair); only stdin has an exact form, stdin_b64"

// utf8Path returns the files API's path query, or answers 400 when it is not
// UTF-8: the agent protocol carries it as a JSON string, which would turn
// each invalid byte into U+FFFD, so distinct names would collide.
func utf8Path(w http.ResponseWriter, r *http.Request) (string, bool) {
	p := r.URL.Query().Get("path")
	if !utf8.ValidString(p) {
		http.Error(w, utf8Rule, http.StatusBadRequest)
		return "", false
	}
	return p, true
}

// loneSurrogate reports whether a JSON text has a \u escape of a surrogate
// (U+D800-U+DFFF) that is not a high surrogate directly followed by an
// escaped low one. encoding/json decodes such an escape to U+FFFD. It scans
// strings only, and skips other escapes, so "\\udcff" (an escaped
// backslash, then text) is not an escape.
func loneSurrogate(b []byte) bool {
	hex4 := func(i int) (rune, bool) {
		if i+4 > len(b) {
			return 0, false
		}
		var r rune
		for _, c := range b[i : i+4] {
			r <<= 4
			switch {
			case c >= '0' && c <= '9':
				r |= rune(c - '0')
			case c >= 'a' && c <= 'f':
				r |= rune(c-'a') + 10
			case c >= 'A' && c <= 'F':
				r |= rune(c-'A') + 10
			default:
				return 0, false
			}
		}
		return r, true
	}
	in := false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if !in {
			if c == '"' {
				in = true
			}
			continue
		}
		switch c {
		case '"':
			in = false
		case '\\':
			if i+1 >= len(b) {
				return false
			}
			if b[i+1] != 'u' {
				i++ // a one-character escape, \\ included
				continue
			}
			r, ok := hex4(i + 2)
			if !ok {
				return false // malformed: the decoder reports it
			}
			i += 5
			switch {
			case r >= 0xDC00 && r <= 0xDFFF:
				return true // a low surrogate with no high one before it
			case r >= 0xD800 && r <= 0xDBFF:
				if i+6 >= len(b) || b[i+1] != '\\' || b[i+2] != 'u' {
					return true
				}
				lo, ok := hex4(i + 3)
				if !ok || lo < 0xDC00 || lo > 0xDFFF {
					return true
				}
				i += 6
			}
		}
	}
	return false
}

func readJSON(w http.ResponseWriter, r *http.Request, v any, allowEmpty bool) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxJSON))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, fmt.Sprintf("request body larger than %d bytes", tooBig.Limit), http.StatusRequestEntityTooLarge)
			return false
		}
		http.Error(w, "reading body: "+err.Error(), http.StatusBadRequest)
		return false
	}
	// encoding/json would turn each byte that is not UTF-8 into U+FFFD, and
	// a \u escape of a lone surrogate too: the data is lost (two names
	// collide), and invalid bytes triple on the way to the agent.
	if !utf8.Valid(body) || loneSurrogate(body) {
		http.Error(w, utf8Rule, http.StatusBadRequest)
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !(allowEmpty && errors.Is(err, io.EOF)) {
		http.Error(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

// writeJSON does not escape <, > and & (the API serves no HTML), so output
// such as `a && b` keeps its size; useB64 relies on that.
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	var re *agentproto.RemoteError
	switch {
	case errors.Is(err, service.ErrNotFound), errors.Is(err, service.ErrNoTemplate):
		code = http.StatusNotFound
	case errors.Is(err, service.ErrBadRequest), errors.As(err, &re):
		code = http.StatusBadRequest
	case errors.Is(err, service.ErrTooMany), errors.Is(err, vm.ErrNoSlots):
		// Full: a session or a VM may free up soon.
		code = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", "1")
	case errors.Is(err, service.ErrShuttingDown), errors.Is(err, pool.ErrClosed):
		code = http.StatusServiceUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		code = http.StatusGatewayTimeout
	case errors.Is(err, context.Canceled):
		code = 499 // the client went away (nginx's code); nobody reads it
	}
	if code == http.StatusInternalServerError {
		log.Printf("api: %v", err)
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// Serve runs h on every listener until ctx ends or one listener fails.
// Then it stops accepting on all of them and waits up to 10 s for
// in-flight requests before it returns, so the caller can tear down what
// those requests use once Serve returns.
func Serve(ctx context.Context, h http.Handler, ls ...net.Listener) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, len(ls))
	for _, l := range ls {
		go func() { errc <- srv.Serve(l) }()
	}
	var errs []error
	running := len(ls)
	select {
	case <-ctx.Done():
	case err := <-errc: // a listener failed
		errs = append(errs, err)
		running--
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		errs = append(errs, fmt.Errorf("api: shutdown: %w", err))
	}
	// Shutdown has closed the listeners, so the other Serve calls return.
	for ; running > 0; running-- {
		if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// CheckLoopback rejects TCP listen addresses that are not loopback.
func CheckLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("api: refusing non-loopback listen address " + addr)
	}
	return nil
}
