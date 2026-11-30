//go:build linux

package vm

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
)

// TestCloneRNGWithoutInit restores two clones of one template and reads
// /dev/urandom in each before and after Init. It records whether clones
// share RNG output when nothing reseeds them, the reason Init exists.
func TestCloneRNGWithoutInit(t *testing.T) {
	if os.Getenv("WARMPOOL_RNG") != "1" {
		t.Skip("WARMPOOL_RNG=1 (integration)")
	}
	m := integrationManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_ = m.DeleteTemplate("rngtest")
	b, err := m.Boot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Snapshot(ctx, "rngtest", "boot"); err != nil {
		t.Fatal(err)
	}
	_ = b.Destroy()
	defer m.DeleteTemplate("rngtest")
	read := func(mc *Machine) string {
		r, err := mc.Call(ctx, &agentproto.Request{Op: agentproto.OpExec,
			Argv: []string{"sh", "-c", "head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \\n'; echo; cat /proc/sys/kernel/random/boot_id"}})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(r.Stdout))
	}
	var before, after []string
	for i := 0; i < 2; i++ {
		mc, err := m.Restore(ctx, "rngtest", RestoreOptions{Backend: BackendUffd, Resume: true})
		if err != nil {
			t.Fatal(err)
		}
		before = append(before, read(mc))
		if err := mc.Init(ctx); err != nil {
			t.Fatal(err)
		}
		after = append(after, read(mc))
		_ = mc.Destroy()
	}
	t.Logf("clone 0 before Init: %q", before[0])
	t.Logf("clone 1 before Init: %q", before[1])
	t.Logf("clone 0 after Init:  %q", after[0])
	t.Logf("clone 1 after Init:  %q", after[1])
	u0, u1 := strings.SplitN(before[0], "\n", 2)[0], strings.SplitN(before[1], "\n", 2)[0]
	t.Logf("urandom identical across clones before Init: %v", u0 == u1)
	a0, a1 := strings.SplitN(after[0], "\n", 2)[0], strings.SplitN(after[1], "\n", 2)[0]
	if a0 == a1 {
		t.Fatal("clones still share urandom output after Init")
	}
}
