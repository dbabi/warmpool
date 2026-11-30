package vm

import (
	"errors"
	"log"
	"os"
	"os/exec"
	"runtime"
	"syscall"
)

// reaperScript waits for EOF on stdin, then kills every microVM with a jail
// under $1 by writing to its cgroup's cgroup.kill under $2. It ignores the
// signals that kill commands and service managers send at shutdown, so it
// is still running after warmpoold has gone. If $3 is not empty, it creates
// that file just before it waits (tests use it to know the reaper is armed).
const reaperScript = `trap '' HUP INT TERM
[ -z "$3" ] || : > "$3"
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
// The reaper inherits lock, the state dir lock from lockStateDir, as fd 3
// and holds it until it exits, after its kills. A warmpoold restarted on the
// same state dir waits for that lock before it touches any jail, so the
// reaper never finds another live warmpoold's jails. armed is for tests (""
// in production).
func startReaper(jails, cgroups string, lock *os.File, armed string) (*os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	cmd := exec.Command("/bin/sh", "-c", reaperScript, "warmpool-reaper", jails, cgroups, armed)
	cmd.Stdin = r
	cmd.ExtraFiles = []*os.File{lock}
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

// lockStateDir takes an exclusive flock on path, waiting while another
// warmpoold, or the reaper of one that has exited, holds it. The lock lasts
// until every copy of the returned file is closed.
func lockStateDir(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		log.Printf("vm: waiting for %s: another warmpoold, or its reaper, still holds it", path)
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
