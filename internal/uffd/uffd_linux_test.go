//go:build linux

package uffd

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// newUffd creates and registers a userfaultfd over a fresh anonymous
// mapping, playing Firecracker's part of the protocol.
func newUffd(t *testing.T, size int) (int, []byte) {
	t.Helper()
	fd, _, e := unix.Syscall(unix.SYS_USERFAULTFD, unix.O_CLOEXEC|unix.O_NONBLOCK, 0, 0)
	if e != 0 {
		dev, err := os.OpenFile("/dev/userfaultfd", os.O_RDWR, 0)
		if err != nil {
			t.Skipf("no userfaultfd (syscall %v, device %v); run as root", e, err)
		}
		defer dev.Close()
		r, _, e2 := unix.Syscall(unix.SYS_IOCTL, dev.Fd(), 0xAA00, unix.O_CLOEXEC|unix.O_NONBLOCK)
		if e2 != 0 {
			t.Skipf("USERFAULTFD_IOC_NEW: %v", e2)
		}
		fd = r
	}
	api := struct{ api, features, ioctls uint64 }{uffdAPIVersion, 0, 0}
	if err := ioctl(int(fd), uffdioAPI, unsafe.Pointer(&api)); err != nil {
		t.Fatalf("UFFDIO_API: %v", err)
	}
	mem, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	reg := struct{ start, len, mode, ioctls uint64 }{uint64(uintptr(unsafe.Pointer(&mem[0]))), uint64(size), uffdRegisterModeMissing, 0}
	if err := ioctl(int(fd), uffdioRegister, unsafe.Pointer(&reg)); err != nil {
		t.Fatalf("UFFDIO_REGISTER: %v", err)
	}
	t.Cleanup(func() { _ = unix.Munmap(mem) })
	return int(fd), mem
}

func sendHandshake(t *testing.T, sock string, uffd int, regions []Region) {
	t.Helper()
	var c *net.UnixConn
	var err error
	for i := 0; i < 100; i++ {
		c, err = net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
		if err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	body, _ := json.Marshal(regions)
	if _, _, err := c.WriteMsgUnix(body, unix.UnixRights(uffd), nil); err != nil {
		t.Fatal(err)
	}
}

func writeMemFile(t *testing.T, pages int) (string, []byte) {
	t.Helper()
	data := make([]byte, pages*4096)
	for p := 0; p < pages; p++ {
		if p%2 == 0 { // odd pages stay zero
			for i := 0; i < 4096; i++ {
				data[p*4096+i] = byte(p + i)
			}
		}
	}
	path := filepath.Join(t.TempDir(), "mem")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, data
}

// noGC disables the garbage collector for the rest of the test. These
// tests fault on memory that the same process serves through uffd, which
// production never does (the faulting threads are Firecracker's). A
// goroutine blocked in such a fault inside an assembly routine (memequal,
// memmove) has no safe point, so a GC stop-the-world waits for it forever,
// while the handler goroutine that would resolve the fault cannot run until
// the stop-the-world ends.
func noGC(t *testing.T) {
	t.Helper()
	old := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(old) })
}

