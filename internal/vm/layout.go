// Package vm launches and tears down Firecracker microVMs under the jailer,
// each with its own chroot, uid, cgroup, network namespace and
// copy-on-write rootfs.
package vm

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
)

// Guest network inside every session's namespace. Each session has its own
// netns, so every guest can use the same addresses; this is what lets clones
// of one snapshot share the kernel ip= configuration baked into it.
const (
	TapName   = "tap0"
	HostIP    = "172.16.0.1"
	GuestIP   = "172.16.0.2"
	NetPrefix = 30
	GuestMAC  = "06:00:ac:10:00:02"
	// HostMAC is tap0's MAC in every netns. A guest keeps the host's MAC in
	// its neighbor table, and a snapshot keeps that table, so a random MAC
	// per netns would leave clones sending to a MAC that is gone (#6).
	HostMAC  = "06:00:ac:10:00:01"
	GuestCID = 3
)

// Paths inside each jail (the chroot root).
const (
	jailKernel  = "/vmlinux"
	jailRootfs  = "/rootfs.ext4"
	jailAPI     = "/api.sock"
	jailVsock   = "/v.sock"
	jailUffd    = "/uffd.sock"
	jailVMState = "/vmstate"
	jailMem     = "/mem"
	jailSnapSt  = "/snap.vmstate"
	jailSnapMem = "/snap.mem"
)

// Config locates binaries and state.
type Config struct {
	Firecracker string // firecracker binary
	Jailer      string // jailer binary
	Kernel      string // guest kernel (uncompressed vmlinux)
	BaseRootfs  string // ext4 image with warmpool-agent as /sbin/warmpool-agent
	StateDir    string // must be on a reflink-capable fs (XFS reflink=1 or btrfs)
	UIDBase     int    // first uid/gid handed to jailed Firecrackers
	MaxVMs      int    // concurrent microVMs (also the uid range size)
	VCPUs       int
	MemMiB      int
	CgroupName  string // parent cgroup v2 directory name
	NetnsPrefix string // network namespaces are named NetnsPrefix + VM id
	BootArgs    string // extra kernel args
	// Egress binds each VM's egress endpoint in its netns at prepare
	// (docs/design/egress.md); a claim arms it. Off, nothing of it runs.
	Egress bool
}

// Defaults fills unset fields.
func (c *Config) Defaults() {
	if c.UIDBase == 0 {
		c.UIDBase = 30000
	}
	if c.MaxVMs == 0 {
		c.MaxVMs = 32
	}
	if c.VCPUs == 0 {
		c.VCPUs = 1
	}
	if c.MemMiB == 0 {
		c.MemMiB = 256
	}
	if c.CgroupName == "" {
		c.CgroupName = "warmpool"
	}
	if c.NetnsPrefix == "" {
		c.NetnsPrefix = "warmpool-"
	}
}

func (c *Config) jailBase() string     { return filepath.Join(c.StateDir, "jail") }
func (c *Config) templatesDir() string { return filepath.Join(c.StateDir, "templates") }

// makeDirs creates the jail and templates dirs, root only: jails hold
// session disks, and templates saved from sessions hold their memory. No
// other uid walks them. The jailer enters a jail as root before it drops to
// the microVM's uid, and a jail reaches its template's files through hard
// links, whose inodes stay 0644.
func (c *Config) makeDirs() error {
	for _, d := range []string{c.jailBase(), c.templatesDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		// MkdirAll keeps the mode of a dir an older run made 0711.
		if err := os.Chmod(d, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// TemplateDir is where a template's snapshot files live.
func (c *Config) TemplateDir(name string) string { return filepath.Join(c.templatesDir(), name) }

// jailDir is the jailer's per-id directory; its root/ is the chroot.
func (c *Config) jailDir(id string) string {
	return filepath.Join(c.jailBase(), filepath.Base(c.Firecracker), id)
}

func (c *Config) chroot(id string) string { return filepath.Join(c.jailDir(id), "root") }

// hostPath maps a jail path to the host.
func (c *Config) hostPath(id, jailPath string) string {
	return filepath.Join(c.chroot(id), jailPath)
}

// BootArgs is the kernel command line for a cold boot.
func (c *Config) bootArgs() string {
	args := fmt.Sprintf("console=ttyS0 reboot=k panic=1 quiet loglevel=1 init=/sbin/warmpool-agent "+
		"ip=%s::%s:255.255.255.252::eth0:off", GuestIP, HostIP)
	if c.BootArgs != "" {
		args += " " + c.BootArgs
	}
	return args
}

// WarmupCommands are what a fresh session typically runs first. They are
// used to record a template's working set and to prewarm pool VMs.
var WarmupCommands = [][]string{{"true"}, {"sh", "-c", "echo; ls / >/dev/null; cat /etc/hostname"}}

func (c *Config) netnsName(id string) string { return c.NetnsPrefix + id }

var idRe = regexp.MustCompile(`^[a-z0-9-]{1,48}$`)

// ValidName reports whether s is usable as a VM id or template name. The
// jailer allows alphanumerics and hyphens; the length leaves room for the
// netns prefix.
func ValidName(s string) bool { return idRe.MatchString(s) }

func newID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ErrNoSlots means MaxVMs microVMs are already running.
var ErrNoSlots = errors.New("vm: no free slots")

// Slots hands out small integers in [0, n), used to pick a unique uid per
// microVM so no two jailed Firecrackers share an identity.
type Slots struct {
	mu   sync.Mutex
	free []int
	used map[int]bool
}

// NewSlots returns n free slots.
func NewSlots(n int) *Slots {
	s := &Slots{used: map[int]bool{}}
	for i := n - 1; i >= 0; i-- {
		s.free = append(s.free, i)
	}
	return s
}

// Acquire takes the lowest free slot.
func (s *Slots) Acquire() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.free) == 0 {
		return 0, ErrNoSlots
	}
	i := s.free[len(s.free)-1]
	s.free = s.free[:len(s.free)-1]
	s.used[i] = true
	return i, nil
}

// Release returns a slot. Releasing a free slot panics: it would let two
// microVMs share a uid.
func (s *Slots) Release(i int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.used[i] {
		panic(fmt.Sprintf("vm: release of free slot %d", i))
	}
	delete(s.used, i)
	s.free = append(s.free, i)
}

// InUse counts acquired slots.
func (s *Slots) InUse() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.used)
}

// dedupKeepOrder drops repeated offsets, keeping first-fault order so
// prefetch loads pages in the order the guest needed them.
func dedupKeepOrder(offsets []uint64) []uint64 {
	seen := make(map[uint64]bool, len(offsets))
	out := make([]uint64, 0, len(offsets))
	for _, o := range offsets {
		if !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
	}
	return out
}

// SessionSource is the meta.json source of a client's snapshot of session
// id: "session <id> from <template>", or "session <id> from a cold boot" for
// a cold-mode session. It never equals "boot", which only warmpoold's own
// template build writes, and the spaces keep it apart from any template
// name (ValidName).
func SessionSource(id, template string) string {
	if template == "" {
		return "session " + id + " from a cold boot"
	}
	return "session " + id + " from " + template
}
