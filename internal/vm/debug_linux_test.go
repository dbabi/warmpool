//go:build linux

package vm

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

// TestDebugTimings prints per-call latencies after boot and restore.
func TestDebugTimings(t *testing.T) {
	if os.Getenv("WARMPOOL_DEBUG") != "1" {
		t.Skip("WARMPOOL_DEBUG=1")
	}
	m := integrationManager(t)
	defer func(old string) { m.cfg.BootArgs = old }(m.cfg.BootArgs) // m is shared with other tests
	m.cfg.BootArgs = os.Getenv("WARMPOOL_BOOTARGS")
	ctx := context.Background()
	_ = m.DeleteTemplate("dbg")
	mc, err := m.Boot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("boot %+v", mc.Phases)
	t.Logf("log tail:\n%s", mc.logTail())
	if _, err := mc.Snapshot(ctx, "dbg", "boot"); err != nil {
		t.Fatal(err)
	}
	mc.Destroy()
	for i := 0; i < 3; i++ {
		r, err := m.Restore(ctx, "dbg", RestoreOptions{Backend: BackendUffd, Resume: true})
		if err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 4; j++ {
			s := time.Now()
			_, err := r.Call(ctx, &agentproto.Request{Op: agentproto.OpPing})
			t.Logf("restore %d ping %d: %v err=%v", i, j, time.Since(s), err)
		}
		for _, cmd := range []string{"i=0; while [ $i -lt 100000 ]; do i=$((i+1)); done", "(while :; do :; done) & sleep 0.5; echo spin"} {
			s := time.Now()
			_, err = r.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", cmd}})
			t.Logf("exec %q: %v %v", cmd, time.Since(s), err)
		}
		for j := 0; j < 4; j++ {
			s := time.Now()
			_, err := r.Call(ctx, &agentproto.Request{Op: agentproto.OpPing})
			t.Logf("busy ping %d: %v err=%v", j, time.Since(s), err)
		}
		s := time.Now()
		_, err = r.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: []string{"true"}})
		t.Logf("exec true: %v %v uffd=%+v", time.Since(s), err, r.UffdStats())
		r.Destroy()
	}
	_ = m.DeleteTemplate("dbg")
}
