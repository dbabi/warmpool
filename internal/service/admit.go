package service

import (
	"context"
	"sync"
	"time"
)

// fair is a counting semaphore that serves waiters in FIFO order (#8,
// step 4). Session places and VM units are each one.
type fair struct {
	mu      sync.Mutex
	free    int
	waiters []chan struct{} // closed when handed a unit
}

func newFair(n int) *fair { return &fair{free: n} }

// tryTake takes a unit if one is free and nobody waits for one.
func (f *fair) tryTake() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.free > 0 && len(f.waiters) == 0 {
		f.free--
		return true
	}
	return false
}

// take takes a unit, waiting in FIFO order until deadline or ctx ends.
// When it has to wait it calls onWait once, which may free a unit (an
// eviction). If that freed one and nobody waits ahead, take waits for it
// even past the deadline, bounded by ctx: so with no wait at all (a
// deadline already passed), a create can still take another template's
// idle VM. It returns ctx's error, or errNoRoom.
func (f *fair) take(ctx context.Context, deadline time.Time, onWait func() bool) error {
	if f.tryTake() {
		return nil
	}
	wait := time.Until(deadline)
	if wait <= 0 && onWait == nil {
		return errNoRoom
	}
	w := make(chan struct{})
	f.mu.Lock()
	if f.free > 0 && len(f.waiters) == 0 { // freed meanwhile
		f.free--
		f.mu.Unlock()
		return nil
	}
	first := len(f.waiters) == 0
	f.waiters = append(f.waiters, w)
	f.mu.Unlock()
	freed := onWait != nil && onWait()
	var timeout <-chan time.Time // nil: wait for the freed unit, bounded by ctx
	if wait > 0 || !freed || !first {
		t := time.NewTimer(max(wait, 0))
		defer t.Stop()
		timeout = t.C
	}
	var err error
	select {
	case <-w:
		return nil
	case <-timeout:
		err = errNoRoom
	case <-ctx.Done():
		err = ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, x := range f.waiters {
		if x == w {
			f.waiters = append(f.waiters[:i], f.waiters[i+1:]...)
			return err
		}
	}
	return nil // handed a unit just as the wait ended: keep it
}

// give returns a unit: to the first waiter, or to the free count.
func (f *fair) give() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.waiters) > 0 {
		w := f.waiters[0]
		f.waiters = f.waiters[1:]
		close(w)
		return
	}
	f.free++
}

func (f *fair) waiting() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.waiters) > 0
}

func (f *fair) stats() (free, waiting int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.free, len(f.waiters)
}
