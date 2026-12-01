//go:build linux

package vm

// KVM tests 15-18 of docs/design/egress.md (W4): real guests and the real
// relay, with a fake gateway of Unix servers in this test process. The
// process is root, so its listeners have uid 0, which the relay refuses
// from anyone but a test: Relay.Peer vouches for them here. Run with
// WARMPOOL_INTEGRATION=1, as root.

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
	"github.com/dbabi/warmpool/internal/egress"
	"golang.org/x/sys/unix"
)

const fakeGatewayUID = 4242

var egtest struct {
	once sync.Once
	m    *Manager
	err  error
}

// egressManager is an integration Manager with Config.Egress on. It runs
// beside integrationManager's, with its own state dir, uids and netns
// prefix. Its template "egtest" is booted once.
func egressManager(t *testing.T) *Manager {
	t.Helper()
	if os.Getenv("WARMPOOL_INTEGRATION") != "1" {
		t.Skip("set WARMPOOL_INTEGRATION=1 (root, KVM, setup-host.sh)")
	}
	egtest.once.Do(func() {
		m, err := NewManager(Config{
			Firecracker: "/srv/warmpool/bin/firecracker",
			Jailer:      "/srv/warmpool/bin/jailer",
			Kernel:      "/srv/warmpool/images/vmlinux",
			BaseRootfs:  "/srv/warmpool/images/rootfs.ext4",
			StateDir:    "/srv/warmpool/test-state-egress",
			MaxVMs:      8, // TestEgressThroughput runs 8 guests at once
			MemMiB:      128,
			UIDBase:     31100, // integrationManager's are 31000-31007
			CgroupName:  "warmpool-test",
			NetnsPrefix: "wpteg-",
			Egress:      true,
		})
		if err != nil {
			egtest.err = err
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = m.DeleteTemplate("egtest")
		b, err := m.Boot(ctx)
		if err == nil {
			_, err = b.Snapshot(ctx, "egtest", "boot")
			_ = b.Destroy()
		}
		egtest.m, egtest.err = m, err
	})
	if egtest.err != nil {
		t.Fatal(egtest.err)
	}
	return egtest.m
}

// fakeGateway stands in for agent-gateway's session sockets,
// Dir/s/<name>/{proxy,gw}.sock, and hands each connection to a handler.
type fakeGateway struct {
	relay    *egress.Relay
	accepted atomic.Int64
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "warmpool-eg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	acked := make(chan struct{})
	close(acked)
	return &fakeGateway{relay: &egress.Relay{Dir: dir, GatewayUID: fakeGatewayUID,
		Ready: func(string) <-chan struct{} { return acked },
		Peer:  func(*net.UnixConn) (uint32, error) { return fakeGatewayUID, nil }}}
}

func (g *fakeGateway) serve(t *testing.T, name string, handle func(net.Conn)) {
	t.Helper()
	sd := filepath.Join(g.relay.Dir, "s", name)
	if err := os.MkdirAll(sd, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, sock := range []string{"proxy.sock", "gw.sock"} {
		l, err := net.Listen("unix", filepath.Join(sd, sock))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				g.accepted.Add(1)
				go func() { defer c.Close(); handle(c) }()
			}
		}()
	}
}

// claimArmed restores template, claims it as a pool VM is claimed, and
// arms its endpoint as session wpt-<id> of g.
func claimArmed(t *testing.T, m *Manager, template string, g *fakeGateway, handle func(net.Conn)) *Machine {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mc, err := m.Restore(ctx, template, RestoreOptions{Backend: BackendUffd})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mc.Destroy() })
	if err := mc.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	if err := mc.Init(ctx); err != nil {
		t.Fatal(err)
	}
	name := "wpt-" + mc.ID
	g.serve(t, name, handle)
	if err := mc.Arm(g.relay, name); err != nil {
		t.Fatal(err)
	}
	return mc
}

// sh runs a shell command in the guest and returns its output and exit code.
func sh(t *testing.T, mc *Machine, cmd string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := mc.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", cmd}})
	if err != nil {
		t.Fatalf("exec %q: %v", cmd, err)
	}
	return string(r.Stdout) + string(r.Stderr), r.ExitCode
}

