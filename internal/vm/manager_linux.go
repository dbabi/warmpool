//go:build linux

package vm

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dbabi/warmpool/internal/agentproto"
	"github.com/dbabi/warmpool/internal/egress"
	"github.com/dbabi/warmpool/internal/fc"
	"github.com/dbabi/warmpool/internal/uffd"
	"golang.org/x/sys/unix"
)

// Backend selects how restored guest memory is populated.
type Backend string

const (
	// BackendUffd serves pages from warmpool's userfaultfd handler.
	BackendUffd Backend = "uffd"
	// BackendFile lets Firecracker mmap the memory file MAP_PRIVATE and the
	// host kernel fault pages in.
	BackendFile Backend = "file"
)

// Phase is one timed step of bringing a microVM up.
type Phase struct {
	Name string        `json:"name"`
	Dur  time.Duration `json:"ns"`
}

// Template is a snapshot that sessions restore from.
type Template struct {
	Name    string    `json:"name"`
	VCPUs   int       `json:"vcpus"`
	MemMiB  int       `json:"mem_mib"`
	Created time.Time `json:"created"`
	Source  string    `json:"source"` // "boot" or the session it came from
	// WorkingSet is the number of recorded page offsets in ws.json.
	WorkingSet int `json:"working_set_pages,omitempty"`
}

// Manager creates microVMs.
type Manager struct {
	cfg   Config
	slots *Slots
	lock  *os.File // state dir lock, held for the life of the process
}

// Machine is one running (or paused) microVM.
type Machine struct {
	ID       string
	Template string // "" for a cold boot
	Phases   []Phase

	m    *Manager
	slot int
	uid  int
	cmd  *exec.Cmd
	dead chan struct{} // closed when the Firecracker process exits
	api  *fc.Client
	uf   *uffd.Handler
	logf *os.File
	ep   *egress.Endpoint // with Config.Egress: bound at prepare, armed at the claim

	// paused is true while the vCPUs are stopped (a restore without
	// Resume, or Prewarm that paused again).
	paused atomic.Bool
	// pausedAt is when the vCPUs last stopped: at a paused load or at the
	// end of Prewarm. Resume reports the wait as the phase "paused" (#9).
	pausedAt time.Time

	destroyOnce sync.Once
	destroyErr  error
}

// NewManager checks the config, creates state directories, waits until no
// other warmpoold uses them, and removes leftovers of a previous run.
func NewManager(cfg Config) (*Manager, error) {
	cfg.Defaults()
	for _, p := range []string{cfg.Firecracker, cfg.Jailer, cfg.Kernel, cfg.BaseRootfs} {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("vm: %w", err)
		}
	}
	if !strings.Contains(filepath.Base(cfg.Firecracker), "firecracker") {
		return nil, fmt.Errorf("vm: jailer needs an exec file named *firecracker*, got %s", cfg.Firecracker)
	}
	if err := cfg.makeDirs(); err != nil {
		return nil, err
	}
	m := &Manager{cfg: cfg, slots: NewSlots(cfg.MaxVMs)}
	if err := m.setupCgroup(); err != nil {
		return nil, err
	}
	// One warmpoold per state dir. A restart that does not wait for the old
	// daemon to exit would otherwise remove its live jails as stale, and the
	// old daemon's reaper would then kill the new one's microVMs.
	lock, err := lockStateDir(filepath.Join(cfg.StateDir, "lock"))
	if err != nil {
		return nil, fmt.Errorf("vm: lock state dir: %w", err)
	}
	m.lock = lock
	jails := filepath.Dir(cfg.jailDir("x"))
	cleanupStale(jails, m.cgroupDir(), cfg.NetnsPrefix)
	if _, err := startReaper(jails, m.cgroupDir(), lock, ""); err != nil {
		lock.Close()
		return nil, fmt.Errorf("vm: start reaper: %w", err)
	}
	return m, nil
}

// Config returns the effective configuration.
func (m *Manager) Config() Config { return m.cfg }

// InUse counts live microVMs.
func (m *Manager) InUse() int { return m.slots.InUse() }

func (m *Manager) cgroupDir() string { return filepath.Join("/sys/fs/cgroup", m.cfg.CgroupName) }

