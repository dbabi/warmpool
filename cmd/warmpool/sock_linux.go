//go:build linux

package main

import (
	"errors"
	"fmt"
	"net"
	"time"

	"golang.org/x/sys/unix"
)

// peerPid is the pid of the process that listens on the Unix socket at
// path: for a client, SO_PEERCRED names the listener.
func peerPid(path string) (int, error) {
	c, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return 0, err
	}
	defer c.Close()
	raw, err := c.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int32
	var serr error
	err = raw.Control(func(fd uintptr) {
		var cr *unix.Ucred
		if cr, serr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED); serr == nil {
			pid = cr.Pid
		}
	})
	return int(pid), errors.Join(err, serr)
}

// socketsInAll counts, for every process with any, its sockets whose netns
// is one of inodes. A process that ends meanwhile is skipped. One that may
// not be inspected (an LSM such as AppArmor can deny it even to root) is
// listed in denied.
func socketsInAll(inodes map[uint64]bool) (counts map[int]int, denied []int, err error) {
	counts = map[int]int{}
	for _, pid := range pids() {
		n, err := socketsIn(pid, inodes)
		switch {
		case errors.Is(err, unix.ESRCH):
		case errors.Is(err, unix.EPERM), errors.Is(err, unix.EACCES):
			denied = append(denied, pid)
		case err != nil:
			return counts, denied, err
		case n > 0:
			counts[pid] = n
		}
	}
	return counts, denied, nil
}

// socketsIn counts pid's sockets whose netns is one of inodes. It takes a
// copy of each with pidfd_getfd (Linux 5.6) and asks the copy's netns with
// SIOCGSKNS (Linux 4.9), so it relies on no count that pid keeps.
func socketsIn(pid int, inodes map[uint64]bool) (int, error) {
	pfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return 0, fmt.Errorf("pidfd_open %d: %w", pid, err)
	}
	defer unix.Close(pfd)
	n := 0
	for target, l := range fdLinks(pid) {
		if _, ok := linkInode(l, "socket"); !ok {
			continue
		}
		fd, err := unix.PidfdGetfd(pfd, target, 0)
		if errors.Is(err, unix.EBADF) { // closed since the listing
			continue
		}
		if err != nil {
			return n, fmt.Errorf("pidfd_getfd %d/%d: %w", pid, target, err)
		}
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFSOCK { // the number was reused meanwhile
			unix.Close(fd)
			continue
		}
		ns, err := unix.IoctlRetInt(fd, unix.SIOCGSKNS)
		unix.Close(fd)
		if err != nil {
			return n, fmt.Errorf("SIOCGSKNS %d/%d: %w", pid, target, err)
		}
		if unix.Fstat(ns, &st) == nil && inodes[st.Ino] {
			n++
		}
		unix.Close(ns)
	}
	return n, nil
}
