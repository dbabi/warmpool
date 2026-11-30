package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

type fakeMachine struct {
	id        string
	paused    bool
	inited    bool
	warmed    bool
	destroyed atomic.Bool
	files     map[string][]byte
	mu        sync.Mutex
	l         *fakeLauncher
	callDelay time.Duration
}

func (m *fakeMachine) ID() string { return m.id }
func (m *fakeMachine) Resume(context.Context) error {
	m.paused = false
	return nil
}
func (m *fakeMachine) Warm(context.Context) error {
	if !m.paused {
		return errors.New("warm on a running machine")
	}
	m.warmed = true
	if m.l.failWarm {
		return errors.New("warm failed")
	}
	return nil
}
func (m *fakeMachine) Init(context.Context) error {
	if m.l.failInit {
		return errors.New("init failed")
	}
	m.inited = true
	return nil
}
func (m *fakeMachine) Call(ctx context.Context, r *agentproto.Request) (*agentproto.Response, error) {
	if m.destroyed.Load() {
		return nil, errors.New("call on destroyed machine")
	}
	if m.paused || !m.inited {
		return nil, errors.New("call before resume+init")
	}
	time.Sleep(m.callDelay)
	m.mu.Lock()
	defer m.mu.Unlock()
	switch r.Op {
	case agentproto.OpExec:
		return &agentproto.Response{ExitCode: len(r.Argv), Stdout: []byte(r.Argv[0] + string(r.Stdin)), TimedOut: r.TimeoutMS == 0}, nil
	case agentproto.OpPut:
		m.files[r.Path] = r.Data
		return &agentproto.Response{}, nil
	case agentproto.OpGet:
		d, ok := m.files[r.Path]
		if !ok {
			return &agentproto.Response{Error: "no such file"}, &agentproto.RemoteError{Op: r.Op, Msg: "no such file"}
		}
		return &agentproto.Response{Data: d}, nil
	}
	return nil, fmt.Errorf("op %s", r.Op)
}
func (m *fakeMachine) Snapshot(_ context.Context, t string) error {
	m.l.mu.Lock()
	defer m.l.mu.Unlock()
	m.l.templates[t] = true
	return nil
}
func (m *fakeMachine) Destroy() error {
	if m.destroyed.Swap(true) {
		panic("double destroy")
	}
	m.l.live.Add(-1)
	return nil
}
func (m *fakeMachine) Info() MachineInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	return MachineInfo{Pid: 1, Uffd: len(m.files)}
}

type fakeLauncher struct {
	mu        sync.Mutex
	n         int
	templates map[string]bool
	live      atomic.Int32
	restores  atomic.Int32
	boots     atomic.Int32
	failInit  bool
	failWarm  bool
	delay     time.Duration
}

func newLauncher() *fakeLauncher {
	return &fakeLauncher{templates: map[string]bool{"base": true}}
}

func (l *fakeLauncher) mk() *fakeMachine {
	l.mu.Lock()
	l.n++
	id := fmt.Sprintf("m%d", l.n)
	l.mu.Unlock()
	l.live.Add(1)
	return &fakeMachine{id: id, files: map[string][]byte{}, l: l}
}

func (l *fakeLauncher) Restore(ctx context.Context, t string, paused bool) (Machine, error) {
	l.restores.Add(1)
	select {
	case <-time.After(l.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	m := l.mk()
	m.paused = paused
	return m, nil
}
func (l *fakeLauncher) Boot(context.Context) (Machine, error) {
	l.boots.Add(1)
	return l.mk(), nil
}
func (l *fakeLauncher) HasTemplate(n string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.templates[n]
}

func TestCreateSources(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 2})
	defer s.Close()
	ctx := context.Background()
	if err := s.WaitPool(ctx); err != nil {
		t.Fatal(err)
	}
	warm, err := s.Create(ctx, "", ModeAuto)
	if err != nil || warm.Source != SourceWarm || warm.Template != "base" {
		t.Fatalf("%+v %v", warm, err)
	}
	r, err := s.Create(ctx, "base", ModeRestore)
	if err != nil || r.Source != SourceRestore {
		t.Fatalf("%+v %v", r, err)
	}
	c, err := s.Create(ctx, "", ModeCold)
	if err != nil || c.Source != SourceCold || c.Template != "" || l.boots.Load() != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := s.Create(ctx, "nope", ModeAuto); !errors.Is(err, ErrNoTemplate) {
		t.Fatalf("want ErrNoTemplate, got %v", err)
	}
	if _, err := s.Create(ctx, "", "weird"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("want ErrBadRequest, got %v", err)
	}
	if len(s.List()) != 3 {
		t.Fatal(len(s.List()))
	}
}