func eventually(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, limit)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Test 15: from a guest, through each endpoint, the fake gateway gets 8
// MiB and sends 8 MiB back, and both sides see the same SHA-256s.
func TestEgressRelayFromGuest(t *testing.T) {
	m := egressManager(t)
	g := newFakeGateway(t)
	const size = 8 << 20
	type sums struct{ up, down string }
	got := make(chan sums, 2)
	mc := claimArmed(t, m, "egtest", g, func(c net.Conn) {
		h := sha256.New()
		if _, err := io.CopyN(h, c, size); err != nil {
			got <- sums{up: "read: " + err.Error()}
			return
		}
		down := make([]byte, size)
		rand.Read(down)
		if _, err := c.Write(down); err != nil {
			got <- sums{up: "write: " + err.Error()}
			return
		}
		d := sha256.Sum256(down)
		got <- sums{hex.EncodeToString(h.Sum(nil)), hex.EncodeToString(d[:])}
	})
	for _, port := range []int{egress.ProxyPort, egress.APIPort} {
		start := time.Now()
		out, _ := sh(t, mc, fmt.Sprintf("head -c %d /dev/urandom > /tmp/up && nc -w 10 172.16.0.1 %d < /tmp/up > /tmp/down; sha256sum /tmp/up /tmp/down; rm -f /tmp/up /tmp/down", size, port))
		var gw sums
		select {
		case gw = <-got:
		case <-time.After(10 * time.Second):
			t.Fatalf("port %d: the gateway got nothing; guest: %s", port, out)
		}
		if f := strings.Fields(out); len(f) != 4 || f[0] != gw.up || f[2] != gw.down {
			t.Fatalf("port %d: guest %q, gateway got %s and sent %s", port, out, gw.up, gw.down)
		}
		t.Logf("port %d: 8 MiB each way in %v", port, time.Since(start))
	}
}

// Test 16: before the claim, a pool VM's endpoint is bound but not
// listening. A guest's connect gets a RST at once (a dropped SYN would wait
// out nc's 2 s), and nothing listens in the VM's netns.
func TestEgressClosedBeforeClaim(t *testing.T) {
	m := egressManager(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mc, err := m.Restore(ctx, "egtest", RestoreOptions{Backend: BackendUffd})
	if err != nil {
		t.Fatal(err)
	}
	defer mc.Destroy()
	if err := mc.Prewarm(ctx, WarmupCommands, true); err != nil { // a running pool VM
		t.Fatal(err)
	}
	for _, port := range []int{egress.ProxyPort, egress.APIPort} {
		start := time.Now()
		out, _ := sh(t, mc, fmt.Sprintf("nc -w 2 172.16.0.1 %d < /dev/null; echo rc=$?", port))
		d := time.Since(start)
		if d > 500*time.Millisecond || strings.Contains(out, "rc=0") {
			t.Fatalf("port %d: %q after %v: want a refusal at once", port, out, d)
		}
		t.Logf("port %d: refused in %v (exec round trip included)", port, d)
	}
	out, err := exec.Command("ip", "netns", "exec", m.cfg.netnsName(mc.ID), "ss", "-Hltn").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("ss -Hltn in a pool VM's netns: %q, %v", out, err)
	}
}

// Test 17: Destroy with 8 tunnels open leaves nothing in the dead netns.
// The TCP orphan count is back to its baseline within 2 s, and no thread or
// socket of this process (warmpoold's part) is in the netns. 50 cycles
// show no growth. Connections the guest closes just before Destroy are
// gone within 10 s.
func TestEgressTeardown(t *testing.T) {
	m := egressManager(t)
	g := newFakeGateway(t)
	base := tcpOrphans(t)
	cycle := func(i int, guestCloses bool) {
		mc := claimArmed(t, m, "egtest", g, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })
		before := g.accepted.Load()
		if out, rc := sh(t, mc, "for i in 1 2 3 4 5 6 7 8; do setsid sh -c 'sleep 600 | nc 172.16.0.1 18151 > /dev/null' < /dev/null > /dev/null 2>&1 & done"); rc != 0 {
			t.Fatalf("cycle %d: %s", i, out)
		}
		eventually(t, 5*time.Second, "8 relayed connections", func() bool { return g.accepted.Load() >= before+8 })
		if guestCloses {
			sh(t, mc, "pkill -x nc")
		}
		ino := nsInode(t, "/var/run/netns/"+m.cfg.netnsName(mc.ID))
		if err := mc.Destroy(); err != nil {
			t.Fatal(err)
		}
		limit := 2 * time.Second
		if guestCloses {
			limit = 10 * time.Second
		}
		eventually(t, limit, fmt.Sprintf("cycle %d: TCP orphans back to the baseline of %d", i, base), func() bool { return tcpOrphans(t) <= base+2 })
		if n, s := threadsIn(ino), socketsIn(ino); n+s != 0 {
			t.Fatalf("cycle %d: %d threads and %d sockets of this process still in the destroyed netns", i, n, s)
		}
	}
	for i := range 50 {
		cycle(i, false)
	}
	cycle(50, true)
	t.Logf("51 cycles; TCP orphans %d, baseline %d", tcpOrphans(t), base)
}

