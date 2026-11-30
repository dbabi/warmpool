// Package pool keeps a target number of ready, single-use items (warm
// microVMs) and refills in the background as they are claimed.
package pool

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Factory makes and destroys items.
type Factory[T any] interface {
	Create(ctx context.Context) (T, error)
	Destroy(item T)
}

// Config tunes a Pool.
type Config struct {
	Target      int           // ready items to keep
	Concurrency int           // parallel Creates during refill (default 1)
	MinBackoff  time.Duration // after a failed Create (default 50ms)
	MaxBackoff  time.Duration // cap on the doubling backoff (default 5s)
	// RefillDelay holds refills for this long after a hit, so the refill
	// (a full restore) does not compete for CPU with the claimed item while
	// it is being activated and used for the first time. The hold starts at
	// the first hit of a burst and is not extended by later hits. A hit
	// that empties the pool, and any miss, refill at once.
	RefillDelay time.Duration
	// Shared, if set, replaces Concurrency and RefillDelay: every pool
	// that has it shares one cap on Creates in flight and one hold, so a
	// refill of one pool does not run beside an item just claimed from
	// another. A pool that missed, or whose hit emptied it, still refills
	// at once, past the hold, until it is full again.
	Shared *Shared
}

// Shared is one refill cap and one refill hold across pools (Config.Shared).
type Shared struct {
	delay time.Duration
	slots chan struct{}

	mu    sync.Mutex
	till  time.Time
	pools map[*func()]struct{}
}

// NewShared returns a cap of concurrency Creates in flight (at least 1)
// and a hold of refillDelay after a hit, for pools to share.
func NewShared(concurrency int, refillDelay time.Duration) *Shared {
	if concurrency <= 0 {
		concurrency = 1
	}
	return &Shared{delay: refillDelay, slots: make(chan struct{}, concurrency), pools: map[*func()]struct{}{}}
}

func (s *Shared) join(kick *func()) {
	s.mu.Lock()
	s.pools[kick] = struct{}{}
	s.mu.Unlock()
}

func (s *Shared) leave(kick *func()) {
	s.mu.Lock()
	delete(s.pools, kick)
	s.mu.Unlock()
}

// kickAll wakes every pool, which re-checks the hold and the free slots.
func (s *Shared) kickAll() {
	s.mu.Lock()
	kicks := make([]func(), 0, len(s.pools))
	for k := range s.pools {
		kicks = append(kicks, *k)
	}
	s.mu.Unlock()
	for _, k := range kicks {
		k()
	}
}

func (s *Shared) take() bool {
	select {
	case s.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *Shared) give() {
	<-s.slots
	s.kickAll()
}

// arm starts the hold at the first hit of a burst; later hits inside it do
// not extend it.
func (s *Shared) arm(now time.Time) {
	if s.delay <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.till) {
		return
	}
	s.till = now.Add(s.delay)
	time.AfterFunc(s.delay, s.kickAll)
}

func (s *Shared) holdTill() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.till
}

// Stats is a snapshot of pool counters.
type Stats struct {
	Target   int    `json:"target"`
	Ready    int    `json:"ready"`
	Inflight int    `json:"inflight"`
	Hits     uint64 `json:"hits"`
	Misses   uint64 `json:"misses"`
	Created  uint64 `json:"created"`
	Failed   uint64 `json:"failed"`
	Evicted  uint64 `json:"evicted"`
}

// ErrClosed is returned by Get after Close.
var ErrClosed = errors.New("pool: closed")

// ErrDefer from a Factory's Create means "not now": the pool tries again
// after MinBackoff, without counting a failure or backing off further.
var ErrDefer = errors.New("pool: create deferred")

// Pool is safe for concurrent use.
type Pool[T any] struct {
	f   Factory[T]
	cfg Config

	mu       sync.Mutex
	ready    []T
	readyAt  []time.Time // when each ready item became ready
	inflight int
	closed   bool
	backoff  time.Duration
	retryAt  time.Time
	holdTill time.Time
	exempt   bool // with Shared: missed or emptied, so refill past the hold until full
	stats    Stats
	kickFn   func()

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	wg     sync.WaitGroup
}