func TestPoolMissFallsBackToRestore(t *testing.T) {
	l := newLauncher()
	l.delay = 50 * time.Millisecond
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 1})
	defer s.Close()
	sess, err := s.Create(context.Background(), "", ModeAuto)
	if err != nil || sess.Source != SourceRestore {
		t.Fatalf("%+v %v", sess, err)
	}
	if st := s.PoolStats(); st.Misses != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestOps(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base"})
	defer s.Close()
	ctx := context.Background()
	sess, err := s.Create(ctx, "", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Exec(ctx, sess.ID, ExecRequest{Argv: []string{"echo", "x"}, Stdin: "!"})
	if err != nil || res.ExitCode != 2 || res.Stdout != "echo!" || res.TimedOut {
		t.Fatalf("%+v %v (timeout must default to the cap, not zero)", res, err)
	}
	if _, err := s.Exec(ctx, sess.ID, ExecRequest{}); !errors.Is(err, ErrBadRequest) {
		t.Fatal(err)
	}
	if err := s.PutFile(ctx, sess.ID, "/a", []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if g, err := s.Get(sess.ID); err != nil || g.Machine.Uffd != 1 || g.ID != sess.ID {
		t.Fatalf("Get must refresh machine info: %+v %v", g, err)
	}
	if d, err := s.GetFile(ctx, sess.ID, "/a"); err != nil || string(d) != "hi" {
		t.Fatalf("%q %v", d, err)
	}
	var re *agentproto.RemoteError
	if _, err := s.GetFile(ctx, sess.ID, "/missing"); !errors.As(err, &re) {
		t.Fatalf("want RemoteError, got %v", err)
	}
	if err := s.Snapshot(ctx, sess.ID, "snap1"); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(ctx, sess.ID, "snap1"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("duplicate template: %v", err)
	}
	child, err := s.Create(ctx, "snap1", ModeAuto)
	if err != nil || child.Source != SourceRestore || child.Template != "snap1" {
		t.Fatalf("%+v %v", child, err)
	}
	if err := s.Destroy(sess.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Destroy(sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := s.Exec(ctx, sess.ID, ExecRequest{Argv: []string{"x"}}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestMaxSessions(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base", MaxSessions: 2})
	defer s.Close()
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := s.Create(ctx, "", ModeAuto); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Create(ctx, "", ModeAuto); !errors.Is(err, ErrTooMany) {
		t.Fatalf("want ErrTooMany, got %v", err)
	}
}

func TestInitFailureDestroys(t *testing.T) {
	l := newLauncher()
	l.failInit = true
	s := New(l, Config{DefaultTemplate: "base"})
	defer s.Close()
	if _, err := s.Create(context.Background(), "", ModeAuto); err == nil {
		t.Fatal("want error")
	}
	if l.live.Load() != 0 {
		t.Fatalf("leaked %d machines", l.live.Load())
	}
}

func TestDestroyWaitsForInflightExec(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base"})
	defer s.Close()
	ctx := context.Background()
	sess, _ := s.Create(ctx, "", ModeAuto)
	sess.m.(*fakeMachine).callDelay = 50 * time.Millisecond
	errc := make(chan error, 1)
	go func() {
		_, err := s.Exec(ctx, sess.ID, ExecRequest{Argv: []string{"sleep"}})
		errc <- err
	}()
	time.Sleep(10 * time.Millisecond)
	if err := s.Destroy(sess.ID); err != nil {
		t.Fatal(err)
	}
	// The fake errors if called after Destroy, so success means Destroy waited.
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
}

func TestCloseCleansEverything(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 3})
	ctx := context.Background()
	_ = s.WaitPool(ctx)
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Create(ctx, "", ModeAuto); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	s.Close()
	if n := l.live.Load(); n != 0 {
		t.Fatalf("%d machines leaked", n)
	}
	if _, err := s.Create(ctx, "", ModeAuto); !errors.Is(err, ErrShuttingDown) {
		t.Fatal(err)
	}
}

func TestPoolItemsAreWarmed(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 1})
	defer s.Close()
	_ = s.WaitPool(context.Background())
	sess, err := s.Create(context.Background(), "", ModeAuto)
	if err != nil || sess.Source != SourceWarm || !sess.m.(*fakeMachine).warmed {
		t.Fatalf("pool item not warmed: %+v %v", sess, err)
	}
	r, err := s.Create(context.Background(), "", ModeRestore)
	if err != nil || r.m.(*fakeMachine).warmed {
		t.Fatalf("on-demand restore must not be warmed: %v", err)
	}
}

func TestWarmFailureDestroysPoolItem(t *testing.T) {
	l := newLauncher()
	l.failWarm = true
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 1})
	time.Sleep(50 * time.Millisecond)
	if st := s.PoolStats(); st.Failed == 0 || st.Ready != 0 {
		t.Fatalf("%+v", st)
	}
	s.Close()
	if n := l.live.Load(); n != 0 {
		t.Fatalf("%d leaked", n)
	}
}
