// Package service holds sessions: it claims microVMs from the warm pool (or
// restores or boots them), runs requests against them and tears them down.
// It depends on small interfaces so the logic is testable without KVM.
package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
	"github.com/dbabi/warmpool/internal/pool"
)

// Machine is one microVM.
type Machine interface {
	ID() string
	Resume(ctx context.Context) error
	Init(ctx context.Context) error
	// Warm optionally prepares a paused pool VM before it is claimed
	// (and leaves it paused). It may be a no-op.
	Warm(ctx context.Context) error
	Call(ctx context.Context, req *agentproto.Request) (*agentproto.Response, error)
	// Arm runs once at the claim, after Init. It returns the env that goes
	// in front of each exec's own env (the session's egress), or nil.
	Arm(ctx context.Context) ([]string, error)
	Snapshot(ctx context.Context, template string) error
	Destroy() error
	Info() MachineInfo
}

// MachineInfo describes a microVM for the API.
type MachineInfo struct {
	Template string  `json:"template,omitempty"`
	Pid      int     `json:"pid"`
	UID      int     `json:"uid"`
	Phases   []Phase `json:"phases"`
	Uffd     any     `json:"uffd,omitempty"`
}

// Phase is one timed step.
type Phase struct {
	Name string        `json:"name"`
	Dur  time.Duration `json:"ns"`
}

// Launcher makes microVMs.
type Launcher interface {
	// Restore loads template; paused leaves the vCPUs stopped.
	Restore(ctx context.Context, template string, paused bool) (Machine, error)
	// Boot cold-boots the base image.
	Boot(ctx context.Context) (Machine, error)
	// HasTemplate reports whether template exists.
	HasTemplate(name string) bool
}

// Config tunes a Service.
type Config struct {
	DefaultTemplate string
	PoolSize        int
	// Pools gives other templates a warm pool each, by name, with that
	// target. PoolSize stays DefaultTemplate's.
	Pools           map[string]int
	PoolConcurrency int
	// RefillDelay holds pool refills after a hit (see pool.Config).
	RefillDelay time.Duration
	// Auto, if set, sizes every template's pool by demand (#8). PoolSize
	// and Pools become floors.
	Auto        *Auto
	MaxSessions int
	// MaxVMs is one VM budget for sessions and every pool (#8, step 4): a
	// session's VM, a pool VM (ready or being made) and a create's restore
	// each hold one. Default: MaxSessions plus every pool's target, plus
	// PoolConcurrency, so nothing waits for one, as before.
	MaxVMs int
	// AdmitWait bounds how long a create waits, in FIFO order, for a
	// session place and a VM; then it gets ErrTooMany. 0 refuses at once,
	// as before.
	AdmitWait time.Duration
	// CreateTimeout bounds restore/boot plus activation.
	CreateTimeout time.Duration
}

// Auto is the demand rule for pool targets (DECISIONS.md, #8 step 3).
type Auto struct {
	Max    int           // a template's target ceiling (at least its floor); default 4
	Idle   time.Duration // a pool VM unclaimed this long lowers its target by 1; default 60 s
	Forget time.Duration // a template with no create this long falls to its floor; default 10 min
	// Total caps all pools' targets together, so pools cannot take the VM
	// slots that sessions need; default: the floors plus Max.
	Total int
}

// Preparer is a Launcher that must prepare a template before its pool
// fills, as warmpoold records a missing working set for -prefetch.
type Preparer interface {
	Prepare(ctx context.Context, template string) error
}

// Source says how a session's microVM was obtained.
type Source string

// Sources.
const (
	SourceWarm    Source = "warm"    // claimed from the pool (pre-restored, paused)
	SourceRestore Source = "restore" // restored from a snapshot on demand
	SourceCold    Source = "cold"    // booted from the kernel
)

// Mode lets a client force a path (for benchmarks).
type Mode string