// Test 18: a tunnel open across Machine.Snapshot keeps every byte. In a VM
// restored from that template, the old connection gets a RST, and the VM's
// own endpoint works.
func TestEgressSnapshot(t *testing.T) {
	m := egressManager(t)
	g := newFakeGateway(t)
	echo := func(c net.Conn) { _, _ = io.Copy(c, c) }
	mc := claimArmed(t, m, "egtest", g, echo)
	// One nc reads a FIFO that a sleeping shell holds open, so each write
	// to it goes out on the same connection.
	if out, rc := sh(t, mc, "mkfifo /tmp/in && setsid sh -c 'nc 172.16.0.1 18151 < /tmp/in > /tmp/out & exec 3> /tmp/in; sleep 600' < /dev/null > /dev/null 2>&1 &"); rc != 0 {
		t.Fatal(out)
	}
	send := func(name string) {
		t.Helper()
		if out, rc := sh(t, mc, "head -c 1048576 /dev/urandom > /tmp/"+name+" && cat /tmp/"+name+" > /tmp/in"); rc != 0 {
			t.Fatal(out)
		}
	}
	size := func() int {
		out, _ := sh(t, mc, "wc -c < /tmp/out")
		n, _ := strconv.Atoi(strings.TrimSpace(out))
		return n
	}
	send("p1")
	eventually(t, 10*time.Second, "1 MiB back before the snapshot", func() bool { return size() == 1<<20 })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	defer m.DeleteTemplate("egsnap")
	if _, err := mc.Snapshot(ctx, "egsnap", "test"); err != nil {
		t.Fatal(err)
	}
	send("p2")
	eventually(t, 10*time.Second, "2 MiB back after the snapshot", func() bool { return size() == 2<<20 })
	if out, _ := sh(t, mc, "cat /tmp/p1 /tmp/p2 | sha256sum; sha256sum < /tmp/out"); len(strings.Fields(out)) != 4 || strings.Fields(out)[0] != strings.Fields(out)[2] {
		t.Fatalf("the tunnel did not keep every byte across the snapshot: %q", out)
	}

	mc2 := claimArmed(t, m, "egsnap", g, echo)
	// The restored nc still holds the old connection. Its next segment
	// meets no socket in the new netns, and the guest kernel counts the
	// RST it gets back.
	r0 := estabResets(t, mc2)
	sh(t, mc2, "echo x > /tmp/in")
	eventually(t, 10*time.Second, "a RST for the restored guest's old connection", func() bool { return estabResets(t, mc2) > r0 })
	if out, _ := sh(t, mc2, "echo own-endpoint | nc -w 5 172.16.0.1 18152"); !strings.Contains(out, "own-endpoint") {
		t.Fatalf("the restored VM's own endpoint: %q", out)
	}
}

// estabResets is the guest's count of established connections that got a
// RST (/proc/net/snmp, Tcp EstabResets).
func estabResets(t *testing.T, mc *Machine) int {
	t.Helper()
	out, _ := sh(t, mc, "cat /proc/net/snmp")
	var names, vals []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "Tcp:") {
			if names == nil {
				names = strings.Fields(l)
			} else {
				vals = strings.Fields(l)
			}
		}
	}
	for i, n := range names {
		if n == "EstabResets" && i < len(vals) {
			v, _ := strconv.Atoi(vals[i])
			return v
		}
	}
	t.Fatalf("no Tcp EstabResets in /proc/net/snmp: %q", out)
	return 0
}

// Adapted from internal/egress/sock_linux_test.go.

func nsInode(t testing.TB, path string) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// threadsIn counts this process's threads in the netns with inode ino.
func threadsIn(ino uint64) int {
	n := 0
	tasks, _ := filepath.Glob("/proc/self/task/*/ns/net")
	for _, p := range tasks {
		if l, err := os.Readlink(p); err == nil && l == fmt.Sprintf("net:[%d]", ino) {
			n++
		}
	}
	return n
}

// socketsIn counts this process's sockets in the netns with inode ino
// (SIOCGSKNS gives a socket's netns).
func socketsIn(ino uint64) int {
	n := 0
	fds, _ := os.ReadDir("/proc/self/fd")
	for _, e := range fds {
		fd, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if l, _ := os.Readlink("/proc/self/fd/" + e.Name()); !strings.HasPrefix(l, "socket:") {
			continue
		}
		nsfd, err := unix.IoctlRetInt(fd, unix.SIOCGSKNS)
		if err != nil {
			continue
		}
		var st unix.Stat_t
		if unix.Fstat(nsfd, &st) == nil && st.Ino == ino {
			n++
		}
		unix.Close(nsfd)
	}
	return n
}

