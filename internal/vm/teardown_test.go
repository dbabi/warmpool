package vm

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Startup cleanup acts only on the ids under its own jail dir, and names
// their netns with its own prefix: another Manager (warmpoold's, or an
// integration test's, with its own state dir) owns the other netns and
// cgroups. A jail whose netns or cgroup is left stays, so the next start
// tries again.
func TestCleanupStaleOnlyOwnJails(t *testing.T) {
	bin, jails, cgroups := t.TempDir(), t.TempDir(), t.TempDir()
	// A stand-in for ip(8) that logs its arguments. The netns of ccc is
	// already gone, and deleting ddd's fails.
	fake := `#!/bin/sh
echo "$*" >> "${0%/*}/calls"
case "$*" in
*wptest-ccc) echo 'Cannot remove namespace file "/run/netns/wptest-ccc": No such file or directory' >&2; exit 1 ;;
*wptest-ddd) echo 'Cannot remove namespace file "/run/netns/wptest-ddd": Device or resource busy' >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ip"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, id := range []string{"aaa", "bbb", "ccc", "ddd", "eee", "not_an_id"} {
		if err := os.MkdirAll(filepath.Join(jails, id, "root"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"aaa", "bbb", "eee", "other"} {
		if err := os.Mkdir(filepath.Join(cgroups, id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A task has not left bbb's cgroup: rmdir fails while the dir is not
	// empty. The empty cgroup.procs gives killJailed nothing to kill.
	if err := os.WriteFile(filepath.Join(cgroups, "bbb", "cgroup.procs"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// eee's cgroup is busy for a moment, as when a killed Firecracker's last
	// task leaves it just after the kill. The blocker is not cgroup.procs,
	// so killJailed does not wait. It goes 20 ms after eee's netns delete,
	// which removeJail runs just before its first rmdir: one rmdir alone
	// fails. (Timed from the start instead, it would go while bbb's cgroup
	// is still being retried, before eee is reached.)
	blocker := filepath.Join(cgroups, "eee", "task")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	stop, unblocked := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(unblocked)
		// Wait for eee's netns delete however long the stand-in takes (one
		// exec can take seconds on a loaded Mac), or until cleanupStale
		// returns without one.
		for {
			if b, _ := os.ReadFile(filepath.Join(bin, "calls")); bytes.Contains(b, []byte("wptest-eee")) {
				break
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
		time.Sleep(20 * time.Millisecond)
		_ = os.Remove(blocker)
	}()

	cleanupStale(jails, cgroups, "wptest-")
	close(stop)
	<-unblocked

	for p, want := range map[string]bool{
		filepath.Join(jails, "aaa"):       false,
		filepath.Join(cgroups, "aaa"):     false,
		filepath.Join(jails, "bbb"):       true, // its cgroup is left
		filepath.Join(cgroups, "bbb"):     true,
		filepath.Join(jails, "ccc"):       false, // its netns was already gone
		filepath.Join(jails, "ddd"):       true,  // its netns is left
		filepath.Join(jails, "eee"):       false, // its cgroup emptied in time
		filepath.Join(cgroups, "eee"):     false,
		filepath.Join(jails, "not_an_id"): true,
		filepath.Join(cgroups, "other"):   true, // another Manager's
	} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s: exists %v, want %v", p, err == nil, want)
		}
	}
	b, err := os.ReadFile(filepath.Join(bin, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "netns del wptest-aaa\nnetns del wptest-bbb\nnetns del wptest-ccc\nnetns del wptest-ddd\nnetns del wptest-eee\n"; string(b) != want {
		t.Fatalf("ip calls:\n%swant only the own jails' netns:\n%s", b, want)
	}
}
