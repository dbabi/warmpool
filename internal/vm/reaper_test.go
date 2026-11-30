package vm

import (
	"os"
	"path/filepath"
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
	w, err := startReaper(jails, cgroups)
	if err != nil {
		t.Fatal(err)
	}
	killed := func(id string) string {
		b, _ := os.ReadFile(filepath.Join(cgroups, id, "cgroup.kill"))
		return string(b)
	}
	time.Sleep(50 * time.Millisecond)
	if killed("aaa") != "" {
		t.Fatal("reaper fired while the pipe was open")
	}
	w.Close() // what the kernel does when the process exits
	// Generous: starting sh alone takes over a second on a loaded host.
	for deadline := time.Now().Add(30 * time.Second); killed("aaa") == "" || killed("bbb") == ""; {
		if time.Now().After(deadline) {
			t.Fatalf("cgroup.kill not written: aaa %q bbb %q", killed("aaa"), killed("bbb"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if killed("aaa") != "1\n" || killed("bbb") != "1\n" {
		t.Fatalf("cgroup.kill: aaa %q bbb %q", killed("aaa"), killed("bbb"))
	}
	if killed("other") != "" {
		t.Fatal("reaper killed a cgroup with no jail under its state dir")
	}
}