// New starts a pool and begins filling it.
func New[T any](f Factory[T], cfg Config) *Pool[T] {
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = 50 * time.Millisecond
	}
	if cfg.MaxBackoff < cfg.MinBackoff {
		cfg.MaxBackoff = 5 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Pool[T]{f: f, cfg: cfg, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1)}
	p.stats.Target = cfg.Target
	p.kickFn = p.kick
	if cfg.Shared != nil {
		cfg.Shared.join(&p.kickFn)
	}
	p.wg.Add(1)
	go p.loop()
	p.kick()
	return p
}

func (p *Pool[T]) kick() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// TryGet returns a ready item if one exists. On a miss it only counts the
// miss and triggers a refill; the caller makes its own item (which need not
// be prepared the way pool items are).
func (p *Pool[T]) TryGet() (item T, ok bool, err error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return item, false, ErrClosed
	}
	if len(p.ready) == 0 {
		p.stats.Misses++
		p.holdTill = time.Time{}
		p.exempt = true
		p.mu.Unlock()
		p.kick()
		return item, false, nil
	}
	// FIFO: oldest first, so no item sits in the pool forever.
	item = p.ready[0]
	var zero T
	p.ready[0] = zero
	p.ready = p.ready[1:]
	p.readyAt = p.readyAt[1:]
	p.stats.Hits++
	// Hold refills after a hit, but never past an empty pool, and never
	// longer than RefillDelay after the first hit of a burst: re-arming on
	// every hit would let steady claims drain the pool.
	now := time.Now()
	if sh := p.cfg.Shared; sh != nil {
		emptied := len(p.ready) == 0
		p.exempt = emptied
		p.mu.Unlock()
		if !emptied {
			sh.arm(now)
		}
		p.kick()
		return item, true, nil
	}
	if d := p.cfg.RefillDelay; d > 0 && len(p.ready) > 0 {
		if !now.Before(p.holdTill) {
			p.holdTill = now.Add(d)
			time.AfterFunc(d, p.kick)
		}
		p.mu.Unlock()
		return item, true, nil
	}
	p.holdTill = time.Time{}
	p.mu.Unlock()
	p.kick()
	return item, true, nil
}

// Get returns a ready item if one exists (hit), or creates one on the
// caller's context with the pool's factory (miss). Either way it triggers a
// refill.
func (p *Pool[T]) Get(ctx context.Context) (item T, hit bool, err error) {
	item, hit, err = p.TryGet()
	if hit || err != nil {
		return item, hit, err
	}
	item, err = p.f.Create(ctx)
	return item, false, err
}

// Stats returns current counters.
func (p *Pool[T]) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.stats
	s.Ready = len(p.ready)
	s.Inflight = p.inflight
	return s
}

// WaitReady blocks until the pool holds n ready items or ctx ends.
func (p *Pool[T]) WaitReady(ctx context.Context, n int) error {
	t := time.NewTicker(2 * time.Millisecond)
	defer t.Stop()
	for {
		p.mu.Lock()
		ok := len(p.ready) >= n
		p.mu.Unlock()
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (p *Pool[T]) loop() {
	defer p.wg.Done()
	var timer *time.Timer
	for {
		var timerC <-chan time.Time
		if wait := p.fill(); wait > 0 {
			timer = time.NewTimer(wait)
			timerC = timer.C
		}
		select {
		case <-p.ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-p.wake:
		case <-timerC:
		}
		if timer != nil {
			timer.Stop()
			timer = nil
		}
	}
}

// fill starts Creates until ready+inflight reaches the target or the
// concurrency cap. It returns how long to wait if it is backing off.
func (p *Pool[T]) fill() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0
	}
	now := time.Now()
	if now.Before(p.retryAt) {
		return p.retryAt.Sub(now)
	}
	hold := p.holdTill
	if sh := p.cfg.Shared; sh != nil {
		hold = time.Time{}
		if !p.exempt {
			hold = sh.holdTill()
		}
	}
	if now.Before(hold) {
		return hold.Sub(now)
	}
	for len(p.ready)+p.inflight < p.cfg.Target {
		if sh := p.cfg.Shared; sh != nil {
			if !sh.take() {
				break // give() kicks every pool when a slot frees
			}
		} else if p.inflight >= p.cfg.Concurrency {
			break
		}
		p.inflight++
		p.wg.Add(1)
		go p.create()
	}
	if len(p.ready) >= p.cfg.Target { // full, not merely being filled: a create may defer or fail
		p.exempt = false
	}
	return 0
}

