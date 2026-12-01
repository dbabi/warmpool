# Decisions

Each entry: what was decided, and why. Newest last.

## 2026-11-29

**Shared-host rules.** The Mac also runs other projects' VMs, so warmpool keeps to these:
one VM of its own at a time (4 vCPUs, 6 GiB), started only when at least 25% of memory is
free, and stopped when not in use. Its VMs, containers and temp files are named
`warmpool*`. It never stops or kills VMs, containers or processes it did not start. Its own
listeners use 127.0.0.1:18150-18159 or Unix sockets. With egress on (#6), warmpoold also
listens on 172.16.0.1:18151 and 172.16.0.1:18152 inside each session's network namespace,
and nowhere else: only that session's guest can reach them (2026-11-30, "Egress").
`warmpool isolation -egress` (rollout step W5) will list the listeners in the host namespace
and in every session namespace. The project stays under 30 GB of disk.
Probes and tests touch only this machine and its own sandboxes, with fake credentials
and capped resource tests. Scripts refer to this as "the shared-host rule".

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
the uffd handshake, concurrently with faults. Pool VMs wait before a client claims them, so
their prefetch has finished by then. Under nested virt each fault costs about 90 µs, so
~2,000 faults are about 170 ms that prefetch takes off the claim path. With prefetch, about
12 uffd faults remain per claim (`results/latency-2026-11-29-v2`).

**The warm pool holds restored microVMs, prewarmed, and paused or running.** A claim is
Resume (if paused) plus Init (clock + entropy) plus the client's first exec. The pool is
generic (`internal/pool`), FIFO (no item ages forever), refills with bounded concurrency,
backs off exponentially on failures, and is used single-shot: a claimed VM is never
returned, because a used sandbox is dirty. The defaults stay conservative (no prewarm,
paused, no refill hold), so the behaviour matches the plain design. The measured best
configuration is `-prefetch -prewarm -pool-running -refill-delay 500ms` (README). The
three entries below explain each flag.

**Prewarm (`-prewarm`).** After prefetch, uffd saw about 12 faults per claim, yet the claim
still took 150-400 ms. KVM tracepoints (`scripts/trace-faults.sh`) showed why: KVM maps each
page into the guest's stage-2 tables on first touch, one exit per page, even when the page
is already in Firecracker's memory. A claim plus first exec made 1,654 such exits, at ~100 µs
each under nesting. Prewarm resumes each restored pool VM, runs `vm.WarmupCommands` (what
the working set was recorded with), then pauses it. Those exits happen before the claim, and
claim plus first exec fell to 74 (`results/kvm-exits/`). Cost: about 0.5 s of guest CPU per
refill, off the claim path. Init still reseeds the RNG and sets the clock at the claim.
Trust model: the warm-up commands are fixed, but they run inside the template's state. In a
template warmpoold built, that is its own image. In a template saved from a session
(`POST /v1/sessions/{id}/snapshot`, then `-template`), the session's binaries and files
decide whether `true`, `sh`, `ls` and `cat` succeed and how long they take, just as they do
for every session restored from it. The host bounds the wait: each warm-up exec gets a 30 s
agent timeout, each pool create (restore + prewarm) `CreateTimeout`, and the startup
working-set recording 2 min, after which warmpoold exits. `source` in meta.json tells a
saved template apart from warmpoold's own build (`vm.SessionSource`, #14). Templates saved
before #14 may still say `"boot"`. A client snapshot may not take the daemon's default
template name, and warmpoold warns at startup when its pool template was not built by itself
(#25): otherwise one client's saved state could become every pool VM's.

**Keep pool VMs running (`-pool-running`).** A pool VM that waited paused for 2 s or more
took 103-190 ms in its first agent call; one claimed after 0.2 s took 63-69 ms
(`results/pause-age-2026-11-30`). A resumed guest finds that its clock jumped and runs its
deferred timer work inside the claim: exits to Firecracker userspace went 22 → 54 and MMIO
exits 39 → 106 after a 5 s pause. With `-pool-running` the pool VM stays resumed after
prewarm. It idles in WFI under NO_HZ_IDLE, so its timers fire in real time while it waits,
and init takes 8-25 ms after any wait. Cost: idle vCPU threads and a few timer wakeups per
second per pooled VM, instead of zero for a paused one. Its clock is real, so there is no
jump. `vm.Machine` tracks paused/running so a claim never resumes a running VM.

**Hold refills after a hit (`-refill-delay`).** Without prewarm a refill keeps its vCPUs
paused, and holding it changed nothing (v2: p50 206 vs 203 ms). With prewarm a refill runs
guest code right after the claim and competes with the claimed VM: a 500 ms hold brought
the first exec from 63-99 ms back to 46-60 ms (`results/prewarm-refill-hold-2026-11-30`).
A miss refills at once, because the pool is empty then, and so does a hit that empties the
pool. The hold starts at the first hit of a burst and later hits do not extend it, so steady
claims cannot drain the pool by keeping the hold armed.

**Pool misses restore without prewarm, and pool creates are bounded.** A miss (empty pool)
restores a VM for the request itself (`pool.TryGet`, then `Launcher.Restore`). Running the
pool's prewarm there would put 0.5 s of warm-up execs and a pause on the request path. Each
pool create (restore + prewarm) runs under `CreateTimeout`, and each warm-up exec under a 30 s
agent timeout. The pool's own context ends only at Close, so without these a guest that
stops answering during prewarm would pin a refill worker forever. With the default
concurrency of 2, two such guests would stop all refills.

**Tried and reverted: settling before the snapshot and best-of-N templates.** Paused-pool
latency is bimodal per daemon run (~75 or ~145-185 ms). Idling the guest 2 s before the
snapshot, and building 3 candidate templates and keeping the one with the fastest trial
claims, both left the slow mode in place. Trial claims on a single VM rated every candidate
the same (`results/variance-2026-11-30`). They were reverted (3e6974b, e150cdb). The running
pool does remove the slow mode.

**Fresh entropy and clock on every claim.** All clones of one snapshot wake with the same
kernel RNG state and the snapshot's wall clock. Init writes 64 random bytes with RNDADDENTROPY
(credited), then forces a CRNG reseed with RNDRESEEDCRNG, and sets CLOCK_REALTIME before a
session is handed out. The reseed is needed: once the CRNG is initialized, credited entropy
waits for the next scheduled reseed (up to a minute on 6.1). Firecracker v1.18 also exposes
VMGenID, and the 6.1 guest reseeds on it after every restore ("crng reseeded due to virtual
machine fork"; `results/rng/`). Init does not depend on that driver being present. The
isolation check verifies that /dev/urandom output and kernel UUIDs differ across clones. The
guest also gets a virtio-rng device, so the CRNG seeds at boot without blocking getrandom.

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
request can send `stdin_b64` instead of `stdin`, and a request body that is not UTF-8 gets a
400 instead of silent corruption. So does a `\u` escape of a lone surrogate, which
encoding/json would also decode to U+FFFD, and a files `path` that is not UTF-8: two
distinct names would otherwise reach the guest as the same one (#11). Path, argv, env and
dir must be UTF-8; only stdin has an exact form. A response sends a stream as `stdout_b64` or `stderr_b64`
(base64, exact bytes), with `""` as its text, when the stream is not UTF-8, or when it is over
64 KiB and its JSON text would be over twice its base64: JSON spends 6 bytes on a control byte
(`\u0000`), so 8 MiB of NULs would be a 48 MiB string. Other UTF-8 stays text even when
escaping grows it (ANSI colour, compact JSON, newlines, tabs), so a client that reads only
`stdout` (`jq -r .stdout`) still gets that output. A stream sent as text then costs at most
6 x 64 KiB = 384 KiB of JSON up to 64 KiB, and 2.7 times its size above that (21 MiB for 8
MiB of output). No stream is sent twice; the Go client reads either form.
Neither the API nor the agent protocol escapes `<`, `>` and `&` (nothing here reaches a
browser). A JSON request body may be 16 MiB (`api.MaxJSON`, set by "Guest memory" below):
16 MiB of text stdin or 12 MiB as `stdin_b64`. On the way to the agent, stdin grows 4/3
(base64) and other strings at most 2x (U+2028 and U+2029 are always escaped, in 6 bytes), so
any accepted body fits the agent's 48 MiB message limit; `TestMaxJSONFitsAgentMessage` checks
the worst cases.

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
Configurations are compared only within one run. A run is interleaved round-robin
chunks of 10 (one chunk per configuration per round), so every configuration sees the same
mix of host load. Across runs on different days, absolute numbers moved by up to 2x.

**A macOS Hypervisor.framework crash under nested KVM is a platform bug, worked around and
documented.** The vz VM process aborts with an assertion in
`HvCore::Hypervisor::VcpuStateManager::set_pstate` (from `handle_exception_exit`) while KVM
guests run. It killed this VM 9 times, and other workflows' nested VMs too, mostly while the
Mac's load average was above 100 (`results/hvf-crash/`). Hiding BTI and PAC from the guest
(`arm64.nobti arm64.nopauth`) did not prevent it, and it also fires with cold boots only, so
it is not tied to snapshot restore. warmpool cannot fix it; the bench harness detects a dead
VM within 5 s, restarts it and reruns the lost chunk.

## 2026-11-30

**A rebuild deletes only the `base` template.** Templates hold a snapshot of the agent and
rootfs they were built from, and warmpoold reuses any template it finds. So
`scripts/build.sh` deletes `base`, warmpoold's default `-template`, when its meta.json says
`"source": "boot"`; warmpoold builds it again from the new image on its next start. Every
other template stays, with a warning that it holds the old agent and rootfs. Only
warmpoold's own build writes `"boot"`. A client's snapshot of a session writes
`session <id> from <template>`, or `session <id> from a cold boot` for a cold-mode session
(`vm.SessionSource`), so build.sh never deletes client state it cannot rebuild. Templates
saved before #14 may still say `"boot"` for a cold-mode session. A template built with
another `-template` is deleted by hand.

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
isatty(stdout)), and Enter starts it with no memory check (the shared-host rule). So
`scripts/isolation-run.sh` probes with `limactl shell --tty=false`: a stopped VM fails the
probe and gets the start that waits for 25% free memory. `scripts/vm.sh` passes
`--tty=false` too, so on a stopped VM it fails with Lima's "instance is stopped" error.
Lima still gives ssh a terminal when stdout is one, so `scripts/vm.sh bash` stays
interactive. bench-matrix.sh is unchanged: it runs limactl in the background, where stdin
is /dev/null, and Lima asks only when stdin is a terminal.

**Guest memory: at most two agent calls per session.** The agent is the guest's PID 1, and
the kernel never OOM-kills PID 1. If the agent alone fills memory, the kernel panics, the VM
resets (`panic=1`), and every later call on the session fails. So the limits come from what one
call costs the agent:
- A request costs its whole JSON line plus the decoded payload, and `bufio.ReadBytes` peaks at
  twice the line. The largest line an accepted call makes is about 23 MiB: 16 MiB of file data
  or stdin is 21.3 MiB as base64, plus at most 2 MiB of argv, env or path that escaping can
  double. So a 16 MiB put costs about 2 x 21.3 = 43 MiB live.
- Replies stream their byte fields as base64 (`agentproto.writeResponse`). So a 16 MiB get
  costs its data plus `io.ReadAll`'s copy, 2 x 16 = 32 MiB. An exec costs its stdin and its
  output buffers, at most 2 x 8 MiB (bytes.Buffer can hold up to twice that).
- Measured, peak RSS above an idle agent (the agent code in a child process on macOS, same Go
  version; `WARMPOOL_MEMPROBE=1 go test -run '^TestMemProbe$' -v ./internal/agent`): a 16 MiB
  put +44 to 60 MiB, an exec with 16 MiB of stdin +44 to 60, a 16 MiB get +36, 8+8 MiB of exec
  output +30. Before replies streamed, json.Marshal's copies made that get +101 and that output
  +105, and an exec with 32 MiB of stdin cost +120.

So a call costs up to about 60 MiB, and each session runs at most two agent calls at once
(`service.CallSlots`; the agent stops an exec whose host call ended, see below): 2 x 60 = 120
MiB, measured +101 to 119 for two 16 MiB calls at once. That is about half of the default 256
MiB guest. tmpfs gets a quarter (below). The last quarter is for the kernel, page cache and the
user's processes, which the OOM killer can kill. Further calls wait for a slot until their
request's context ends or the session is destroyed; an exec's `duration_ns` does not count that
wait. To keep every call within that cost, JSON bodies are capped at 16 MiB (was 32), and an
exec's argv, env and dir at 2 MiB together (`service.MaxArgs`). 2 MiB is also all that the
guest's execve takes: a quarter of the 8 MiB stack limit. The price: a third call on a session
waits, and two long foreground execs hold both slots, so long jobs belong in the background
(`cmd &`). Weighing calls by bytes instead would gain little, because any exec may return 16
MiB. The numbers assume `-mem 256`; smaller guests need smaller caps.

**The agent caps its heap at half the guest's RAM** (`debug.SetMemoryLimit`, sized from
sysinfo). GOGC alone lets the heap reach twice what was live at the last GC, so garbage from
one burst stacks on the next. Four back-to-back rounds of two 16 MiB calls reached +163 to 184
MiB without a limit, and +120 to 125 MiB with a 118 MiB limit (close to half of a 256 MiB
guest). The limit is soft: if more than that is really live, the cost is GC time, not a crash.
The wire format is unchanged, so existing templates keep working. Their agent runs inside the
snapshot, though, so it gets these savings only from a rebuilt image and new templates. The
same holds for the next two entries.

**The agent stops an exec when the host hangs up.** The host frees a slot when its call ends,
and a client's cancel or timeout ends it early. The agent used to run that exec to its own
timeout (10 min by default), holding its stdin and output, while the next call took the slot,
so a client that kept retrying a long exec stacked them in the guest. Now the agent reads the
connection once more after the request. The host sends nothing else, so that read returns when
the host closes the connection. Then the agent kills the exec's process group, as on a timeout,
and sends no reply. So what the guest runs matches the host's slots, within about `PipeGrace`
(200 ms) of each cancel. The price is a goroutine per call, and a thread while it runs (the
vsock fd is blocking). Puts and gets are not cut short: they end on their own, and a get
blocked on a pseudo-file such as /proc/kmsg holds no data.

**tmpfs gets a quarter of the guest's RAM.** /tmp, /dev/shm and /run had no `size=`, so each
could fill half of RAM. tmpfs pages stay until their files are deleted: there is no swap, and
the OOM killer cannot free them. So a few puts to /tmp could leave no room for two calls, and
with no user process left to kill, the kernel panics. The agent now mounts /tmp at 20%,
/dev/shm at 4% and /run at 1% of RAM (under 52, 11 and 3 MiB in a 256 MiB guest), and a full
tmpfs fails writes with ENOSPC. Large files belong on the rootfs disk. Root in the guest can
still mount a bigger tmpfs and lose its own session that way, as it can by other means.

**Agent calls end with their context, and say so.** The vsock handshake used only ctx's
deadline. A cancel (Destroy, or a client that left) did not reach a guest that never answers
the CONNECT, such as one whose uffd handler stopped, so Destroy waited out the op's whole
deadline (10 min for an exec). Now a cancel interrupts the handshake too. A call that ctx cut
short returns ctx's error (`context.DeadlineExceeded` or `context.Canceled`). That includes the
case where the conn deadline, which is ctx's, fires just before ctx's own timer. The API maps a
timeout to 504. It maps a client that went away to 499 (nginx's code), and does not log it as
an internal error. The host also treats a reply over `MaxOutput` or `MaxFile` as a protocol
error, and keeps at most 64 KiB of a reply's error text (`agentproto.MaxError`). A subverted
agent could send 48 MiB of bytes that are not UTF-8, which decode to 144 MiB of U+FFFD that
every error response would copy. The error is cut, not refused, because a real one can be long:
"not found in PATH" quotes argv[0], which may be 2 MiB, and stays a 400. So what the host keeps
of a reply, and copies and re-encodes for the API, is bounded by those caps, not by what the
guest sends; only decoding one reply is bounded by `MaxMessage` alone.

**Pooled VMs share template pages through the File backend; KSM is dropped (#7).** uffd
copies every page a guest touches into the Firecracker process, so a warm-best VM
(`-backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms`) holds 8.7 MiB of
anonymous memory that nothing shares: PSS 11.1 MiB, 71-83 VMs per GiB of MemAvailable at
`-pool 16` (`results/memory-2026-11-30/`, two runs, `-mem 256`). Two ways to share were
measured against it:
- **The File backend with a running pool** (`-backend file -prewarm -pool-running
  -refill-delay 500ms`). Firecracker maps the template file `MAP_PRIVATE`, so a page the
  guest only reads stays in the file's page cache, mapped by every VM of the template: 3.1
  MiB anonymous and PSS 6.5 MiB per VM at pool 16, 118-161 VMs per GiB. Ready to first exec
  in one interleaved run (n = 100 each): p50 62.3 ms against warm-best's 43.8 at pool 4,
  67.2 against 43.3 at pool 16; p99 124.0 against 133.1, and 156.2 against 158.2.
- **KSM** (`prctl(PR_SET_MEMORY_MERGE)` in warmpoold, which the jailer and Firecracker keep
  across exec and the jailer's setuid on kernel 6.8, plus ksmd on). It cut the anonymous memory
  charged per VM to 2.2-2.4 MiB at pool 16, for 3.3-4.8 s of ksmd CPU per pool fill. But claims got 13x
  slower: p50 567.6 and 798.6 ms, p99 about 3 s. Merging a page remaps it, and KVM drops its
  stage-2 mapping, which undoes prewarm: a claim after 20 s took 439 guest faults instead of
  26. Nor can warmpool keep a session's pages out of it. The prctl marks the whole process;
  `MADV_UNMERGEABLE` acts only on the caller's own memory, and `process_madvise` does not
  take it. So any session's page can merge with another session's equal page, and a guest
  that times its writes can learn that another session holds that content. The `-ksm` flag
  used for the measurement (6624687) is removed.

The pool flags stay off by default. warm-best stays the config for latency. The File
backend with a running pool is the config for density: 1.7-1.9x the VMs per GiB for 18-24
ms more at p50 and the same p99. VMs of one template then share only pages that none of
them has written: a write gives the writer a private copy, which is never shared again. A
guest can still time cache hits on the shared template pages (Flush+Reload) to learn which
of them other VMs touch, but no session's own data is ever on a shared page. uffd shares
nothing but the kernel's zero page. With these flags the isolation check passes all 7
checks with 8 sessions (`results/isolation/2026-11-30-n8-file-running.txt`). MemAvailable
is a noisy measure for small pools (warm-best at pool 4 dropped it by 85 and by 17 MiB in
two runs), while PSS and anonymous memory agree across runs to 0.2 MiB.

**Egress: each session's tap, relayed to agent-gateway (#6, W0; design in
`docs/design/egress.md`).** A guest reaches two endpoints on the gateway address its `ip=`
argument already gives it: 172.16.0.1:18151 (a CONNECT proxy) and 172.16.0.1:18152 (the model
API). warmpoold binds their sockets inside the session's netns at refill and calls `listen()`
at the claim, after Init. So a pool VM, and code resumed from a client's saved template, meets
a closed port, and no key exists before the claim. warmpoold copies each connection byte for
byte to the session's own Unix sockets on agent-gateway. agent-gateway runs beside it as an
unprivileged user, holds the real keys, and accepts on a session's socket only that
session's placeholder key. warmpoold parses nothing, holds no real key, and never starts the
gateway. Each connection's identity comes from the endpoint it arrived on: its netns, then a
socket path warmpoold builds from the VM id. So a key copied into a saved template does not
work from a clone. Rejected:
- vsock: it needs a TCP forwarder in the guest, so new templates, and every template a
  client saved lacks it. Firecracker also resets vsock at `POST /snapshot`, which would cut
  every tunnel.
- A route or NAT out of the netns with a filter: allowlists name hosts, CDNs share
  addresses, and the guest would need DNS and a real key.
- A broker inside warmpoold, adapted from agent-gateway: root would parse guest HTTP and TLS
  and hold the real keys.

**The listener rule gains the session endpoints.** The rule above named only 127.0.0.1 and
Unix sockets. The two endpoints are neither, so the rule now says so in writing. A socket
made in netns `warmpool-<id>` exists only there. That netns holds only lo and tap0, nothing
is routed in or out, and Lima forwards no port, so only that one guest, and root processes
that enter the netns, can reach it. That is narrower than loopback, which every process in
the Lima VM can reach. The cost is attack surface for guest code: the relay, which parses
nothing and answers only fixed refusal bytes, and agent-gateway, which parses every request
(design, sections 7.3 and 7.9). Root warmpoold dials paths in a dir that the gateway's uid
owns. So after each dial it requires `SO_PEERCRED` to be the gateway's uid, never 0;
otherwise a gateway bug could link a socket to warmpoold's own API.

**agent-gateway prerequisites are hard ones.** warmpoold registers no session with a gateway
whose `hello` lacks any of these features:
- `admin`: agent-gateway#15, amended so that the caller picks the key, which survives a
  gateway restart.
- `session_sockets`: per-session sockets that accept only their own key.
- `deny_bounds`: agent-gateway#28, plus rotation of the audit log.
- `body_shares`: agent-gateway#29.
- `own_addrs`: refuse the host's own addresses and denied prefixes.

The relay bounds connections, not requests. Without `deny_bounds` and `body_shares`, one
guest could fill the audit disk or stall every session's model calls.

**Netns work switches the thread back.** `internal/egress` runs code in a session's netns on
a locked thread. It switches that thread back to the host netns before it unlocks it.
Leaving the thread locked so that Go would end it (the design's first text) fails on the
main thread: Go parks the main thread instead of ending it, and a main thread parked in a
session's netns keeps that netns alive. That showed up in 1 of 5 `-race` runs of the
root-only test.

**Each template can have its own warm pool (#8, step 1).** `-pools name=n,name=n` gives
other templates a warm pool each. `-pool` stays the size of `-template`'s pool, so with no
`-pools` warmpoold runs exactly as before. An auto-mode create claims from its own
template's pool; a template with no pool restores on demand, as before. A `-pools`
template must exist at startup, because only a client snapshot makes one: warmpoold does
not build it. The same startup checks apply to it as to `-template`: its size must match
`-mem`, warmpoold warns when it was saved from a session, and with `-prefetch` its working
set is recorded before its pool fills. `GET /v1/stats` keeps `pool` as the default
template's pool, which the client and the scripts read, and adds `pools` with every
template's. `warmpool isolation` counts the VMs of every pool, or its teardown check would
fail once a second pool holds VMs. This step keeps fixed targets, one refill hold and
concurrency cap per pool, and a VM cap that adds up every pool. A shared refill cap and
hold, demand-driven targets and one VM budget are the next steps of #8.

**Pools share one refill cap and one hold (#8, step 2).** With `-pools`, `-pool-concurrency`
caps restores in flight across all pools, and `-refill-delay` holds every pool's refills
after a hit in any of them. So one template's refill does not run beside a VM just claimed
from another: a refill with `-prewarm` runs guest code for about 0.5 s. A pool that missed,
or whose hit emptied it, still refills at once, past the hold, until it is full again; the
one pool had that rule before. With no `-pools`, the one pool keeps its own cap and hold,
on the same code path as before. A freed slot wakes every pool, and the first to run takes
it. No pool has priority yet; the demand-driven targets of step 3 decide how much each pool
asks for.

**Pool targets can follow demand (`-pool-auto`, #8, step 3).** With `-pool-auto`, a template
gets a pool on its first auto-mode create, and every pool's target moves within bounds:
- A miss raises that template's target by one, up to `-pool-max` (default 4). So a burst of
  n creates on a template with no pool asks for min(n, 4) VMs, and steady claims that hit
  change nothing.
- A pool VM unclaimed for `-pool-idle` (default 60 s) lowers its pool's target by one, and
  that VM is destroyed.
- A template with no create for `-pool-forget` (default 10 min) falls to its floor.
- Floors are `-pool` for `-template` and the `-pools` targets; every other template's floor
  is 0. A template's ceiling is the larger of its floor and `-pool-max`.
- `-pool-total` caps all pools' targets together (default `-pool` plus `-pools` plus
  `-pool-max`), and the VM cap counts it, so pools cannot take the slots sessions need. A
  miss that would pass it raises nothing.

A new pool stays at target 0 until its template is prepared: with `-prefetch`, warmpoold
records a missing working set first, as at startup, and a create restores on demand
meanwhile. A failed preparation is retried at the next miss after a minute. The sizer
checks every quarter of the shorter of `-pool-idle` and `-pool-forget`. It decides under
the pools' lock and destroys VMs outside it, so a create never waits for a teardown.
Without `-pool-auto` nothing here runs, and the targets stay fixed. Taking another
template's idle pool VM when no slot is free, and queueing creates, are step 4.

**One VM budget, eviction, and admission in arrival order (#8, step 4).** `-max-vms` is one
budget for sessions and every pool. A session's VM, a pool VM (ready or being made) and a
create's restore each hold one unit. The default is `-max-sessions`, plus every pool's
target (or `-pool-total`), plus `-pool-concurrency`. So with none of the new flags no
create or refill ever waits for a unit, as before. warmpoold's microVM cap is one more
than the budget, because a working-set recording runs outside it.
- A create that finds no free unit first takes the oldest idle pool VM of another template.
  With `-pool-auto`, that pool's target also drops by one. A pool hit brings its own unit.
- A refill takes a unit only when one is free and no create is waiting, so creates come
  first. A refill that cannot get one returns `pool.ErrDefer`: the pool tries again in
  50 ms, without counting a failure or backing off further.
- Session places (`-max-sessions`) and units are each handed out first come, first served.
  With `-admit-wait`, a create waits up to that long in total for both, then gets
  `ErrTooMany`. With the default 0 it is refused at once, as before.
- Every full 503 (`ErrTooMany`, `vm.ErrNoSlots`) carries `Retry-After: 1`.

**Several hosts (#8, step 6; the code is #42).** A separate `warmpool-scheduler` process
places sessions on several warmpoold hosts. It serves the same session API, so a client
that talks to one warmpoold can talk to the scheduler instead.
- **Reaching warmpoold.** warmpoold's API stays local-only by default (DECISIONS.md, "API on
  a Unix socket"). For the scheduler, warmpoold can also serve the API over TLS 1.3 on a
  private address that must be given explicitly (`-listen-tls`; never `0.0.0.0`, `::` or
  a default). That listener accepts only client certificates signed by the CA given with
  `-tls-client-ca`.
- **Authentication.** Mutual TLS, a standard mechanism rather than one of our own: a client
  without a certificate from that CA never reaches the HTTP handler. The scheduler's
  certificate is root-equivalent on every host, as the Unix socket is on one, so the CA
  signs nothing else.
- **Placement.** For a create of template T, among the hosts that have T and answer:
  first a host whose pool for T has a ready VM, so it is a warm hit; else the host with the
  most free VM units of the step 4 budget; ties go to the host chosen least recently. The
  scheduler polls each host's `/v1/stats` every second. A host that fails 3 polls in a row
  is down until it answers again. Session ids carry their host, so later calls route
  without a table.
- **Not in this design.** A snapshot stays on its host, and templates are not copied
  between hosts. The scheduler is one process; running it highly available is later work.

## 2026-12-01

**The working set is recorded along a paused pool VM's claim (#9).** The recording resumed at once, then ran
Init and the warm-up commands. A pool VM instead waits paused, then wakes to a clock that jumped and runs the
timer work it deferred, and those pages were never prefetched.
- Every claim faulted them in. How many depended on the template's timer state at its snapshot: 95, 152 and
  175 faults a claim for three fresh templates on x86 nested KVM, the same in each of 5 daemon runs.
- The faults set the latency: 37 µs a fault there (r = 0.73 with `init`), and about 0.57 ms under the Mac's
  nesting (r = 0.64). That is where the Mac's ~75 vs ~145-185 ms came from.
- Settling before the snapshot and best-of-N selection could not remove it. The trial claims never paused.
- The recording now restores paused, runs Prewarm, pauses 6 s (longer than the guest's 5 s writeback timer),
  then resumes and runs Init and the warm-up commands.
- In a same-host A/B, a claim's faults fell from 78-141 to 2-3, and ready to first exec fell by 5 to 11 ms
  at p50 (95% intervals all below 0). The three templates landed within 0.8 ms of each other. A template's
  recording takes about 7 s longer, once.

Evidence: `results/bimodal-x86-2026-12-01/`. Not yet measured on the Mac (#10).
