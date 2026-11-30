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
	// PipeGrace is how long exec waits for stdout/stderr EOF after the
	// child exits, in case it left background processes holding the pipes.
	PipeGrace time.Duration
	// Env is the base environment for exec.
	Env []string
}

// Listener yields connections. net.Listener satisfies it via an adapter;
// the vsock listener implements it directly.
type Listener interface {
	Accept() (io.ReadWriteCloser, error)
}

// Serve accepts connections until the listener fails.
func (a *Agent) Serve(l Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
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
	resp := a.Handle(&req)
	if err := agentproto.Write(c, resp); err != nil {
		log.Printf("agent: write response: %v", err)
	}
}

// Handle runs one request.
func (a *Agent) Handle(req *agentproto.Request) *agentproto.Response {
	var resp *agentproto.Response
	var err error
	switch req.Op {
	case agentproto.OpPing:
		resp = &agentproto.Response{}
	case agentproto.OpInit:
		resp, err = a.init(req)
	case agentproto.OpExec:
		resp, err = a.exec(req)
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
	mode := fs.FileMode(req.Mode).Perm()
	if mode == 0 {
		mode = 0o644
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

// maxGet leaves room for base64 and JSON overhead inside MaxMessage.
const maxGet = agentproto.MaxMessage / 4 * 3 / 2

func (a *Agent) get(req *agentproto.Request) (*agentproto.Response, error) {
	if !filepath.IsAbs(req.Path) {
		return nil, fmt.Errorf("path must be absolute: %q", req.Path)
	}
	f, err := os.Open(req.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxGet+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxGet {
		return nil, fmt.Errorf("file larger than %d bytes", maxGet)
	}
	return &agentproto.Response{Data: data}, nil
}

// capBuffer keeps the first max bytes written and discards the rest, so a
// chatty child never blocks on a full pipe.
type capBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *capBuffer) Write(p []byte) (int, error) {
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

func (a *Agent) exec(req *agentproto.Request) (*agentproto.Response, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("empty argv")
	}
	path := req.Argv[0]
	if !filepath.IsAbs(path) {
		p, err := lookPath(path, append(a.Env, req.Env...))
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
		Env:   append(append([]string{}, a.Env...), req.Env...),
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

	go func() {
		_, _ = inW.Write(req.Stdin)
		_ = inW.Close()
	}()
	stdout := &capBuffer{max: agentproto.MaxOutput}
	stderr := &capBuffer{max: agentproto.MaxOutput}
	var readers sync.WaitGroup
	readers.Add(2)
	go func() { defer readers.Done(); _, _ = io.Copy(stdout, outR) }()
	go func() { defer readers.Done(); _, _ = io.Copy(stderr, errR) }()

	ctx := context.Background()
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
	case <-ctx.Done():
		timedOut = true
		_ = syscall.Kill(-proc.Pid, syscall.SIGKILL)
		st = <-statusCh
	}

	// Background children may still hold the pipes; give them a moment,
	// then stop reading.
	done := make(chan struct{})
	go func() { readers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(a.PipeGrace):
		closeAll(outR, errR)
		<-done
	}
	closeAll(outR, errR)

	code := st.ExitStatus()
	if st.Signaled() {
		code = 128 + int(st.Signal())
	}
	return &agentproto.Response{
		ExitCode:  code,
		Stdout:    stdout.buf.Bytes(),
		Stderr:    stderr.buf.Bytes(),
		Truncated: stdout.truncated || stderr.truncated,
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