func (m *Manager) setupCgroup() error {
	if err := os.MkdirAll(m.cgroupDir(), 0o755); err != nil {
		return fmt.Errorf("vm: cgroup: %w", err)
	}
	// Delegate the controllers the jailer sets limits through.
	ctl := filepath.Join(m.cgroupDir(), "cgroup.subtree_control")
	if err := os.WriteFile(ctl, []byte("+memory +pids +cpu"), 0); err != nil {
		return fmt.Errorf("vm: enable cgroup controllers: %w", err)
	}
	return nil
}

func (mc *Machine) phase(name string, start time.Time) time.Time {
	now := time.Now()
	mc.Phases = append(mc.Phases, Phase{name, now.Sub(start)})
	return now
}

// prepare allocates a slot and builds the jail and network namespace.
// The returned Machine owns those resources; Destroy releases them.
func (m *Manager) prepare(rootfsSrc string, extra map[string]string) (_ *Machine, err error) {
	slot, err := m.slots.Acquire()
	if err != nil {
		return nil, err
	}
	mc := &Machine{ID: newID(), m: m, slot: slot, uid: m.cfg.UIDBase + slot, dead: make(chan struct{})}
	defer func() {
		if err != nil {
			_ = mc.Destroy()
		}
	}()
	t := time.Now()
	root := m.cfg.chroot(mc.ID)
	if err := os.MkdirAll(root, 0o711); err != nil {
		return mc, err
	}
	// Read-only inputs are hard links (no copy); the rootfs is a reflink
	// copy, so a session's writes never reach the template.
	if err := os.Link(m.cfg.Kernel, m.cfg.hostPath(mc.ID, jailKernel)); err != nil {
		return mc, fmt.Errorf("link kernel: %w", err)
	}
	for jp, src := range extra {
		if err := os.Link(src, m.cfg.hostPath(mc.ID, jp)); err != nil {
			return mc, fmt.Errorf("link %s: %w", jp, err)
		}
	}
	rootfs := m.cfg.hostPath(mc.ID, jailRootfs)
	if out, err := exec.Command("cp", "--reflink=always", rootfsSrc, rootfs).CombinedOutput(); err != nil {
		return mc, fmt.Errorf("reflink rootfs: %v: %s", err, out)
	}
	if err := os.Chown(rootfs, mc.uid, mc.uid); err != nil {
		return mc, err
	}
	t = mc.phase("jail", t)

	ns := m.cfg.netnsName(mc.ID)
	if err := runIP(nil, "netns", "add", ns); err != nil {
		return mc, err
	}
	batch := fmt.Sprintf("link set lo up\ntuntap add dev %s mode tap user %d\nlink set %s address %s\naddr add %s/%d dev %s\nlink set %s up\n",
		TapName, mc.uid, TapName, HostMAC, HostIP, NetPrefix, TapName, TapName)
	if err := runIP([]byte(batch), "-n", ns, "-batch", "-"); err != nil {
		return mc, err
	}
	t = mc.phase("netns", t)
	if m.cfg.Egress {
		if mc.ep, err = egress.Bind("/var/run/netns/" + ns); err != nil {
			return mc, err
		}
		mc.phase("egress-bind", t)
	}
	return mc, nil
}

// Arm starts the VM's egress endpoint, relaying as gateway session name.
func (mc *Machine) Arm(r *egress.Relay, name string) error {
	if mc.ep == nil {
		return errors.New("vm: no egress endpoint (egress is off)")
	}
	t := time.Now()
	if err := mc.ep.Arm(r, name); err != nil {
		return err
	}
	mc.phase("egress", t)
	return nil
}

