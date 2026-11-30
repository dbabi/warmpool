//go:build unix

package agent

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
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
	return a.Handle(&req)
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
	r := run(t, a, agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", "echo hi; sleep 5 &"}})
	if r.ExitCode != 0 || string(r.Stdout) != "hi\n" {
		t.Fatalf("%+v", r)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("exec blocked on background child: %v", d)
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
	if c.buf.String() != "abcd" || !c.truncated {
		t.Fatalf("%q %v", c.buf.String(), c.truncated)
	}
}

func TestPutGet(t *testing.T) {
	a := newAgent()
	p := filepath.Join(t.TempDir(), "sub", "f.txt")
	if r := run(t, a, agentproto.Request{Op: agentproto.OpPut, Path: p, Data: []byte("hello"), Mode: 0o600}); r.Error != "" {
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
