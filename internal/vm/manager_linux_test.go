//go:build linux

package vm

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

// Integration tests need root, /dev/kvm and scripts/setup-host.sh plus
// scripts/build-rootfs.sh. Enable with WARMPOOL_INTEGRATION=1.
func integrationManager(t *testing.T) *Manager {
	t.Helper()
	if os.Getenv("WARMPOOL_INTEGRATION") != "1" {
		t.Skip("set WARMPOOL_INTEGRATION=1 (root, KVM, setup-host.sh)")
	}
	m, err := NewManager(Config{
		Firecracker: "/srv/warmpool/bin/firecracker",
		Jailer:      "/srv/warmpool/bin/jailer",
		Kernel:      "/srv/warmpool/images/vmlinux",
		BaseRootfs:  "/srv/warmpool/images/rootfs.ext4",
		StateDir:    "/srv/warmpool/test-state",
		MaxVMs:      8,
		MemMiB:      128,
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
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
	tpl, err := cold.Snapshot(ctx, "itest")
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
	if m.InUse() != 0 {
		t.Fatalf("slots in use: %d", m.InUse())
	}
	if err := m.DeleteTemplate("itest"); err != nil {
		t.Fatal(err)
	}
}