// spawn starts Firecracker under the jailer and waits for its API socket.
func (m *Manager) spawn(mc *Machine) error {
	t := time.Now()
	logPath := filepath.Join(m.cfg.jailDir(mc.ID), "firecracker.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	mc.logf = lf
	memMax := (m.cfg.MemMiB + 128) << 20
	args := []string{
		"--id", mc.ID,
		"--exec-file", m.cfg.Firecracker,
		"--uid", strconv.Itoa(mc.uid), "--gid", strconv.Itoa(mc.uid),
		"--chroot-base-dir", m.cfg.jailBase(),
		"--netns", "/var/run/netns/" + m.cfg.netnsName(mc.ID),
		"--cgroup-version", "2",
		"--parent-cgroup", m.cfg.CgroupName,
		"--cgroup", "memory.max=" + strconv.Itoa(memMax),
		"--cgroup", "pids.max=64",
		"--",
		"--api-sock", jailAPI,
		"--level", "Warning",
	}
	cmd := exec.Command(m.cfg.Jailer, args...)
	cmd.Stdout, cmd.Stderr = lf, lf
	// Pdeathsig covers only the jailer: the kernel clears it when the jailer
	// switches to the VM's uid to exec Firecracker. The Manager's reaper
	// kills Firecrackers that outlive warmpoold.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start jailer: %w", err)
	}
	mc.cmd = cmd
	go func() { _ = cmd.Wait(); close(mc.dead) }()

	sock := m.cfg.hostPath(mc.ID, jailAPI)
	deadline := time.Now().Add(5 * time.Second)
	// Wait for a successful connect, not just the socket file: Firecracker
	// creates the file at bind() and accepts only after listen(), so a
	// request in between fails with ECONNREFUSED.
	for {
		if c, err := net.DialTimeout("unix", sock, time.Second); err == nil {
			c.Close()
			break
		}
		select {
		case <-mc.dead:
			return fmt.Errorf("firecracker exited during startup: %s", mc.logTail())
		default:
		}
		if time.Now().After(deadline) {
			return errors.New("firecracker API socket did not accept connections")
		}
		time.Sleep(200 * time.Microsecond)
	}
	mc.api = fc.New(sock)
	mc.phase("spawn", t)
	return nil
}

func (mc *Machine) logTail() string {
	b, _ := os.ReadFile(filepath.Join(mc.m.cfg.jailDir(mc.ID), "firecracker.log"))
	if len(b) > 2000 {
		b = b[len(b)-2000:]
	}
	return string(b)
}

// Boot cold-boots a microVM from the base rootfs and waits for its agent.
func (m *Manager) Boot(ctx context.Context) (_ *Machine, err error) {
	mc, err := m.prepare(m.cfg.BaseRootfs, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = mc.Destroy()
		}
	}()
	if err := m.spawn(mc); err != nil {
		return nil, err
	}
	t := time.Now()
	steps := []func() error{
		func() error {
			return mc.api.PutMachineConfig(ctx, fc.MachineConfig{VcpuCount: m.cfg.VCPUs, MemSizeMib: m.cfg.MemMiB})
		},
		func() error {
			return mc.api.PutBootSource(ctx, fc.BootSource{KernelImagePath: jailKernel, BootArgs: m.cfg.bootArgs()})
		},
		func() error {
			return mc.api.PutDrive(ctx, fc.Drive{DriveID: "rootfs", PathOnHost: jailRootfs, IsRootDevice: true})
		},
		func() error {
			return mc.api.PutNetworkInterface(ctx, fc.NetworkInterface{IfaceID: "eth0", HostDevName: TapName, GuestMac: GuestMAC})
		},
		func() error { return mc.api.PutVsock(ctx, fc.Vsock{GuestCID: GuestCID, UdsPath: jailVsock}) },
		func() error { return mc.api.PutEntropy(ctx) },
		func() error { return mc.api.Start(ctx) },
	}
	for _, s := range steps {
		if err := s(); err != nil {
			return nil, err
		}
	}
	t = mc.phase("configure+start", t)
	if err := waitAgent(ctx, m.cfg.hostPath(mc.ID, jailVsock), time.Millisecond); err != nil {
		return nil, fmt.Errorf("%w; firecracker log: %s", err, mc.logTail())
	}
	mc.phase("agent", t)
	return mc, nil
}

// RestoreOptions tunes Restore.
type RestoreOptions struct {
	Backend Backend
	// Resume starts the vCPUs right after loading. A warm pool keeps
	// restored microVMs paused and resumes on claim.
	Resume bool
	// Prefetch eagerly copies the template's recorded working set (uffd).
	Prefetch bool
	// Record keeps the offsets of faulted pages (uffd) for RecordedPages.
	Record bool
}

// LoadTemplate reads a template's metadata.
func (m *Manager) LoadTemplate(name string) (*Template, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("vm: bad template name %q", name)
	}
	b, err := os.ReadFile(filepath.Join(m.cfg.TemplateDir(name), "meta.json"))
	if err != nil {
		return nil, err
	}
	var t Template
	return &t, json.Unmarshal(b, &t)
}

// Templates lists template names.
func (m *Manager) Templates() []Template {
	ents, _ := os.ReadDir(m.cfg.templatesDir())
	var out []Template
	for _, e := range ents {
		if t, err := m.LoadTemplate(e.Name()); err == nil {
			out = append(out, *t)
		}
	}
	return out
}

