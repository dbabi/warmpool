// Package agent is the guest side of warmpool: it serves exec, file put/get
// and init requests from the host over one connection per request.
package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

// System is the privileged, platform-specific part of the agent.
type System interface {
	SetClock(unixNano int64) error
	AddEntropy(b []byte) error
}

// Agent serves agentproto requests.
type Agent struct {
	Sys    System
	Reaper *Reaper // nil: wait with os.Process.Wait (agent is not PID 1)
	// PipeGrace is how long exec waits for stdout/stderr EOF and for the
	// stdin write after the child exits, in case it left background
	// processes holding the pipes.
	PipeGrace time.Duration
	// Env is the base environment for exec.
	Env []string
}

// Listener yields connections. net.Listener satisfies it via an adapter;
// the vsock listener implements it directly.
type Listener interface {
	Accept() (io.ReadWriteCloser, error)
}

// Serve accepts connections until the listener fails. Running out of file
// descriptors or kernel memory is temporary: Serve backs off and retries, so
// a burst of requests waits instead of PID 1 exiting (which panics the guest).
func (a *Agent) Serve(l Listener) error {
	var delay time.Duration
	for {
		c, err := l.Accept()
		if err != nil {
			if !errors.Is(err, syscall.EMFILE) && !errors.Is(err, syscall.ENFILE) &&
				!errors.Is(err, syscall.ENOBUFS) && !errors.Is(err, syscall.ENOMEM) {
				return err
			}
			delay = min(max(2*delay, 5*time.Millisecond), time.Second)
			log.Printf("agent: accept: %v; retrying in %v", err, delay)
			time.Sleep(delay)
			continue
		}
		delay = 0
		go a.ServeConn(c)
	}
}

// ServeConn handles one request on c and closes it.
func (a *Agent) ServeConn(c io.ReadWriteCloser) {
	defer c.Close()
	var req agentproto.Request
	if err := agentproto.Read(c, &req); err != nil {
		if !errors.Is(err, io.EOF) {
			log.Printf("agent: read request: %v", err)
		}
		return
	}
	// The host sends nothing after its request, so this read returns only
	// when c closes. Before the reply, that means the host's call was
	// cancelled or timed out. Then the request is cancelled too, so the
	// guest does not keep running (and holding memory for) work that nobody
	// waits for.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, _ = c.Read(make([]byte, 1))
		cancel()
	}()
	resp := a.Handle(ctx, &req)
	if ctx.Err() != nil {
		return // nobody reads the reply
	}
	if err := agentproto.Write(c, resp); err != nil {
		log.Printf("agent: write response: %v", err)
	}
}

// Handle runs one request. Cancelling ctx kills an exec.
func (a *Agent) Handle(ctx context.Context, req *agentproto.Request) *agentproto.Response {
	var resp *agentproto.Response
	var err error
	switch req.Op {
	case agentproto.OpPing:
		resp = &agentproto.Response{}
	case agentproto.OpInit:
		resp, err = a.init(req)
	case agentproto.OpExec:
		resp, err = a.exec(ctx, req)
	case agentproto.OpPut:
		resp, err = a.put(req)
	case agentproto.OpGet:
		resp, err = a.get(req)
	default:
		err = fmt.Errorf("unknown op %q", req.Op)
	}
	if err != nil {
		return &agentproto.Response{Error: err.Error()}
	}
	return resp
}

func (a *Agent) init(req *agentproto.Request) (*agentproto.Response, error) {
	if req.UnixNano > 0 {
		if err := a.Sys.SetClock(req.UnixNano); err != nil {
			return nil, fmt.Errorf("set clock: %w", err)
		}
	}
	if len(req.Entropy) > 0 {
		if err := a.Sys.AddEntropy(req.Entropy); err != nil {
			return nil, fmt.Errorf("add entropy: %w", err)
		}
	}
	return &agentproto.Response{}, nil
}

func (a *Agent) put(req *agentproto.Request) (*agentproto.Response, error) {
	if !filepath.IsAbs(req.Path) {
		return nil, fmt.Errorf("path must be absolute: %q", req.Path)
	}
	if len(req.Data) > agentproto.MaxFile {
		return nil, fmt.Errorf("file larger than %d bytes", agentproto.MaxFile)
	}
	// A given mode applies as is, 0 included. With none, an existing regular
	// file keeps its permission bits, as shell ">" and cp do; anything else
	// (no file, a symlink, which put replaces) gets 0644.
	mode := fs.FileMode(0o644)
	if req.Mode != nil {
		mode = fs.FileMode(*req.Mode).Perm()
	} else if fi, err := os.Lstat(req.Path); err == nil && fi.Mode().IsRegular() {
		mode = fi.Mode().Perm()
	}
	dir := filepath.Dir(req.Path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".warmpool-put-*")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.Write(req.Data); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp.Name(), req.Path); err != nil {
		return nil, err
	}
	ok = true
	return &agentproto.Response{}, nil
}