// Modes.
const (
	ModeAuto    Mode = ""
	ModeRestore Mode = "restore"
	ModeCold    Mode = "cold"
)

// Errors.
var (
	ErrNotFound     = errors.New("session not found")
	ErrTooMany      = errors.New("too many sessions")
	ErrBadRequest   = errors.New("bad request")
	ErrNoTemplate   = errors.New("template not found")
	ErrShuttingDown = errors.New("shutting down")
)

// Session is one live sandbox.
type Session struct {
	ID       string        `json:"id"`
	Template string        `json:"template,omitempty"`
	Source   Source        `json:"source"`
	Created  time.Time     `json:"created"`
	CreateNS time.Duration `json:"create_ns"`
	Machine  MachineInfo   `json:"machine"`

	m  Machine
	mu sync.RWMutex // ops hold R (Snapshot holds W); Destroy holds W
	// ctx ends when Destroy (or Close) starts. Ops derive theirs from it, so
	// teardown cuts them short instead of waiting on a guest that does not
	// answer.
	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{} // one per agent call in flight (CallSlots)
	env    []string      // from Arm: in front of each exec's env
}

// CallSlots bounds a session's agent calls in flight; more wait for a slot.
// The agent is PID 1 of a 256 MiB guest and the kernel never OOM-kills it:
// one call can cost it up to about 60 MiB, so two stay within half the
// guest (DECISIONS.md, "Guest memory").
const CallSlots = 2

// Service is safe for concurrent use.
type Service struct {
	cfg    Config
	l      Launcher
	shared *pool.Shared
	places *fair // MaxSessions: sessions, Creates and Destroys in progress
	units  *fair // MaxVMs
	// prepareRetry is how long a failed Prepare waits before a miss retries it.
	prepareRetry time.Duration

	pmu    sync.Mutex
	pools  map[string]*pool.Pool[Machine] // by template
	floors map[string]int                 // targets from PoolSize and Pools
	demand map[string]*demand             // with Auto: by template

	mu         sync.Mutex
	sessions   map[string]*Session
	pending    int // Creates in progress
	destroying int // Destroys in progress: their VMs still hold slots
	closed     bool
	// wg tracks pending Creates and Destroys, whose VMs are not in
	// sessions, so Close can wait for them.
	wg sync.WaitGroup
	// ctx is cancelled by Close. Pending Creates and every session end with it.
	ctx    context.Context
	cancel context.CancelFunc
}

type poolFactory struct {
	l        Launcher
	template string
	timeout  time.Duration // bounds restore + warm, like Create does for claims
	s        *Service
}

func (f poolFactory) Create(ctx context.Context) (Machine, error) {
	// A refill takes a VM only when one is free and no create waits for
	// one: creates come first.
	if !f.s.units.tryTake() {
		return nil, pool.ErrDefer
	}
	// The pool's own ctx ends only at Close; a guest that stops answering
	// during Warm must fail this create (the pool backs off) instead of
	// pinning a refill worker.
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()
	m, err := f.l.Restore(ctx, f.template, true)
	if err != nil {
		f.s.units.give()
		return nil, err
	}
	if err := m.Warm(ctx); err != nil {
		f.s.destroyVM(m)
		return nil, fmt.Errorf("warm: %w", err)
	}
	return m, nil
}

// Destroy tears a pool VM down and returns its VM.
func (f poolFactory) Destroy(m Machine) { f.s.destroyVM(m) }

// destroyVM destroys a VM that holds one of MaxVMs, and returns it.
func (s *Service) destroyVM(m Machine) error {
	err := m.Destroy()
	s.units.give()
	return err
}