// tcpOrphans is the host-wide count of orphaned TCP sockets.
func tcpOrphans(t testing.TB) int {
	t.Helper()
	b, err := os.ReadFile("/proc/net/sockstat")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == "TCP:" {
			for i := 1; i+1 < len(f); i++ {
				if f[i] == "orphan" {
					n, _ := strconv.Atoi(f[i+1])
					return n
				}
			}
		}
	}
	t.Fatal("no TCP orphan count in /proc/net/sockstat")
	return 0
}

// The tap and the relay alone, the first baseline of docs/design/egress.md,
// 10.3: each guest downloads WARMPOOL_EGRESS_BYTES (64 MiB by default) from
// a fake gateway of Unix servers in this process, through the real relay
// in this process, with 1, 4 and 8 guests at once. The sink stops after
// WARMPOOL_EGRESS_LIMIT (60 s), and the rate counts what came. It is a
// benchmark: CI's kvm job skips it, and results/ab-egress-2026-12-01/parts.sh
// runs it.
func TestEgressThroughput(t *testing.T) {
	m := egressManager(t)
	size, err := strconv.ParseInt(cmp.Or(os.Getenv("WARMPOOL_EGRESS_BYTES"), "67108864"), 10, 64)
	if err != nil || size <= 0 {
		t.Fatalf("WARMPOOL_EGRESS_BYTES: %v", err)
	}
	limit, err := time.ParseDuration(cmp.Or(os.Getenv("WARMPOOL_EGRESS_LIMIT"), "60s"))
	if err != nil {
		t.Fatalf("WARMPOOL_EGRESS_LIMIT: %v", err)
	}
	fill := make([]byte, 64<<10)
	rand.Read(fill)
	var end atomic.Int64 // when the sinks stop, in Unix ns
	send := func(c net.Conn) {
		for n := size; n > 0 && time.Now().UnixNano() < end.Load(); {
			k, err := c.Write(fill[:min(n, int64(len(fill)))])
			if err != nil {
				return
			}
			n -= int64(k)
		}
	}
	for _, k := range []int{1, 4, 8} {
		end.Store(time.Now().Add(time.Hour).UnixNano()) // set for real once the guests are up
		g := newFakeGateway(t)
		mcs := make([]*Machine, k)
		for i := range mcs {
			mcs[i] = claimArmed(t, m, "egtest", g, send)
		}
		procs := []int{os.Getpid()}
		for _, mc := range mcs {
			procs = append(procs, mc.Pid())
		}
		cpu0 := cpuTicks(procs)
		start := time.Now()
		end.Store(start.Add(limit).UnixNano())
		got := make([]string, k)
		errs := make([]error, k)
		var wg sync.WaitGroup
		for i, mc := range mcs {
			wg.Go(func() { got[i], errs[i] = guestSh(mc, "nc 172.16.0.1 18151 < /dev/null | wc -c", 10*time.Minute) })
		}
		wg.Wait()
		secs := time.Since(start).Seconds()
		cpu1 := cpuTicks(procs)
		var total int64
		for i := range mcs {
			n, err := strconv.ParseInt(strings.TrimSpace(got[i]), 10, 64)
			if errs[i] != nil || err != nil || n <= 0 || n > size {
				t.Fatalf("%d guests, guest %d: %q, %v; want up to %d bytes", k, i, got[i], errs[i], size)
			}
			total += n
		}
		gib := float64(total) / (1 << 30)
		relay, fc := float64(cpu1[0]-cpu0[0])/100/gib, 0.0
		for i := 1; i < len(procs); i++ {
			fc += float64(cpu1[i]-cpu0[i]) / 100 / gib
		}
		t.Logf("tap and relay, %d guests: %.1f MB/s (%d bytes of %d in %.2f s); CPU s per GiB: this process (the relay and the sink) %.2f, firecracker %.2f",
			k, float64(total)/secs/1e6, total, int64(k)*size, secs, relay, fc)
		for _, mc := range mcs {
			if err := mc.Destroy(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// guestSh is sh for a goroutine: it returns the exec's error, with a longer limit.
func guestSh(mc *Machine, cmd string, limit time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	r, err := mc.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: []string{"sh", "-c", cmd}, TimeoutMS: int(limit.Milliseconds())})
	if err != nil {
		return "", err
	}
	if r.ExitCode != 0 {
		return string(r.Stdout), fmt.Errorf("exit %d: %s", r.ExitCode, r.Stderr)
	}
	return string(r.Stdout), nil
}

// cpuTicks is each pid's utime plus stime, in clock ticks (USER_HZ, 100).
func cpuTicks(pids []int) []int64 {
	out := make([]int64, len(pids))
	for i, pid := range pids {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		s := string(b)
		f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		if len(f) > 12 {
			u, _ := strconv.ParseInt(f[11], 10, 64)
			st, _ := strconv.ParseInt(f[12], 10, 64)
			out[i] = u + st
		}
	}
	return out
}