func (a *Agent) get(req *agentproto.Request) (*agentproto.Response, error) {
	if !filepath.IsAbs(req.Path) {
		return nil, fmt.Errorf("path must be absolute: %q", req.Path)
	}
	// Only regular files are read: FIFOs, devices and sockets can block
	// forever. Pseudo-files such as /proc/kmsg are regular and can still
	// block; only a deadline on the host's call bounds those.
	// Stat before open: opening a FIFO completes a blocked writer's open
	// (and closing it then loses that writer's data), and opening a device
	// runs its driver's open (/dev/ptmx allocates a pty).
	fi, err := os.Stat(req.Path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", req.Path)
	}
	// The path can change after the stat: O_NONBLOCK so that opening a FIFO
	// does not wait for a writer, and fstat checks the file actually opened.
	f, err := os.OpenFile(req.Path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err = f.Stat(); err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", req.Path)
	}
	data, err := io.ReadAll(io.LimitReader(f, agentproto.MaxFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > agentproto.MaxFile {
		return nil, fmt.Errorf("file larger than %d bytes", agentproto.MaxFile)
	}
	return &agentproto.Response{Data: data}, nil
}

// capBuffer keeps the first max bytes written and discards the rest, so a
// chatty child never blocks on a full pipe.
type capBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *capBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := c.max - c.buf.Len(); room > 0 {
		if len(p) > room {
			c.buf.Write(p[:room])
			c.truncated = true
		} else {
			c.buf.Write(p)
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

// take returns the bytes kept so far and whether any were dropped. Later
// writes are discarded, so a background child can keep writing to the pipe
// after exec has returned.
func (c *capBuffer) take() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, truncated := c.buf.Bytes(), c.truncated
	c.buf, c.max = bytes.Buffer{}, 0
	return b, truncated
}

func (a *Agent) exec(ctx context.Context, req *agentproto.Request) (*agentproto.Response, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("empty argv")
	}
	env := dedupEnv(append(append([]string{}, a.Env...), req.Env...))
	path := req.Argv[0]
	// Like execvp, a name with a slash is a path (relative to Dir), not a
	// PATH lookup.
	if !strings.Contains(path, "/") {
		p, err := lookPath(path, env)
		if err != nil {
			return nil, err
		}
		path = p
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		closeAll(inR, inW)
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		closeAll(inR, inW, outR, outW)
		return nil, err
	}
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}
	attr := &os.ProcAttr{
		Dir:   dir,
		Env:   env,
		Files: []*os.File{inR, outW, errW},
		Sys:   &syscall.SysProcAttr{Setpgid: true},
	}
	var proc *os.Process
	start := func() (int, error) {
		p, err := os.StartProcess(path, req.Argv, attr)
		if err != nil {
			return 0, err
		}
		proc = p
		return p.Pid, nil
	}
	if a.Reaper != nil {
		_, err = a.Reaper.Start(start)
	} else {
		_, err = start()
	}
	closeAll(inR, outW, errW) // child holds its own copies
	if err != nil {
		closeAll(inW, outR, errR)
		return nil, err
	}

	stdinDone := make(chan struct{})
	go func() {
		_, _ = inW.Write(req.Stdin)
		_ = inW.Close()
		close(stdinDone)
	}()
	stdout := &capBuffer{max: agentproto.MaxOutput}
	stderr := &capBuffer{max: agentproto.MaxOutput}
	var readers sync.WaitGroup
	readers.Add(2)
	// The readers drain to EOF, even after exec returns, and only then close
	// the read ends: a background child writing to a pipe with no reader
	// would die of SIGPIPE.
	go func() { defer readers.Done(); _, _ = io.Copy(stdout, outR); _ = outR.Close() }()
	go func() { defer readers.Done(); _, _ = io.Copy(stderr, errR); _ = errR.Close() }()

	if req.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutMS)*time.Millisecond)
		defer cancel()
	}
	statusCh := make(chan syscall.WaitStatus, 1)
	go func() { statusCh <- a.wait(proc) }()

	var st syscall.WaitStatus
	timedOut := false
	select {
	case st = <-statusCh:
	case <-ctx.Done(): // the timeout, or the host went away
		timedOut = ctx.Err() == context.DeadlineExceeded
		_ = syscall.Kill(-proc.Pid, syscall.SIGKILL)
		st = <-statusCh
	}

	// Background children may still hold the pipes; give them a moment to
	// finish output and read stdin (as os/exec's WaitDelay does), then
	// return what we have.
	done := make(chan struct{})
	go func() { readers.Wait(); <-stdinDone; close(done) }()
	select {
	case <-done:
	case <-time.After(a.PipeGrace):
	}
	// Stdin was for the main process. If a background child holds it and
	// never reads, the blocked writer would otherwise keep inW and req (with
	// all of Stdin) alive for as long as that child lives.
	_ = inW.Close()
	outBytes, outTrunc := stdout.take()
	errBytes, errTrunc := stderr.take()

	code := st.ExitStatus()
	if st.Signaled() {
		code = 128 + int(st.Signal())
	}
	return &agentproto.Response{
		ExitCode:  code,
		Stdout:    outBytes,
		Stderr:    errBytes,
		Truncated: outTrunc || errTrunc,
		TimedOut:  timedOut,
	}, nil
}

func (a *Agent) wait(p *os.Process) syscall.WaitStatus {
	if a.Reaper != nil {
		return a.Reaper.Wait(p.Pid)
	}
	ps, err := p.Wait()
	if err != nil {
		return syscall.WaitStatus(255 << 8)
	}
	return ps.Sys().(syscall.WaitStatus)
}

func closeAll(fs ...*os.File) {
	for _, f := range fs {
		_ = f.Close()
	}
}

// dedupEnv keeps only the last value of each key, so a request's env
// overrides the base env: most programs read only the first copy of a key.
func dedupEnv(env []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(env))
	for _, kv := range slices.Backward(env) {
		if k, _, _ := strings.Cut(kv, "="); !seen[k] {
			seen[k] = true
			out = append(out, kv)
		}
	}
	slices.Reverse(out)
	return out
}

// lookPath resolves file against PATH from env (not the agent's own env).
func lookPath(file string, env []string) (string, error) {
	pathEnv := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, kv := range env {
		if len(kv) > 5 && kv[:5] == "PATH=" {
			pathEnv = kv[5:]
		}
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, file)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: not found in PATH", file)
}
