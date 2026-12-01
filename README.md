<p align="center"><img src="mascot/banner.png" alt="warmpool banner: Kip, a pixel-art microVM cube in a swim ring, and the warmpool wordmark" width="560"></p>

<p align="center">
  <a href="https://github.com/dbabi/warmpool/actions/workflows/ci.yml"><img src="https://github.com/dbabi/warmpool/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/dbabi/warmpool" alt="License: Apache-2.0"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/dbabi/warmpool" alt="Go version"></a>
  <img src="https://img.shields.io/badge/status-v0%2C%20nested--KVM%20numbers-orange" alt="Status: v0, numbers from nested KVM">
</p>

# warmpool

Firecracker microVM sandboxes that start from snapshots, with a warm pool of pre-restored
VMs and a userfaultfd memory handler that loads guest memory lazily.

A single Go daemon (`warmpoold`) does the following:

- builds a base template once: cold-boots the guest, waits for its agent, snapshots it, and
  records the pages a session touches first
- keeps a warm pool of microVMs restored from that snapshot, prewarmed, and either paused
  or running idle
- gives each session its own jail (chroot, uid, cgroup), network namespace and reflink
  copy-on-write rootfs
- serves guest memory through its own userfaultfd handler (or Firecracker's File backend,
  for comparison), with zero-page mapping and working-set prefetch
- tears everything down: process, uffd handler, netns, jail and cgroup, verified after
  every run

API (Unix socket `/run/warmpool/warmpool.sock`, mode 0600; optional TCP, loopback only; and,
for a scheduler across hosts, optional mutual TLS on a private address, with `-listen-tls`):

| method | path | |
|---|---|---|
| POST | `/v1/sessions` | `{"template":"base","mode":""\|"restore"\|"cold"}` → session (source `warm`/`restore`/`cold`, timed phases) |
| POST | `/v1/sessions/{id}/exec` | `{"argv":[...],"stdin":"","env":[],"timeout_ms":0}`, up to 16 MiB (`stdin_b64`, base64, instead of `stdin` for bytes that are not UTF-8) → exit code, stdout, stderr. A stream that is not UTF-8, or is over 64 KiB and would be over twice its base64 as JSON text (many control bytes such as NUL), comes as `stdout_b64`/`stderr_b64` (base64, exact bytes) instead, and its text is `""` |
| PUT / GET | `/v1/sessions/{id}/files?path=/abs/path[&mode=644]` | raw body, up to 16 MiB. `path` must be UTF-8 (else 400). `mode` is octal, 0 to 777; without it an existing regular file keeps its mode and anything else gets 0644 |
| POST | `/v1/sessions/{id}/snapshot` | `{"template":"name"}`: saves the running session as a new template |
| DELETE | `/v1/sessions/{id}` | destroy |
| GET | `/v1/sessions`, `/v1/templates`, `/v1/stats`, `/healthz` | |

```sh
S=/run/warmpool/warmpool.sock
id=$(curl -s --unix-socket $S -XPOST http://localhost/v1/sessions | jq -r .id)
curl -s --unix-socket $S -XPOST http://localhost/v1/sessions/$id/exec -d '{"argv":["uname","-a"]}'
curl -s --unix-socket $S -XDELETE http://localhost/v1/sessions/$id
```

## Results

Measured on an Apple M5 Pro (macOS 26.7.3), inside a Lima `vz` VM with **nested KVM** (4 vCPUs,
6 GiB, Ubuntu 24.04, kernel 6.8), with Firecracker v1.18.0 and the Firecracker CI guest
kernel 6.1. Guests have 1 vCPU and 256 MiB. **Ready → first exec** is the time from the
client's `POST /v1/sessions` until the result of the first `exec ["true"]` comes back,
through the real API. n = 100 per row and run. Rows ran as interleaved round-robin chunks of
10, so every row saw the same host load. Neither run had a VM crash.

- **v0**: the shipped code (commit f562fae), [`results/latency-v0/`](results/latency-v0/).
  The Mac's 1-minute load was 25-91 at chunk start, median 42. It climbed to 50-90 in rounds
  4-8, which is where cold boot and restore have their tails.
- **earlier**: the same configurations one review round earlier,
  [`results/latency-final2/`](results/latency-final2/). 1-minute load 20-86, median 36.

