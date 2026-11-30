//go:build linux

// Package uffd serves Firecracker guest memory from a snapshot file through
// userfaultfd, so a restored microVM starts before its memory is loaded and
// each page is copied in on first touch.
//
// The handshake follows Firecracker's docs/snapshotting/
// handling-page-faults-on-snapshot-resume.md: the handler listens on a Unix
// socket, Firecracker connects during PUT /snapshot/load and sends the uffd
// with SCM_RIGHTS plus a JSON array of guest memory regions.
package uffd

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ioctl numbers from linux/userfaultfd.h (identical on arm64 and amd64).
const (
	uffdioAPI        = 0xC018AA3F
	uffdioRegister   = 0xC020AA00
	uffdioUnregister = 0x8010AA01
	uffdioCopy       = 0xC028AA03
	uffdioZeropage   = 0xC020AA04
	uffdioWake       = 0x8010AA02

	uffdAPIVersion          = 0xAA
	uffdRegisterModeMissing = 1

	eventPagefault = 0x12
	eventRemove    = 0x15
	msgSize        = 32
)

// Region is one guest memory region as Firecracker describes it.
type Region struct {
	BaseHostVirtAddr uint64 `json:"base_host_virt_addr"`
	Size             uint64 `json:"size"`
	Offset           uint64 `json:"offset"`
	PageSize         uint64 `json:"page_size"`
	PageSizeKiB      uint64 `json:"page_size_kib"` // older Firecracker
}

func (r Region) pageSize() uint64 {
	if r.PageSize != 0 {
		return r.PageSize
	}
	if r.PageSizeKiB != 0 {
		return r.PageSizeKiB * 1024
	}
	return 4096
}

// Options tunes a Handler.
type Options struct {
	// Prefetch lists file offsets to copy in eagerly right after the
	// handshake, in order (for example a recorded working set).
	Prefetch []uint64
	// Record keeps the file offset of every page served by a fault.
	Record bool
}

// Stats counts what a Handler did.
type Stats struct {
	Faults       uint64        `json:"faults"`
	Copied       uint64        `json:"pages_copied"`
	Zero         uint64        `json:"pages_zero"`
	Prefetched   uint64        `json:"pages_prefetched"`
	Exists       uint64        `json:"eexist"`
	HandshakeDur time.Duration `json:"handshake_ns"`
}

// Handler owns one listening socket and, after the handshake, one uffd.
type Handler struct {
	opts    Options
	ln      *net.UnixListener
	mem     []byte
	regions []Region
	uffd    int
	wakeR   int
	wakeW   int

	ready chan struct{} // closed after the handshake (or on failure)
	done  chan struct{} // closed when the serve loop exits
	err   error

	faults, copied, zero, prefetched, exists atomic.Uint64
	handshake                                time.Duration

	recMu    sync.Mutex
	recorded []uint64

	closeOnce  sync.Once
	closing    atomic.Bool
	prefetchWG sync.WaitGroup
}

// Listen mmaps memFile read-only and listens on sockPath. Serving starts
// when Firecracker connects.
func Listen(sockPath, memFile string, opts Options) (*Handler, error) {
	f, err := os.Open(memFile)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if fi.Size() == 0 {
		f.Close()
		return nil, fmt.Errorf("uffd: %s is empty", memFile)
	}
	// Shared, read-only: every handler serving this template reads the same
	// page cache pages.
	mem, err := unix.Mmap(int(f.Fd()), 0, int(fi.Size()), unix.PROT_READ, unix.MAP_SHARED)
	f.Close()
	if err != nil {
		return nil, fmt.Errorf("uffd: mmap %s: %w", memFile, err)
	}
	_ = os.Remove(sockPath)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		_ = unix.Munmap(mem)
		return nil, err
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		ln.Close()
		_ = unix.Munmap(mem)
		return nil, err
	}
	h := &Handler{opts: opts, ln: ln, mem: mem, uffd: -1, wakeR: p[0], wakeW: p[1],
		ready: make(chan struct{}), done: make(chan struct{})}
	go h.run()
	return h, nil
}

// Ready is closed once the handshake finished or failed.
func (h *Handler) Ready() <-chan struct{} { return h.ready }

// Done is closed once the handler stopped serving.
func (h *Handler) Done() <-chan struct{} { return h.done }

// Err reports why serving stopped, if it was not Close.
func (h *Handler) Err() error {
	select {
	case <-h.done:
		return h.err
	default:
		return nil
	}
}