// evict makes room for a create of template that waits for a VM: it
// destroys the oldest idle pool VM of another template (with Auto, that
// pool's target drops by one too). It reports whether there was one.
func (s *Service) evict(template string) bool {
	var best *pool.Pool[Machine]
	var bestName string
	var age time.Duration
	for name, p := range s.allPools() {
		if name == template {
			continue
		}
		if a := p.Oldest(); a > age {
			best, bestName, age = p, name, a
		}
	}
	if best == nil {
		return false
	}
	m, ok := best.Evict()
	if !ok {
		return false
	}
	if s.cfg.Auto != nil {
		s.pmu.Lock()
		if t := best.Stats().Target; t > s.floors[bestName] {
			best.SetTarget(t - 1)
			if d := s.demand[bestName]; d != nil {
				d.want = t - 1
			}
		}
		s.pmu.Unlock()
	}
	s.wg.Add(1) // the calling Create holds s.wg, so Close is not yet past its Wait
	go func() { defer s.wg.Done(); _ = s.destroyVM(m) }()
	return true
}

// New starts a Service. The pool fills in the background.
func New(l Launcher, cfg Config) *Service {
	if cfg.CreateTimeout == 0 {
		cfg.CreateTimeout = 60 * time.Second
	}
	if cfg.MaxSessions == 0 {
		cfg.MaxSessions = 16
	}
	s := &Service{cfg: cfg, l: l, sessions: map[string]*Session{}, pools: map[string]*pool.Pool[Machine]{}, prepareRetry: time.Minute}
	s.places = newFair(cfg.MaxSessions)
	s.ctx, s.cancel = context.WithCancel(context.Background())
	targets := map[string]int{}
	for name, n := range cfg.Pools {
		targets[name] = n
	}
	if cfg.DefaultTemplate != "" {
		targets[cfg.DefaultTemplate] = cfg.PoolSize
	}
	// With more than one pool, one refill cap and one hold cover them all,
	// so one template's refill does not compete with a VM just claimed from
	// another. A lone pool keeps its own, as before #8.
	if len(cfg.Pools) > 0 || cfg.Auto != nil {
		s.shared = pool.NewShared(cfg.PoolConcurrency, cfg.RefillDelay)
	}
	s.floors = targets
	if a := cfg.Auto; a != nil {
		if a.Max <= 0 {
			a.Max = 4
		}
		if a.Idle <= 0 {
			a.Idle = time.Minute
		}
		if a.Forget <= 0 {
			a.Forget = 10 * time.Minute
		}
		if a.Total <= 0 {
			a.Total = a.Max + sum(targets)
		}
	}
	if s.cfg.MaxVMs <= 0 {
		s.cfg.MaxVMs = cfg.MaxSessions + max(cfg.PoolConcurrency, 1)
		for _, n := range targets {
			s.cfg.MaxVMs += n
		}
		if cfg.Auto != nil && cfg.Auto.Total > 0 {
			s.cfg.MaxVMs += max(0, cfg.Auto.Total-sum(targets))
		}
	}
	s.units = newFair(s.cfg.MaxVMs)
	for name, n := range targets {
		if n > 0 {
			s.pools[name] = s.newPool(name, n)
		}
	}
	if cfg.Auto != nil {
		s.demand = map[string]*demand{}
		now := time.Now()
		for name := range s.pools {
			s.demand[name] = &demand{last: now, prepared: true}
		}
		s.wg.Add(1)
		go s.size()
	}
	return s
}

