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
	if _, err := b.Snapshot(ctx, "pwtest"); err != nil {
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
		if mc.paused.Load() == keep {
			t.Fatalf("keep=%v: paused=%v after Prewarm", keep, mc.paused.Load())
		}
		before := len(mc.Phases)
		if err := mc.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		resumed := len(mc.Phases) > before
		if resumed == keep {
			t.Fatalf("keep=%v: Resume ran=%v", keep, resumed)
		}
		if err := mc.Init(ctx); err != nil {
			t.Fatal(err)
		}
		execOK(t, mc, "true")
		_ = mc.Destroy()
	}
}
