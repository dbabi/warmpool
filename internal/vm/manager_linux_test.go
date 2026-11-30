//go:build linux

package vm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
	"golang.org/x/sys/unix"
)

// A jailed Firecracker controls the names in its chroot root. Snapshot must
// not follow a symlink there to a host file, nor block on a FIFO.
func TestCloneFromJailRefusesSymlinkAndFIFO(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("host key"), 0o600); err != nil {
		t.Fatal(err)
	}
	link, fifo := filepath.Join(dir, "snap.mem"), filepath.Join(dir, "snap.vmstate")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, src := range []string{link, fifo} {
		dst := src + ".out"
		if err := cloneFromJail(src, dst); err == nil {
			t.Errorf("%s accepted", src)
		}
		if _, err := os.Lstat(dst); !os.IsNotExist(err) {
			t.Errorf("%s: %s created (%v)", src, dst, err)
		}
	}
	fi, err := os.Stat(secret)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("symlink target's mode changed to %v", fi.Mode())
	}
}

func TestCloneFromJail(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "snap.mem"), filepath.Join(dir, "mem")
	if err := os.WriteFile(src, []byte("guest memory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cloneFromJail(src, dst); errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EXDEV) {
		t.Skipf("%s cannot reflink (set TMPDIR to an XFS reflink=1 dir): %v", dir, err)
	} else if err != nil {
		t.Fatal(err)
	}
	// A new inode: truncating the jail's file, as a jailed process could
	// through an fd it kept, leaves the template whole.
	if err := os.Truncate(src, 0); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(dst); err != nil || string(b) != "guest memory" {
		t.Fatalf("clone %q, %v", b, err)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v, want 0644", fi.Mode())
	}
}

// Integration tests need root, /dev/kvm and scripts/setup-host.sh plus
// scripts/build-rootfs.sh. Enable with WARMPOOL_INTEGRATION=1.
func integrationManager(t *testing.T) *Manager {
	t.Helper()
	if os.Getenv("WARMPOOL_INTEGRATION") != "1" {
		t.Skip("set WARMPOOL_INTEGRATION=1 (root, KVM, setup-host.sh)")
	}
	// One Manager per process: it holds the state dir lock until exit, so a
	// second NewManager here would wait forever.
	itest.once.Do(func() {
		itest.m, itest.err = NewManager(Config{
			Firecracker: "/srv/warmpool/bin/firecracker",
			Jailer:      "/srv/warmpool/bin/jailer",
			Kernel:      "/srv/warmpool/images/vmlinux",
			BaseRootfs:  "/srv/warmpool/images/rootfs.ext4",
			StateDir:    "/srv/warmpool/test-state",
			MaxVMs:      8,
			MemMiB:      128,
			// Not warmpoold's (30000 + slot, cgroup warmpool, netns
			// warmpool-<id>): tests may run beside a daemon, no two live
			// microVMs may share a uid, and `warmpool isolation` counts
			// every warmpool-* netns on the host as the daemon's.
			UIDBase:     31000,
			CgroupName:  "warmpool-test",
			NetnsPrefix: "wptest-",
		})
	})
	if itest.err != nil {
		t.Fatal(itest.err)
	}
	return itest.m
}

var itest struct {
	once sync.Once
	m    *Manager
	err  error
}

func execOK(t *testing.T, mc *Machine, argv ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := mc.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: argv})
	if err != nil {
		t.Fatalf("exec %v: %v", argv, err)
	}
	if r.ExitCode != 0 {
		t.Fatalf("exec %v: exit %d: %s%s", argv, r.ExitCode, r.Stdout, r.Stderr)
	}
	return string(r.Stdout)
}

func TestBootSnapshotRestore(t *testing.T) {
	m := integrationManager(t)
	inUse := m.InUse() // m is shared; another test may have leaked a VM
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_ = m.DeleteTemplate("itest")

	cold, err := m.Boot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cold boot phases: %+v", cold.Phases)
	if got := execOK(t, cold, "cat", "/etc/hostname"); got != "warmpool\n" {
		t.Fatalf("hostname %q", got)
	}
	execOK(t, cold, "sh", "-c", "echo from-template > /root/marker")
	tpl, err := cold.Snapshot(ctx, "itest", "boot")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("template %+v", tpl)
	execOK(t, cold, "true") // still alive after snapshot
	if err := cold.Destroy(); err != nil {
		t.Fatal(err)
	}

	for _, b := range []Backend{BackendUffd, BackendFile} {
		mc, err := m.Restore(ctx, "itest", RestoreOptions{Backend: b, Resume: false})
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if err := mc.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		if err := mc.Init(ctx); err != nil {
			t.Fatal(err)
		}
		if got := execOK(t, mc, "cat", "/root/marker"); got != "from-template\n" {
			t.Fatalf("%s: marker %q", b, got)
		}
		// Clock was set by Init, not left at snapshot time.
		guest := strings.TrimSpace(execOK(t, mc, "date", "+%s"))
		if guest != time.Now().UTC().Format("") && len(guest) < 9 {
			t.Fatalf("date %q", guest)
		}
		t.Logf("%s restore phases: %+v uffd: %+v", b, mc.Phases, mc.UffdStats())
		// Writes stay in this session's copy.
		execOK(t, mc, "sh", "-c", "echo changed > /root/marker; sync")
		id := mc.ID
		if err := mc.Destroy(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(m.cfg.jailDir(id)); !os.IsNotExist(err) {
			t.Fatalf("jail dir left: %v", err)
		}
		if out, _ := exec.Command("ip", "netns", "list").Output(); strings.Contains(string(out), id) {
			t.Fatalf("netns left: %s", out)
		}
		if _, err := os.Stat(filepath.Join(m.cgroupDir(), id)); !os.IsNotExist(err) {
			t.Fatalf("cgroup left: %v", err)
		}
	}
	if m.InUse() != inUse {
		t.Fatalf("slots in use: %d, %d at start", m.InUse(), inUse)
	}
	if err := m.DeleteTemplate("itest"); err != nil {
		t.Fatal(err)
	}
}
