package agent

import (
	"sync"
	"syscall"
)

// Reaper hands exit statuses from a single wait4(-1) loop to the goroutines
// waiting on specific pids. As PID 1 the agent must reap every orphan, and a
// wait4(-1) loop would steal the statuses that os.Process.Wait expects, so
// all waits go through here instead. A status can arrive before anyone waits
// for it (fast exit), so unclaimed statuses are kept until claimed.
type Reaper struct {
	// mu is held across fork and tracking in Start, and across wait4 and
	// recording in the reap loop. So a child is tracked before its status
	// can be recorded, and a pid freed by wait4 is recorded before a new
	// child can reuse it.
	mu      sync.Mutex
	waiting map[int]chan syscall.WaitStatus
	exited  map[int]syscall.WaitStatus
	tracked map[int]bool
}

// NewReaper returns an empty Reaper.
func NewReaper() *Reaper {
	return &Reaper{
		waiting: map[int]chan syscall.WaitStatus{},
		exited:  map[int]syscall.WaitStatus{},
		tracked: map[int]bool{},
	}
}

// Start runs start, which must start one child and return its pid, and
// tracks that pid so a later Wait can claim its status. A child that exits
// instantly keeps its status: the reap loop cannot record it until Start
// has tracked the pid.
func (r *Reaper) Start(start func() (int, error)) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	pid, err := start()
	if err != nil {
		return 0, err
	}
	r.tracked[pid] = true
	return pid, nil
}

// Reaped records the exit status of pid.
func (r *Reaper) Reaped(pid int, st syscall.WaitStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reaped(pid, st)
}

// reaped is Reaped with r.mu held.
func (r *Reaper) reaped(pid int, st syscall.WaitStatus) {
	if !r.tracked[pid] {
		return // an orphan: nobody waits for it
	}
	delete(r.tracked, pid)
	if ch, ok := r.waiting[pid]; ok {
		delete(r.waiting, pid)
		ch <- st
		return
	}
	r.exited[pid] = st
}

// Wait blocks until pid's status is reaped and returns it.
func (r *Reaper) Wait(pid int) syscall.WaitStatus {
	r.mu.Lock()
	if st, ok := r.exited[pid]; ok {
		delete(r.exited, pid)
		r.mu.Unlock()
		return st
	}
	ch := make(chan syscall.WaitStatus, 1)
	r.waiting[pid] = ch
	r.mu.Unlock()
	return <-ch
}

// Pending reports stored, unclaimed statuses (for tests).
func (r *Reaper) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.exited)
}