func (m *Manager) workingSet(name string) []uint64 {
	b, err := os.ReadFile(filepath.Join(m.cfg.TemplateDir(name), "ws.json"))
	if err != nil {
		return nil
	}
	var ws []uint64
	_ = json.Unmarshal(b, &ws)
	return ws
}

// Restore starts a microVM from a template snapshot.
func (m *Manager) Restore(ctx context.Context, name string, o RestoreOptions) (_ *Machine, err error) {
	if _, err := m.LoadTemplate(name); err != nil {
		return nil, fmt.Errorf("vm: template %s: %w", name, err)
	}
	dir := m.cfg.TemplateDir(name)
	extra := map[string]string{jailVMState: filepath.Join(dir, "vmstate")}
	if o.Backend == BackendFile {
		extra[jailMem] = filepath.Join(dir, "mem")
	}
	mc, err := m.prepare(filepath.Join(dir, "rootfs.ext4"), extra)
	if err != nil {
		return nil, err
	}
	mc.Template = name
	defer func() {
		if err != nil {
			_ = mc.Destroy()
		}
	}()
	backend := fc.MemoryBackend{BackendType: "File", BackendPath: jailMem}
	if o.Backend != BackendFile {
		uo := uffd.Options{Record: o.Record}
		if o.Prefetch {
			uo.Prefetch = m.workingSet(name)
		}
		sock := m.cfg.hostPath(mc.ID, jailUffd)
		mc.uf, err = uffd.Listen(sock, filepath.Join(dir, "mem"), uo)
		if err != nil {
			return nil, err
		}
		if err := os.Chown(sock, mc.uid, mc.uid); err != nil {
			return nil, err
		}
		backend = fc.MemoryBackend{BackendType: "Uffd", BackendPath: jailUffd}
	}
	if err := m.spawn(mc); err != nil {
		return nil, err
	}
	t := time.Now()
	mc.paused.Store(!o.Resume)
	if !o.Resume {
		mc.pausedAt = time.Now()
	}
	if err := mc.api.LoadSnapshot(ctx, fc.SnapshotLoad{SnapshotPath: jailVMState, MemBackend: backend, ResumeVM: o.Resume}); err != nil {
		return nil, fmt.Errorf("%w; firecracker log: %s", err, mc.logTail())
	}
	if mc.uf != nil {
		if err := mc.uf.Err(); err != nil {
			return nil, err
		}
	}
	mc.phase("load", t)
	return mc, nil
}

// Resume starts a paused microVM's vCPUs.
// It is a no-op on a running microVM (a pool VM kept running).
func (mc *Machine) Resume(ctx context.Context) error {
	if !mc.paused.Load() {
		return nil
	}
	if !mc.pausedAt.IsZero() {
		mc.phase("paused", mc.pausedAt)
	}
	t := time.Now()
	err := mc.api.Resume(ctx)
	if err == nil {
		mc.paused.Store(false)
	}
	mc.phase("resume", t)
	return err
}

// Prewarm resumes a paused microVM, runs argvs, and pauses it again. Pages
// a restored guest touches are mapped into its stage-2 page tables lazily,
// one KVM exit per page even when uffd has already placed the page in
// memory; doing that work before a VM is claimed takes it off the claim
// path. The vCPUs stop again before the VM waits in the pool.
//
// With keepRunning the vCPUs stay running afterwards. A paused guest wakes
// to a clock that jumped and runs its deferred timer work (network timers,
// writeback, vmstat) inside the claim; a running idle guest does that work
// while it waits (results/pause-age-2026-11-30).
func (mc *Machine) Prewarm(ctx context.Context, argvs [][]string, keepRunning bool) error {
	t := time.Now()
	// Resume through the API, not mc.Resume: that would record the session's
	// "resume" phase for work done before any claim.
	if mc.paused.Load() {
		if err := mc.api.Resume(ctx); err != nil {
			return err
		}
		mc.paused.Store(false)
	}
	for _, argv := range argvs {
		// TimeoutMS makes the agent kill a stuck warm-up command itself.
		if _, err := mc.Call(ctx, &agentproto.Request{Op: agentproto.OpExec, Argv: argv, TimeoutMS: 30000}); err != nil {
			return fmt.Errorf("prewarm exec %v: %w", argv, err)
		}
	}
	if !keepRunning {
		if err := mc.api.Pause(ctx); err != nil {
			return err
		}
		mc.paused.Store(true)
	}
	mc.phase("prewarm", t)
	if !keepRunning {
		mc.pausedAt = time.Now() // after the phase, so "paused" starts where "prewarm" ends
	}
	return nil
}

