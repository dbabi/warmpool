//go:build unix

package agent

import (
	"os"
	"os/signal"
	"syscall"
	"time"
)

// RunReapLoop reaps every exited child of this process and hands each status
// to r. It never returns. Only PID 1 (or a test that owns all its children)
// should run it, since it claims statuses os/exec would otherwise wait for.
func RunReapLoop(r *Reaper) {
	sig := make(chan os.Signal, 16)
	signal.Notify(sig, syscall.SIGCHLD)
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		for {
			var st syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &st, syscall.WNOHANG, nil)
			if err == syscall.EINTR {
				continue
			}
			if pid <= 0 || err != nil {
				break
			}
			r.Reaped(pid, st)
		}
		select {
		case <-sig:
		case <-tick.C:
			r.Prune()
		}
	}
}
