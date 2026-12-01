//go:build unix

package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
	"github.com/dbabi/warmpool/internal/egress"
)

type fakeSys struct {
	clock   int64
	entropy []byte
	fail    bool
}

func (f *fakeSys) SetClock(n int64) error {
	if f.fail {
		return errors.New("denied")
	}
	f.clock = n
	return nil
}
func (f *fakeSys) AddEntropy(b []byte) error { f.entropy = append(f.entropy, b...); return nil }

func newAgent() *Agent {
	return &Agent{Sys: &fakeSys{}, PipeGrace: 100 * time.Millisecond, Env: []string{"PATH=/usr/bin:/bin"}}
}

func run(t *testing.T, a *Agent, req agentproto.Request) *agentproto.Response {
	t.Helper()
	return a.Handle(context.Background(), &req)
}

func TestExecBasics(t *testing.T) {
	a := newAgent()
	r := run(t, a, agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}})
	if r.Error != "" || r.ExitCode != 3 || string(r.Stdout) != "out\n" || string(r.Stderr) != "err\n" {
		t.Fatalf("%+v", r)
	}
	r = run(t, a, agentproto.Request{Op: agentproto.OpExec, Argv: []string{"cat"}, Stdin: []byte("piped")})
	if string(r.Stdout) != "piped" {
		t.Fatalf("stdin: %+v", r)
	}
	r = run(t, a, agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", "echo $FOO; pwd"}, Env: []string{"FOO=bar"}, Dir: os.TempDir()})
	if !strings.HasPrefix(string(r.Stdout), "bar\n") {
		t.Fatalf("env: %+v", r)
	}
}

func TestExecSignalAndTimeout(t *testing.T) {
	a := newAgent()
	r := run(t, a, agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", "kill -9 $$"}})
	if r.ExitCode != 137 {
		t.Fatalf("signal exit: %+v", r)
	}
	start := time.Now()
	r = run(t, a, agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", "sleep 30 & sleep 30"}, TimeoutMS: 100})
	if !r.TimedOut || r.ExitCode != 137 || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout: %+v after %v", r, time.Since(start))
	}
}

func TestExecBackgroundChildHoldingPipe(t *testing.T) {
	a := newAgent()
	start := time.Now()
	// The child sleeps 60 s; a 20 s bound tells "returned after PipeGrace"
	// from "waited for the child" even on a heavily loaded host.
	r := run(t, a, agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", "echo hi; sleep 60 &"}})
	if r.ExitCode != 0 || string(r.Stdout) != "hi\n" {
		t.Fatalf("%+v", r)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("exec blocked on background child: %v", d)
	}
}

// waitFile waits for a background job to create path and returns its content.
func waitFile(t *testing.T, path string) []byte {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil {
			return b
		}
	}
	t.Fatalf("%s never appeared", path)
	return nil
}

// When the host closes the conn before the reply (its call was cancelled or
// timed out), the agent kills the exec instead of running it to the end.
func TestServeConnStopsExecWhenHostLeaves(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "started")
	c, s := net.Pipe()
	served := make(chan struct{})
	go func() { newAgent().ServeConn(s); close(served) }()
	req := agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", `touch "$0"; exec sleep 60`, marker}}
	if err := agentproto.Write(c, &req); err != nil {
		t.Fatal(err)
	}
	waitFile(t, marker)
	c.Close()
	select {
	case <-served:
	case <-time.After(20 * time.Second): // sleep 60 tells "killed" from "ran out"
		t.Fatal("exec kept running after the host closed the conn")
	}
	// A cancel kills the exec too, and is not a timeout.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if r := newAgent().Handle(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sleep", "60"}}); r.ExitCode != 137 || r.TimedOut {
		t.Fatalf("cancelled exec: %+v", r)
	}
}

func TestExecBackgroundChildKeepsWriting(t *testing.T) {
	// The job writes after exec has returned. If exec closed the read ends,
	// the job would die of SIGPIPE before it creates the marker.
	marker := filepath.Join(t.TempDir(), "marker")
	r := run(t, newAgent(), agentproto.Request{Op: agentproto.OpExec,
		Argv: []string{"sh", "-c", `(sleep 1; echo late; echo late >&2; touch "$0") &`, marker}})
	if r.Error != "" || r.ExitCode != 0 {
		t.Fatalf("%+v", r)
	}
	waitFile(t, marker)
}

