package egress

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Root-only: these make scratch netns named wptest-eg-<rand> (warmpoold's
// are warmpool-<id>, the vm tests' wptest-<id>). CI runs them as root.

func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root (netns)")
	}
}

// scratchNS makes a netns with 172.16.0.1/30 on its lo (no tun device
// needed) and returns its path.
func scratchNS(t testing.TB) string {
	t.Helper()
	b := make([]byte, 4)
	rand.Read(b)
	name := fmt.Sprintf("wptest-eg-%x", b)
	if out, err := exec.Command("ip", "netns", "add", name).CombinedOutput(); err != nil {
		t.Fatalf("ip netns add: %v: %s", err, out)
	}
	t.Cleanup(func() { exec.Command("ip", "netns", "del", name).Run() })
	cmd := exec.Command("ip", "-n", name, "-batch", "-")
	cmd.Stdin = strings.NewReader("link set lo up\naddr add 172.16.0.1/30 dev lo\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ip -batch: %v: %s", err, out)
	}
	return "/var/run/netns/" + name
}

// dialIn connects to 172.16.0.1:port from inside the netns at nsPath.
func dialIn(nsPath string, port int) (net.Conn, error) {
	fd := -1
	err := inNetns(nsPath, func() error {
		s, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return err
		}
		if err := unix.Connect(s, &unix.SockaddrInet4{Port: port, Addr: hostIP}); err != nil {
			unix.Close(s)
			return err
		}
		fd = s
		return nil
	})
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "dialIn")
	defer f.Close()
	return net.FileConn(f)
}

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

// socketsIn counts this process's sockets that belong to the netns with
// inode ino (SIOCGSKNS gives a socket's netns).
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

func cloexec(t *testing.T, what string, fd int) {
	t.Helper()
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Errorf("%s: fd %d flags %#x (%v), want FD_CLOEXEC", what, fd, flags, err)
	}
}

func listenerFD(t *testing.T, l net.Listener) int {
	t.Helper()
	raw, err := l.(*net.TCPListener).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	fd := -1
	raw.Control(func(f uintptr) { fd = int(f) })
	return fd
}

// Test 12: bound but closed before Arm, relayed after it, CLOEXEC, and no
// thread left in the session's netns.
func TestEgressRootBind(t *testing.T) {
	needRoot(t)
	ns := scratchNS(t)
	ino := nsInode(t, ns)
	e, err := Bind(ns)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	for _, fd := range e.fds {
		cloexec(t, "bound socket", fd)
	}
	if n := threadsIn(ino); n != 0 {
		t.Fatalf("%d threads of this process in the session's netns after Bind", n)
	}
	for _, port := range []int{ProxyPort, APIPort} {
		if c, err := dialIn(ns, port); !errors.Is(err, syscall.ECONNREFUSED) {
			if c != nil {
				c.Close()
			}
			t.Fatalf("connect to :%d before Arm: %v, want ECONNREFUSED", port, err)
		}
	}
	dir := shortDir(t)
	newGateway(t, dir, "wpt-bind", func(c net.Conn) { c.Write([]byte("ok")) })
	if err := e.Arm(testRelay(dir), "wpt-bind"); err != nil {
		t.Fatal(err)
	}
	for _, l := range e.s.lns {
		cloexec(t, "listener", listenerFD(t, l))
	}
	for _, port := range []int{ProxyPort, APIPort} {
		c, err := dialIn(ns, port)
		if err != nil {
			t.Fatalf("connect to :%d after Arm: %v", port, err)
		}
		buf := make([]byte, 2)
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ok" {
			t.Fatalf(":%d relayed %q, %v", port, buf, err)
		}
		c.Close()
	}
	if n := threadsIn(ino); n != 0 {
		t.Fatalf("%d threads of this process in the session's netns after Arm", n)
	}
}

// helperEnv makes the test binary act as a gateway that listens on the
// socket path in it, as the uid it was started with.
const helperEnv = "WARMPOOL_EGRESS_HELPER_SOCKET"

func TestMain(m *testing.M) {
	if path := os.Getenv(helperEnv); path != "" {
		l, err := net.Listen("unix", path)
		if err != nil {
			fmt.Println("listen:", err)
			os.Exit(1)
		}
		fmt.Println("ready")
		for {
			c, err := l.Accept()
			if err != nil {
				os.Exit(0)
			}
			c.Write([]byte("ok"))
			c.Close()
		}
	}
	os.Exit(m.Run())
}

