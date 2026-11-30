package client

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dbabi/warmpool/internal/api"
	"github.com/dbabi/warmpool/internal/pool"
	"github.com/dbabi/warmpool/internal/service"
)

type stubSvc struct{ api.Service }

func (stubSvc) Create(_ context.Context, t string, m service.Mode) (*service.Session, error) {
	return &service.Session{ID: "x", Template: t, Source: service.Source(m)}, nil
}
func (stubSvc) Exec(_ context.Context, id string, r service.ExecRequest) (*service.ExecResult, error) {
	if id != "x" {
		return nil, service.ErrNotFound
	}
	return &service.ExecResult{ExitCode: 1, Stdout: r.Argv[2] + r.Stdin, Stderr: "bad\n" + r.Stdin}, nil
}
func (stubSvc) PutFile(context.Context, string, string, []byte, *uint32) error { return nil }
func (stubSvc) GetFile(context.Context, string, string) ([]byte, error)        { return []byte{0, 1}, nil }
func (stubSvc) Destroy(string) error                                           { return nil }
func (stubSvc) List() []*service.Session                                       { return nil }
func (stubSvc) PoolStats() pool.Stats                                          { return pool.Stats{Target: 1, Ready: 1} }
func (stubSvc) VMs() service.VMStats                                           { return service.VMStats{Budget: 23, Free: 20, Waiting: 1} }
func (stubSvc) PoolsStats() map[string]pool.Stats {
	return map[string]pool.Stats{"base": {Target: 1, Ready: 1}, "alt": {Target: 2, Ready: 1}}
}

func TestClientOverUnixSocket(t *testing.T) {
	dir, _ := os.MkdirTemp("", "warmpool-cl")
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: api.Handler(stubSvc{}, func() any { return nil })}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()
	c := New(sock)
	ctx := context.Background()
	st, err := c.Stats(ctx)
	if err != nil || st.Pool.Target != 1 || st.Pools["alt"].Target != 2 || st.Pools["base"].Ready != 1 || st.VMs.Free != 20 || st.VMs.Waiting != 1 {
		t.Fatalf("stats %+v %v", st, err)
	}
	s, err := c.Create(ctx, "base", service.ModeCold)
	if err != nil || s.ID != "x" || s.Template != "base" || s.Source != "cold" {
		t.Fatalf("%+v %v", s, err)
	}
	out, err := c.Sh(ctx, "x", "echo")
	if err == nil || out != "echo" {
		t.Fatalf("Sh should fail on exit 1: %q %v", out, err)
	}
	// Bytes that are not UTF-8 survive the JSON round trip both ways.
	raw := "\xff\xfeA\x80"
	if r, err := c.Exec(ctx, "x", service.ExecRequest{Argv: []string{"sh", "-c", ""}, Stdin: raw}); err != nil || r.Stdout != raw || r.Stderr != "bad\n"+raw {
		t.Fatalf("binary exec: %q %q %v", r.Stdout, r.Stderr, err)
	}
	var ae *Error
	if _, err := c.Exec(ctx, "nope", service.ExecRequest{Argv: []string{"a", "b", "c"}}); !errors.As(err, &ae) || ae.Status != 404 {
		t.Fatalf("%v", err)
	}
	if b, err := c.GetFile(ctx, "x", "/f"); err != nil || len(b) != 2 {
		t.Fatalf("%v %v", b, err)
	}
	if _, err := c.Exec(ctx, "x", service.ExecRequest{Argv: []string{"\xff"}}); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("argv that is not UTF-8 must be refused before it is sent: %v", err)
	}
	if _, err := c.Exec(ctx, "x", service.ExecRequest{Argv: []string{"a", "b", "c"}, Env: []string{"X=\xfe"}}); err == nil {
		t.Fatal("env that is not UTF-8 must be refused")
	}
	if err := c.PutFile(ctx, "x", "/f", []byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := c.WaitPoolFull(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Destroy(ctx, "x"); err != nil {
		t.Fatal(err)
	}
}