func TestExecStdinClosedOnReturn(t *testing.T) {
	// A background job holds stdin (fd 3) but does not read it until after
	// exec has returned. exec must stop writing stdin when it returns, so the
	// job sees EOF after what was already in the pipe.
	count := filepath.Join(t.TempDir(), "count")
	stdin := make([]byte, 1<<20)
	r := run(t, newAgent(), agentproto.Request{Op: agentproto.OpExec, Stdin: stdin,
		Argv: []string{"sh", "-c", `exec 3<&0; (sleep 1; wc -c <&3 >"$0.tmp"; mv "$0.tmp" "$0") >/dev/null 2>&1 &`, count}})
	if r.Error != "" || r.ExitCode != 0 {
		t.Fatalf("%+v", r)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(waitFile(t, count))))
	if err != nil || n >= len(stdin) {
		t.Fatalf("background job read %d of %d stdin bytes (%v)", n, len(stdin), err)
	}
}

func TestExecStdinGrace(t *testing.T) {
	// The main process exits at once, and a background job holding stdin
	// starts reading it within PipeGrace. exec must wait for the stdin write
	// (not only for stdout/stderr EOF) so the job gets all of it, and return
	// as soon as the write is done.
	count := filepath.Join(t.TempDir(), "count")
	stdin := make([]byte, 1<<20)
	a := newAgent()
	a.PipeGrace = 20 * time.Second
	start := time.Now()
	r := run(t, a, agentproto.Request{Op: agentproto.OpExec, Stdin: stdin,
		Argv: []string{"sh", "-c", `exec 3<&0; (sleep 0.2; wc -c <&3 >"$0.tmp"; mv "$0.tmp" "$0") >/dev/null 2>&1 &`, count}})
	if r.Error != "" || r.ExitCode != 0 {
		t.Fatalf("%+v", r)
	}
	if d := time.Since(start); d >= a.PipeGrace {
		t.Fatalf("exec waited the whole grace (%v) after stdin was read", d)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(waitFile(t, count))))
	if err != nil || n != len(stdin) {
		t.Fatalf("background job read %d of %d stdin bytes (%v)", n, len(stdin), err)
	}
}

func TestExecRelativePath(t *testing.T) {
	// A name with a slash is a path relative to Dir, not a PATH lookup.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.sh"), []byte("#!/bin/sh\necho ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := run(t, newAgent(), agentproto.Request{Op: agentproto.OpExec, Argv: []string{"./x.sh"}, Dir: dir})
	if r.Error != "" || string(r.Stdout) != "ran\n" {
		t.Fatalf("%+v", r)
	}
}

func TestExecEnvOverridesBase(t *testing.T) {
	a := newAgent()
	a.Env = append(a.Env, "HOME=/base")
	r := run(t, a, agentproto.Request{Op: agentproto.OpExec, Argv: []string{"env"}, Env: []string{"HOME=/work", "PATH=/usr/bin:/bin:/x"}})
	env := strings.Split(string(r.Stdout), "\n")
	if r.Error != "" || !slices.Contains(env, "HOME=/work") || !slices.Contains(env, "PATH=/usr/bin:/bin:/x") ||
		slices.Contains(env, "HOME=/base") || slices.Contains(env, "PATH=/usr/bin:/bin") {
		t.Fatalf("%+v", r)
	}
}