func sum(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

func (s *Service) newPool(template string, target int) *pool.Pool[Machine] {
	return pool.New[Machine](poolFactory{s.l, template, s.cfg.CreateTimeout, s},
		pool.Config{Target: target, Concurrency: s.cfg.PoolConcurrency, RefillDelay: s.cfg.RefillDelay, Shared: s.shared})
}

// demand is one template's recent use, with Auto.
type demand struct {
	last      time.Time // last auto-mode create
	want      int       // target that misses asked for while unprepared
	prepared  bool      // its working set may be loaded (Preparer done)
	preparing bool
	failedAt  time.Time // last failed Prepare
}

// ceiling is a template's highest target with Auto.
func (s *Service) ceiling(template string) int {
	return max(s.cfg.Auto.Max, s.floors[template])
}

// autoPool records a create of template and returns its pool, making one
// (empty) on its first create. With a Preparer the new pool stays at 0
// until the template is prepared.
func (s *Service) autoPool(template string) *pool.Pool[Machine] {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	d := s.demand[template]
	if d == nil {
		_, needs := s.l.(Preparer)
		d = &demand{prepared: !needs}
		s.demand[template] = d
	}
	d.last = time.Now()
	p := s.pools[template]
	if p == nil && s.ctx.Err() == nil {
		p = s.newPool(template, s.floors[template])
		s.pools[template] = p
	}
	return p
}

// missed raises template's target by one after a miss, up to its ceiling.
func (s *Service) missed(template string, p *pool.Pool[Machine]) {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	d := s.demand[template]
	// A failed Prepare is retried here, before the ceiling check: an
	// unprepared template's want may already sit at its ceiling.
	if !d.prepared && !d.preparing && time.Since(d.failedAt) >= s.prepareRetry && s.ctx.Err() == nil {
		d.preparing = true
		s.wg.Add(1)
		go s.prepare(template, p)
	}
	// While the template is unprepared its target stays 0, so count up
	// from what earlier misses asked for.
	cur := max(p.Stats().Target, d.want)
	sum := 0
	for name, q := range s.pools {
		if name != template {
			sum += q.Stats().Target
		}
	}
	if cur >= s.ceiling(template) || sum+cur >= s.cfg.Auto.Total {
		return // at the ceiling, or all pools together are at Total
	}
	d.want = cur + 1
	if d.prepared {
		p.SetTarget(d.want)
	}
}

func (s *Service) prepare(template string, p *pool.Pool[Machine]) {
	defer s.wg.Done()
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Minute)
	err := s.l.(Preparer).Prepare(ctx, template)
	cancel()
	s.pmu.Lock()
	defer s.pmu.Unlock()
	d := s.demand[template]
	d.preparing = false
	if err != nil {
		d.failedAt = time.Now()
		log.Printf("service: preparing template %s for its pool: %v (it restores on demand meanwhile)", template, err)
		return
	}
	d.prepared = true
	// Other pools may have grown while this one waited: stay within Total.
	// (Its own misses counted only its want, never the other templates'.)
	room := s.cfg.Auto.Total
	for name, q := range s.pools {
		if name != template {
			room -= q.Stats().Target
		}
	}
	d.want = max(0, min(d.want, room))
	p.SetTarget(d.want)
}

// size lowers targets that demand no longer needs: by one when a pool's
// oldest VM went unclaimed for Idle, and to the floor after Forget without
// a create.
func (s *Service) size() {
	defer s.wg.Done()
	a := s.cfg.Auto
	tick := time.NewTicker(max(min(a.Idle, a.Forget)/4, 100*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-tick.C:
		}
		// Decide under pmu, then lower outside it: lowering destroys VMs,
		// and a create must not wait for that.
		type lower struct {
			p *pool.Pool[Machine]
			n int
		}
		var todo []lower
		s.pmu.Lock()
		for name, p := range s.pools {
			floor, d := s.floors[name], s.demand[name]
			cur := p.Stats().Target
			n := cur
			switch {
			case cur <= floor:
				continue
			case d != nil && time.Since(d.last) >= a.Forget:
				n = floor
			case p.Oldest() >= a.Idle:
				n = cur - 1
			default:
				continue
			}
			if d != nil {
				d.want = n
			}
			todo = append(todo, lower{p, n})
		}
		s.pmu.Unlock()
		for _, l := range todo {
			l.p.SetTarget(l.n)
		}
	}
}

// PoolStats reports the default template's pool (zero value without one).
func (s *Service) PoolStats() pool.Stats {
	if p := s.pool(s.cfg.DefaultTemplate); p != nil {
		return p.Stats()
	}
	return pool.Stats{}
}