func (h *Handler) run() {
	defer close(h.done)
	debug.SetPanicOnFault(true)
	defer func() {
		if r := recover(); r != nil {
			h.err = faultErr(r)
		}
	}()
	start := time.Now()
	err := h.accept()
	h.handshake = time.Since(start)
	close(h.ready)
	if err != nil {
		h.err = err
		return
	}
	if len(h.opts.Prefetch) > 0 {
		h.prefetchWG.Add(1)
		go h.prefetch()
	}
	h.err = h.serve()
}

func (h *Handler) accept() error {
	// Close interrupts Accept by closing the listener.
	c, err := h.ln.AcceptUnix()
	_ = h.ln.Close()
	if err != nil {
		return fmt.Errorf("uffd: accept: %w", err)
	}
	defer c.Close()
	buf := make([]byte, 64<<10)
	oob := make([]byte, unix.CmsgSpace(4*4))
	var n, oobn int
	// Firecracker sends one message; tolerate a short first read the way
	// its example handler does.
	for i := 0; i < 5; i++ {
		n, oobn, _, _, err = c.ReadMsgUnix(buf, oob)
		if err != nil {
			return fmt.Errorf("uffd: recvmsg: %w", err)
		}
		if oobn > 0 {
			break
		}
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) == 0 {
		return fmt.Errorf("uffd: no control message (err %v)", err)
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) == 0 {
		return fmt.Errorf("uffd: no fd in control message (err %v)", err)
	}
	for _, extra := range fds[1:] {
		unix.Close(extra)
	}
	h.uffd = fds[0]
	if err := unix.SetNonblock(h.uffd, true); err != nil {
		return err
	}
	if err := json.Unmarshal(buf[:n], &h.regions); err != nil {
		return fmt.Errorf("uffd: bad mappings %q: %w", buf[:n], err)
	}
	var total uint64
	for _, r := range h.regions {
		if r.Offset+r.Size > uint64(len(h.mem)) {
			return fmt.Errorf("uffd: region %+v beyond memory file (%d bytes)", r, len(h.mem))
		}
		total += r.Size
	}
	if total == 0 {
		return errors.New("uffd: no memory regions")
	}
	return nil
}

// Close stops serving and releases the mapping. It is safe to call twice
// and before the handshake.
func (h *Handler) Close() {
	h.closeOnce.Do(func() {
		h.closing.Store(true)
		_ = h.ln.Close()
		_, _ = unix.Write(h.wakeW, []byte{1})
		<-h.done
		h.prefetchWG.Wait()
		if h.uffd >= 0 {
			unix.Close(h.uffd)
		}
		unix.Close(h.wakeR)
		unix.Close(h.wakeW)
		_ = unix.Munmap(h.mem)
	})
}

// Stats returns counters so far.
func (h *Handler) Stats() Stats {
	return Stats{Faults: h.faults.Load(), Copied: h.copied.Load(), Zero: h.zero.Load(),
		Prefetched: h.prefetched.Load(), Exists: h.exists.Load(), HandshakeDur: h.handshake}
}

// Recorded returns the file offsets served by faults, in fault order.
func (h *Handler) Recorded() []uint64 {
	h.recMu.Lock()
	defer h.recMu.Unlock()
	return append([]uint64(nil), h.recorded...)
}

func (h *Handler) serve() error {
	buf := make([]byte, msgSize*64)
	var deferred []uint64
	fds := []unix.PollFd{{Fd: int32(h.uffd), Events: unix.POLLIN}, {Fd: int32(h.wakeR), Events: unix.POLLIN}}
	for {
		fds[0].Revents, fds[1].Revents = 0, 0
		timeout := -1
		if len(deferred) > 0 {
			timeout = 1
		}
		if _, err := unix.Poll(fds, timeout); err != nil && err != unix.EINTR {
			return fmt.Errorf("uffd: poll: %w", err)
		}
		if fds[1].Revents != 0 {
			return nil // Close
		}
		var addrs []uint64
		addrs, deferred = deferred, nil
		for {
			n, err := unix.Read(h.uffd, buf)
			if err == unix.EAGAIN || err == unix.EINTR {
				break
			}
			if err != nil {
				return fmt.Errorf("uffd: read: %w", err)
			}
			if n == 0 {
				return nil
			}
			for off := 0; off+msgSize <= n; off += msgSize {
				m := buf[off : off+msgSize]
				switch m[0] {
				case eventPagefault:
					addrs = append(addrs, binary.NativeEndian.Uint64(m[16:24]))
				case eventRemove:
					// Balloon or madvise freed a range; stop tracking it
					// so later touches get fresh zero pages from the kernel.
					start := binary.NativeEndian.Uint64(m[8:16])
					end := binary.NativeEndian.Uint64(m[16:24])
					rng := [2]uint64{start, end - start}
					_ = ioctl(h.uffd, uffdioUnregister, unsafe.Pointer(&rng))
				}
			}
		}
		for _, a := range addrs {
			again, err := h.servePage(a, true)
			if err != nil {
				return err
			}
			if again {
				deferred = append(deferred, a)
			}
		}
		if fds[0].Revents&(unix.POLLHUP|unix.POLLERR) != 0 && len(deferred) == 0 {
			return nil // Firecracker exited
		}
	}
}

