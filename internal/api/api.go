// Package api is warmpoold's HTTP interface. It is served on a Unix socket
// (default) or on 127.0.0.1 only.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
	"github.com/dbabi/warmpool/internal/pool"
	"github.com/dbabi/warmpool/internal/service"
)

// Service is what the API needs from service.Service.
type Service interface {
	Create(ctx context.Context, template string, mode service.Mode) (*service.Session, error)
	Get(id string) (*service.Session, error)
	List() []*service.Session
	Exec(ctx context.Context, id string, r service.ExecRequest) (*service.ExecResult, error)
	PutFile(ctx context.Context, id, path string, data []byte, mode uint32) error
	GetFile(ctx context.Context, id, path string) ([]byte, error)
	Snapshot(ctx context.Context, id, template string) error
	Destroy(id string) error
	PoolStats() pool.Stats
}

// TemplateLister lists templates for GET /v1/templates.
type TemplateLister func() any

// MaxFile caps a file upload or download.
const MaxFile = 32 << 20

// Handler returns the API mux.
func Handler(s Service, templates TemplateLister) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /v1/stats", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"pool": s.PoolStats(), "sessions": len(s.List())})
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
		var req service.ExecRequest
		if !readJSON(w, r, &req, false) {
			return
		}
		res, err := s.Exec(r.Context(), r.PathValue("id"), req)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("PUT /v1/sessions/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Query().Get("path")
		mode := uint64(0o644)
		if m := r.URL.Query().Get("mode"); m != "" {
			var err error
			if mode, err = strconv.ParseUint(m, 8, 32); err != nil || mode > 0o777 {
				writeErr(w, service.ErrBadRequest)
				return
			}
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxFile))
		if err != nil {
			http.Error(w, "body too large or unreadable", http.StatusRequestEntityTooLarge)
			return
		}
		if err := s.PutFile(r.Context(), r.PathValue("id"), path, data, uint32(mode)); err != nil {
			writeErr(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/sessions/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		data, err := s.GetFile(r.Context(), r.PathValue("id"), r.URL.Query().Get("path"))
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
		if err := s.Snapshot(r.Context(), r.PathValue("id"), req.Template); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"template": req.Template})
	})
	return localOnly(mux)
}

// localOnly rejects requests whose Host is not a loopback name, so a web
// page cannot reach a TCP listener through DNS rebinding.
func localOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if hh, _, err := net.SplitHostPort(host); err == nil {
			host = hh
		}
		switch host {
		case "localhost", "127.0.0.1", "::1", "warmpool":
		default:
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any, allowEmpty bool) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxFile))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !(allowEmpty && errors.Is(err, io.EOF)) {
		http.Error(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	var re *agentproto.RemoteError
	switch {
	case errors.Is(err, service.ErrNotFound), errors.Is(err, service.ErrNoTemplate):
		code = http.StatusNotFound
	case errors.Is(err, service.ErrBadRequest), errors.As(err, &re):
		code = http.StatusBadRequest
	case errors.Is(err, service.ErrTooMany), errors.Is(err, service.ErrShuttingDown):
		code = http.StatusServiceUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		code = http.StatusGatewayTimeout
	}
	if code == http.StatusInternalServerError {
		log.Printf("api: %v", err)
	}
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// Serve runs h on l until ctx ends.
func Serve(ctx context.Context, l net.Listener, h http.Handler) error {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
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
