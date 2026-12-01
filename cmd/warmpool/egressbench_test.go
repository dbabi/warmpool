package main

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/dbabi/warmpool/internal/egress"
	"github.com/dbabi/warmpool/internal/stats"
)

func TestCPUSecs(t *testing.T) {
	// utime 250 and stime 50 ticks: fields 14 and 15, after a comm with a space and a ")".
	line := "4242 (fire) cracker) S 1 4242 4242 0 -1 4194560 1200 0 0 0 250 50 0 0 20 0 3 0 9999 123456789 2048 18446744073709551615"
	if s, err := cpuSecs(line); err != nil || s != 3 {
		t.Fatalf("%v s, %v; want 3", s, err)
	}
	if _, err := cpuSecs("4242 (x) S 1"); err == nil {
		t.Fatal("a short line passed")
	}
	a, b := map[string]float64{"warmpoold": 1, "gateway": 2}, map[string]float64{"warmpoold": 1.5, "gateway": 4}
	got := perGiB(a, b, []probeResult{{Bytes: 1 << 29}, {Bytes: 1 << 29}})
	if got["warmpoold"] != 0.5 || got["gateway"] != 2 {
		t.Fatalf("%v", got)
	}
	if len(perGiB(a, b, nil)) != 0 {
		t.Fatal("per GiB of nothing")
	}
	if mbps(50e6, 500) != 100 || mbps(1, 0) != 0 {
		t.Fatal("mbps")
	}
}

func TestVmRSS(t *testing.T) {
	if n := vmRSS("Name:\twarmpoold\nVmHWM:\t  40000 kB\nVmRSS:\t   31337 kB\nThreads:\t9\n"); n != 31337 {
		t.Fatalf("%d", n)
	}
	if vmRSS("Name:\tx\n") != -1 {
		t.Fatal("no VmRSS line")
	}
}

func TestSpread(t *testing.T) {
	held := make([]int, 8)
	for _, total := range []int{0, 100, 500} {
		add := spread(total, held)
		sum, most := 0, 0
		for i := range held {
			held[i] += add[i]
			sum += held[i]
			most = max(most, held[i])
		}
		// Under the relay's and the gateway's 64 a session.
		if sum != total || most > (total+7)/8 {
			t.Fatalf("total %d: %v", total, held)
		}
	}
	if slices.Max(held) != 63 {
		t.Fatalf("%v", held)
	}
	if v, err := ints("1, 4,8"); err != nil || !slices.Equal(v, []int{1, 4, 8}) {
		t.Fatalf("%v %v", v, err)
	}
	if _, err := ints("1,x"); err == nil {
		t.Fatal("ints took x")
	}
}

// ncCall is a model call by hand, through nc: against the fake model API,
// it must get a 200, and print no key.
func TestNCCall(t *testing.T) {
	if _, err := exec.LookPath("nc"); err != nil {
		t.Skip("no nc")
	}
	key := egress.Mint()
	api := fakeModelAPI(t, key)
	script := strings.Replace(ncCall, "nc 172.16.0.1 18152", "nc "+strings.Replace(strings.TrimPrefix(api.URL, "http://"), ":", " ", 1), 1)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "ANTHROPIC_API_KEY="+key)
	out, err := cmd.Output()
	if err != nil || !strings.HasPrefix(string(out), "HTTP/1.1 200") || !strings.Contains(string(out), vendorText) || strings.Contains(string(out), key) {
		t.Fatalf("%v: %q", err, out)
	}
}

func TestSummaryOf(t *testing.T) {
	for _, r := range []any{
		&firstUseResult{Summary: map[string]stats.Summary{}},
		&throughputResult{Runs: []throughputRun{{Path: "guest", Sessions: 1, CPU: map[string]float64{"gateway": 1}}}},
		&callsResult{Summary: map[string]stats.Summary{}},
		&idleResult{Rows: []idleRow{{Tunnels: 100}}},
		&stallResult{Rows: []stallRow{{Snapshot: true, Err: "x"}}},
	} {
		if s := summaryOf(r); s == "" || strings.Count(s, "\n") < 1 {
			t.Errorf("%T: %q", r, s)
		}
	}
}