func (s *Service) pool(template string) *pool.Pool[Machine] {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	return s.pools[template]
}

func (s *Service) allPools() map[string]*pool.Pool[Machine] {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	out := make(map[string]*pool.Pool[Machine], len(s.pools))
	for name, p := range s.pools {
		out[name] = p
	}
	return out
}

// VMStats is the VM budget (#8): units in all, free, and creates waiting
// for one.
type VMStats struct {
	Budget  int `json:"budget"`
	Free    int `json:"free"`
	Waiting int `json:"waiting"`
}

// VMs reports the VM budget.
func (s *Service) VMs() VMStats {
	free, waiting := s.units.stats()
	return VMStats{Budget: s.cfg.MaxVMs, Free: free, Waiting: waiting}
}

// PoolsStats reports every template's pool, by template.
func (s *Service) PoolsStats() map[string]pool.Stats {
	out := map[string]pool.Stats{}
	for name, p := range s.allPools() {
		out[name] = p.Stats()
	}
	return out
}

// WaitPool blocks until every pool is full.
func (s *Service) WaitPool(ctx context.Context) error {
	for _, p := range s.allPools() {
		if err := p.WaitReady(ctx, p.Stats().Target); err != nil {
			return err
		}
	}
	return nil
}

// Create starts a session.
func (s *Service) Create(ctx context.Context, template string, mode Mode) (*Session, error) {
	if template == "" {
		template = s.cfg.DefaultTemplate
	}
	if mode != ModeCold && !s.l.HasTemplate(template) {
		return nil, fmt.Errorf("%w: %q", ErrNoTemplate, template)
	}
	if mode != ModeAuto && mode != ModeRestore && mode != ModeCold {
		return nil, fmt.Errorf("%w: mode %q", ErrBadRequest, mode)
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, ErrShuttingDown
	}
	start := time.Now()
	deadline := start.Add(s.cfg.AdmitWait)
	// The wait for a place ends with Close too.
	actx, acancel := context.WithCancel(ctx)
	defer acancel()
	defer context.AfterFunc(s.ctx, acancel)()
	if err := s.places.take(actx, deadline, nil); err != nil {
		return nil, s.shutdownErr(s.admitErr(err))
	}
	placeHeld := true
	defer func() {
		if placeHeld {
			s.places.give()
		}
	}()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrShuttingDown
	}
	s.pending++
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		s.pending--
		s.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(ctx, s.cfg.CreateTimeout)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	m, src, err := s.obtain(ctx, template, mode, deadline)
	if err != nil {
		return nil, s.shutdownErr(s.admitErr(err))
	}
	if src != SourceCold {
		if err := m.Resume(ctx); err != nil {
			_ = s.destroyVM(m)
			return nil, s.shutdownErr(fmt.Errorf("resume: %w", err))
		}
	}
	if err := m.Init(ctx); err != nil {
		_ = s.destroyVM(m)
		return nil, s.shutdownErr(fmt.Errorf("init: %w", err))
	}
	env, err := m.Arm(ctx)
	if err != nil {
		_ = s.destroyVM(m)
		return nil, s.shutdownErr(fmt.Errorf("arm: %w", err))
	}
	sess := &Session{ID: m.ID(), Source: src, Created: start.UTC(), CreateNS: time.Since(start), m: m,
		slots: make(chan struct{}, CallSlots), env: env}
	sess.ctx, sess.cancel = context.WithCancel(s.ctx)
	if src != SourceCold {
		sess.Template = template
	}
	sess.Machine = m.Info()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = s.destroyVM(m)
		return nil, ErrShuttingDown
	}
	s.sessions[sess.ID] = sess
	s.mu.Unlock()
	placeHeld = false // the session holds it until its Destroy
	return sess, nil
}