// locate maps a guest host-virtual address to its page start, the file
// offset of that page and the page size.
func (h *Handler) locate(addr uint64) (page, fileOff, size uint64, ok bool) {
	for _, r := range h.regions {
		if addr >= r.BaseHostVirtAddr && addr < r.BaseHostVirtAddr+r.Size {
			ps := r.pageSize()
			page = addr &^ (ps - 1)
			return page, r.Offset + (page - r.BaseHostVirtAddr), ps, true
		}
	}
	return 0, 0, 0, false
}

func (h *Handler) addrForOffset(fileOff uint64) (uint64, uint64, bool) {
	for _, r := range h.regions {
		if fileOff >= r.Offset && fileOff < r.Offset+r.Size {
			ps := r.pageSize()
			return r.BaseHostVirtAddr + (fileOff - r.Offset), ps, true
		}
	}
	return 0, 0, false
}

// servePage populates the page holding addr. again reports EAGAIN (a remove
// event is pending), in which case the caller retries after reading events.
func (h *Handler) servePage(addr uint64, fault bool) (again bool, err error) {
	page, fileOff, size, ok := h.locate(addr)
	if !ok {
		return false, fmt.Errorf("uffd: fault at %#x outside guest memory", addr)
	}
	if fault {
		h.faults.Add(1)
		if h.opts.Record {
			h.recMu.Lock()
			h.recorded = append(h.recorded, fileOff)
			h.recMu.Unlock()
		}
	}
	src := h.mem[fileOff : fileOff+size]
	if size == 4096 && isZero(src) {
		// The kernel's shared zero page: no copy and no memory until the
		// guest writes it.
		z := struct {
			start, len, mode uint64
			zeropage         int64
		}{page, size, 0, 0}
		err = ioctl(h.uffd, uffdioZeropage, unsafe.Pointer(&z))
		if err == nil {
			h.zero.Add(1)
		}
	} else {
		c := struct {
			dst, src, len, mode uint64
			copy                int64
		}{page, uint64(uintptr(unsafe.Pointer(&src[0]))), size, 0, 0}
		err = ioctl(h.uffd, uffdioCopy, unsafe.Pointer(&c))
		if err == nil {
			h.copied.Add(1)
		}
	}
	switch err {
	case nil:
		return false, nil
	case unix.EEXIST:
		// Already populated (prefetch and fault raced). The faulting thread
		// may still sleep on the page; wake it.
		h.exists.Add(1)
		rng := [2]uint64{page, size}
		_ = ioctl(h.uffd, uffdioWake, unsafe.Pointer(&rng))
		return false, nil
	case unix.EAGAIN:
		return true, nil
	case unix.ENOENT, unix.ESRCH:
		// The target mm is gone: Firecracker exited.
		return false, nil
	}
	return false, fmt.Errorf("uffd: populate %#x: %w", page, err)
}

func (h *Handler) prefetch() {
	defer h.prefetchWG.Done()
	debug.SetPanicOnFault(true)
	defer func() {
		if r := recover(); r != nil {
			_ = faultErr(r) // stop prefetching; serve reports the page if the guest touches it
		}
	}()
	for _, off := range h.opts.Prefetch {
		if h.closing.Load() {
			return
		}
		addr, _, ok := h.addrForOffset(off)
		if !ok {
			continue
		}
		again, err := h.servePage(addr, false)
		if err != nil {
			return
		}
		if !again {
			h.prefetched.Add(1)
		}
	}
}

// faultErr turns a recovered memory fault into an error and re-panics
// anything else, which is a bug. Reading the shared mapping raises SIGBUS if
// the memory file shrinks or its storage fails; with debug.SetPanicOnFault
// that panics the reading goroutine instead of crashing warmpoold and every
// microVM it serves.
func faultErr(r any) error {
	f, ok := r.(interface{ Addr() uintptr })
	if !ok {
		panic(r)
	}
	return fmt.Errorf("uffd: reading the memory file faulted at %#x (file shrank or storage failed)", f.Addr())
}

func isZero(b []byte) bool {
	// 8 bytes at a time; pages are 8-byte aligned.
	for i := 0; i+8 <= len(b); i += 8 {
		if binary.NativeEndian.Uint64(b[i:]) != 0 {
			return false
		}
	}
	return true
}

func ioctl(fd int, req uintptr, arg unsafe.Pointer) error {
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if e != 0 {
		return e
	}
	return nil
}
