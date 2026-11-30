# Decisions

Each entry: what was decided, and why. Newest last.

## 2026-11-29

**KVM via nested virtualization in Lima (vz).** The Mac has no /dev/kvm. A Lima VM with
`vmType: vz` and `nestedVirtualization: true` (4 vCPU, 6 GiB, `lima/warmpool.yaml`) exposes
/dev/kvm, and Firecracker v1.18.0 boots in it. Everything KVM-dependent runs there; pure-Go
logic is also tested on macOS.

**Firecracker v1.18.0 and its CI guest kernel (6.1.155, aarch64).** These are the latest
release and a kernel the Firecracker team tests. The kernel has virtio-vsock, virtio-rng,
userfaultfd and ext4 built in, so no initrd is needed.

**Guest userland: Alpine minirootfs plus a Go agent as PID 1.** The rootfs is small (29 MiB
used), boots fast and has a busybox shell for exec. The agent (`cmd/warmpool-agent`) mounts
/proc, /sys, /dev and tmpfs, reaps orphans, and serves requests on vsock port 52. There is no
init system, so nothing else runs in the guest that could perturb measurements.

**Agent protocol: one JSON request and one JSON response per vsock connection.** Snapshot
restore breaks every open vsock connection (Firecracker resets the transport), so a
connection-per-request protocol needs no reconnect logic. A connect through Firecracker's
hybrid vsock costs far less than the restore itself.

**Single reaper as PID 1.** A PID 1 must reap orphans with wait4(-1). That steals exit
statuses from os/exec, so the agent starts children with os.StartProcess and claims statuses
through one Reaper (`internal/agent/reaper.go`). One lock is held across fork and tracking in
Start, and across wait4 and recording in the reap loop. So a child is tracked before its
status can be recorded, even if it exits at once, and a pid freed by wait4 is settled before
a new child can reuse it. An untracked status is an orphan's and is dropped at once; there is
no Prune and no ticker. Keeping it would hand it to a new child that reuses the pid.

**Exec waits a short grace period for pipe EOF.** `sh -c 'cmd &'` leaves a background child
holding stdout open. Exec returns 200 ms after the main process exits even if the pipes are
still open, instead of hanging. The same grace covers the stdin write, as os/exec's WaitDelay
does, so a background job that starts reading stdin in time gets all of it. Then exec closes
its end of stdin: a job that holds stdin and never reads would otherwise pin the writer
goroutine and the request (with all of Stdin) for as long as it lives. Output that arrives
after the grace is drained to EOF and discarded, not cut off, because closing the read ends
would kill a job that writes later with SIGPIPE. So each such job keeps 2 agent fds (the
stdout and stderr read ends) and 3 goroutines (two readers and their waiter) until it closes
its copies of the pipes.

**Every microVM runs under the jailer.** Each microVM gets its own chroot, its own uid/gid
(30000 + slot), its own cgroup v2 (memory.max, pids.max) and its own network namespace, and
Firecracker's built-in seccomp filters apply. The per-session uid comes from a slot
allocator, so no two live microVMs share an identity. Releasing a free slot panics. The
integration tests' Manager uses uids from 31000, its own cgroup parent (`warmpool-test`) and
its own netns prefix (`wptest-`, `Config.NetnsPrefix`). So tests run beside a warmpoold never
share a uid with its microVMs, and a killed test's leftovers never look like the daemon's:
`warmpool isolation` counts every `warmpool-*` netns and `warmpool/*` cgroup on the host as
the daemon's. Test VMs leaked before this split keep a `warmpool/<id>` cgroup, and maybe a
`warmpool-<id>` netns, that no cleanup removes any more. That state is one-time, so there is
no migration code: reboot the Lima VM once after upgrading, or stop warmpoold and run
`rmdir /sys/fs/cgroup/warmpool/*/` and `ip netns del` on each `warmpool-*`. The state dir's
`jail/` and `templates/` are 0700, root only: a jail holds a session's disk, and a template
saved from a session holds its memory and disk. No microVM uid needs to walk them. The
jailer enters `<id>/root` as root before it switches to the microVM's uid, and a jail
reaches its template's vmstate and mem through hard links, whose inodes stay 0644. Startup
also tightens these dirs if an older run made them 0711.

**Same guest IP in every session; one netns each.** The guest's network config is baked into
the snapshot (`ip=` kernel argument), so every clone has 172.16.0.2 behind a tap0 at
172.16.0.1. Isolation comes from each Firecracker running in its own netns. Nothing is routed
out of that netns, so the guest has no egress (brokered egress is a later item).

