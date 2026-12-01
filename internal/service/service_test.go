package service

import (
	"context"
	"errors"
	"fmt"
	"github.com/dbabi/warmpool/internal/pool"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

type fakeMachine struct {
	id        string
	template  string // what Restore loaded; "" for a cold boot
	paused    bool
	inited    bool
	warmed    bool
	destroyed atomic.Bool
	files     map[string][]byte
	mu        sync.Mutex
	l         *fakeLauncher
	callDelay time.Duration
	timeoutMS int          // of the last exec
	env       []string     // of the last exec
	calls     atomic.Int32 // Calls in flight
	started   atomic.Int32 // Calls ever started
	snaps     atomic.Int32 // Snapshots in flight
	overlaps  atomic.Int32 // times a Snapshot ran alongside another op
}

// wait stands in for guest work: callDelay, cut short when ctx ends.
func (m *fakeMachine) wait(ctx context.Context) error {
	select {
	case <-time.After(m.callDelay):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *fakeMachine) ID() string { return m.id }
func (m *fakeMachine) Resume(context.Context) error {
	m.paused = false
	return nil
}
func (m *fakeMachine) Warm(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("warm without a deadline: the host must bound every guest op")
	}
	if !m.paused {
		return errors.New("warm on a running machine")
	}
	m.warmed = true
	if m.l.failWarm {
		return errors.New("warm failed")
	}
	return nil
}
func (m *fakeMachine) Arm(context.Context) ([]string, error) {
	if !m.inited {
		return nil, errors.New("arm before init")
	}
	if m.l.onArm != nil {
		m.l.onArm()
	}
	if m.l.failArm {
		return nil, errors.New("arm failed")
	}
	return m.l.armEnv, nil
}
func (m *fakeMachine) Init(context.Context) error {
	if m.l.failInit {
		return errors.New("init failed")
	}
	m.inited = true
	return nil
}
func (m *fakeMachine) Call(ctx context.Context, r *agentproto.Request) (*agentproto.Response, error) {
	m.started.Add(1)
	if m.destroyed.Load() {
		return nil, errors.New("call on destroyed machine")
	}
	if m.paused || !m.inited {
		return nil, errors.New("call before resume+init")
	}
	// The host must bound every guest op, and Destroy must wait for it.
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("call without a deadline")
	}
	m.calls.Add(1)
	defer m.calls.Add(-1)
	defer func() {
		if m.destroyed.Load() {
			panic("machine destroyed during a call")
		}
	}()
	if m.snaps.Load() != 0 {
		m.overlaps.Add(1)
	}
	if err := m.wait(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch r.Op {
	case agentproto.OpExec:
		m.timeoutMS, m.env = r.TimeoutMS, r.Env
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
func (m *fakeMachine) Snapshot(ctx context.Context, t string) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("snapshot without a deadline")
	}
	if m.snaps.Add(1) != 1 || m.calls.Load() != 0 {
		m.overlaps.Add(1)
	}
	defer m.snaps.Add(-1)
	if err := m.wait(ctx); err != nil {
		return err
	}
	m.l.mu.Lock()
	defer m.l.mu.Unlock()
	m.l.templates[t] = true
	return nil
}
func (m *fakeMachine) Destroy() error {
	if g := m.l.destroyGate; g != nil {
		<-g
	}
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
	failArm   bool
	armEnv    []string // what Arm returns
	onArm     func()   // runs inside Arm
	delay     time.Duration
	// destroyGate, if set, holds every Destroy until it is closed: a slow
	// teardown.
	destroyGate chan struct{}
	// onRestore, if set, runs as a Restore starts; what it returns runs as
	// it ends.
	onRestore func() func()
}

func newLauncher() *fakeLauncher {
	return &fakeLauncher{templates: map[string]bool{"base": true}}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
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
	if l.onRestore != nil {
		defer l.onRestore()()
	}
	select {
	case <-time.After(l.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	m := l.mk()
	m.paused = paused
	m.template = t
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

func TestEachTemplateClaimsFromItsOwnPool(t *testing.T) {
	l := newLauncher()
	l.templates["alt"] = true
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 1, Pools: map[string]int{"alt": 2}})
	defer s.Close()
	ctx := context.Background()
	if err := s.WaitPool(ctx); err != nil {
		t.Fatal(err)
	}
	if st := s.PoolsStats(); len(st) != 2 || st["base"].Ready != 1 || st["alt"].Ready != 2 {
		t.Fatalf("pools %+v", st)
	}
	for _, tmpl := range []string{"alt", "alt", "base"} {
		sess, err := s.Create(ctx, tmpl, ModeAuto)
		if err != nil || sess.Source != SourceWarm || sess.m.(*fakeMachine).template != tmpl {
			t.Fatalf("%s: %+v %v, want a hit from its own pool", tmpl, sess, err)
		}
	}
	st := s.PoolsStats()
	if st["alt"].Hits != 2 || st["base"].Hits != 1 || s.PoolStats().Hits != 1 {
		t.Fatalf("hits: pools %+v, default %+v", st, s.PoolStats())
	}
	// A template without a pool restores on demand, as before.
	l.templates["other"] = true
	if sess, err := s.Create(ctx, "other", ModeAuto); err != nil || sess.Source != SourceRestore {
		t.Fatalf("other: %+v %v", sess, err)
	}
}

func TestPoolsShareOneRefillCap(t *testing.T) {
	l := newLauncher()
	l.templates["alt"] = true
	l.delay = 20 * time.Millisecond
	var cur, peak atomic.Int32
	l.onRestore = func() func() {
		n := cur.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		return func() { cur.Add(-1) }
	}
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 3, Pools: map[string]int{"alt": 3}, PoolConcurrency: 2})
	defer s.Close()
	if err := s.WaitPool(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := peak.Load(); p != 2 {
		t.Fatalf("restores in flight across two pools peaked at %d, want -pool-concurrency 2", p)
	}
}

func TestNoExtraPoolsKeepsOneDefaultPool(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 2})
	defer s.Close()
	if st := s.PoolsStats(); len(st) != 1 || st["base"].Target != 2 {
		t.Fatalf("pools %+v", st)
	}
	s2 := New(l, Config{DefaultTemplate: "base"})
	defer s2.Close()
	if st := s2.PoolsStats(); len(st) != 0 || s2.PoolStats() != (pool.Stats{}) {
		t.Fatalf("-pool 0: pools %+v", st)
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
	mode := uint32(0o600)
	if err := s.PutFile(ctx, sess.ID, "/a", []byte("hi"), &mode); err != nil {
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

func TestExecLimits(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base"})
	defer s.Close()
	ctx := context.Background()
	sess, err := s.Create(ctx, "", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	m := sess.m.(*fakeMachine)
	capMS := int(MaxExecTimeout / time.Millisecond)
	// 18446744073710 ms is 2^64 ns plus 448 us: multiplied first, it wraps
	// to under a millisecond, and the agent would get 0 (no timeout).
	for in, want := range map[int]int{0: capMS, -1: capMS, 1500: 1500, capMS + 1: capMS, 18446744073710: capMS, math.MaxInt: capMS} {
		if _, err := s.Exec(ctx, sess.ID, ExecRequest{Argv: []string{"x"}, TimeoutMS: in}); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		got := m.timeoutMS
		m.mu.Unlock()
		if got != want {
			t.Errorf("timeout_ms %d: agent got %d, want %d", in, got, want)
		}
	}
	half := strings.Repeat("a", MaxArgs/2)
	if _, err := s.Exec(ctx, sess.ID, ExecRequest{Argv: []string{half}, Env: []string{half}}); err != nil {
		t.Fatalf("argv+env of MaxArgs: %v", err)
	}
	if _, err := s.Exec(ctx, sess.ID, ExecRequest{Argv: []string{half}, Env: []string{half}, Dir: "/"}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("over MaxArgs: want ErrBadRequest, got %v", err)
	}
}

// At most CallSlots agent calls run at once on a session (the guest agent
// cannot afford more). The rest wait, and give up when their ctx ends or
// the session is destroyed.
func TestCallSlots(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base"})
	defer s.Close()
	ctx := context.Background()
	sess, err := s.Create(ctx, "", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	m := sess.m.(*fakeMachine)
	m.callDelay = time.Hour
	errc := make(chan error, CallSlots+1)
	for i := 0; i < CallSlots+1; i++ {
		go func() {
			_, err := s.GetFile(ctx, sess.ID, "/fifo")
			errc <- err
		}()
	}
	waitFor(t, "calls in flight", func() bool { return m.calls.Load() == CallSlots })
	time.Sleep(20 * time.Millisecond)
	if n := m.calls.Load(); n != CallSlots {
		t.Fatalf("%d calls in flight, want %d", n, CallSlots)
	}
	sctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := s.Exec(sctx, sess.ID, ExecRequest{Argv: []string{"x"}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting for a slot past the deadline: got %v", err)
	}
	if err := s.Destroy(sess.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < CallSlots+1; i++ {
		if err := <-errc; !errors.Is(err, ErrNotFound) {
			t.Fatalf("after Destroy: want ErrNotFound, got %v", err)
		}
	}
	// The waiter gave up when Destroy began, instead of taking a slot that a
	// cancelled call freed and starting a guest call.
	if n := m.started.Load(); n != CallSlots {
		t.Fatalf("%d guest calls started, want %d", n, CallSlots)
	}
}

// An exec's duration_ns is its guest call's, without the wait for a slot.
func TestExecDurationExcludesSlotWait(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base"})
	defer s.Close()
	ctx := context.Background()
	sess, err := s.Create(ctx, "", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	for range CallSlots {
		sess.slots <- struct{}{} // calls in flight
	}
	start := time.Now() // so the exec takes at least the 200 ms below
	go func() { time.Sleep(200 * time.Millisecond); <-sess.slots }()
	res, err := s.Exec(ctx, sess.ID, ExecRequest{Argv: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); res.Duration >= waited/2 {
		t.Fatalf("duration %v of an exec that took %v counts the wait for a slot", res.Duration, waited)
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

// Arm runs after Init and before the session is listed. Its env goes in
// front of each exec's own env and counts toward MaxArgs; an Arm error
// destroys the VM (#6, W3).
func TestArm(t *testing.T) {
	ctx := context.Background()
	exec := func(s *Service, sess *Session, r ExecRequest) ([]string, error) {
		_, err := s.Exec(ctx, sess.ID, r)
		m := sess.m.(*fakeMachine)
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.env, err
	}
	l := newLauncher()
	l.armEnv = []string{"HTTPS_PROXY=http://wp:k@172.16.0.1:18151", "A=arm"}
	s := New(l, Config{DefaultTemplate: "base"})
	defer s.Close()
	listed := -1
	l.onArm = func() { listed = len(s.List()) }
	sess, err := s.Create(ctx, "", ModeAuto)
	if err != nil || listed != 0 {
		t.Fatalf("create: %v; %d sessions listed during Arm, want 0", err, listed)
	}
	env, err := exec(s, sess, ExecRequest{Argv: []string{"x"}, Env: []string{"A=req"}})
	if want := slices.Concat(l.armEnv, []string{"A=req"}); err != nil || !slices.Equal(env, want) {
		t.Fatalf("agent env %q (%v), want %q", env, err, want)
	}
	if _, err := exec(s, sess, ExecRequest{Argv: []string{strings.Repeat("a", MaxArgs)}}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("MaxArgs by itself plus the env: want ErrBadRequest, got %v", err)
	}

	// With no env from Arm, the agent gets the request's env as before.
	l2 := newLauncher()
	s2 := New(l2, Config{DefaultTemplate: "base"})
	defer s2.Close()
	sess2, err := s2.Create(ctx, "", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	if env, err := exec(s2, sess2, ExecRequest{Argv: []string{"x"}}); err != nil || env != nil {
		t.Fatalf("agent env %q (%v), want none", env, err)
	}
	if env, err := exec(s2, sess2, ExecRequest{Argv: []string{strings.Repeat("a", MaxArgs)}}); err != nil || env != nil {
		t.Fatalf("MaxArgs with no env from Arm: %q, %v", env, err)
	}

	l3 := newLauncher()
	l3.failArm = true
	s3 := New(l3, Config{DefaultTemplate: "base"})
	defer s3.Close()
	if _, err := s3.Create(ctx, "", ModeAuto); err == nil || !strings.Contains(err.Error(), "arm failed") {
		t.Fatalf("create with a failing Arm: %v", err)
	}
	if l3.live.Load() != 0 || len(s3.List()) != 0 {
		t.Fatalf("a failed Arm left %d machines and %d sessions", l3.live.Load(), len(s3.List()))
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

// A guest that never answers (a get on a FIFO, a runaway exec) must not
// hold up teardown: Destroy and Close cancel in-flight calls, and destroy
// the VM only after the calls return (the fake panics otherwise).
func TestTeardownCancelsInflightCalls(t *testing.T) {
	for _, viaClose := range []bool{false, true} {
		l := newLauncher()
		s := New(l, Config{DefaultTemplate: "base"})
		ctx := context.Background()
		sess, err := s.Create(ctx, "", ModeAuto)
		if err != nil {
			t.Fatal(err)
		}
		m := sess.m.(*fakeMachine)
		m.callDelay = time.Hour
		errc := make(chan error, 2)
		go func() {
			_, err := s.Exec(ctx, sess.ID, ExecRequest{Argv: []string{"sleep"}})
			errc <- err
		}()
		go func() {
			_, err := s.GetFile(ctx, sess.ID, "/fifo")
			errc <- err
		}()
		waitFor(t, "calls in flight", func() bool { return m.calls.Load() == 2 })
		done := make(chan struct{})
		go func() {
			if viaClose {
				s.Close()
			} else if err := s.Destroy(sess.ID); err != nil {
				t.Error(err)
			}
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("close=%v: teardown blocked behind in-flight calls", viaClose)
		}
		for i := 0; i < 2; i++ {
			if err := <-errc; !errors.Is(err, ErrNotFound) {
				t.Fatalf("close=%v: in-flight call: want ErrNotFound, got %v", viaClose, err)
			}
		}
		if n := l.live.Load(); n != 0 {
			t.Fatalf("close=%v: %d machines leaked", viaClose, n)
		}
		s.Close()
	}
}

// Snapshot pauses the VM and resets its vsock, and every snapshot of a VM
// writes the same jail files, so it must not overlap any other op.
func TestSnapshotIsExclusive(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base"})
	defer s.Close()
	ctx := context.Background()
	sess, err := s.Create(ctx, "", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	m := sess.m.(*fakeMachine)
	m.callDelay = 5 * time.Millisecond
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := s.Snapshot(ctx, sess.ID, fmt.Sprintf("snap%d", i)); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := s.Exec(ctx, sess.ID, ExecRequest{Argv: []string{"true"}}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := m.overlaps.Load(); n != 0 {
		t.Fatalf("snapshots overlapped other ops %d times", n)
	}
}

// A Snapshot waits for the session's in-flight ops, but while it waits new
// ops (Get, say) must still start, and it must give up when its context ends
// or Destroy starts. A blocked RWMutex.Lock does neither.
func TestSnapshotWaitIsBounded(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base"})
	defer s.Close()
	ctx := context.Background()
	sess, err := s.Create(ctx, "", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	m := sess.m.(*fakeMachine)
	m.callDelay = time.Hour
	recv := func(c chan error, what string) error {
		t.Helper()
		select {
		case err := <-c:
			return err
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: blocked", what)
			return nil
		}
	}
	execErr := make(chan error, 1)
	go func() {
		_, err := s.Exec(ctx, sess.ID, ExecRequest{Argv: []string{"sleep"}})
		execErr <- err
	}()
	waitFor(t, "exec in flight", func() bool { return m.calls.Load() == 1 })

	snapErr := make(chan error, 1)
	sctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	go func() { snapErr <- s.Snapshot(sctx, sess.ID, "snap") }()
	time.Sleep(20 * time.Millisecond) // the Snapshot is waiting by now
	got := make(chan error, 1)
	go func() {
		_, err := s.Get(sess.ID)
		got <- err
	}()
	if err := recv(got, "Get behind a waiting Snapshot"); err != nil {
		t.Fatal(err)
	}
	if err := recv(snapErr, "Snapshot past its deadline"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want DeadlineExceeded, got %v", err)
	}
	if m.calls.Load() != 1 || m.overlaps.Load() != 0 || l.HasTemplate("snap") {
		t.Fatal("the Snapshot must give up while the exec runs, not run alongside it")
	}

	go func() { snapErr <- s.Snapshot(ctx, sess.ID, "snap") }()
	time.Sleep(20 * time.Millisecond)
	if err := s.Destroy(sess.ID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []chan error{snapErr, execErr} {
		if err := recv(c, "op after Destroy"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
}

// A session being torn down still holds its VM's slot, so it counts
// against MaxSessions until Destroy returns.
func TestMaxSessionsCountsTeardowns(t *testing.T) {
	l := newLauncher()
	l.destroyGate = make(chan struct{})
	s := New(l, Config{DefaultTemplate: "base", MaxSessions: 1})
	ctx := context.Background()
	sess, err := s.Create(ctx, "", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Destroy(sess.ID) }()
	waitFor(t, "teardown", func() bool { return len(s.List()) == 0 })
	if _, err := s.Create(ctx, "", ModeAuto); !errors.Is(err, ErrTooMany) {
		t.Fatalf("want ErrTooMany during a teardown, got %v", err)
	}
	close(l.destroyGate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, "", ModeAuto); err != nil {
		t.Fatal(err)
	}
	s.Close()
}

// The daemon exits right after Close, so Close must cancel pending restores
// and must not return while a Create or Destroy still holds a VM.
func TestCloseWaitsForPendingWork(t *testing.T) {
	for _, pending := range []string{"create", "destroy"} {
		l := newLauncher()
		l.delay = time.Hour // restores run until cancelled
		l.destroyGate = make(chan struct{})
		s := New(l, Config{DefaultTemplate: "base"})
		ctx := context.Background()
		created := make(chan error, 2)
		if pending == "destroy" {
			sess, err := s.Create(ctx, "", ModeCold)
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = s.Destroy(sess.ID) }()
		} else {
			l.failInit = true // the cold Create destroys its VM at the gate
			for _, mode := range []Mode{ModeCold, ModeRestore} {
				go func() {
					_, err := s.Create(ctx, "", mode)
					created <- err
				}()
			}
		}
		waitFor(t, pending+" in progress", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.pending == 2 || s.destroying == 1
		})
		closed := make(chan struct{})
		go func() { s.Close(); close(closed) }()
		select {
		case <-closed:
			t.Fatalf("%s: Close returned while a VM was being torn down", pending)
		case <-time.After(50 * time.Millisecond):
		}
		waitFor(t, "Close to cancel pending work", func() bool { return s.ctx.Err() != nil })
		close(l.destroyGate)
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: Close still blocked: pending restore not cancelled?", pending)
		}
		if n := l.live.Load(); n != 0 {
			t.Fatalf("%s: %d machines leaked", pending, n)
		}
		if pending == "create" {
			// Close cut one short in Restore and one in its cleanup after a
			// failed Init. Both report the shutdown (503), not a raw
			// cancellation (500).
			for i := 0; i < 2; i++ {
				if err := <-created; !errors.Is(err, ErrShuttingDown) {
					t.Fatalf("pending Create: want ErrShuttingDown, got %v", err)
				}
			}
		}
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
	// An auto-mode pool miss restores for the request and must not warm.
	miss, err := s.Create(context.Background(), "", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	if miss.Source == SourceRestore && miss.m.(*fakeMachine).warmed {
		t.Fatal("pool miss was warmed on the request path")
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

func TestSnapshotRefusesTheDefaultTemplateName(t *testing.T) {
	l := newLauncher()
	delete(l.templates, "base") // free, as when warmpoold runs another -template
	l.templates["other"] = true
	s := New(l, Config{DefaultTemplate: "base"})
	defer s.Close()
	sess, err := s.Create(context.Background(), "other", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(context.Background(), sess.ID, "base"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("snapshot named like the default template: %v", err)
	}
	if l.HasTemplate("base") {
		t.Fatal("a template named base was written")
	}
	if err := s.Snapshot(context.Background(), sess.ID, "mine"); err != nil {
		t.Fatal(err)
	}
}

func TestAutoRaisesOnMissesUpToTheCeiling(t *testing.T) {
	l := newLauncher()
	l.templates["alt"] = true
	l.delay = 30 * time.Millisecond
	s := New(l, Config{DefaultTemplate: "base", Auto: &Auto{Max: 3, Idle: time.Hour, Forget: time.Hour}})
	defer s.Close()
	ctx := context.Background()
	// The first create of a template makes its pool and misses.
	sess, err := s.Create(ctx, "alt", ModeAuto)
	if err != nil || sess.Source != SourceRestore {
		t.Fatalf("%+v %v", sess, err)
	}
	if st := s.PoolsStats()["alt"]; st.Target != 1 || st.Misses != 1 {
		t.Fatalf("after one miss: %+v", st)
	}
	waitFor(t, "alt's pool filled", func() bool { return s.PoolsStats()["alt"].Ready == 1 })
	// A burst of 5 at once: one hit, then misses, each raising the target,
	// up to the ceiling of 3.
	burst(t, s, "alt", 5)
	st := s.PoolsStats()["alt"]
	if st.Hits != 1 || st.Misses != 5 || st.Target != 3 {
		t.Fatalf("after a burst of 5: %+v, want 1 hit, 4 more misses and the ceiling 3", st)
	}
	waitFor(t, "alt's pool refilled to 3", func() bool { return s.PoolsStats()["alt"].Ready == 3 })
}

func TestAutoLowersIdlePoolsToTheirFloor(t *testing.T) {
	l := newLauncher()
	l.templates["alt"] = true
	l.delay = 30 * time.Millisecond // so a burst's refills cannot land between its creates
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 1, Auto: &Auto{Max: 3, Idle: 150 * time.Millisecond, Forget: time.Hour, Total: 6}})
	defer s.Close()
	for _, tmpl := range []string{"base", "alt"} { // misses raise both to 3
		burst(t, s, tmpl, 5)
	}
	// Right after the bursts no pool VM is old enough to lower a target.
	if st := s.PoolsStats(); st["base"].Target != 3 || st["alt"].Target != 3 {
		t.Fatalf("after the bursts: %+v, want both targets at 3", st)
	}
	waitFor(t, "base and alt filled", func() bool {
		st := s.PoolsStats()
		return st["base"].Created >= 3 && st["alt"].Created >= 3
	})
	// No claims: each unclaimed VM lowers its pool by one, down to the floor:
	// -pool 1 for base, 0 for alt.
	waitFor(t, "idle decay to the floors", func() bool {
		st := s.PoolsStats()
		return st["base"].Target == 1 && st["alt"].Target == 0 && st["base"].Ready == 1 && st["alt"].Ready == 0
	})
	time.Sleep(400 * time.Millisecond)
	if st := s.PoolsStats(); st["base"].Target != 1 {
		t.Fatalf("base fell below its floor: %+v", st["base"])
	}
	if n := l.live.Load(); n != 1 {
		t.Fatalf("%d machines live, want base's 1", n)
	}
}

func TestAutoForgetsUnusedTemplates(t *testing.T) {
	l := newLauncher()
	l.templates["alt"] = true
	s := New(l, Config{DefaultTemplate: "base", Auto: &Auto{Max: 2, Idle: time.Hour, Forget: 200 * time.Millisecond}})
	defer s.Close()
	sess, err := s.Create(context.Background(), "alt", ModeAuto)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Destroy(sess.ID)
	waitFor(t, "alt's pool filled", func() bool { return s.PoolsStats()["alt"].Ready == 1 })
	waitFor(t, "alt forgotten", func() bool { st := s.PoolsStats()["alt"]; return st.Target == 0 && st.Ready == 0 })
}

// preparingLauncher records working sets on demand, as warmpoold does
// with -prefetch; Prepare waits for gate.
type preparingLauncher struct {
	*fakeLauncher
	gate     chan struct{}
	prepared atomic.Int32
}

func (l *preparingLauncher) Prepare(ctx context.Context, template string) error {
	select {
	case <-l.gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	l.prepared.Add(1)
	return nil
}

func TestAutoPreparesATemplateBeforeItsPoolFills(t *testing.T) {
	l := &preparingLauncher{fakeLauncher: newLauncher(), gate: make(chan struct{})}
	l.templates["alt"] = true
	s := New(l, Config{DefaultTemplate: "base", Auto: &Auto{Max: 2, Idle: time.Hour, Forget: time.Hour}})
	defer s.Close()
	ctx := context.Background()
	for range 2 {
		if _, err := s.Create(ctx, "alt", ModeAuto); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if st := s.PoolsStats()["alt"]; st.Target != 0 || st.Ready+st.Inflight != 0 {
		t.Fatalf("the pool filled before its template was prepared: %+v", st)
	}
	close(l.gate)
	waitFor(t, "the pool filled after Prepare", func() bool { return s.PoolsStats()["alt"].Ready == 2 })
	if n := l.prepared.Load(); n != 1 {
		t.Fatalf("Prepare ran %d times, want once", n)
	}
}

// burst makes n auto-mode creates of template at once, then destroys them.
func burst(t *testing.T, s *Service, template string, n int) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess, err := s.Create(context.Background(), template, ModeAuto)
			if err != nil {
				errs <- err
				return
			}
			_ = s.Destroy(sess.ID)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestAutoTotalCapsAllPools(t *testing.T) {
	l := newLauncher()
	l.templates["a"], l.templates["b"] = true, true
	l.delay = 30 * time.Millisecond // so a burst's refills cannot land between its creates
	s := New(l, Config{DefaultTemplate: "base", Auto: &Auto{Max: 3, Idle: time.Hour, Forget: time.Hour, Total: 4}})
	defer s.Close()
	burst(t, s, "a", 5)
	burst(t, s, "b", 5)
	st := s.PoolsStats()
	if st["a"].Target != 3 || st["b"].Target != 1 {
		t.Fatalf("targets a %d, b %d; want 3 and 1 (Total 4)", st["a"].Target, st["b"].Target)
	}
}

func TestAdmissionIsFIFO(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base", MaxSessions: 1, AdmitWait: 5 * time.Second})
	defer s.Close()
	ctx := context.Background()
	a, err := s.Create(ctx, "", ModeCold)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 2)
	start := func(name string) {
		go func() {
			sess, err := s.Create(ctx, "", ModeCold)
			if err != nil {
				got <- name + ": " + err.Error()
				return
			}
			got <- name
			<-time.After(100 * time.Millisecond)
			_ = s.Destroy(sess.ID)
		}()
	}
	start("b")
	waitFor(t, "b queued", s.places.waiting)
	start("c")
	time.Sleep(20 * time.Millisecond) // c queues behind b
	if err := s.Destroy(a.ID); err != nil {
		t.Fatal(err)
	}
	if first, second := <-got, <-got; first != "b" || second != "c" {
		t.Fatalf("admitted %q then %q, want b then c", first, second)
	}
}

func TestAdmissionWaitIsBounded(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base", MaxSessions: 1, AdmitWait: 100 * time.Millisecond})
	defer s.Close()
	ctx := context.Background()
	if _, err := s.Create(ctx, "", ModeCold); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := s.Create(ctx, "", ModeCold)
	if d := time.Since(start); !errors.Is(err, ErrTooMany) || d < 100*time.Millisecond || d > 2*time.Second {
		t.Fatalf("got %v after %v, want ErrTooMany after the 100 ms bound", err, d)
	}
	if s.places.waiting() {
		t.Fatal("a timed-out create is still queued")
	}
}

func TestBudgetEvictsAnotherTemplatesIdleVM(t *testing.T) {
	l := newLauncher()
	l.templates["alt"], l.templates["other"] = true, true
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 1, Pools: map[string]int{"alt": 2}, MaxVMs: 3, AdmitWait: 2 * time.Second})
	defer s.Close()
	ctx := context.Background()
	if err := s.WaitPool(ctx); err != nil {
		t.Fatal(err)
	}
	sess, err := s.Create(ctx, "other", ModeAuto)
	if err != nil || sess.Source != SourceRestore {
		t.Fatalf("%+v %v", sess, err)
	}
	st := s.PoolsStats()
	if ev := st["base"].Evicted + st["alt"].Evicted; ev != 1 {
		t.Fatalf("evicted %d pool VMs, want 1: %+v", ev, st)
	}
	time.Sleep(50 * time.Millisecond)
	if n := l.live.Load(); n != 3 {
		t.Fatalf("%d VMs live, want MaxVMs 3", n)
	}
}

func TestPoolsYieldToWaitingCreates(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 1, MaxVMs: 2, AdmitWait: 2 * time.Second})
	defer s.Close()
	ctx := context.Background()
	_ = s.WaitPool(ctx)
	s1, err := s.Create(ctx, "", ModeAuto) // a hit; the refill takes the second VM
	if err != nil || s1.Source != SourceWarm {
		t.Fatalf("%+v %v", s1, err)
	}
	waitFor(t, "the refill", func() bool { return s.PoolStats().Ready == 1 })
	s2, err := s.Create(ctx, "", ModeAuto) // a hit; no VM is left for a refill
	if err != nil || s2.Source != SourceWarm {
		t.Fatalf("%+v %v", s2, err)
	}
	done := make(chan *Session, 1)
	go func() {
		sess, err := s.Create(ctx, "", ModeAuto) // a miss: waits for a VM
		if err != nil {
			t.Error(err)
		}
		done <- sess
	}()
	waitFor(t, "a create waiting for a VM", s.units.waiting)
	if err := s.Destroy(s1.ID); err != nil {
		t.Fatal(err)
	}
	if s3 := <-done; s3 == nil || s3.Source != SourceRestore {
		t.Fatalf("%+v: want the freed VM to go to the waiting create", s3)
	}
	time.Sleep(100 * time.Millisecond)
	if st := s.PoolStats(); st.Ready != 0 {
		t.Fatalf("the pool refilled with the VM a create was waiting for: %+v", st)
	}
}

func TestCloseEndsAWaitForAPlace(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base", MaxSessions: 1, AdmitWait: time.Hour})
	if _, err := s.Create(context.Background(), "", ModeCold); err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { _, err := s.Create(context.Background(), "", ModeCold); errc <- err }()
	waitFor(t, "a create waiting for a place", s.places.waiting)
	go s.Close()
	select {
	case err := <-errc:
		if !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("got %v, want ErrShuttingDown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not end the wait")
	}
}

// gatedPreparer fails its first `fails` Prepares, and waits for gate.
type gatedPreparer struct {
	*fakeLauncher
	gate  chan struct{}
	fails atomic.Int32
	calls atomic.Int32
}

func (l *gatedPreparer) Prepare(ctx context.Context, template string) error {
	l.calls.Add(1)
	select {
	case <-l.gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	if l.fails.Add(-1) >= 0 {
		return errors.New("recording failed")
	}
	return nil
}

func TestTotalHoldsWhileTemplatesArePrepared(t *testing.T) {
	l := &gatedPreparer{fakeLauncher: newLauncher(), gate: make(chan struct{})}
	l.templates["a"], l.templates["b"] = true, true
	l.delay = 30 * time.Millisecond
	s := New(l, Config{DefaultTemplate: "base", Auto: &Auto{Max: 4, Idle: time.Hour, Forget: time.Hour, Total: 4}})
	defer s.Close()
	burst(t, s, "a", 5)
	burst(t, s, "b", 5) // while a is unprepared, its want of 4 is not a target
	close(l.gate)
	waitFor(t, "both prepared", func() bool { return l.calls.Load() == 2 })
	time.Sleep(50 * time.Millisecond)
	st := s.PoolsStats()
	if sum := st["a"].Target + st["b"].Target; sum > 4 {
		t.Fatalf("targets a %d + b %d = %d, over Total 4", st["a"].Target, st["b"].Target, sum)
	}
}

func TestAFailedPrepareIsRetriedAtTheCeiling(t *testing.T) {
	l := &gatedPreparer{fakeLauncher: newLauncher(), gate: make(chan struct{})}
	close(l.gate)
	l.fails.Store(1)
	l.templates["a"] = true
	l.delay = 30 * time.Millisecond
	s := New(l, Config{DefaultTemplate: "base", Auto: &Auto{Max: 2, Idle: time.Hour, Forget: time.Hour}})
	s.prepareRetry = 20 * time.Millisecond
	defer s.Close()
	burst(t, s, "a", 4) // want reaches the ceiling, 2; the first Prepare fails
	waitFor(t, "the first Prepare", func() bool { return l.calls.Load() == 1 })
	time.Sleep(50 * time.Millisecond)
	if _, err := s.Create(context.Background(), "a", ModeAuto); err != nil { // a miss at the ceiling retries
		t.Fatal(err)
	}
	waitFor(t, "a's pool after the retry", func() bool { return s.PoolsStats()["a"].Ready == 2 })
}

func TestEvictionWorksWithNoAdmitWait(t *testing.T) {
	l := newLauncher()
	l.templates["alt"], l.templates["other"] = true, true
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 1, Pools: map[string]int{"alt": 2}, MaxVMs: 3})
	defer s.Close()
	if err := s.WaitPool(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess, err := s.Create(context.Background(), "other", ModeAuto)
	if err != nil || sess.Source != SourceRestore {
		t.Fatalf("%+v %v: want a restore after an eviction, with no -admit-wait", sess, err)
	}
	if st := s.PoolsStats(); st["base"].Evicted+st["alt"].Evicted != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestCloseWaitsForAnEvictedVMsTeardown(t *testing.T) {
	l := newLauncher()
	l.templates["alt"], l.templates["other"] = true, true
	s := New(l, Config{DefaultTemplate: "base", Pools: map[string]int{"alt": 1}, MaxVMs: 1})
	if err := s.WaitPool(context.Background()); err != nil {
		t.Fatal(err)
	}
	l.destroyGate = make(chan struct{}) // the evicted VM's teardown hangs
	go func() { _, _ = s.Create(context.Background(), "other", ModeAuto) }()
	waitFor(t, "the eviction", func() bool { return s.PoolsStats()["alt"].Evicted == 1 })
	closed := make(chan struct{})
	go func() { s.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned while an evicted VM was still being torn down")
	case <-time.After(100 * time.Millisecond):
	}
	close(l.destroyGate)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	if n := l.live.Load(); n != 0 {
		t.Fatalf("%d machines live after Close", n)
	}
}

func TestDefaultBudgetCountsAutoMax(t *testing.T) {
	s := New(newLauncher(), Config{DefaultTemplate: "base", MaxSessions: 2, PoolConcurrency: 1, Auto: &Auto{Max: 4}})
	defer s.Close()
	if got := s.cfg.MaxVMs; got != 2+1+4 {
		t.Fatalf("budget %d, want MaxSessions 2 + PoolConcurrency 1 + Total 4", got)
	}
}

func TestVMStats(t *testing.T) {
	l := newLauncher()
	s := New(l, Config{DefaultTemplate: "base", PoolSize: 1, MaxSessions: 2, MaxVMs: 3})
	defer s.Close()
	_ = s.WaitPool(context.Background())
	if _, err := s.Create(context.Background(), "", ModeCold); err != nil {
		t.Fatal(err)
	}
	if st := s.VMs(); st.Budget != 3 || st.Free != 1 || st.Waiting != 0 {
		t.Fatalf("%+v: want budget 3, 1 free (a pool VM and a session hold the others)", st)
	}
}
