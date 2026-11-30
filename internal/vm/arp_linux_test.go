package vm

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

// A template saved right after its guest talked to the host keeps the host
// tap's MAC in the guest's neighbor table. Every session gets a new tap0 in
// its own netns; unless that MAC is the same in every netns (HostMAC), a
// clone sends its first packets to 172.16.0.1 at a MAC that no longer
// exists, and they are dropped until the guest's entry goes stale (#6, W1).
func TestCloneReachesHostAfterSnapshot(t *testing.T) {
	m := integrationManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	_ = m.DeleteTemplate("arptest")
	defer m.DeleteTemplate("arptest")

	cold, err := m.Boot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	execOK(t, cold, "ping", "-c", "1", "-W", "2", HostIP)
	_, err = cold.Snapshot(ctx, "arptest", "boot")
	if derr := cold.Destroy(); derr != nil {
		t.Fatal(derr)
	}
	if err != nil {
		t.Fatal(err)
	}

	mc, err := m.Restore(ctx, "arptest", RestoreOptions{Backend: BackendUffd, Resume: false})
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Destroy()
	if err := mc.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if err := mc.Init(ctx); err != nil {
		t.Fatal(err)
	}
	execOK(t, mc, "true") // fault in the agent's exec path first
	start := time.Now()
	r, err := mc.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: []string{"ping", "-c", "1", "-W", "2", HostIP}})
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	neigh := execOK(t, mc, "ip", "neigh", "show", HostIP)
	t.Logf("clone's first ping: exit %d in %v; neighbor after it: %s; ping: %s", r.ExitCode, took.Round(time.Millisecond),
		strings.TrimSpace(neigh), strings.Join(strings.Fields(string(r.Stdout)), " "))
	// Under nesting the exec alone takes ~100 ms, so the check is that the
	// ping got an answer (within its 2 s deadline) from the pinned MAC.
	if r.ExitCode != 0 || !strings.Contains(neigh, HostMAC) {
		t.Fatalf("a clone's first ping to %s: exit %d after %v, neighbor %q; want an answer from %s", HostIP, r.ExitCode, took, neigh, HostMAC)
	}
}