// errNoRoom is a FIFO wait that reached its deadline.
var errNoRoom = errors.New("no room")

// admitErr turns a wait for a place or a VM that ran out into ErrTooMany.
func (s *Service) admitErr(err error) error {
	if errors.Is(err, errNoRoom) {
		return ErrTooMany
	}
	return err
}

// vm takes one of MaxVMs for a create of template, waiting in FIFO order
// until deadline. Waiting first takes another template's idle pool VM.
func (s *Service) vm(ctx context.Context, template string, deadline time.Time) error {
	return s.units.take(ctx, deadline, func() bool { return s.evict(template) })
}

// shutdownErr reports a failed Create as ErrShuttingDown once Close has
// begun: Close cuts pending Creates short, and their callers should see the
// shutdown, not the cancellation (or whatever error it caused).
func (s *Service) shutdownErr(err error) error {
	if s.ctx.Err() != nil {
		return fmt.Errorf("%w: %v", ErrShuttingDown, err)
	}
	return err
}

func (s *Service) obtain(ctx context.Context, template string, mode Mode, deadline time.Time) (Machine, Source, error) {
	// restore makes a VM on demand; a pool hit brings its own.
	restore := func(src Source) (Machine, Source, error) {
		if err := s.vm(ctx, template, deadline); err != nil {
			return nil, src, err
		}
		var m Machine
		var err error
		if src == SourceCold {
			m, err = s.l.Boot(ctx)
		} else {
			m, err = s.l.Restore(ctx, template, true)
		}
		if err != nil {
			s.units.give()
		}
		return m, src, err
	}
	switch {
	case mode == ModeCold:
		return restore(SourceCold)
	case mode == ModeAuto && (s.cfg.Auto != nil || s.pool(template) != nil):
		p := s.pool(template)
		if s.cfg.Auto != nil {
			p = s.autoPool(template)
		}
		if p == nil { // shutting down
			return nil, SourceRestore, ErrShuttingDown
		}
		m, hit, err := p.TryGet()
		if err != nil {
			return nil, SourceWarm, err
		}
		if hit {
			return m, SourceWarm, nil
		}
		if s.cfg.Auto != nil {
			s.missed(template, p)
		}
		// Miss: restore for this request without Warm, which would put the
		// pool's prewarm (and a pause) on the request path.
		return restore(SourceRestore)
	default:
		return restore(SourceRestore)
	}
}

func (s *Service) get(id string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[id]
	if !ok {
		return nil, ErrNotFound
	}
	return sess, nil
}

// with runs f under the session's read lock (write lock if excl; ctx bounds
// the wait for it). It fails with ErrNotFound if the session was destroyed,
// or if f failed because Destroy cut it short.
func (s *Service) with(ctx context.Context, id string, excl bool, f func(*Session) error) error {
	sess, err := s.get(id)
	if err != nil {
		return err
	}
	if excl {
		if err := sess.lock(ctx); err != nil {
			if sess.ctx.Err() != nil {
				return ErrNotFound
			}
			return err
		}
		defer sess.mu.Unlock()
	} else {
		sess.mu.RLock()
		defer sess.mu.RUnlock()
	}
	if sess.ctx.Err() != nil {
		return ErrNotFound
	}
	if err := f(sess); err != nil {
		if sess.ctx.Err() != nil {
			return fmt.Errorf("%w: destroyed during the request", ErrNotFound)
		}
		return err
	}
	return nil
}

