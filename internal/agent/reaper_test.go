package agent

import (
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestReaperStatusBeforeWait(t *testing.T) {
	r := NewReaper()
	pid, _ := r.Start(func() (int, error) { return 42, nil })
	r.Reaped(pid, syscall.WaitStatus(3<<8))
	r.Prune() // tracked, so kept
	if got := r.Wait(42).ExitStatus(); got != 3 {
		t.Fatalf("exit %d", got)
	}
	if r.Pending() != 0 {
		t.Fatal("status not consumed")
	}
}

func TestReaperWaitBeforeStatus(t *testing.T) {
	r := NewReaper()
	_, _ = r.Start(func() (int, error) { return 7, nil })
	got := make(chan int)
	go func() { got <- r.Wait(7).ExitStatus() }()
	time.Sleep(10 * time.Millisecond)
	r.Reaped(7, syscall.WaitStatus(9<<8))
	if c := <-got; c != 9 {
		t.Fatalf("exit %d", c)
	}
}

func TestReaperPruneDropsOrphans(t *testing.T) {
	r := NewReaper()
	r.Reaped(100, 0) // orphan: never started through r
	if r.Pending() != 1 {
		t.Fatal("want 1 pending")
	}
	r.Prune()
	if r.Pending() != 0 {
		t.Fatal("orphan not pruned")
	}
}

func TestReaperPruneWaitsForStart(t *testing.T) {
	// A child that exits inside start, before tracking, must survive a
	// concurrent Prune.
	r := NewReaper()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = r.Start(func() (int, error) {
			r.Reaped(5, syscall.WaitStatus(1<<8))
			time.Sleep(20 * time.Millisecond)
			return 5, nil
		})
	}()
	time.Sleep(5 * time.Millisecond)
	r.Prune()
	wg.Wait()
	if got := r.Wait(5).ExitStatus(); got != 1 {
		t.Fatalf("exit %d", got)
	}
}