// Init gives the guest the current time and fresh entropy. Every clone of a
// snapshot wakes with the snapshot's clock and RNG state, so this runs
// before a session is handed out.
func (mc *Machine) Init(ctx context.Context) error {
	t := time.Now()
	ent := make([]byte, 64)
	if _, err := rand.Read(ent); err != nil {
		return err
	}
	_, err := mc.Call(ctx, &agentproto.Request{Op: agentproto.OpInit, UnixNano: time.Now().UnixNano(), Entropy: ent})
	mc.phase("init", t)
	return err
}

// Call sends one request to the guest agent.
func (mc *Machine) Call(ctx context.Context, req *agentproto.Request) (*agentproto.Response, error) {
	select {
	case <-mc.dead:
		return nil, errors.New("vm: microVM is not running")
	default:
	}
	return callAgent(ctx, mc.m.cfg.hostPath(mc.ID, jailVsock), req)
}

// UffdStats reports page fault handling, if the uffd backend is in use.
func (mc *Machine) UffdStats() *uffd.Stats {
	if mc.uf == nil {
		return nil
	}
	s := mc.uf.Stats()
	return &s
}

// RecordedPages returns faulted page offsets (RestoreOptions.Record).
func (mc *Machine) RecordedPages() []uint64 {
	if mc.uf == nil {
		return nil
	}
	return mc.uf.Recorded()
}

// Pid is the Firecracker process id.
func (mc *Machine) Pid() int {
	if mc.cmd == nil || mc.cmd.Process == nil {
		return 0
	}
	return mc.cmd.Process.Pid
}

// State asks Firecracker whether the vCPUs run ("Running", "Paused").
func (mc *Machine) State(ctx context.Context) (string, error) { return mc.api.State(ctx) }

// UID is the uid the jailed Firecracker runs as.
func (mc *Machine) UID() int { return mc.uid }

// Snapshot pauses the microVM, writes a full snapshot plus a reflink copy of
// its disk as template name, and resumes it. Memory and disk are captured
// while the vCPUs are stopped, so they agree.
// source goes into meta.json: "boot" for warmpoold's own template build,
// SessionSource for a client's snapshot of a session.
func (mc *Machine) Snapshot(ctx context.Context, name, source string) (*Template, error) {
	m := mc.m
	if !ValidName(name) {
		return nil, fmt.Errorf("vm: bad template name %q", name)
	}
	final := m.cfg.TemplateDir(name)
	if _, err := os.Stat(final); err == nil {
		return nil, fmt.Errorf("vm: template %s exists", name)
	}
	tmp, err := os.MkdirTemp(m.cfg.templatesDir(), ".tmp-"+name+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	if err := mc.api.Pause(ctx); err != nil {
		return nil, err
	}
	resumed := false
	defer func() {
		if !resumed {
			_ = mc.api.Resume(context.Background())
		}
	}()
	// Firecracker (as the jailed uid) writes into the chroot root, which
	// the jailer owns as that uid.
	if err := mc.api.CreateSnapshot(ctx, fc.SnapshotCreate{SnapshotType: "Full", SnapshotPath: jailSnapSt, MemFilePath: jailSnapMem}); err != nil {
		return nil, err
	}
	if err := cloneFromJail(m.cfg.hostPath(mc.ID, jailRootfs), filepath.Join(tmp, "rootfs.ext4")); err != nil {
		return nil, err
	}
	if err := mc.api.Resume(ctx); err != nil {
		return nil, err
	}
	resumed = true
	for src, dst := range map[string]string{jailSnapSt: "vmstate", jailSnapMem: "mem"} {
		p := m.cfg.hostPath(mc.ID, src)
		if err := cloneFromJail(p, filepath.Join(tmp, dst)); err != nil {
			return nil, err
		}
		_ = os.Remove(p) // the template has its own copy
	}
	t := &Template{Name: name, VCPUs: m.cfg.VCPUs, MemMiB: m.cfg.MemMiB, Created: time.Now().UTC(), Source: source}
	if err := writeJSON(filepath.Join(tmp, "meta.json"), t); err != nil {
		return nil, err
	}
	// Publish only what is on disk: a crash after the rename must not leave
	// a template whose files are empty (#53).
	for _, f := range []string{"rootfs.ext4", "vmstate", "mem"} {
		if err := syncFile(filepath.Join(tmp, f)); err != nil {
			return nil, err
		}
	}
	if err := syncDir(tmp); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, final); err != nil {
		return nil, err
	}
	if err := syncDir(m.cfg.templatesDir()); err != nil {
		return nil, err
	}
	return t, nil
}