// opContext bounds one op: it ends after d, when ctx ends, or when Destroy
// starts.
func (sess *Session) opContext(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, d)
	stop := context.AfterFunc(sess.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

// call sends req to the guest once a call slot is free, and returns how long
// the guest call took (without the wait). The wait ends with ctx or
// Destroy; d bounds the call itself.
func (sess *Session) call(ctx context.Context, d time.Duration, req *agentproto.Request) (*agentproto.Response, time.Duration, error) {
	select {
	case sess.slots <- struct{}{}:
		defer func() { <-sess.slots }()
	case <-ctx.Done():
		return nil, 0, fmt.Errorf("session busy: %w", ctx.Err())
	case <-sess.ctx.Done():
		return nil, 0, ErrNotFound
	}
	ctx, cancel := sess.opContext(ctx, d)
	defer cancel()
	start := time.Now()
	resp, err := sess.m.Call(ctx, req)
	return resp, time.Since(start), err
}

// opTimeout bounds a file put or get (the guest could hold one open
// forever, reading a FIFO say) and a snapshot.
const opTimeout = time.Minute

// lockPoll is how often lock retries the write lock.
const lockPoll = 5 * time.Millisecond

// lock takes the session's write lock. It polls TryLock rather than calling
// Lock: a waiting Lock stops new ops (Get included) from starting until the
// ops ahead of it finish, which can take MaxExecTimeout. The price is that
// a steady stream of overlapping ops can starve it. It gives up when ctx
// ends, after opTimeout, or when Destroy starts.
func (sess *Session) lock(ctx context.Context) error {
	ctx, cancel := sess.opContext(ctx, opTimeout)
	defer cancel()
	tick := time.NewTicker(lockPoll)
	defer tick.Stop()
	for !sess.mu.TryLock() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("session busy: %w", ctx.Err())
		case <-tick.C:
		}
	}
	return nil
}

// Get returns a copy of a session with its machine info (phases, uffd
// counters) read now rather than at creation.
func (s *Service) Get(id string) (*Session, error) {
	var out *Session
	err := s.with(context.Background(), id, false, func(sess *Session) error {
		out = &Session{ID: sess.ID, Template: sess.Template, Source: sess.Source, Created: sess.Created,
			CreateNS: sess.CreateNS, Machine: sess.m.Info()}
		return nil
	})
	return out, err
}

// List returns all sessions.
func (s *Service) List() []*Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Session, 0, len(s.sessions))
	for _, v := range s.sessions {
		out = append(out, v)
	}
	return out
}

// ExecRequest runs a command in a session.
type ExecRequest struct {
	Argv      []string `json:"argv"`
	Env       []string `json:"env,omitempty"`
	Dir       string   `json:"dir,omitempty"`
	Stdin     string   `json:"stdin,omitempty"`
	TimeoutMS int      `json:"timeout_ms,omitempty"`
}

// ExecResult is the outcome of ExecRequest.
type ExecResult struct {
	ExitCode  int           `json:"exit_code"`
	Stdout    string        `json:"stdout"`
	Stderr    string        `json:"stderr"`
	TimedOut  bool          `json:"timed_out,omitempty"`
	Truncated bool          `json:"truncated,omitempty"`
	Duration  time.Duration `json:"duration_ns"`
}

// MaxExecTimeout caps one exec.
const MaxExecTimeout = 10 * time.Minute

// MaxArgs caps an exec's argv, env and dir together, in bytes. The guest's
// execve takes at most 2 MiB of argv and env (a quarter of its 8 MiB stack
// limit), and the cap bounds what a request costs the agent to read.
const MaxArgs = 2 << 20

