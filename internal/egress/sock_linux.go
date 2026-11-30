package egress

import (
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"time"

	"golang.org/x/sys/unix"
)

// hostIP is 172.16.0.1, the host side of every session's tap (vm.HostIP).
var hostIP = [4]byte{172, 16, 0, 1}

// Endpoint is one session's two sockets in its netns: bound at refill, so a
// guest's SYN gets a RST, and listening from the claim (Arm) on.
type Endpoint struct {
	fds [2]int // bound, not listening; -1 once Arm took it
	s   *Session
}

// Bind creates the two sockets inside the netns at nsPath and binds them to
// 172.16.0.1:18151 and :18152, without listen(). The sockets are
// SOCK_CLOEXEC: a child of warmpoold (jailer, ip) that inherited one would
// keep the netns alive.
func Bind(nsPath string) (*Endpoint, error) {
	var fds [2]int
	err := inNetns(nsPath, func() error {
		for i, port := range []int{ProxyPort, APIPort} {
			fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
			if err == nil {
				if err = unix.Bind(fd, &unix.SockaddrInet4{Port: port, Addr: hostIP}); err != nil {
					unix.Close(fd)
				}
			}
			if err != nil {
				for _, f := range fds[:i] {
					unix.Close(f)
				}
				return fmt.Errorf("bind 172.16.0.1:%d: %w", port, err)
			}
			fds[i] = fd
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("egress: %w", err)
	}
	return &Endpoint{fds: fds}, nil
}

// inNetns runs f on a locked thread switched into the netns at nsPath, then
// switches that thread back before unlocking it. Leaving it locked instead
// (so that Go ends the thread) is not enough: Go never ends the process's
// main thread, it only parks it, and a main thread parked in a session's
// netns keeps that netns alive. If switching back fails, the thread stays
// locked and Go ends it with the goroutine (the main thread would leak the
// netns; switching back has no known way to fail). f must not start
// goroutines: one started on this thread may run anywhere, but nothing
// else may run here.
func inNetns(nsPath string, f func() error) error {
	ch := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		host, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			runtime.UnlockOSThread()
			ch <- err
			return
		}
		defer host.Close()
		ns, err := os.Open(nsPath)
		if err != nil {
			runtime.UnlockOSThread()
			ch <- err
			return
		}
		err = unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET)
		ns.Close()
		if err != nil {
			runtime.UnlockOSThread()
			ch <- fmt.Errorf("setns %s: %w", nsPath, err)
			return
		}
		ferr := f()
		if err := unix.Setns(int(host.Fd()), unix.CLONE_NEWNET); err == nil {
			runtime.UnlockOSThread()
		} // else: stay locked, so the thread ends with this goroutine
		ch <- ferr
	}()
	return <-ch
}

// Arm starts listening on both sockets and relays what they accept as
// session name.
func (e *Endpoint) Arm(r *Relay, name string) error {
	if e.s != nil {
		return errors.New("egress: endpoint already armed")
	}
	s, err := r.NewSession(name)
	if err != nil {
		return err
	}
	for i, fd := range e.fds {
		if fd < 0 {
			s.Close()
			return errors.New("egress: endpoint closed")
		}
		err := unix.Listen(fd, 128)
		var l net.Listener
		if err == nil {
			f := os.NewFile(uintptr(fd), "egress")
			l, err = net.FileListener(f) // a dup; the original is closed next
			f.Close()
			e.fds[i] = -1
		}
		if err != nil {
			s.Close()
			return fmt.Errorf("egress: listen: %w", err)
		}
		s.Serve(l, Kind(i))
	}
	e.s = s
	return nil
}

// Close closes the sockets and everything relayed through them. Destroy
// calls it after the VM is killed and before the netns is deleted, so the
// netns has no socket left to keep it alive.
func (e *Endpoint) Close() {
	for i, fd := range e.fds {
		if fd >= 0 {
			unix.Close(fd)
			e.fds[i] = -1
		}
	}
	if e.s != nil {
		e.s.Close()
	}
}

// peerUID is the connection's SO_PEERCRED uid: for a client, that of the
// process that called listen(). From agentbox internal/broker/peer_linux.go
// (Apache-2.0, same owner).
func peerUID(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid uint32
	var serr error
	err = raw.Control(func(fd uintptr) {
		var cr *unix.Ucred
		if cr, serr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED); serr == nil {
			uid = cr.Uid
		}
	})
	if err == nil {
		err = serr
	}
	return uid, err
}

func setUserTimeout(c *net.TCPConn, d time.Duration) {
	if raw, err := c.SyscallConn(); err == nil {
		raw.Control(func(fd uintptr) {
			unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(d.Milliseconds()))
		})
	}
}