// Test 13: SO_PEERCRED against real sockets. A socket that root listens on
// at the gateway's path is refused; one a process with the gateway's uid
// listens on is relayed.
func TestEgressRootPeer(t *testing.T) {
	needRoot(t)
	const nobody = 65534
	dir := shortDir(t)
	sd := filepath.Join(dir, "s", "wpt-peer")
	if err := os.MkdirAll(sd, 0o700); err != nil {
		t.Fatal(err)
	}
	r := testRelay(dir)
	r.Peer = nil // the real check
	r.GatewayUID = nobody

	// root listens: refused.
	l, err := net.Listen("unix", filepath.Join(sd, Proxy.socket()))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("ok"))
			c.Close()
		}
	}()
	_, addr := serve(t, r, "wpt-peer", Proxy)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(c)
	c.Close()
	l.Close()
	if !bytes.Equal(got, refusal("peer")) {
		t.Fatalf("a root listener: got %q, want the peer refusal", got)
	}

	// The gateway's uid listens: relayed. The helper is this test binary,
	// copied where uid 65534 can run it.
	bin := filepath.Join(dir, "egress.test")
	if err := copyFile(os.Args[0], bin); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dir, filepath.Join(dir, "s"), sd} {
		os.Chmod(p, 0o777) // test only: the helper must reach and create the socket
	}
	os.Remove(filepath.Join(sd, Proxy.socket()))
	cmd := exec.Command(bin, "-test.run=^$")
	cmd.Env = append(os.Environ(), helperEnv+"="+filepath.Join(sd, Proxy.socket()))
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: nobody, Gid: nobody}}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	if line, _ := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
		t.Fatalf("helper: %q", line)
	}
	c, err = net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	buf := make([]byte, 2)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ok" {
		t.Fatalf("the gateway uid's listener: %q, %v", buf, err)
	}
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o755)
}

// tcpOrphans is the host-wide count of orphaned TCP sockets.
func tcpOrphans(t testing.TB) int {
	t.Helper()
	b, err := os.ReadFile("/proc/net/sockstat")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		for i := 0; i+1 < len(f); i++ {
			if f[0] == "TCP:" && f[i] == "orphan" {
				n, _ := strconv.Atoi(f[i+1])
				return n
			}
		}
	}
	t.Fatal("no TCP orphan count in /proc/net/sockstat")
	return 0
}

// Test 14: a connection open through Destroy leaves no socket in the
// deleted netns and no orphan, over many cycles. WARMPOOL_EGRESS_CYCLES
// sets the count (default 200; the design's 1,000 is a manual run).
func TestEgressRootTeardown(t *testing.T) {
	needRoot(t)
	cycles := 200
	if v, err := strconv.Atoi(os.Getenv("WARMPOOL_EGRESS_CYCLES")); err == nil && v > 0 {
		cycles = v
	}
	dir := shortDir(t)
	hold := make(chan struct{})
	defer close(hold)
	newGateway(t, dir, "wpt-down", func(c net.Conn) { c.Write([]byte("ok")); <-hold })
	r := testRelay(dir)
	orphans0 := tcpOrphans(t)
	for i := range cycles {
		ns := scratchNS(t)
		ino := nsInode(t, ns)
		e, err := Bind(ns)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Arm(r, "wpt-down"); err != nil {
			t.Fatal(err)
		}
		c, err := dialIn(ns, ProxyPort)
		if err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		buf := make([]byte, 2)
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(c, buf); err != nil {
			t.Fatalf("cycle %d: %v", i, err)
		}
		e.Close()
		c.Close() // the guest side; in a real Destroy it died with the VM
		name := filepath.Base(ns)
		if out, err := exec.Command("ip", "netns", "del", name).CombinedOutput(); err != nil {
			t.Fatalf("ip netns del: %v: %s", err, out)
		}
		if n := socketsIn(ino); n != 0 {
			t.Fatalf("cycle %d: %d sockets of this process still in the deleted netns", i, n)
		}
	}
	if n := tcpOrphans(t); n > orphans0+5 {
		t.Fatalf("TCP orphans %d after %d cycles, %d before", n, cycles, orphans0)
	}
	t.Logf("%d cycles; TCP orphans %d before, %d after", cycles, orphans0, tcpOrphans(t))
}