**Copy-on-write rootfs via XFS reflink.** `/srv/warmpool` is an XFS loop filesystem with
`reflink=1`, and each session's rootfs is `cp --reflink=always` of the template disk. That
copy is constant-time and shares blocks until written. Kernel, vmstate and (for the File
backend) memory files are hard links into the jail. The alternatives cost more: dm-thin needs
a pool and device management, and overlayfs needs a guest-side union.

**Memory: userfaultfd handler written in Go (`internal/uffd`), with the File backend kept for
comparison.** The handler mmaps the snapshot memory file shared and read-only (one page cache
for all clones). It serves faults with UFFDIO_COPY, and maps all-zero pages with
UFFDIO_ZEROPAGE (no copy and no memory until written). It handles EEXIST/EAGAIN and remove
events as Firecracker's example handler documents. It can record fault order and prefetch a
recorded working set.

**Working-set prefetch.** A template's working set is recorded once: restore, init, a few
trivial execs, save the faulted page offsets. Later restores copy those pages in right after
the uffd handshake, concurrently with faults. Warm-pool VMs sit paused, so their prefetch
finishes before a client claims them. Under nested virt each fault costs about 90 µs, so
~1,900 faults are about 170 ms that prefetch takes off the claim path.

**The warm pool holds restored, paused microVMs.** A claim is Resume plus Init (clock +
entropy) plus the client's first exec. The pool is generic (`internal/pool`), FIFO (no item
ages forever), refills with bounded concurrency, backs off exponentially on failures, and is
used single-shot: a claimed VM is never returned, because a used sandbox is dirty.

**Fresh entropy and clock on every claim.** All clones of one snapshot wake with the same
kernel RNG state and the snapshot's wall clock. Init writes 64 random bytes with RNDADDENTROPY
(credited) and sets CLOCK_REALTIME before a session is handed out. The isolation check
verifies that /dev/urandom output and kernel UUIDs differ across clones. The guest also gets a
virtio-rng device, so the CRNG seeds at boot without blocking getrandom.

**API on a Unix socket by default (0600, root), optional TCP on loopback only.** The daemon
refuses a non-loopback `-listen`. The handler also rejects requests whose Host header is not a
loopback name, which blocks DNS rebinding against the TCP listener, and cross-site browser
requests (`http.CrossOriginProtection`, by Sec-Fetch-Site or Origin), which blocks a page that
POSTs to 127.0.0.1 directly. No authentication beyond socket permissions: the API is
local-only by design, the same model as the Docker socket. So the TCP listener is open to
every process in the VM, and `lima/warmpool.yaml` forwards nothing from this VM to the Mac
(TCP or UDP). One daemon runs per host: warmpoold holds an flock on
`/run/warmpool/warmpoold.lock`, so a second one waits instead of killing the first one's
microVMs in its startup cleanup or taking over its socket. The lock is host-wide, not per
`-state`, because what two daemons would collide on is host-wide: the uids (30000 + slot),
the `warmpool` cgroup and the default socket.

**Exec I/O is byte-exact.** Exec stdin, stdout and stderr are JSON strings, which keeps curl
use simple, but encoding/json silently replaces bytes that are not UTF-8 with U+FFFD. So a
request can send `stdin_b64` instead of `stdin`, and a response adds `stdout_b64` or
`stderr_b64` (base64, exact bytes) for a stream that is not valid UTF-8. The Go client uses
them. A JSON request body may be 32 MiB (`api.MaxJSON`), separate from the 16 MiB file cap:
that is 32 MiB of text stdin or 24 MiB as `stdin_b64`, and base64 on the way to the agent
(4/3) still fits its 48 MiB message limit.

**Host-side tools shell out to `ip` and `cp`.** Netns and tap setup runs `ip -batch` (two
execs per VM), and reflink uses `cp --reflink=always`. This avoids a netlink dependency for
a few ms per VM, a cost the warm pool hides.

