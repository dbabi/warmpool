package vm

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReaperKillsOwnMicroVMsOnExit(t *testing.T) {
	jails, cgroups := t.TempDir(), t.TempDir()
	for _, d := range []string{
		filepath.Join(jails, "aaa"), filepath.Join(cgroups, "aaa"),
		filepath.Join(jails, "bbb"), filepath.Join(cgroups, "bbb"),
		filepath.Join(cgroups, "other"), // another Manager's microVM
	} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lockPath, armed := filepath.Join(t.TempDir(), "lock"), filepath.Join(t.TempDir(), "armed")
	lock, err := lockStateDir(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	w, err := startReaper(jails, cgroups, lock, armed)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close() // the reaper's copy keeps it locked
	killed := func(id string) string {
		b, _ := os.ReadFile(filepath.Join(cgroups, id, "cgroup.kill"))
		return string(b)
	}
	locked := func() bool {
		f, err := os.Open(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatal(err)
		}
		return err != nil
	}
	// Generous: starting sh alone takes over a second on a loaded host.
	waitFor := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !done(); {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor("the reaper to arm", func() bool { _, err := os.Stat(armed); return err == nil })
	// A reaper that does not block on the pipe (stdin not the pipe, say)
	// fires right after it arms.
	time.Sleep(200 * time.Millisecond)
	if killed("aaa") != "" || killed("bbb") != "" {
		t.Fatal("reaper fired while the pipe was open")
	}
	if !locked() {
		t.Fatal("state dir lock released while the reaper runs")
	}
	w.Close() // what the kernel does when the process exits
	// A restarted warmpoold gets the lock only once the reaper has exited,
	// so by then every kill must be written.
	waitFor("the reaper to release the state dir lock", func() bool { return !locked() })
	if killed("aaa") != "1\n" || killed("bbb") != "1\n" {
		t.Fatalf("cgroup.kill: aaa %q bbb %q", killed("aaa"), killed("bbb"))
	}
	if killed("other") != "" {
		t.Fatal("reaper killed a cgroup with no jail under its state dir")
	}
}

func TestLockStateDirWaitsForHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	first, err := lockStateDir(path)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *os.File, 1)
	go func() {
		f, err := lockStateDir(path)
		if err != nil {
			t.Error(err)
		}
		got <- f
	}()
	select {
	case <-got:
		t.Fatal("second lock taken while the first is held")
	case <-time.After(200 * time.Millisecond):
	}
	first.Close()
	select {
	case f := <-got:
		if f != nil {
			f.Close()
		}
	case <-time.After(10 * time.Second):
		t.Fatal("second lock not taken after the first was closed")
	}
}
