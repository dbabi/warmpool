package main

// What the listeners and teardown-sockets checks read in /proc, on the
// warmpoold host. The parsers take the files' text, so tests feed them
// canned files.

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// sockEntry is one line of /proc/net/tcp or tcp6: its local address and
// its socket's inode.
type sockEntry struct {
	addr string
	ino  uint64
}

// listening returns the sockets in LISTEN (st 0A) of a /proc/net/tcp or
// tcp6 file.
func listening(data string) []sockEntry {
	var out []sockEntry
	for _, l := range strings.Split(data, "\n") {
		f := strings.Fields(l)
		if len(f) < 10 || f[3] != "0A" {
			continue
		}
		addr, err := hexAddr(f[1])
		ino, err2 := strconv.ParseUint(f[9], 10, 64)
		if err == nil && err2 == nil {
			out = append(out, sockEntry{addr, ino})
		}
	}
	return out
}

// hexAddr reads an address of /proc/net/tcp: the IP as 32-bit words in
// host order, then the port, in hex. x86_64 and arm64 are little-endian.
func hexAddr(s string) (string, error) {
	ipHex, portHex, ok := strings.Cut(s, ":")
	b, err := hex.DecodeString(ipHex)
	if !ok || err != nil || (len(b) != 4 && len(b) != 16) {
		return "", fmt.Errorf("bad address %q", s)
	}
	for i := 0; i < len(b); i += 4 {
		binary.BigEndian.PutUint32(b[i:], binary.LittleEndian.Uint32(b[i:]))
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return "", fmt.Errorf("bad port %q", s)
	}
	ip, _ := netip.AddrFromSlice(b)
	return netip.AddrPortFrom(ip.Unmap(), uint16(port)).String(), nil
}

// readListeners returns the listening TCP sockets of the netns that dir
// shows: /proc/<pid>/net shows its pid's netns.
func readListeners(dir string) ([]sockEntry, error) {
	var out []sockEntry
	for _, name := range []string{"tcp", "tcp6"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) && name == "tcp6" { // no IPv6
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, listening(string(b))...)
	}
	return out, nil
}

// orphans reads the TCP orphan count of a /proc/net/sockstat. The count is
// host-wide, not per netns.
func orphans(sockstat string) (int, error) {
	for _, l := range strings.Split(sockstat, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || f[0] != "TCP:" {
			continue
		}
		for i := 1; i+1 < len(f); i++ {
			if f[i] == "orphan" {
				return strconv.Atoi(f[i+1])
			}
		}
	}
	return 0, errors.New("no TCP orphan count in /proc/net/sockstat")
}

func tcpOrphans() (int, error) {
	b, err := os.ReadFile("/proc/net/sockstat")
	if err != nil {
		return 0, err
	}
	return orphans(string(b))
}

// linkInode reads the inode of a /proc link such as "socket:[123]" or
// "net:[4026531840]", whose kind is "socket" or "net".
func linkInode(l, kind string) (uint64, bool) {
	s, ok := strings.CutPrefix(l, kind+":[")
	if !ok {
		return 0, false
	}
	s, ok = strings.CutSuffix(s, "]")
	n, err := strconv.ParseUint(s, 10, 64)
	return n, ok && err == nil
}

// pids lists the processes in /proc.
func pids() []int {
	ents, _ := os.ReadDir("/proc")
	var out []int
	for _, e := range ents {
		if n, err := strconv.Atoi(e.Name()); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// fdLinks returns pid's descriptors: their numbers and what they link to.
func fdLinks(pid int) map[int]string {
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	ents, _ := os.ReadDir(dir)
	out := map[int]string{}
	for _, e := range ents {
		n, err := strconv.Atoi(e.Name())
		if l, err2 := os.Readlink(filepath.Join(dir, e.Name())); err == nil && err2 == nil {
			out[n] = l
		}
	}
	return out
}

// socketInodes returns the inodes of pid's sockets.
func socketInodes(pid int) map[uint64]bool {
	out := map[uint64]bool{}
	for _, l := range fdLinks(pid) {
		if ino, ok := linkInode(l, "socket"); ok {
			out[ino] = true
		}
	}
	return out
}

// netnsOf returns pid's netns inode.
func netnsOf(pid int) (uint64, error) {
	l, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/net", pid))
	if err != nil {
		return 0, err
	}
	ino, ok := linkInode(l, "net")
	if !ok {
		return 0, fmt.Errorf("pid %d: netns link %q", pid, l)
	}
	return ino, nil
}

// nsRefs counts, in every process, the threads in one of the netns
// inodes, and the descriptors that refer to one.
func nsRefs(inodes map[uint64]bool) (threads, fds int) {
	for _, pid := range pids() {
		tasks, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/ns/net", pid))
		for _, t := range tasks {
			if l, err := os.Readlink(t); err == nil {
				if ino, ok := linkInode(l, "net"); ok && inodes[ino] {
					threads++
				}
			}
		}
		for _, l := range fdLinks(pid) {
			if ino, ok := linkInode(l, "net"); ok && inodes[ino] {
				fds++
			}
		}
	}
	return threads, fds
}

// procName is pid's command name, as ps shows it.
func procName(pid int) string {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	return strings.TrimSpace(string(b))
}