// cloneFromJail reflinks a file from a jail into a new file dst that root
// creates with mode 0644. The jailed uid owns the chroot root, so its
// entries are untrusted: never follow a symlink (root would act on a host
// path), open only a regular file (a FIFO would block), and never adopt the
// jail's inode, which a jailed process may still hold open for writing and
// could truncate under the uffd handler's mapping.
func cloneFromJail(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("vm: %s is not a regular file", src)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		out.Close()
		return fmt.Errorf("vm: reflink %s: %w", src, err)
	}
	// Set explicitly so the umask cannot narrow it: restored jails read
	// vmstate and mem as their own uid.
	if err := out.Chmod(0o644); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// SaveWorkingSet stores page offsets for Prefetch restores of a template.
func (m *Manager) SaveWorkingSet(name string, offsets []uint64) error {
	t, err := m.LoadTemplate(name)
	if err != nil {
		return err
	}
	uniq := dedupKeepOrder(offsets)
	if err := writeJSON(filepath.Join(m.cfg.TemplateDir(name), "ws.json"), uniq); err != nil {
		return err
	}
	t.WorkingSet = len(uniq)
	return writeJSON(filepath.Join(m.cfg.TemplateDir(name), "meta.json"), t)
}

// DeleteTemplate removes a template. Running sessions restored from it keep
// working: their jails hold hard links and reflinks, and the uffd handler
// keeps its mapping.
func (m *Manager) DeleteTemplate(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("vm: bad template name %q", name)
	}
	dir := m.cfg.TemplateDir(name)
	if _, err := os.Stat(filepath.Join(dir, "meta.json")); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// writeJSON replaces path atomically and durably: the data is synced
// before the rename and the directory after it. Without the syncs, XFS can
// leave the renamed file empty after a crash (#53).
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(b)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncFile flushes a file's data and metadata to disk.
func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	serr := f.Sync()
	return errors.Join(serr, f.Close())
}

// syncDir flushes a directory, so the entries created or renamed in it
// survive a crash.
func syncDir(dir string) error {
	return syncFile(dir)
}

// QuarantineTemplate moves a template that exists but does not load (an
// empty meta.json after a crash, #53) aside as .broken-<name>-<time>, so
// it can be built again. It reports whether it moved one.
func (m *Manager) QuarantineTemplate(name string) (bool, error) {
	dir := m.cfg.TemplateDir(name)
	if _, err := os.Stat(dir); err != nil {
		return false, nil // nothing there
	}
	if _, err := m.LoadTemplate(name); err == nil {
		return false, nil // it loads
	}
	aside := filepath.Join(m.cfg.templatesDir(), fmt.Sprintf(".broken-%s-%d", name, time.Now().Unix()))
	if err := os.Rename(dir, aside); err != nil {
		return false, err
	}
	return true, syncDir(m.cfg.templatesDir())
}

// Destroy kills the microVM and removes its jail, netns and cgroup. A jail
// whose netns or cgroup is left stays for the next start's cleanup. It is
// idempotent and safe on a partly built Machine.
func (mc *Machine) Destroy() error {
	mc.destroyOnce.Do(func() { mc.destroyErr = mc.destroy() })
	return mc.destroyErr
}

func (mc *Machine) destroy() error {
	m := mc.m
	var errs []error
	if mc.cmd != nil && mc.cmd.Process != nil {
		_ = mc.cmd.Process.Kill()
		select {
		case <-mc.dead:
		case <-time.After(5 * time.Second):
			errs = append(errs, errors.New("firecracker did not exit"))
		}
	}
	if mc.api != nil {
		mc.api.Close()
	}
	if mc.uf != nil {
		mc.uf.Close()
	}
	if mc.logf != nil {
		_ = mc.logf.Close()
	}
	// Before the netns goes: a socket left in it would keep it alive.
	if mc.ep != nil {
		mc.ep.Close()
	}
	if err := removeJail(filepath.Dir(m.cfg.jailDir(mc.ID)), m.cgroupDir(), m.cfg.NetnsPrefix, mc.ID); err != nil {
		errs = append(errs, err)
	}
	m.slots.Release(mc.slot)
	return errors.Join(errs...)
}