// Exec runs a command.
func (s *Service) Exec(ctx context.Context, id string, r ExecRequest) (*ExecResult, error) {
	if len(r.Argv) == 0 {
		return nil, fmt.Errorf("%w: empty argv", ErrBadRequest)
	}
	// Compare before converting: a large TimeoutMS times time.Millisecond
	// wraps around, possibly to under a millisecond (0 to the agent: none).
	timeout := MaxExecTimeout
	if r.TimeoutMS > 0 && r.TimeoutMS < int(MaxExecTimeout/time.Millisecond) {
		timeout = time.Duration(r.TimeoutMS) * time.Millisecond
	}
	var out *ExecResult
	err := s.with(ctx, id, false, func(sess *Session) error {
		// The session's env goes first, so the request's own wins (the
		// agent keeps the last value of each key), and counts toward MaxArgs.
		env := r.Env
		if sess.env != nil {
			env = slices.Concat(sess.env, r.Env)
		}
		n := len(r.Dir)
		for _, a := range slices.Concat(r.Argv, env) {
			n += len(a)
		}
		if n > MaxArgs {
			return fmt.Errorf("%w: argv, env and dir over %d bytes", ErrBadRequest, MaxArgs)
		}
		// The guest enforces the timeout; the host deadline is a backstop.
		resp, dur, err := sess.call(ctx, timeout+5*time.Second, &agentproto.Request{Op: agentproto.OpExec, Argv: r.Argv,
			Env: env, Dir: r.Dir, Stdin: []byte(r.Stdin), TimeoutMS: int(timeout / time.Millisecond)})
		if err != nil {
			return err
		}
		out = &ExecResult{ExitCode: resp.ExitCode, Stdout: string(resp.Stdout), Stderr: string(resp.Stderr),
			TimedOut: resp.TimedOut, Truncated: resp.Truncated, Duration: dur}
		return nil
	})
	return out, err
}

// PutFile writes a file in a session.
func (s *Service) PutFile(ctx context.Context, id, path string, data []byte, mode *uint32) error {
	return s.with(ctx, id, false, func(sess *Session) error {
		_, _, err := sess.call(ctx, opTimeout, &agentproto.Request{Op: agentproto.OpPut, Path: path, Data: data, Mode: mode})
		return err
	})
}

// GetFile reads a file from a session.
func (s *Service) GetFile(ctx context.Context, id, path string) ([]byte, error) {
	var data []byte
	err := s.with(ctx, id, false, func(sess *Session) error {
		resp, _, err := sess.call(ctx, opTimeout, &agentproto.Request{Op: agentproto.OpGet, Path: path})
		if err != nil {
			return err
		}
		data = resp.Data
		return nil
	})
	return data, err
}

// Snapshot saves a session as a new template that later sessions can be
// created from. The session keeps running. It runs alone on the session:
// Firecracker resets vsock while it saves state, which breaks in-flight
// calls, and every snapshot of a VM writes the same jail files. It fails if
// other ops keep the session busy for opTimeout.
func (s *Service) Snapshot(ctx context.Context, id, template string) error {
	if template == "" || s.l.HasTemplate(template) {
		return fmt.Errorf("%w: template name %q empty or taken", ErrBadRequest, template)
	}
	// The default template is the pool's. A free default name means the
	// daemon builds it at its next start; a client's state saved there would
	// be served to every pool VM instead (#25).
	if template == s.cfg.DefaultTemplate {
		return fmt.Errorf("%w: %q is the pool's template name; pick another", ErrBadRequest, template)
	}
	return s.with(ctx, id, true, func(sess *Session) error {
		ctx, cancel := sess.opContext(ctx, opTimeout)
		defer cancel()
		return sess.m.Snapshot(ctx, template)
	})
}

// Destroy tears a session down. It cancels in-flight requests and waits for
// them to return.
func (s *Service) Destroy(id string) error {
	s.mu.Lock()
	sess, ok := s.sessions[id]
	if ok {
		delete(s.sessions, id)
		s.destroying++
		s.wg.Add(1)
	}
	s.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		s.destroying--
		s.mu.Unlock()
		s.places.give()
	}()
	sess.cancel()
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return s.destroyVM(sess.m)
}

// Close destroys every session and the pool. It cancels pending Creates and
// waits for them and for Destroys in progress, so no VM outlives it.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	s.cancel()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() { defer wg.Done(); _ = s.Destroy(id) }()
	}
	wg.Wait()
	// No Add can follow: closed stops Creates, and the map is now empty.
	s.wg.Wait()
	for _, p := range s.allPools() {
		p.Close()
	}
}
