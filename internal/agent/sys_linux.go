//go:build linux

package agent

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// LinuxSystem implements System with real syscalls. It needs CAP_SYS_TIME
// and CAP_SYS_ADMIN, which PID 1 in the guest has.
type LinuxSystem struct{}

// SetClock sets CLOCK_REALTIME.
func (LinuxSystem) SetClock(unixNano int64) error {
	ts := unix.NsecToTimespec(unixNano)
	return unix.ClockSettime(unix.CLOCK_REALTIME, &ts)
}

// rndAddEntropy is RNDADDENTROPY, _IOW('R', 0x03, int[2]); rndReseedCRNG is
// RNDRESEEDCRNG, _IO('R', 0x07).
const (
	rndAddEntropy = 0x40085203
	rndReseedCRNG = 0x5207
)

// AddEntropy mixes b into the kernel RNG, credits it, and reseeds the CRNG
// from it, so every clone of a snapshot diverges from its siblings at once.
// The reseed matters: once the CRNG is initialized, crediting entropy alone
// does not reseed it until its next scheduled reseed (up to a minute later
// on 6.1), and clones of one snapshot would share output until then unless
// the kernel also reseeds on VMGenID.
func (LinuxSystem) AddEntropy(b []byte) error {
	if len(b) == 0 || len(b) > 4096 {
		return fmt.Errorf("entropy length %d out of range", len(b))
	}
	f, err := os.OpenFile("/dev/urandom", os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	// struct rand_pool_info { int entropy_count; int buf_size; __u32 buf[]; }
	info := make([]byte, 8+len(b))
	binary.NativeEndian.PutUint32(info[0:], uint32(len(b)*8))
	binary.NativeEndian.PutUint32(info[4:], uint32(len(b)))
	copy(info[8:], b)
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), rndAddEntropy, uintptr(unsafe.Pointer(&info[0])))
	if errno != 0 {
		return errno
	}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), rndReseedCRNG, 0); errno != 0 {
		return fmt.Errorf("RNDRESEEDCRNG: %w", errno)
	}
	return nil
}

// VsockListener accepts AF_VSOCK stream connections.
type VsockListener struct{ fd int }

// ListenVsock listens on port for any CID.
func ListenVsock(port uint32) (*VsockListener, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("vsock socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock bind: %w", err)
	}
	if err := unix.Listen(fd, 128); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("vsock listen: %w", err)
	}
	return &VsockListener{fd: fd}, nil
}

// Accept returns the next connection.
func (l *VsockListener) Accept() (io.ReadWriteCloser, error) {
	for {
		nfd, _, err := unix.Accept4(l.fd, unix.SOCK_CLOEXEC)
		if err == unix.EINTR || err == unix.ECONNABORTED {
			continue
		}
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(nfd), "vsock"), nil
	}
}