func TestDedupEnv(t *testing.T) {
	got := dedupEnv([]string{"A=1", "B=2", "A=3", "C", "C"})
	if want := []string{"B=2", "A=3", "C"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// The egress env sits between the agent's base env and the request's own
// (docs/design/egress.md, 5.4): it beats the base, and the request beats
// it, so a request can opt one exec out with HTTPS_PROXY=.
func TestEgressEnvPrecedence(t *testing.T) {
	base := []string{"PATH=/usr/bin", "ANTHROPIC_API_KEY=base"}
	req := []string{"HTTPS_PROXY="}
	env := dedupEnv(slices.Concat(base, egress.Env("k"), req))
	for _, want := range []string{"PATH=/usr/bin", "ANTHROPIC_API_KEY=k", "HTTPS_PROXY=", "https_proxy=http://wp:k@172.16.0.1:18151"} {
		if !slices.Contains(env, want) {
			t.Errorf("env %q lacks %q", env, want)
		}
	}
}

func TestExecErrors(t *testing.T) {
	a := newAgent()
	if r := run(t, a, agentproto.Request{Op: agentproto.OpExec}); r.Error == "" {
		t.Fatal("empty argv accepted")
	}
	if r := run(t, a, agentproto.Request{Op: agentproto.OpExec, Argv: []string{"no-such-binary-warmpool"}}); r.Error == "" {
		t.Fatal("missing binary accepted")
	}
	if r := run(t, a, agentproto.Request{Op: "bogus"}); r.Error == "" {
		t.Fatal("unknown op accepted")
	}
}

func TestExecWithReaper(t *testing.T) {
	// The reap loop claims every child of the process, so run it in a
	// subprocess where it cannot steal other tests' children.
	if os.Getenv("WARMPOOL_REAPER_CHILD") == "1" {
		r := NewReaper()
		go RunReapLoop(r)
		a := newAgent()
		a.Reaper = r
		for i := 0; i < 20; i++ {
			resp := run(t, a, agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", "exit 4"}})
			if resp.ExitCode != 4 {
				t.Fatalf("iteration %d: %+v", i, resp)
			}
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestExecWithReaper$", "-test.count=1")
	cmd.Env = append(os.Environ(), "WARMPOOL_REAPER_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
}

func TestCapBuffer(t *testing.T) {
	c := &capBuffer{max: 4}
	_, _ = c.Write([]byte("ab"))
	_, _ = c.Write([]byte("cdef"))
	_, _ = c.Write([]byte("g"))
	b, truncated := c.take()
	if string(b) != "abcd" || !truncated {
		t.Fatalf("%q %v", b, truncated)
	}
	c = &capBuffer{max: 4}
	_, _ = c.Write([]byte("ab"))
	b, truncated = c.take()
	if n, err := c.Write([]byte("later")); n != 5 || err != nil {
		t.Fatalf("write after take: %d %v", n, err)
	}
	if rest, _ := c.take(); string(b) != "ab" || truncated || len(rest) != 0 {
		t.Fatalf("after take: %q %v, then kept %q", b, truncated, rest)
	}
}

func TestPutGet(t *testing.T) {
	a := newAgent()
	p := filepath.Join(t.TempDir(), "sub", "f.txt")
	m600 := uint32(0o600)
	if r := run(t, a, agentproto.Request{Op: agentproto.OpPut, Path: p, Data: []byte("hello"), Mode: &m600}); r.Error != "" {
		t.Fatal(r.Error)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("stat: %v %v", fi, err)
	}
	r := run(t, a, agentproto.Request{Op: agentproto.OpGet, Path: p})
	if r.Error != "" || string(r.Data) != "hello" {
		t.Fatalf("%+v", r)
	}
	if r := run(t, a, agentproto.Request{Op: agentproto.OpGet, Path: "rel"}); r.Error == "" {
		t.Fatal("relative get accepted")
	}
	if r := run(t, a, agentproto.Request{Op: agentproto.OpPut, Path: "rel"}); r.Error == "" {
		t.Fatal("relative put accepted")
	}
	if r := run(t, a, agentproto.Request{Op: agentproto.OpGet, Path: p + ".missing"}); r.Error == "" {
		t.Fatal("missing file accepted")
	}
	ents, _ := os.ReadDir(filepath.Dir(p))
	if len(ents) != 1 {
		t.Fatalf("temp file left behind: %v", ents)
	}
}

func TestPutGetLimit(t *testing.T) {
	a := newAgent()
	p := filepath.Join(t.TempDir(), "big")
	data := make([]byte, agentproto.MaxFile)
	if r := run(t, a, agentproto.Request{Op: agentproto.OpPut, Path: p, Data: data}); r.Error != "" {
		t.Fatal(r.Error)
	}
	if r := run(t, a, agentproto.Request{Op: agentproto.OpGet, Path: p}); r.Error != "" || len(r.Data) != len(data) {
		t.Fatalf("get at limit: %q, %d bytes", r.Error, len(r.Data))
	}
	big := append(data, 0)
	if r := run(t, a, agentproto.Request{Op: agentproto.OpPut, Path: p, Data: big}); r.Error == "" {
		t.Fatal("oversized put accepted")
	}
	if err := os.WriteFile(p, big, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, a, agentproto.Request{Op: agentproto.OpGet, Path: p}); r.Error == "" {
		t.Fatal("oversized get accepted")
	}
}

func TestGetRejectsFIFO(t *testing.T) {
	// Opening a FIFO that has no writer blocks forever unless O_NONBLOCK.
	p := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan *agentproto.Response, 1)
	go func() {
		done <- newAgent().Handle(context.Background(), &agentproto.Request{Op: agentproto.OpGet, Path: p})
	}()
	select {
	case r := <-done:
		if r.Error == "" {
			t.Fatal("FIFO accepted")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("get blocked on a FIFO")
	}
}

func TestGetDoesNotOpenFIFO(t *testing.T) {
	// A writer blocks in open(2) until a reader opens the FIFO. get must
	// reject the FIFO without opening it, or that writer's open completes
	// and what it writes is lost when get closes the FIFO.
	p := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
	opened := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(p, os.O_WRONLY, 0)
		if err == nil {
			_ = f.Close()
		}
		opened <- err
	}()
	time.Sleep(100 * time.Millisecond) // let the writer block in open(2); if it has not yet, the test passes vacuously
	if r := newAgent().Handle(context.Background(), &agentproto.Request{Op: agentproto.OpGet, Path: p}); r.Error == "" {
		t.Fatal("FIFO accepted")
	}
	select {
	case <-opened:
		t.Fatal("get opened the FIFO and released a blocked writer")
	case <-time.After(100 * time.Millisecond):
	}
	rf, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0) // release the writer
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
}

func TestInit(t *testing.T) {
	a := newAgent()
	fs := a.Sys.(*fakeSys)
	if r := run(t, a, agentproto.Request{Op: agentproto.OpInit, UnixNano: 123, Entropy: []byte{1, 2}}); r.Error != "" {
		t.Fatal(r.Error)
	}
	if fs.clock != 123 || !bytes.Equal(fs.entropy, []byte{1, 2}) {
		t.Fatalf("%+v", fs)
	}
	fs.fail = true
	if r := run(t, a, agentproto.Request{Op: agentproto.OpInit, UnixNano: 1}); r.Error == "" {
		t.Fatal("clock error swallowed")
	}
}

type netListener struct{ net.Listener }

func (l netListener) Accept() (io.ReadWriteCloser, error) { return l.Listener.Accept() }

// errListener fails with errs in turn, then yields conn, then fails for good.
type errListener struct {
	errs []error
	conn io.ReadWriteCloser
}

func (l *errListener) Accept() (io.ReadWriteCloser, error) {
	if len(l.errs) > 0 {
		err := l.errs[0]
		l.errs = l.errs[1:]
		return nil, err
	}
	if c := l.conn; c != nil {
		l.conn = nil
		return c, nil
	}
	return nil, net.ErrClosed
}

func TestServeRetriesTemporaryErrors(t *testing.T) {
	c, s := net.Pipe()
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	l := &errListener{errs: []error{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM}, conn: s}
	served := make(chan error, 1)
	go func() { served <- newAgent().Serve(l) }()
	if _, err := agentproto.Call(c, &agentproto.Request{Op: agentproto.OpPing}); err != nil {
		t.Fatal(err)
	}
	if err := <-served; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Serve returned %v, want the permanent error", err)
	}
}

func TestServeOverTCP(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	a := newAgent()
	go func() { _ = a.Serve(netListener{l}) }()
	for i := 0; i < 3; i++ {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		resp, err := agentproto.Call(c, &agentproto.Request{Op: agentproto.OpExec, Argv: []string{"echo", "x"}})
		c.Close()
		if err != nil || string(resp.Stdout) != "x\n" {
			t.Fatalf("%v %+v", err, resp)
		}
	}
}

func TestPutModes(t *testing.T) {
	a := newAgent()
	dir := t.TempDir()
	put := func(p string, mode *uint32) {
		t.Helper()
		if r := run(t, a, agentproto.Request{Op: agentproto.OpPut, Path: p, Data: []byte("x"), Mode: mode}); r.Error != "" {
			t.Fatal(r.Error)
		}
	}
	perm := func(p string) os.FileMode {
		t.Helper()
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	zero := uint32(0)
	put(filepath.Join(dir, "zero"), &zero)
	if m := perm(filepath.Join(dir, "zero")); m != 0 { // Stat only: a non-root test cannot read it back
		t.Fatalf("mode 0 gave %o", m)
	}
	put(filepath.Join(dir, "new"), nil)
	if m := perm(filepath.Join(dir, "new")); m != 0o644 {
		t.Fatalf("new file without mode: %o", m)
	}
	script := filepath.Join(dir, "script")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	put(script, nil)
	if m := perm(script); m != 0o755 {
		t.Fatalf("put without mode over a 0755 file gave %o", m)
	}
	// A symlink is replaced, not followed, and its target keeps its mode.
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	put(link, nil)
	if fi, _ := os.Lstat(link); !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o644 {
		t.Fatalf("symlink not replaced by a 0644 file: %v", fi.Mode())
	}
	if m := perm(target); m != 0o600 {
		t.Fatalf("target changed to %o", m)
	}
}
