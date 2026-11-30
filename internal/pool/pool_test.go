package pool

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeFactory struct {
	mu        sync.Mutex
	next      int
	live      map[int]bool
	destroyed int
	cur, peak atomic.Int32
	delay     time.Duration
	failFirst atomic.Int32 // fail this many Creates
	deferNext atomic.Int32 // then return ErrDefer from this many
	failTimes []time.Time
	block     chan struct{} // if set, Create waits on it or ctx
	// finishOnCancel makes Create wait for ctx to end and then succeed
	// anyway, like a restore that completes just as Close cancels it.
	finishOnCancel bool
}

func newFake() *fakeFactory { return &fakeFactory{live: map[int]bool{}} }

func (f *fakeFactory) Create(ctx context.Context) (int, error) {
	n := f.cur.Add(1)
	defer f.cur.Add(-1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if f.finishOnCancel {
		<-ctx.Done()
	}
	time.Sleep(f.delay)
	if f.deferNext.Add(-1) >= 0 {
		return 0, ErrDefer
	}
	if f.failFirst.Add(-1) >= 0 {
		f.mu.Lock()
		f.failTimes = append(f.failTimes, time.Now())
		f.mu.Unlock()
		return 0, errors.New("boom")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	f.live[f.next] = true
	return f.next, nil
}

func (f *fakeFactory) Destroy(i int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.live[i] {
		panic("double destroy or unknown item")
	}
	delete(f.live, i)
	f.destroyed++
}

func (f *fakeFactory) liveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.live)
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

func TestFillsToTarget(t *testing.T) {
	f := newFake()
	p := New[int](f, Config{Target: 4, Concurrency: 2})
	defer p.Close()
	if err := p.WaitReady(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if s := p.Stats(); s.Ready != 4 || s.Created != 4 || s.Inflight != 0 {
		t.Fatalf("overfilled: %+v", s)
	}
}

func TestHitThenRefill(t *testing.T) {
	f := newFake()
	p := New[int](f, Config{Target: 2})
	defer p.Close()
	_ = p.WaitReady(context.Background(), 2)
	a, hit, err := p.Get(context.Background())
	if err != nil || !hit || a != 1 {
		t.Fatalf("got %d %v %v (want oldest item 1, hit)", a, hit, err)
	}
	waitFor(t, "refill", func() bool { return p.Stats().Ready == 2 })
	if s := p.Stats(); s.Hits != 1 || s.Created != 3 {
		t.Fatalf("%+v", s)
	}
	f.Destroy(a)
}

func TestMissCreatesOnDemand(t *testing.T) {
	f := newFake()
	f.delay = 30 * time.Millisecond
	p := New[int](f, Config{Target: 1})
	defer p.Close()
	// Claim before the first fill lands.
	it, hit, err := p.Get(context.Background())
	if err != nil || hit {
		t.Fatalf("want miss, got %v %v", hit, err)
	}
	if s := p.Stats(); s.Misses != 1 {
		t.Fatalf("%+v", s)
	}
	f.Destroy(it)
}

func TestMissUsesCallerContext(t *testing.T) {
	f := newFake()
	f.block = make(chan struct{})
	p := New[int](f, Config{Target: 1})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := p.Get(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline, got %v", err)
	}
	p.Close() // cancels the blocked refill Create
}

func TestConcurrencyCap(t *testing.T) {
	f := newFake()
	f.delay = 10 * time.Millisecond
	p := New[int](f, Config{Target: 10, Concurrency: 3})
	defer p.Close()
	_ = p.WaitReady(context.Background(), 10)
	if pk := f.peak.Load(); pk > 3 || pk < 2 {
		t.Fatalf("peak concurrent creates %d, want <=3 (and parallel)", pk)
	}
}

func TestBackoffOnFailure(t *testing.T) {
	f := newFake()
	f.failFirst.Store(3)
	p := New[int](f, Config{Target: 1, MinBackoff: 20 * time.Millisecond, MaxBackoff: time.Second})
	defer p.Close()
	if err := p.WaitReady(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	s := p.Stats()
	if s.Failed != 3 || s.Created != 1 {
		t.Fatalf("%+v", s)
	}
	f.mu.Lock()
	ft := f.failTimes
	f.mu.Unlock()
	// Gaps double: >=20ms then >=40ms.
	if g1, g2 := ft[1].Sub(ft[0]), ft[2].Sub(ft[1]); g1 < 18*time.Millisecond || g2 < 38*time.Millisecond {
		t.Fatalf("backoff gaps %v %v", g1, g2)
	}
}

func TestCloseDestroysReadyAndInflight(t *testing.T) {
	f := newFake()
	p := New[int](f, Config{Target: 3})
	_ = p.WaitReady(context.Background(), 3)
	// Keep the refill that Get starts in flight until Close. Set it before
	// Get, so the refill's read is ordered after this write (no race).
	f.finishOnCancel = true
	held, _, _ := p.Get(context.Background())
	waitFor(t, "refill in flight", func() bool { return p.Stats().Inflight == 1 })
	p.Close()
	p.Close()
	if n := f.liveCount(); n != 1 {
		t.Fatalf("live after close %d, want only the held item", n)
	}
	if s := p.Stats(); s.Created != 4 {
		t.Fatalf("%+v: want the in-flight refill created, then destroyed", s)
	}
	f.Destroy(held)
	if _, _, err := p.Get(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Get after Close: %v", err)
	}
}

func TestConcurrentGetNoLeaks(t *testing.T) {
	f := newFake()
	p := New[int](f, Config{Target: 4, Concurrency: 4})
	var wg sync.WaitGroup
	seen := sync.Map{}
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				it, _, err := p.Get(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				if _, dup := seen.LoadOrStore(it, true); dup {
					t.Errorf("item %d handed out twice", it)
				}
				f.Destroy(it)
			}
		}()
	}
	wg.Wait()
	p.Close()
	if n := f.liveCount(); n != 0 {
		t.Fatalf("%d items leaked", n)
	}
	s := p.Stats()
	if s.Hits+s.Misses != 400 {
		t.Fatalf("%+v", s)
	}
}

func TestZeroTargetIsPassThrough(t *testing.T) {
	f := newFake()
	p := New[int](f, Config{Target: 0})
	defer p.Close()
	it, hit, err := p.Get(context.Background())
	if err != nil || hit {
		t.Fatal("want on-demand create")
	}
	f.Destroy(it)
	time.Sleep(10 * time.Millisecond)
	if s := p.Stats(); s.Created != 0 || s.Ready != 0 {
		t.Fatalf("zero-target pool filled: %+v", s)
	}
}

func TestRefillDelayAfterHit(t *testing.T) {
	f := newFake()
	p := New[int](f, Config{Target: 3, RefillDelay: 400 * time.Millisecond})
	defer p.Close()
	_ = p.WaitReady(context.Background(), 3)
	start := time.Now()
	it, hit, _ := p.Get(context.Background())
	if !hit {
		t.Fatal("want hit")
	}
	f.Destroy(it)
	// A second hit inside the window must neither refill nor extend it.
	time.Sleep(200 * time.Millisecond)
	it2, _, _ := p.Get(context.Background())
	f.Destroy(it2)
	time.Sleep(50 * time.Millisecond)
	if s := p.Stats(); s.Created != 3 || s.Inflight != 0 {
		t.Fatalf("refill started inside the hold window: %+v", s)
	}
	waitFor(t, "refill after hold", func() bool { return p.Stats().Ready == 3 })
	// Not extended: the pool refills soon after 400 ms from the FIRST hit.
	// An extended hold would end at 200+400 ms; 550 ms leaves room for a
	// slow runner on both sides.
	if d := time.Since(start); d > 550*time.Millisecond {
		t.Fatalf("second hit extended the hold: full after %v", d)
	}
}

func TestHitThatEmptiesPoolRefillsAtOnce(t *testing.T) {
	f := newFake()
	p := New[int](f, Config{Target: 1, RefillDelay: time.Hour})
	defer p.Close()
	_ = p.WaitReady(context.Background(), 1)
	it, hit, _ := p.Get(context.Background())
	if !hit {
		t.Fatal("want hit")
	}
	f.Destroy(it)
	waitFor(t, "refill of an emptied pool", func() bool { return p.Stats().Ready == 1 })
}

func TestTryGetMissDoesNotCreate(t *testing.T) {
	f := newFake()
	f.block = make(chan struct{})
	p := New[int](f, Config{Target: 1})
	_, ok, err := p.TryGet()
	if ok || err != nil {
		t.Fatalf("want a plain miss, got ok=%v err=%v", ok, err)
	}
	if s := p.Stats(); s.Misses != 1 || s.Created != 0 {
		t.Fatalf("%+v", s)
	}
	close(f.block)
	waitFor(t, "refill after miss", func() bool { return p.Stats().Ready == 1 })
	it, ok, _ := p.TryGet()
	if !ok {
		t.Fatal("want hit")
	}
	f.Destroy(it)
	p.Close()
	if _, _, err := p.TryGet(); !errors.Is(err, ErrClosed) {
		t.Fatalf("TryGet after Close: %v", err)
	}
}

// A hit that empties the pool must refill at once despite RefillDelay, and
// a Get while that refill is still in flight is a miss. The factory is
// blocked, so the refill cannot land first (it did, with an instant
// factory, on a CI runner: #20).
func TestEmptyingHitRefillsWhileMissing(t *testing.T) {
	f := newFake()
	p := New[int](f, Config{Target: 1, RefillDelay: time.Hour})
	defer p.Close()
	if err := p.WaitReady(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	f.block = make(chan struct{}) // set before the next Get; the pool's lock orders it
	a, hit, _ := p.Get(context.Background())
	if !hit {
		t.Fatal("want hit")
	}
	f.Destroy(a)
	waitFor(t, "refill in flight", func() bool { return p.Stats().Inflight == 1 })
	if _, ok, err := p.TryGet(); ok || err != nil {
		t.Fatalf("want a miss while the refill is blocked, got ok=%v err=%v", ok, err)
	}
	close(f.block)
	waitFor(t, "refill after the emptying hit", func() bool { return p.Stats().Ready == 1 })
	if s := p.Stats(); s.Hits != 1 || s.Misses != 1 {
		t.Fatalf("%+v", s)
	}
}

// One fake factory serves both pools, so its peak counts Creates in flight
// across them.
func TestSharedCapAcrossPools(t *testing.T) {
	f := newFake()
	f.delay = 20 * time.Millisecond
	sh := NewShared(2, 0)
	a := New[int](f, Config{Target: 4, Shared: sh})
	b := New[int](f, Config{Target: 4, Shared: sh})
	defer a.Close()
	defer b.Close()
	if err := a.WaitReady(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	if err := b.WaitReady(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	if pk := f.peak.Load(); pk != 2 {
		t.Fatalf("peak Creates in flight across two pools: %d, want the shared cap of 2", pk)
	}
}

func TestSharedHoldAcrossPools(t *testing.T) {
	f := newFake()
	sh := NewShared(2, 400*time.Millisecond)
	a := New[int](f, Config{Target: 2, Shared: sh})
	b := New[int](f, Config{Target: 2, Shared: sh})
	defer a.Close()
	defer b.Close()
	_ = a.WaitReady(context.Background(), 2)
	_ = b.WaitReady(context.Background(), 2)
	start := time.Now()
	// A hit in a arms the hold for both; a hit in b inside it neither
	// refills b nor extends the hold.
	ia, hit, _ := a.TryGet()
	if !hit {
		t.Fatal("want a hit in a")
	}
	f.Destroy(ia)
	time.Sleep(100 * time.Millisecond)
	ib, hit, _ := b.TryGet()
	if !hit {
		t.Fatal("want a hit in b")
	}
	f.Destroy(ib)
	time.Sleep(50 * time.Millisecond)
	if sa, sb := a.Stats(), b.Stats(); sa.Created != 2 || sb.Created != 2 || sa.Inflight+sb.Inflight != 0 {
		t.Fatalf("a refill started inside the shared hold: a %+v, b %+v", sa, sb)
	}
	waitFor(t, "both refilled after the hold", func() bool { return a.Stats().Ready == 2 && b.Stats().Ready == 2 })
	if d := time.Since(start); d > 550*time.Millisecond {
		t.Fatalf("the hold was extended: full after %v", d)
	}
}

func TestSharedHoldSkipsAPoolThatMissed(t *testing.T) {
	fa, fb := newFake(), newFake()
	sh := NewShared(2, time.Hour)
	a := New[int](fa, Config{Target: 2, Shared: sh})
	b := New[int](fb, Config{Target: 1, Shared: sh})
	defer a.Close()
	defer b.Close()
	_ = a.WaitReady(context.Background(), 2)
	_ = b.WaitReady(context.Background(), 1)
	ia, _, _ := a.TryGet() // arms the hour-long hold
	fa.Destroy(ia)
	ib, hit, _ := b.TryGet() // empties b: b refills at once
	if !hit {
		t.Fatal("want a hit in b")
	}
	fb.Destroy(ib)
	waitFor(t, "b refilled past the hold", func() bool { return b.Stats().Ready == 1 })
	// Block b's next refill, so the Get after the next hit is a miss.
	fb.block = make(chan struct{}) // set before the hit; b's lock orders it
	ib, _, _ = b.TryGet()
	fb.Destroy(ib)
	waitFor(t, "b's refill in flight", func() bool { return b.Stats().Inflight == 1 })
	if _, ok, _ := b.TryGet(); ok {
		t.Fatal("want a miss in b")
	}
	close(fb.block)
	waitFor(t, "b refilled after its miss", func() bool { return b.Stats().Ready == 1 })
	time.Sleep(20 * time.Millisecond)
	if st := a.Stats(); st.Ready != 1 || st.Inflight != 0 {
		t.Fatalf("a refilled inside the hold: %+v", st)
	}
}

func TestSetTarget(t *testing.T) {
	f := newFake()
	p := New[int](f, Config{Target: 3})
	defer p.Close()
	if err := p.WaitReady(context.Background(), 3); err != nil {
		t.Fatal(err)
	}
	// Lowering destroys the oldest ready items over the new target.
	p.SetTarget(1)
	if st := p.Stats(); st.Target != 1 || st.Ready != 1 || f.destroyed != 2 {
		t.Fatalf("after lowering to 1: %+v, destroyed %d", st, f.destroyed)
	}
	if it, ok, _ := p.TryGet(); !ok || it != 3 {
		t.Fatalf("kept item %d (want the newest, 3)", it)
	} else {
		f.Destroy(it)
	}
	// Raising refills.
	p.SetTarget(4)
	waitFor(t, "refill to 4", func() bool { return p.Stats().Ready == 4 })
	// 0 empties the pool and keeps it empty.
	p.SetTarget(0)
	time.Sleep(20 * time.Millisecond)
	if st := p.Stats(); st.Ready != 0 || st.Inflight != 0 {
		t.Fatalf("target 0: %+v", st)
	}
	if n := f.liveCount(); n != 0 {
		t.Fatalf("%d items live at target 0", n)
	}
}

func TestSetTargetDropsACreateThatLandsOver(t *testing.T) {
	f := newFake()
	f.block = make(chan struct{})
	p := New[int](f, Config{Target: 1})
	defer p.Close()
	waitFor(t, "a create in flight", func() bool { return p.Stats().Inflight == 1 })
	p.SetTarget(0)
	close(f.block)
	waitFor(t, "the create to land", func() bool { return p.Stats().Inflight == 0 })
	if st := p.Stats(); st.Ready != 0 || f.liveCount() != 0 {
		t.Fatalf("a create that landed over the target was kept: %+v, live %d", st, f.liveCount())
	}
}

func TestOldest(t *testing.T) {
	f := newFake()
	p := New[int](f, Config{Target: 2})
	defer p.Close()
	if d := p.Oldest(); d != 0 && p.Stats().Ready == 0 {
		t.Fatalf("empty pool: oldest %v", d)
	}
	_ = p.WaitReady(context.Background(), 2)
	time.Sleep(30 * time.Millisecond)
	if d := p.Oldest(); d < 30*time.Millisecond {
		t.Fatalf("oldest %v, want at least 30 ms", d)
	}
	it, _, _ := p.TryGet()
	f.Destroy(it)
	if d := p.Oldest(); d < 30*time.Millisecond || d > time.Second {
		t.Fatalf("after a claim the second item is oldest: %v", d)
	}
}

// A pool that emptied stays exempt from the shared hold until it is full
// again, so a create that defers is retried past the hold (#47).
func TestSharedExemptUntilFull(t *testing.T) {
	fa, fb := newFake(), newFake()
	sh := NewShared(2, time.Hour)
	a := New[int](fa, Config{Target: 1, Shared: sh, MinBackoff: 10 * time.Millisecond})
	b := New[int](fb, Config{Target: 2, Shared: sh})
	defer a.Close()
	defer b.Close()
	_ = a.WaitReady(context.Background(), 1)
	_ = b.WaitReady(context.Background(), 2)
	ib, _, _ := b.TryGet() // arms the hour-long hold
	fb.Destroy(ib)
	fa.deferNext.Store(1)    // a's next Create defers once
	ia, hit, _ := a.TryGet() // empties a
	if !hit {
		t.Fatal("want a hit in a")
	}
	fa.Destroy(ia)
	waitFor(t, "a refilled past the hold after its deferred create", func() bool { return a.Stats().Ready == 1 })
}

// ErrDefer keeps a backoff that a real failure set (#47).
func TestDeferKeepsABackoff(t *testing.T) {
	f := newFake()
	f.block = make(chan struct{})
	p := New[int](f, Config{Target: 1, MinBackoff: 10 * time.Millisecond})
	defer p.Close()
	waitFor(t, "a create in flight", func() bool { return p.Stats().Inflight == 1 })
	far := time.Now().Add(time.Hour)
	p.mu.Lock()
	p.retryAt = far // as if a failure had backed off this long
	p.mu.Unlock()
	f.deferNext.Store(1)
	close(f.block)
	waitFor(t, "the deferred create", func() bool { return p.Stats().Inflight == 0 })
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.retryAt.Before(far) {
		t.Fatalf("ErrDefer moved retryAt up to %v, before the backoff's %v", p.retryAt, far)
	}
}
