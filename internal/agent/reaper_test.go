package agent

import (
	"syscall"
	"testing"
	"time"
)

func TestReaperStatusBeforeWait(t *testing.T) {
	r := NewReaper()
	pid, _ := r.Start(func() (int, error) { return 42, nil })
	r.Reaped(pid, syscall.WaitStatus(3<<8))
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

func TestReaperDropsOrphans(t *testing.T) {
	r := NewReaper()
	r.Reaped(100, 0) // orphan: never started through r
	if r.Pending() != 0 {
		t.Fatal("orphan status kept")
	}
}

func TestReaperPidReuse(t *testing.T) {
	// An orphan's status must not be handed to a later child with its pid.
	r := NewReaper()
	r.Reaped(42, 0) // orphan
	_, _ = r.Start(func() (int, error) { return 42, nil })
	go r.Reaped(42, syscall.WaitStatus(7<<8))
	if got := r.Wait(42).ExitStatus(); got != 7 {
		t.Fatalf("exit %d, want the new child's 7", got)
	}
}

func TestReaperStatusDuringStart(t *testing.T) {
	// A child can exit and be reaped before Start returns. Its status must
	// wait for the tracking instead of being dropped as an orphan's.
	r := NewReaper()
	_, _ = r.Start(func() (int, error) {
		go r.Reaped(5, syscall.WaitStatus(1<<8))
		time.Sleep(20 * time.Millisecond)
		return 5, nil
	})
	got := make(chan int, 1)
	go func() { got <- r.Wait(5).ExitStatus() }()
	select {
	case c := <-got:
		if c != 1 {
			t.Fatalf("exit %d", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("status dropped")
	}
}
