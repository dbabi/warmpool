package vm

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

// A template saved right after its guest talked to the host keeps the host
// tap's MAC in the guest's neighbor table. Every session gets a new tap0 in
// its own netns; unless that MAC is the same in every netns (HostMAC), a
// clone sends its first packets to 172.16.0.1 at a MAC that no longer
// exists, and they are dropped until the guest's entry goes stale (#6, W1).
//
// WARMPOOL_ARP_CLONES restores that many clones of the one template, 7 at a
// time (docs/design/egress.md, 10.7: 20). WARMPOOL_ARP_WAIT, on a clone
// whose first ping got no answer, pings once a second until one comes or
// the wait is up, to time the stall of the code before W1.
func TestCloneReachesHostAfterSnapshot(t *testing.T) {
	m := integrationManager(t)
	clones, err := strconv.Atoi(cmp.Or(os.Getenv("WARMPOOL_ARP_CLONES"), "1"))
	if err != nil || clones < 1 {
		t.Fatalf("WARMPOOL_ARP_CLONES: %v", err)
	}
	wait, err := time.ParseDuration(cmp.Or(os.Getenv("WARMPOOL_ARP_WAIT"), "0s"))
	if err != nil {
		t.Fatalf("WARMPOOL_ARP_WAIT: %v", err)
	}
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

	sem := make(chan struct{}, 7) // the integration manager runs 8 VMs
	var wg sync.WaitGroup
	for i := range clones {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := cloneFirstPing(t, m, i, wait); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

// cloneFirstPing restores a clone of arptest, and pings the host once.
func cloneFirstPing(t *testing.T, m *Manager, i int, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait+90*time.Second)
	defer cancel()
	mc, err := m.Restore(ctx, "arptest", RestoreOptions{Backend: BackendUffd, Resume: false})
	if err != nil {
		return err
	}
	defer mc.Destroy()
	if err := mc.Resume(ctx); err != nil {
		return err
	}
	if err := mc.Init(ctx); err != nil {
		return err
	}
	exec := func(argv ...string) (*agentproto.Response, error) {
		return mc.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: argv})
	}
	if _, err := exec("true"); err != nil { // fault in the agent's exec path first
		return err
	}
	start := time.Now()
	r, err := exec("ping", "-c", "1", "-W", "2", HostIP)
	took := time.Since(start)
	if err != nil {
		return err
	}
	n, err := exec("ip", "neigh", "show", HostIP)
	if err != nil {
		return err
	}
	neigh := strings.TrimSpace(string(n.Stdout))
	answer := "at once"
	if r.ExitCode != 0 && wait > 0 {
		answer = fmt.Sprintf("none within %v", wait)
		for time.Since(start) < wait {
			if p, err := exec("ping", "-c", "1", "-W", "1", HostIP); err == nil && p.ExitCode == 0 {
				answer = fmt.Sprintf("after %v", time.Since(start).Round(100*time.Millisecond))
				break
			}
		}
	}
	t.Logf("clone %d: first ping exit %d in %v; neighbor after it: %s; first answer %s; ping: %s", i, r.ExitCode, took.Round(time.Millisecond),
		neigh, answer, strings.Join(strings.Fields(string(r.Stdout)), " "))
	// Under nesting the exec alone takes ~100 ms, so the check is that the
	// ping got an answer (within its 2 s deadline) from the pinned MAC.
	if r.ExitCode != 0 || !strings.Contains(neigh, HostMAC) {
		return fmt.Errorf("clone %d's first ping to %s: exit %d after %v, neighbor %q; want an answer from %s", i, HostIP, r.ExitCode, took, neigh, HostMAC)
	}
	return nil
}
