package vm

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

// reaperScript waits for EOF on stdin, then kills every microVM with a jail
// under $1 by writing to its cgroup's cgroup.kill under $2. It ignores the
// signals that kill commands and service managers send at shutdown, so it
// is still running after warmpoold has gone.
const reaperScript = `trap '' HUP INT TERM
read -r _
for d in "$1"/*/; do
	d=${d%/}
	[ -d "$d" ] && echo 1 > "$2/${d##*/}/cgroup.kill"
done`

// startReaper starts a process that kills the microVMs under jails once
// this process exits, however it exits: a crash, SIGKILL, the OOM killer,
// or main returning while a VM is still starting. Pdeathsig cannot do this:
// the jailer switches to the VM's uid before it execs Firecracker, and the
// kernel clears the parent-death signal on that switch. The reaper waits for
// EOF on a pipe whose write end only this process holds; the kernel closes
// it on exit. Closing the returned write end fires the reaper too, so
// callers leave it open.
//
// shortcut: a warmpoold restarted on the same state dir before this reaper
// has run would lose the microVMs it already started; the reaper wakes as the
// old process exits, long before a new one gets that far. Add a state-dir
// lock if restarts ever race it.
func startReaper(jails, cgroups string) (*os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	cmd := exec.Command("/bin/sh", "-c", reaperScript, "warmpool-reaper", jails, cgroups)
	cmd.Stdin = r
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // no terminal signals or job control
	if err := cmd.Start(); err != nil {
		w.Close()
		return nil, err
	}
	go func() {
		_ = cmd.Wait()
		runtime.KeepAlive(w) // if collected, w's finalizer would close it and fire the reaper
	}()
	return w, nil
}
