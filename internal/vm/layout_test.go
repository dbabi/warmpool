package vm

import (
	"os"
	"strings"
	"testing"
)

func TestSlots(t *testing.T) {
	s := NewSlots(3)
	a, _ := s.Acquire()
	b, _ := s.Acquire()
	c, _ := s.Acquire()
	if a != 0 || b != 1 || c != 2 {
		t.Fatalf("%d %d %d", a, b, c)
	}
	if _, err := s.Acquire(); err != ErrNoSlots {
		t.Fatalf("want ErrNoSlots, got %v", err)
	}
	s.Release(b)
	if got, _ := s.Acquire(); got != 1 {
		t.Fatalf("reacquire %d", got)
	}
	if s.InUse() != 3 {
		t.Fatal(s.InUse())
	}
	defer func() {
		if recover() == nil {
			t.Fatal("double release did not panic")
		}
	}()
	s.Release(a)
	s.Release(a)
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"base", "a1-b2", strings.Repeat("a", 48)} {
		if !ValidName(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", "../x", "A", "a_b", "a/b", strings.Repeat("a", 49), "a b"} {
		if ValidName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	if id := newID(); !ValidName(id) || len(id) != 12 {
		t.Errorf("newID %q", id)
	}
}

func TestLayout(t *testing.T) {
	c := Config{Firecracker: "/opt/fc/firecracker", StateDir: "/srv/wp"}
	c.Defaults()
	if got := c.chroot("abc"); got != "/srv/wp/jail/firecracker/abc/root" {
		t.Fatal(got)
	}
	if got := c.hostPath("abc", jailVsock); got != "/srv/wp/jail/firecracker/abc/root/v.sock" {
		t.Fatal(got)
	}
	if !strings.Contains(c.bootArgs(), "ip=172.16.0.2::172.16.0.1:") || !strings.Contains(c.bootArgs(), "init=/sbin/warmpool-agent") {
		t.Fatal(c.bootArgs())
	}
	if c.MemMiB != 256 || c.UIDBase != 30000 || c.netnsName("abc") != "warmpool-abc" {
		t.Fatalf("%+v", c)
	}
}

// Jails hold session disks and templates hold session memory, so no other
// local user may walk into them, also when an older run made them 0711.
func TestMakeDirsRootOnly(t *testing.T) {
	c := Config{Firecracker: "/opt/fc/firecracker", StateDir: t.TempDir()}
	if err := os.Mkdir(c.templatesDir(), 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(c.templatesDir(), 0o711); err != nil { // whatever the umask
		t.Fatal(err)
	}
	if err := c.makeDirs(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{c.jailBase(), c.templatesDir()} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: mode %v, want 0700", d, fi.Mode().Perm())
		}
	}
}

func TestDedupKeepOrder(t *testing.T) {
	got := dedupKeepOrder([]uint64{8192, 0, 8192, 4096, 0})
	want := []uint64{8192, 0, 4096}
	if len(got) != len(want) {
		t.Fatal(got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatal(got)
		}
	}
}

func TestSessionSource(t *testing.T) {
	if got := SessionSource("0a1b", "base"); got != "session 0a1b from base" {
		t.Fatal(got)
	}
	cold := SessionSource("0a1c", "")
	if cold != "session 0a1c from a cold boot" || cold == "boot" || ValidName(cold) {
		t.Fatalf("%q must differ from \"boot\" and from any template name", cold)
	}
}