func TestServesFaultsFromFile(t *testing.T) {
	noGC(t)
	const pages = 64
	memPath, want := writeMemFile(t, pages)
	sock := filepath.Join(t.TempDir(), "uffd.sock")
	h, err := Listen(sock, memPath, Options{Record: true})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	fd, mem := newUffd(t, pages*4096)
	base := uint64(uintptr(unsafe.Pointer(&mem[0])))
	// Two regions to exercise the lookup: file offset order matches.
	half := uint64(pages / 2 * 4096)
	sendHandshake(t, sock, fd, []Region{
		{BaseHostVirtAddr: base, Size: half, Offset: 0, PageSize: 4096},
		{BaseHostVirtAddr: base + half, Size: half, Offset: half, PageSizeKiB: 4},
	})
	<-h.Ready()

	got := make(chan []byte)
	go func() {
		runtime.LockOSThread()
		got <- append([]byte(nil), mem...) // faults every page
	}()
	select {
	case g := <-got:
		if !bytes.Equal(g, want) {
			t.Fatal("guest memory differs from snapshot file")
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("faults not served; stats %+v err %v", h.Stats(), h.Err())
	}
	// Close waits for the serve loop to exit, so the counters are final:
	// the faulting thread wakes inside the ioctl, before the handler counts
	// the page, and a duplicate event may still be in flight until then.
	h.Close()
	st := h.Stats()
	// A fault can be reported twice: a signal (Go's async preemption uses
	// SIGURG) interrupts the blocked thread, the fault restarts, and the
	// kernel queues a second event, which the handler resolves with EEXIST.
	if st.Copied != pages/2 || st.Zero != pages/2 || st.Faults != st.Copied+st.Zero+st.Exists {
		t.Fatalf("stats %+v", st)
	}
	// Every page is recorded once. The order is the copy routine's, not the
	// handler's: on amd64, memmove copies a large buffer's tail first, so the
	// last page faults first.
	rec := dedup(h.Recorded())
	sorted := slices.Sorted(slices.Values(rec))
	if len(rec) != pages {
		t.Fatalf("recorded %d pages, want %d: %v", len(rec), pages, rec)
	}
	for i, off := range sorted {
		if off != uint64(i)*4096 {
			t.Fatalf("recorded offsets %v, want each of 0..%d pages once", sorted, pages-1)
		}
	}
	unix.Close(fd)
}

func TestPrefetch(t *testing.T) {
	noGC(t)
	const pages = 16
	memPath, want := writeMemFile(t, pages)
	sock := filepath.Join(t.TempDir(), "uffd.sock")
	pre := []uint64{0, 2 * 4096, 4 * 4096}
	h, err := Listen(sock, memPath, Options{Prefetch: pre})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	fd, mem := newUffd(t, pages*4096)
	defer unix.Close(fd)
	sendHandshake(t, sock, fd, []Region{{BaseHostVirtAddr: uint64(uintptr(unsafe.Pointer(&mem[0]))), Size: pages * 4096, PageSize: 4096}})
	<-h.Ready()
	deadline := time.Now().Add(5 * time.Second)
	for h.Stats().Prefetched < uint64(len(pre)) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if h.Stats().Prefetched != uint64(len(pre)) {
		t.Fatalf("stats %+v", h.Stats())
	}
	if !bytes.Equal(mem[:4096], want[:4096]) { // no fault needed
		t.Fatal("prefetched page wrong")
	}
	if h.Stats().Faults != 0 {
		t.Fatalf("prefetched page faulted: %+v", h.Stats())
	}
	if !bytes.Equal(mem, want) {
		t.Fatal("memory wrong")
	}
	h.Close() // final counters, as above
	st := h.Stats()
	// Prefetched pages never fault; every other page faults at least once.
	if st.Faults < pages-uint64(len(pre)) || st.Faults != st.Copied+st.Zero+st.Exists-uint64(len(pre)) {
		t.Fatalf("stats %+v", st)
	}
}

// TestPrefetchDuplicateHitsEEXIST forces the EEXIST path: the second
// prefetch of the same page finds it populated, counts it and wakes.
func TestPrefetchDuplicateHitsEEXIST(t *testing.T) {
	noGC(t)
	memPath, want := writeMemFile(t, 4)
	sock := filepath.Join(t.TempDir(), "uffd.sock")
	h, err := Listen(sock, memPath, Options{Prefetch: []uint64{0, 0}})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	fd, mem := newUffd(t, 4*4096)
	defer unix.Close(fd)
	sendHandshake(t, sock, fd, []Region{{BaseHostVirtAddr: uint64(uintptr(unsafe.Pointer(&mem[0]))), Size: 4 * 4096, PageSize: 4096}})
	<-h.Ready()
	deadline := time.Now().Add(5 * time.Second)
	for h.Stats().Prefetched < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !bytes.Equal(mem[:4096], want[:4096]) {
		t.Fatal("page 0 wrong")
	}
	h.Close()
	if st := h.Stats(); st.Prefetched != 2 || st.Exists != 1 || st.Copied != 1 || st.Faults != 0 {
		t.Fatalf("stats %+v", st)
	}
}

func TestCloseBeforeHandshake(t *testing.T) {
	memPath, _ := writeMemFile(t, 1)
	h, err := Listen(filepath.Join(t.TempDir(), "u.sock"), memPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	h.Close()
	h.Close()
	if h.Err() == nil {
		t.Fatal("want accept error after Close")
	}
}

func TestStopsWhenPeerExits(t *testing.T) {
	memPath, _ := writeMemFile(t, 4)
	sock := filepath.Join(t.TempDir(), "uffd.sock")
	h, err := Listen(sock, memPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	fd, mem := newUffd(t, 4*4096)
	sendHandshake(t, sock, fd, []Region{{BaseHostVirtAddr: uint64(uintptr(unsafe.Pointer(&mem[0]))), Size: 4 * 4096, PageSize: 4096}})
	<-h.Ready()
	// Our copy of the fd is the only other reference, so closing it plus
	// unmapping is the closest stand-in for Firecracker exiting. The handler
	// keeps its own fd, so it must be stopped by Close; this checks Close
	// returns promptly with a live uffd.
	unix.Close(fd)
	done := make(chan struct{})
	go func() { h.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung")
	}
}

func TestRejectsOversizedRegion(t *testing.T) {
	memPath, _ := writeMemFile(t, 1)
	sock := filepath.Join(t.TempDir(), "uffd.sock")
	h, err := Listen(sock, memPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	fd, mem := newUffd(t, 2*4096)
	defer unix.Close(fd)
	sendHandshake(t, sock, fd, []Region{{BaseHostVirtAddr: uint64(uintptr(unsafe.Pointer(&mem[0]))), Size: 2 * 4096, PageSize: 4096}})
	<-h.Done()
	if h.Err() == nil {
		t.Fatal("region larger than file accepted")
	}
}

// A fault while reading the memory file (here the file shrank under the
// mapping, so the read raises SIGBUS) must stop this handler, not crash the
// process and every other microVM's handler with it.
func TestFaultingMemoryFileStopsHandler(t *testing.T) {
	noGC(t)
	memPath, _ := writeMemFile(t, 2)
	sock := filepath.Join(t.TempDir(), "uffd.sock")
	h, err := Listen(sock, memPath, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	fd, mem := newUffd(t, 2*4096)
	sendHandshake(t, sock, fd, []Region{{BaseHostVirtAddr: uint64(uintptr(unsafe.Pointer(&mem[0]))), Size: 2 * 4096, PageSize: 4096}})
	<-h.Ready()
	if err := os.Truncate(memPath, 4096); err != nil {
		t.Fatal(err)
	}
	got := make(chan byte, 1)
	go func() { got <- mem[4096] }() // faults page 1, now past the file's end
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("handler still serving; stats %+v", h.Stats())
	}
	if err := h.Err(); err == nil || !strings.Contains(err.Error(), "faulted") {
		t.Fatalf("err %v, want a fault", err)
	}
	// With every copy of the uffd closed, the kernel serves the pending
	// fault itself. Wait for that, so cleanup does not unmap under it.
	h.Close()
	unix.Close(fd)
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("faulting thread still blocked")
	}
}

func TestFaultErrRepanicsOtherPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("a non-fault panic was turned into an error")
		}
	}()
	_ = faultErr("bug")
}

// dedup keeps the first occurrence of each offset, in order.
func dedup(offs []uint64) []uint64 {
	seen := map[uint64]bool{}
	var out []uint64
	for _, o := range offs {
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	return out
}
