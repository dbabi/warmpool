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
	spawnMu sync.RWMutex // held shared across Start; Prune takes it exclusively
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
// tracks that pid so a later Wait can claim its status. Prune cannot run
// between the start and the tracking, so a child that exits instantly keeps
// its status.
func (r *Reaper) Start(start func() (int, error)) (int, error) {
	r.spawnMu.RLock()
	defer r.spawnMu.RUnlock()
	pid, err := start()
	if err != nil {
		return 0, err
	}
	r.mu.Lock()
	r.tracked[pid] = true
	r.mu.Unlock()
	return pid, nil
}

// Reaped records the exit status of pid. The reap loop calls it.
func (r *Reaper) Reaped(pid int, st syscall.WaitStatus) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ch, ok := r.waiting[pid]; ok {
		delete(r.waiting, pid)
		delete(r.tracked, pid)
		ch <- st
		return
	}
	// The child may have exited before Start tracked it; keep the status.
	// Orphan statuses are dropped by Prune.
	r.exited[pid] = st
}

// Wait blocks until pid's status is reaped and returns it.
func (r *Reaper) Wait(pid int) syscall.WaitStatus {
	r.mu.Lock()
	if st, ok := r.exited[pid]; ok {
		delete(r.exited, pid)
		delete(r.tracked, pid)
		r.mu.Unlock()
		return st
	}
	ch := make(chan syscall.WaitStatus, 1)
	r.waiting[pid] = ch
	r.mu.Unlock()
	return <-ch
}

// Prune drops stored statuses of pids nobody tracks (reaped orphans).
func (r *Reaper) Prune() {
	r.spawnMu.Lock()
	defer r.spawnMu.Unlock()
	r.mu.Lock()
	for pid := range r.exited {
		if !r.tracked[pid] {
			delete(r.exited, pid)
		}
	}
	r.mu.Unlock()
}

// Pending reports stored, unclaimed statuses (for tests).
func (r *Reaper) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.exited)
}
