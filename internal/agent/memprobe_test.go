//go:build unix

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

// TestMemProbe measures what calls cost the agent in memory: it runs the
// agent in a child process on pipes and reports the child's peak RSS above
// an idle one (DECISIONS.md, "Guest memory"). It starts no VM or listener.
//
//	WARMPOOL_MEMPROBE=1 go test -run '^TestMemProbe$' -v ./internal/agent
func TestMemProbe(t *testing.T) {
	if os.Getenv("WARMPOOL_MEMPROBE") == "" {
		t.Skip("set WARMPOOL_MEMPROBE=1 to measure")
	}
	dir := t.TempDir()
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, make([]byte, agentproto.MaxFile), 0o644); err != nil {
		t.Fatal(err)
	}
	get := agentproto.Request{Op: agentproto.OpGet, Path: big}
	put := agentproto.Request{Op: agentproto.OpPut, Path: filepath.Join(dir, "p"), Data: make([]byte, agentproto.MaxFile)}
	stdin := agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", "cat >/dev/null"},
		Stdin: []byte(strings.Repeat("a", 16<<20))}
	out := agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", "head -c 8388608 /dev/zero; head -c 8388608 /dev/zero >&2"}}
	for _, c := range []struct {
		name   string
		rounds int
		limit  int64 // GC soft limit, MiB (0: none)
		batch  []agentproto.Request
	}{
		{"16 MiB get", 1, 0, []agentproto.Request{get}},
		{"16 MiB put", 1, 0, []agentproto.Request{put}},
		{"exec, 16 MiB stdin", 1, 0, []agentproto.Request{stdin}},
		{"exec, 8+8 MiB output", 1, 0, []agentproto.Request{out}},
		{"two 16 MiB puts at once", 1, 0, []agentproto.Request{put, put}},
		{"put + exec with 16 MiB stdin", 1, 0, []agentproto.Request{put, stdin}},
		{"4 rounds of two puts", 4, 0, []agentproto.Request{put, put}},
		{"4 rounds of two puts, GC limit 118 MiB", 4, 118, []agentproto.Request{put, put}},
		{"4 rounds of two 16 MiB stdins", 4, 0, []agentproto.Request{stdin, stdin}},
		{"4 rounds of two 16 MiB stdins, GC limit 118 MiB", 4, 118, []agentproto.Request{stdin, stdin}},
	} {
		var mib []string
		for range 3 {
			base := probeRSS(t, c.limit, 1, agentproto.Request{Op: agentproto.OpPing})
			mib = append(mib, fmt.Sprint((probeRSS(t, c.limit, c.rounds, c.batch...)-base)>>20))
		}
		t.Logf("%-48s +%s MiB", c.name, strings.Join(mib, ", +"))
	}
}

// probeRSS serves rounds of batch (each batch at once) in a fresh child and
// returns the child's peak RSS in bytes.
func probeRSS(t *testing.T, limitMiB int64, rounds int, batch ...agentproto.Request) int64 {
	t.Helper()
	n := rounds * len(batch)
	cmd := exec.Command(os.Args[0], "-test.run=^TestMemProbeChild$")
	cmd.Env = append(os.Environ(), fmt.Sprintf("WARMPOOL_MEMPROBE_CHILD=%d,%d", n, limitMiB))
	cmd.Stderr = os.Stderr
	var toChild, fromChild []*os.File
	for range n {
		cr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		pr, cw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		toChild, fromChild = append(toChild, pw), append(fromChild, pr)
		cmd.ExtraFiles = append(cmd.ExtraFiles, cr, cw)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for _, f := range cmd.ExtraFiles {
		f.Close()
	}
	var wg sync.WaitGroup
	for i := range n {
		if i%len(batch) == 0 {
			wg.Wait() // rounds run one after another in the same child
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer toChild[i].Close()
			defer fromChild[i].Close()
			var resp agentproto.Response
			err := agentproto.Write(toChild[i], &batch[i%len(batch)])
			if err == nil {
				err = agentproto.Read(fromChild[i], &resp)
			}
			if err != nil || resp.Error != "" {
				t.Errorf("call %d: %v %s", i, err, resp.Error)
			}
		}()
	}
	wg.Wait()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	rss := cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss
	if runtime.GOOS == "linux" {
		rss <<= 10 // KiB there, bytes on macOS
	}
	return rss
}

// TestMemProbeChild is the agent side of TestMemProbe: it serves one call
// on each pipe pair it was given (fds 3 and 4, 5 and 6, ...).
func TestMemProbeChild(t *testing.T) {
	env := os.Getenv("WARMPOOL_MEMPROBE_CHILD")
	if env == "" {
		t.Skip("run by TestMemProbe")
	}
	ns, ls, _ := strings.Cut(env, ",")
	n, _ := strconv.Atoi(ns)
	if limit, _ := strconv.ParseInt(ls, 10, 64); limit > 0 {
		debug.SetMemoryLimit(limit << 20)
	}
	a := &Agent{Sys: &fakeSys{}, PipeGrace: 200 * time.Millisecond, Env: []string{"PATH=/usr/bin:/bin"}}
	var wg sync.WaitGroup
	for i := range n {
		c := pipeConn{os.NewFile(uintptr(3+2*i), "req"), os.NewFile(uintptr(4+2*i), "resp")}
		wg.Add(1)
		go func() { defer wg.Done(); a.ServeConn(c) }()
	}
	wg.Wait()
}

type pipeConn struct{ r, w *os.File }

func (p pipeConn) Read(b []byte) (int, error)  { return p.r.Read(b) }
func (p pipeConn) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p pipeConn) Close() error                { p.r.Close(); return p.w.Close() }
