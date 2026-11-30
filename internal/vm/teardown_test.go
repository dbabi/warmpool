package vm

import (
	"os"
	"path/filepath"
	"testing"
)

// Startup cleanup acts only on the ids under its own jail dir: another
// Manager (an integration test's, with its own state dir) owns the other
// warmpool-* netns and cgroups. A jail whose netns or cgroup is left stays,
// so the next start tries again.
func TestCleanupStaleOnlyOwnJails(t *testing.T) {
	bin, jails, cgroups := t.TempDir(), t.TempDir(), t.TempDir()
	// A stand-in for ip(8) that logs its arguments. The netns of ccc is
	// already gone, and deleting ddd's fails.
	fake := `#!/bin/sh
echo "$*" >> "${0%/*}/calls"
case "$*" in
*warmpool-ccc) echo 'Cannot remove namespace file "/run/netns/warmpool-ccc": No such file or directory' >&2; exit 1 ;;
*warmpool-ddd) echo 'Cannot remove namespace file "/run/netns/warmpool-ddd": Device or resource busy' >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ip"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, id := range []string{"aaa", "bbb", "ccc", "ddd", "not_an_id"} {
		if err := os.MkdirAll(filepath.Join(jails, id, "root"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"aaa", "bbb", "other"} {
		if err := os.Mkdir(filepath.Join(cgroups, id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A task has not left bbb's cgroup: rmdir fails while the dir is not
	// empty. The empty cgroup.procs gives killJailed nothing to kill.
	if err := os.WriteFile(filepath.Join(cgroups, "bbb", "cgroup.procs"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	cleanupStale(jails, cgroups)

	for p, want := range map[string]bool{
		filepath.Join(jails, "aaa"):       false,
		filepath.Join(cgroups, "aaa"):     false,
		filepath.Join(jails, "bbb"):       true, // its cgroup is left
		filepath.Join(cgroups, "bbb"):     true,
		filepath.Join(jails, "ccc"):       false, // its netns was already gone
		filepath.Join(jails, "ddd"):       true,  // its netns is left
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
	if want := "netns del warmpool-aaa\nnetns del warmpool-bbb\nnetns del warmpool-ccc\nnetns del warmpool-ddd\n"; string(b) != want {
		t.Fatalf("ip calls:\n%swant only the own jails' netns:\n%s", b, want)
	}
}
