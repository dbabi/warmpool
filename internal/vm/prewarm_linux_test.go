//go:build linux

package vm

import (
	"context"
	"testing"
	"time"
)

// TestPrewarmKeepRunning checks both prewarm modes on a real microVM: a
// paused pool VM is resumed at claim, a running one is not resumed again.
func TestPrewarmKeepRunning(t *testing.T) {
	m := integrationManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_ = m.DeleteTemplate("pwtest")
	b, err := m.Boot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Snapshot(ctx, "pwtest", "boot"); err != nil {
		t.Fatal(err)
	}
	_ = b.Destroy()
	defer m.DeleteTemplate("pwtest")
	for _, keep := range []bool{false, true} {
		mc, err := m.Restore(ctx, "pwtest", RestoreOptions{Backend: BackendUffd})
		if err != nil {
			t.Fatal(err)
		}
		if err := mc.Prewarm(ctx, WarmupCommands, keep); err != nil {
			t.Fatal(err)
		}
		want := map[bool]string{false: "Paused", true: "Running"}[keep]
		if st, err := mc.State(ctx); err != nil || st != want || mc.paused.Load() == keep {
			t.Fatalf("keep=%v: Firecracker state %q (err %v), paused flag %v", keep, st, err, mc.paused.Load())
		}
		for _, p := range mc.Phases {
			if p.Name == "resume" {
				t.Fatalf("keep=%v: Prewarm recorded a session resume phase", keep)
			}
		}
		before := len(mc.Phases)
		if err := mc.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		resumed := len(mc.Phases) > before
		if resumed == keep {
			t.Fatalf("keep=%v: Resume ran=%v", keep, resumed)
		}
		// A paused pool VM's claim reports how long it sat paused (#9).
		paused := false
		for _, p := range mc.Phases[before:] {
			paused = paused || p.Name == "paused" && p.Dur > 0
		}
		if paused == keep {
			t.Fatalf("keep=%v: a %q phase at the claim: %v (%+v)", keep, "paused", paused, mc.Phases[before:])
		}
		if err := mc.Init(ctx); err != nil {
			t.Fatal(err)
		}
		execOK(t, mc, "true")
		_ = mc.Destroy()
	}
}