**A reaper kills a dead warmpoold's microVMs, a lock allows one warmpoold per state dir, and
startup removes stale jails.** Pdeathsig covers only the jailer: the kernel clears it when
the jailer switches to the VM's uid to exec Firecracker. So each Manager starts a reaper
process (`internal/vm/reaper.go`, not the guest's PID 1 reaper). It waits for EOF on a pipe
whose write end only warmpoold holds. However warmpoold exits, the kernel closes that end,
and the reaper writes `cgroup.kill` for every jail under the state dir. warmpoold takes an
exclusive flock on `<state>/lock`; the reaper inherits it and keeps it until its kills are
done.
A restarted warmpoold waits for that lock. So the old reaper never sees the new daemon's
jails, the new daemon never removes the old one's live jails as stale, and the old daemon's
shutdown cannot remove the new one's API socket. The scripts restart with `pkill; sleep 1`
and do not wait for the old daemon; the lock makes that safe. With the lock held, startup
removes the jails left under its own state dir, each with its `warmpool-<id>` netns and its
cgroup. It acts only on ids it finds under its jail dir, never on every `warmpool-*` netns:
netns names and cgroups are host-wide, and another Manager with its own state dir (an
integration test's) may own the rest. So the jail dir is the record that a state dir owns an
id. prepare creates it before the netns, and the jailer creates the cgroup after it. Destroy
and startup cleanup remove it last: they delete the netns, then the cgroup (retrying for
about 100 ms while killed tasks finish exiting), and keep the jail dir if either is left, so
the next start tries again.

**Measure under the shared host's load, and record it.** The Mac runs other workflows' VMs.
An early probe showed a 6x guest slowdown that was entirely host contention (load average 75+
on 18 cores). Every benchmark records the Mac's load average before and after
(`scripts/bench-matrix.sh`), and results are labeled as nested-virt numbers.

**A macOS Hypervisor.framework crash under nested KVM is a platform bug, worked around and
documented.** The vz VM process aborts with an assertion in
`HvCore::Hypervisor::VcpuStateManager::set_pstate` (from `handle_exception_exit`) while KVM
guests run. It hit this VM three times and other workflows' nested VMs too
(`results/hvf-crash/`). Hypothesis: an L2 exception taken with a PSTATE bit that Apple's
virtual-EL2 emulation rejects (BTYPE from BTI is the leading suspect). Experiment: boot guests
with `arm64.nobti arm64.nopauth` and compare crash-free time under the same stress
(`scripts/hvf-stress.sh`).

## 2026-11-30

**A rebuild deletes only the `base` template.** Templates hold a snapshot of the agent and
rootfs they were built from, and warmpoold reuses any template it finds. So
`scripts/build.sh` deletes `base`, warmpoold's default `-template`, when its meta.json says
`"source": "boot"`; warmpoold builds it again from the new image on its next start. Every
other template stays, with a warning that it holds the old agent and rootfs. The source
field cannot tell warmpoold's own builds from a client's state: a client's snapshot of a
cold-mode session also says `"boot"`, and that state cannot be rebuilt. A template built
with another `-template` is deleted by hand.

**Bench chunks record their template, and an out dir holds one template.** Rebuilding
`base` from the same binaries gives a new snapshot, and claim latency differs between such
snapshots by up to 2x (`results/template-variance-2026-11-30`: ready p50 184, 100 and
107 ms). So once warmpoold has started, `scripts/bench-matrix.sh` writes the template's
`created` time from meta.json into `chunk-k.env`. If it differs from that of any finished
chunk 0 in the out dir, of any configuration, it stops the daemon and exits before the
bench. Comparing only with the configuration's own chunk 0 missed a configuration's first
chunk, and configurations in one out dir are compared with each other. Cold chunks are
checked too: build.sh rebuilds the rootfs and `base` together. Out dirs from before this
check have no template line, so no chunk can be added to them. `-prefetch` chunks also
record `working_set_pages`, and they compare it with each other. No other configuration
reads the working set, and warmpoold records a missing one (left by a daemon that died
after publishing the template) only with `-prefetch`. So for the other configurations a
new count is still the same snapshot, and comparing it would stop valid runs.

**Scripts never let Lima start the VM.** From a terminal, `limactl shell` on a stopped
instance asks "Do you want to start the instance now?" (Lima 2.3.0: `--tty` defaults to
isatty(stdout)), and Enter starts it with no memory check (BRIEF rule 3). So
`scripts/isolation-run.sh` probes with `limactl shell --tty=false`: a stopped VM fails the
probe and gets the start that waits for 25% free memory. `scripts/vm.sh` passes
`--tty=false` too, so on a stopped VM it fails with Lima's "instance is stopped" error.
Lima still gives ssh a terminal when stdout is one, so `scripts/vm.sh bash` stays
interactive. bench-matrix.sh is unchanged: it runs limactl in the background, where stdin
is /dev/null, and Lima asks only when stdin is a terminal.
