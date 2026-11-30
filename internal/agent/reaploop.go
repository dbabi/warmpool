//go:build unix

package agent

import (
	"os"
	"os/signal"
	"syscall"
)

// RunReapLoop reaps every exited child of this process and hands each status
// to r. It never returns. Only PID 1 (or a test that owns all its children)
// should run it, since it claims statuses os/exec would otherwise wait for.
func RunReapLoop(r *Reaper) {
	sig := make(chan os.Signal, 16)
	signal.Notify(sig, syscall.SIGCHLD)
	for {
		r.mu.Lock() // see Reaper.mu
		for {
			var st syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &st, syscall.WNOHANG, nil)
			if err == syscall.EINTR {
				continue
			}
			if pid <= 0 || err != nil {
				break
			}
			r.reaped(pid, st)
		}
		r.mu.Unlock()
		<-sig
	}
}