func (p *Pool[T]) create() {
	defer p.wg.Done()
	item, err := p.f.Create(p.ctx)
	if sh := p.cfg.Shared; sh != nil {
		defer sh.give()
	}
	p.mu.Lock()
	p.inflight--
	if errors.Is(err, ErrDefer) {
		if t := time.Now().Add(p.cfg.MinBackoff); t.After(p.retryAt) {
			p.retryAt = t // never cut short a failure's backoff
		}
		p.mu.Unlock()
		p.kick()
		return
	}
	if err != nil {
		p.stats.Failed++
		if p.backoff == 0 {
			p.backoff = p.cfg.MinBackoff
		} else if p.backoff *= 2; p.backoff > p.cfg.MaxBackoff {
			p.backoff = p.cfg.MaxBackoff
		}
		p.retryAt = time.Now().Add(p.backoff)
		p.mu.Unlock()
		p.kick()
		return
	}
	p.backoff = 0
	p.stats.Created++
	if p.closed {
		p.mu.Unlock()
		p.f.Destroy(item)
		return
	}
	if len(p.ready) >= p.cfg.Target { // SetTarget lowered it meanwhile
		p.mu.Unlock()
		p.f.Destroy(item)
		return
	}
	p.ready = append(p.ready, item)
	p.readyAt = append(p.readyAt, time.Now())
	p.mu.Unlock()
	p.kick()
}

// SetTarget changes the number of ready items to keep. Lowering it
// destroys the oldest ready items over the new target; raising it starts
// the refill (past any hold, like a miss).
func (p *Pool[T]) SetTarget(n int) {
	if n < 0 {
		n = 0
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if n > p.cfg.Target {
		p.holdTill = time.Time{}
		p.exempt = true
	}
	p.cfg.Target, p.stats.Target = n, n
	var drop []T
	if excess := len(p.ready) - n; excess > 0 {
		drop = append(drop, p.ready[:excess]...)
		p.ready = append(p.ready[:0:0], p.ready[excess:]...)
		p.readyAt = append(p.readyAt[:0:0], p.readyAt[excess:]...)
	}
	p.mu.Unlock()
	for _, it := range drop {
		p.f.Destroy(it)
	}
	p.kick()
}

// Evict takes the oldest ready item out for the caller to destroy, as a
// claim would, without counting a hit. The pool refills as after a hit.
func (p *Pool[T]) Evict() (item T, ok bool) {
	p.mu.Lock()
	if p.closed || len(p.ready) == 0 {
		p.mu.Unlock()
		return item, false
	}
	item = p.ready[0]
	var zero T
	p.ready[0] = zero
	p.ready = p.ready[1:]
	p.readyAt = p.readyAt[1:]
	p.stats.Evicted++
	p.mu.Unlock()
	p.kick()
	return item, true
}

// Oldest is how long the oldest ready item has waited (0 with none).
func (p *Pool[T]) Oldest() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.readyAt) == 0 {
		return 0
	}
	return time.Since(p.readyAt[0])
}

// Close stops refilling, waits for in-flight Creates and destroys every
// ready item. Items already handed out are the caller's to destroy.
func (p *Pool[T]) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	if p.cfg.Shared != nil {
		p.cfg.Shared.leave(&p.kickFn)
	}
	p.cancel()
	p.wg.Wait()
	p.mu.Lock()
	items := p.ready
	p.ready, p.readyAt = nil, nil
	p.mu.Unlock()
	for _, it := range items {
		p.f.Destroy(it)
	}
}