| path | v0 p50 | v0 p90 | v0 p99 | earlier p50 | earlier p99 |
|---|---|---|---|---|---|
| cold boot (kernel → agent) | 2726 ms | 5358 ms | 6331 ms | 2583 ms | 4048 ms |
| restore on demand, Firecracker File backend | 445 ms | 1155 ms | 1874 ms | 409 ms | 686 ms |
| restore on demand, uffd + working-set prefetch | 236 ms | 517 ms | 715 ms | 210 ms | 375 ms |
| warm pool, File backend (paused) | 598 ms | 1237 ms | 1481 ms | 515 ms | 1418 ms |
| warm pool, uffd + prefetch + prewarm (paused) | 90 ms | 251 ms | 532 ms | 274 ms | 600 ms |
| **warm pool, uffd + prefetch + prewarm, running pool, refill hold** | **57 ms** | **146 ms** | **612 ms** | **61 ms** | **119 ms** |

A last check on the final code (commit e9a7eb1, [`results/latency-v0.1/`](results/latency-v0.1/),
n = 50 per row, Mac 1-minute load 20-24): cold boot 2549 / 2859 ms (p50 / p99), restore with
uffd + prefetch 218 / 372 ms, best warm path **44 / 91 ms**.

The best configuration (`warmpoold -backend uffd -prefetch -prewarm -pool-running
-refill-delay 500ms`) gets a session to its first exec **about 45x faster than a cold boot at
p50** (57 vs 2,726 ms in v0, 61 vs 2,583 ms earlier). At p99 the factor is 10x in v0
(612 vs 6,331 ms, set by two outliers of 612 and 756 ms in rounds 5 and 7) and 34x earlier
(119 vs 4,048 ms). The paused pool was bimodal from run to run (90 vs 274 ms p50 here).
The cause was its working set, recorded without a pause, and it is fixed (#9; see caveats).
The running pool is not bimodal.

**Isolation** (8 concurrent sessions, on the v0 binary,
[`results/isolation/2026-11-30-n8-final.txt`](results/isolation/)): all 7 checks pass. No
session finds another's files or tmpfs contents, or sees another's processes. A connection
to 172.16.0.2:8080 in each session reaches only its own listener, even though every guest has
that same IP. Nothing outside a session's netns is reachable. /dev/urandom output and kernel
UUIDs differ across all clones. Each session has its own pid, uid and gid (read from
/proc), netns, cgroup and rootfs inode. Teardown leaves no jail, netns, cgroup or process
behind. With egress on, `warmpool isolation -egress` adds 7 checks, and all 14 pass against
a real agent-gateway (8 sessions, x86_64 nested KVM in CI,
[`results/isolation/2026-12-01-egress/`](results/isolation/2026-12-01-egress/)). Each
session reaches only the allowlisted host, with TLS end to end, and the model API with its
own key. Another session's key gets 403 `wrong_session`, and so does a key taken from a
saved template. A flood of denials or of slow bodies stays bounded. Destroy leaves no
socket in a session's netns, even with tunnels open.

### Memory per pooled VM

Pools of 16 in the same Lima VM (#7, [`results/memory-2026-11-30/`](results/memory-2026-11-30/),
two memory runs and one interleaved latency run, n = 100 per row):

| pool config | anonymous per VM | PSS per VM | VMs per GiB | ready → first exec p50 / p99 |
|---|---|---|---|---|
| uffd + prefetch + prewarm, running pool, refill hold (the best path above) | 8.7 MiB | 11.1 MiB | 71-83 | 43 / 158 ms |
| File backend + prewarm, running pool, refill hold | 3.1 MiB | 6.5 MiB | 118-161 | 67 / 156 ms |
| the best path + KSM (measured, then removed) | 2.2-2.4 MiB (cgroup) | 4.5-4.7 MiB | 164-297 | 799 / 3,025 ms |

uffd gives every VM its own copy of each page it touches. The File backend leaves a page in
the template file's page cache, shared by every VM of the template, until a guest writes it.
So it is the config for density (`warmpoold -backend file -prewarm -pool-running
-refill-delay 500ms`): 1.7-1.9x the VMs per GiB for about 20 ms more at p50. KSM
merged the rest, but merging dropped the stage-2 mappings that prewarm had built (439 guest
faults at claim instead of 26), and it would merge equal pages across sessions; see
DECISIONS.md. VMs per GiB is pooled VMs over the drop in MemAvailable, which varies between
runs.

### What each step bought, and how it was found

1. **Snapshot restore instead of booting** (2.6 s → 0.41 s). Restoring is cheap: jail
   2 ms, netns 5-7 ms, jailer and Firecracker spawn 12-16 ms, snapshot load 7-15 ms. What
   is left is the guest touching memory after resume.
2. **userfaultfd with working-set prefetch** (0.41 → 0.21 s). Plain uffd *lost* to the
   File backend under nesting: 1.6 s vs 0.75 s
   ([`results/latency-2026-11-29/`](results/latency-2026-11-29/)). Each fault is a round
   trip to a userspace thread on a contended L1, while File-backend faults stay in the
   kernel. Prefetching the ~2,000 pages recorded at template build time removes all but
   ~12 uffd faults per claim.
3. **Prewarm pool VMs.** KVM tracepoints showed what remained: KVM maps each page into
   the guest's stage-2 tables on first touch, about 1,650 exits per claim, even when uffd
   has already placed the page. Under nesting each exit costs ~100 µs. Prewarm resumes
   each restored pool VM, runs the warm-up commands, and pauses it, so those exits happen
   before the claim. Claim + first exec went from 1,654 to 74 stage-2 faults
   ([`results/kvm-exits/`](results/kvm-exits/)).
4. **Keep pool VMs running, not paused.** A VM that sat paused for 2 s or more spent
   103-190 ms in its first agent call; one claimed after 0.2 s spent 63-69 ms. The guest
   wakes to a clock that jumped and replays its deferred timer work: 2.5x the exits to
   Firecracker userspace, 2.7x the MMIO exits. An idle running guest does that work while
   it waits: init 8-25 ms regardless of wait
   ([`results/pause-age-2026-11-30/`](results/pause-age-2026-11-30/)).
5. **Hold refills briefly after a claim.** With prewarm on, a refill runs guest code,
   which competes with the claimed VM. Holding refills for 500 ms brought the first exec
   back from 63-99 ms to 46-60 ms
   ([`results/prewarm-refill-hold-2026-11-30/`](results/prewarm-refill-hold-2026-11-30/)).

Ideas that did not work are kept with their data. A refill hold without prewarm changed
nothing (v2). Settling the guest before the snapshot and best-of-N template selection
were both reverted ([`results/variance-2026-11-30/`](results/variance-2026-11-30/)).

### Caveats

- **Nested virtualization inflates every number.** Exits cost ~100 µs here and
  microseconds on bare metal. The ordering of the paths should hold; the absolute numbers
  are upper bounds. The bare-metal x86 runs are listed in [STATUS.md](STATUS.md).
- **Paused warm pools were bimodal per daemon run** (~75 ms or ~145-185 ms;
  [`results/variance-2026-11-30/`](results/variance-2026-11-30/)). Each template's working
  set was recorded without a pause, so every claim faulted in the timer work that the pool's
  pause deferred. A slow template took 50 to 100 more faults at about 0.57 ms each. The
  recording now pauses as a pool VM does. In a same-host A/B on x86 nested KVM, a claim's
  faults fell from 78-141 to 2-3, and its p50 by 5 to 11 ms, to within 0.8 ms across templates
  ([`results/bimodal-x86-2026-12-01/`](results/bimodal-x86-2026-12-01/)). The Mac is not
  measured again yet.
- **macOS Hypervisor.framework aborts the Lima VM under sustained nested-KVM load**
  (`VcpuStateManager::set_pstate` assertion). It killed this VM 6 times during the first
  matrix, and 6 times on 2026-11-30 at a Mac load of 40-120; it hits other nested VMs on
  this Mac too
  ([`results/hvf-crash/`](results/hvf-crash/)). The bench harness detects it, restarts
  the VM and reruns the lost chunk.

## How it works

```
POST /v1/sessions
   │
   ├─ pool hit ──► (resume if paused) ─► init (clock + 64 B entropy) ─► session
   │                 ▲
   │   pool refill (held 500 ms after a hit):
   │     reflink rootfs ─► netns + tap0 ─► jailer+firecracker ─► snapshot/load
   │       ─► prewarm: resume, run warm-up execs (maps stage-2 pages) ─► pause, or keep running idle
   │                                                    │
   │              uffd handler ◄── uffd fd + regions ───┘
   │              (prefetch the recorded working set, then serve faults:
   │               UFFDIO_COPY from a shared mmap of the memory file,
   │               UFFDIO_ZEROPAGE for zero pages)
   └─ miss ──► the same restore path, on the request
```

- **Guest**: Firecracker CI kernel 6.1, Alpine minirootfs, `warmpool-agent` as PID 1 on
  vsock port 52 (one JSON request per connection, which survives restore's vsock reset).
- **Per session**: jailer chroot `/srv/warmpool/state/jail/firecracker/<id>/root`, uid
  `30000+slot`, cgroup `warmpool/<id>` (memory.max, pids.max), netns `warmpool-<id>` with
  `tap0` 172.16.0.1/30. Every guest is 172.16.0.2. Nothing is routed out of the netns, so
  by default guests have no egress.
- **Egress** (#6, off by default; design in
  [`docs/design/egress.md`](docs/design/egress.md)): with `-egress-gateway DIR`, warmpoold
  relays two endpoints in each session's netns to that session's own sockets on
  [agent-gateway](https://github.com/dbabi/agent-gateway), whose admin socket is in DIR:
  - `172.16.0.1:18151`, an HTTPS CONNECT proxy to the `host:port` entries the gateway
    allows. A tunnel's TLS ClientHello must name its CONNECT host. The gateway refuses a
    name that resolves to an address that is not public, the host's own addresses, and the
    model vendors' hosts.
  - `172.16.0.1:18152`, the Anthropic and OpenAI APIs. The gateway sends the real key on
    each call.

  Each exec gets `HTTPS_PROXY`, `ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL` and a key minted at
  the claim. That key works only on its own session's endpoints, and no real key enters a
  guest. What does not work: DNS (the guest has no resolver; the base URLs are IP literals,
  and the gateway resolves names), UDP, ICMP past 172.16.0.1, plain HTTP to any site (the
  proxy only tunnels TLS), and programs that ignore `HTTPS_PROXY`. Domain fronting is not
  stopped: a Host header for another site inside an allowed tunnel is invisible to the
  gateway, and whether it works is the CDN's call. warmpoold refuses a gateway that lacks
  the features it needs (agent-gateway 751eca8 or later). It then adds no gateway session,
  and each egress connection gets a 503. `scripts/setup-host.sh` makes the gateway's user
  and dirs, and `scripts/gateway.sh start` runs agent-gateway at a pinned commit, as the
  tests do. Measured on x86_64 nested KVM
  ([`results/ab-egress-2026-12-01/`](results/ab-egress-2026-12-01/)): with egress on, a
  claim's first exec comes 0.43 ms later at p50 (1.16 ms on a pool miss), a small model call
  takes 0.85 ms more than from the host, and one session's tunnel moves 722 MB/s.
- **Rootfs**: `cp --reflink=always` on an XFS (reflink=1) filesystem, so the copy takes
  constant time and shares blocks until written.
- **Snapshots**: `POST /snapshot` pauses the VM, writes vmstate + memory, reflinks the disk
  while paused (memory and disk agree), then resumes.
- **Pools** (#8; all off by default):
  - `-pool` sizes the default template's pool.
  - `-pools name=n,...` gives other templates a pool each.
  - `-pool-auto` sizes every template's pool by demand: a miss raises a pool's target, and
    idle VMs and unused templates lower it, within `-pool-max` and `-pool-total`.
  - All pools share one refill cap and one refill hold.
  - `-max-vms` is one budget of microVMs for sessions and pools. A create that finds the
    budget full first takes another template's idle pool VM.
  - With `-admit-wait`, a create waits, first come first served, before it gets a 503
    with `Retry-After`.
  - `/v1/stats` reports every pool under `pools`.

Design decisions and their reasons: [DECISIONS.md](DECISIONS.md). Current state:
[STATUS.md](STATUS.md).

## Closest projects and how this differs

- **E2B infra** (Apache-2.0): production Firecracker sandboxes with snapshot restore and a
  Go uffd handler. This is the closest match and far more complete (orchestration, NBD
  rootfs, templates from Dockerfiles). warmpool is a small, single-host study: one binary,
  every phase timed, warm-pool vs on-demand restore vs cold boot and uffd vs File backend
  measured side by side, and an isolation check that runs against the live daemon.
- **Kata Containers VM templating/factory**: pre-created VM templates and a cache of VMs
  for container workloads (OCI runtime). warmpool is an API sandbox, not a container runtime.
- **firecracker-containerd**: a containerd runtime for Firecracker; it has no snapshot pool.
- **Firecracker's example uffd handlers** (Rust, in the Firecracker repo): the protocol
  reference that `internal/uffd` follows.
- **REAP (Ustiugov et al., ASPLOS '21) and FaaSnap**: record-and-prefetch of a snapshot's
  working set. warmpool's prefetch is the same idea applied to a warm pool, where the
  prefetch finishes before the VM is claimed.

## Layout

```
cmd/warmpoold        daemon (Linux)
cmd/warmpool         bench | burst | isolation | egress-bench | summarize | memprobe
cmd/warmpool-agent   guest PID 1
cmd/warmpool-scheduler  sessions across several warmpoold hosts, over mutual TLS
internal/pool        generic warm pool (fill to target, bounded refill, backoff, FIFO)
internal/service     sessions over pools + launcher interfaces, VM budget, admission
internal/sched       placement and routing across hosts
internal/egress      brokered egress: relay, gateway Registrar, session key and env (#6)
internal/api         HTTP handlers, loopback/Host checks, mutual TLS listener
internal/vm          jailer, netns, reflink, boot/restore/snapshot/destroy
internal/uffd        userfaultfd page server
internal/fc          Firecracker API client
internal/agent       guest agent (exec with a PID 1 reaper, files, clock, entropy)
scripts/             Lima VM setup, rootfs build, bench matrix, stress/probe tools
results/             raw data for every number above
```

## Running it

On an M3+ Mac (macOS 15+) or any Linux host with /dev/kvm. Inside the VM (or Linux host),
fetch the inputs once:

```sh
mkdir -p /opt/warmpool && cd /opt/warmpool
curl -sSLO https://github.com/firecracker-microvm/firecracker/releases/download/v1.18.0/firecracker-v1.18.0-aarch64.tgz
tar xzf firecracker-v1.18.0-aarch64.tgz
curl -sSL -o vmlinux https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15/aarch64/vmlinux-6.1.155
curl -sSL -o alpine.tgz https://dl-cdn.alpinelinux.org/alpine/latest-stable/releases/aarch64/alpine-minirootfs-3.24.4-aarch64.tar.gz
```

Then, from the repo on the Mac:

```sh
limactl create --name=warmpool lima/warmpool.yaml && limactl start warmpool   # Mac only
scripts/vm.sh scripts/setup-host.sh     # XFS reflink fs, firecracker+jailer, kernel
scripts/vm.sh scripts/build.sh          # binaries + base rootfs
scripts/vm.sh bin/linux/warmpoold -prefetch -prewarm -pool-running -refill-delay 500ms
                                        # builds template "base" on first start
scripts/vm.sh go test -race ./...       # unit tests; WARMPOOL_INTEGRATION=1 (and WARMPOOL_RNG=1) add the KVM tests
scripts/bench-matrix.sh results/latency-new 100 10 cold restore-uffd-ws warm-best
scripts/isolation-run.sh results/isolation/run 8
```

With `-prewarm` (and working-set recording), warmpoold runs fixed warm-up commands inside
the `-template` template. For a template saved from a session, those run in the session's
own state, with host time bounds; see DECISIONS.md, "Prewarm".

On x86_64 use the `-x86_64` release and `firecracker-ci/v1.15/x86_64/vmlinux-6.1.*`;
`setup-host.sh` picks the build that matches `uname -m`. CI's `kvm` job does exactly this on
GitHub's `ubuntu-24.04` runner (nested KVM, x86_64), with every input pinned by SHA-256
(`.github/workflows/ci.yml`), and runs the KVM integration tests as root on every pull
request.

License: Apache-2.0.
