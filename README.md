<p align="center"><img src="mascot/banner.png" alt="warmpool banner: Kip, a pixel-art microVM cube in a swim ring, and the warmpool wordmark" width="560"></p>

<p align="center">
  <a href="https://github.com/dbabi/warmpool/actions/workflows/ci.yml"><img src="https://github.com/dbabi/warmpool/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/dbabi/warmpool" alt="License: Apache-2.0"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/dbabi/warmpool" alt="Go version"></a>
  <img src="https://img.shields.io/badge/status-v0%2C%20nested--KVM%20numbers-orange" alt="Status: v0, numbers from nested KVM">
</p>

# warmpool

> [!WARNING]
> **v0. Not for production use.** Every number here comes from nested KVM: a Lima VM on an
> Apple M5 Pro, or GitHub's x86_64 runners. Nothing has run on bare metal (#4). There is no
> install command, no release and no outside security review yet.

Firecracker microVM sandboxes for untrusted code, such as an AI agent's. They start from
snapshots, with a warm pool of pre-restored VMs and a userfaultfd memory handler that loads
guest memory lazily.

[Quickstart](#quickstart) · [Results](#results) · [Architecture](docs/design/ARCHITECTURE.md) ·
[Plan](docs/design/PLAN.md) · [Decisions](DECISIONS.md) · [Security](SECURITY.md)

## What is warmpool

A single Go daemon (`warmpoold`) does the following:

- builds a base template once: cold-boots the guest, waits for its agent, snapshots it, and
  records the pages a session touches first
- keeps a warm pool of microVMs restored from that snapshot, prewarmed, and either paused
  or running idle
- gives each session its own jail (chroot, uid, cgroup), network namespace and reflink
  copy-on-write rootfs
- serves guest memory through its own userfaultfd handler (or Firecracker's File backend,
  for comparison), with zero-page mapping and working-set prefetch
- tears everything down: process, uffd handler, netns, jail and cgroup. Every isolation run
  and `TestBootSnapshotRestore` check that nothing is left behind; bench runs do not check.

Clients call its HTTP API on a root-only Unix socket ([The API](#the-api)). Guests have no
network by default. With egress on, a guest reaches allowlisted hosts and the model APIs
through [agent-gateway](https://github.com/dbabi/agent-gateway), and no real key enters it
([Architecture](#architecture)).

## Status

warmpool is v0, a measured study. v0 is done ([STATUS.md](STATUS.md)), and so are pools for
several templates (#8) and brokered egress (#6). These are milestones 1 to 3 of the
[plan](docs/design/PLAN.md). The v1 work has not started, except the plan (#61). v1 is
the version other people install with one command, call from their agents, and run Python
and Node in. Every number below comes from nested KVM, and nothing has run on bare metal
(#4). warmpool has had no outside security review ([SECURITY.md](SECURITY.md)).

**Works today**, built from source and run as root, on a Linux host with KVM or in the Lima
VM on a Mac:

- Sessions over a local HTTP API: create, exec, file put and get, snapshot to a new
  template, and destroy ([The API](#the-api)).
- A pool hit reaches its first exec in 44 ms at p50 in the Lima VM, where a cold boot takes
  2,549 ms ([`results/latency-v0.1/`](results/latency-v0.1/)). On GitHub's x86_64 runners it
  takes 2.7 ms ([`results/egress-wiring-2026-12-01/`](results/egress-wiring-2026-12-01/)).
- 8 concurrent sessions pass all 7 isolation checks
  ([`results/isolation/2026-11-30-n8-final.txt`](results/isolation/2026-11-30-n8-final.txt)).
  `warmpool isolation` runs those checks, and a `listeners` check, against your own daemon.
- Warm pools for several templates, sized by demand within one VM budget
  ([`results/pools-burst-2026-11-30/`](results/pools-burst-2026-11-30/)).
- Brokered egress, off by default. Its checks pass against a real agent-gateway, on x86_64
  nested KVM in CI ([`results/isolation/2026-12-01-egress/`](results/isolation/2026-12-01-egress/)).

**Not yet:**

- An install command, releases or a systemd unit. You build from source and run the daemon
  as root (milestone 4).
- A client library or a CLI for sessions: you call the API with curl. Sessions have no
  timeout, and no route deletes a template (milestone 5).
- Python, Node or your own image in the guest. The guest is an Alpine minirootfs with
  busybox (milestone 6).
- An MCP server or SDKs for agents (milestone 7). Egress has not reached a real vendor or a
  public registry: every run used stand-ins and fake keys (milestone 8).
- Bare-metal numbers or an outside security review (milestone 9). The scheduler has run
  only against fake hosts in unit tests. Milestone 9 runs it on two hosts only if a second
  host is at hand.

### Results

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
n = 50 per row, Mac 1-minute load 20-24): cold boot 2549 / 2858 ms (p50 / p99), restore with
uffd + prefetch 218 / 371 ms, best warm path **44 / 91 ms**.

On GitHub's x86_64 runners, nested too, the best warm path took 2.7 ms at p50 and 3.2 ms at
p99 (n = 50, an Intel Xeon 6975P-C runner under KVM; arm A of
[`results/egress-wiring-2026-12-01/`](results/egress-wiring-2026-12-01/)). No x86 run
benchmarks a cold boot.

The best configuration (`warmpoold -backend uffd -prefetch -prewarm -pool-running
-refill-delay 500ms`) gets a session to its first exec 42 to 48 times faster than a cold
boot at p50 (57 vs 2,726 ms in v0, 61 vs 2,583 ms earlier). At p99 the factor is 10x in v0
(612 vs 6,331 ms, set by two outliers of 612 and 756 ms in rounds 5 and 7) and 34x earlier
(119 vs 4,048 ms). The paused pool was bimodal from run to run (90 vs 274 ms p50 here).
The cause was its working set, recorded without a pause. The fix is measured on x86 nested
KVM only (#9; see [Caveats](#caveats)). No run tested whether the running pool is bimodal:
every variance run used a paused pool. Its p50 was 43-61 ms in the four Mac runs of
warm-best, one create at a time ([`results/latency-final2/`](results/latency-final2/),
[`results/latency-v0/`](results/latency-v0/), [`results/latency-v0.1/`](results/latency-v0.1/),
[`results/memory-2026-11-30/`](results/memory-2026-11-30/)).

**Isolation** (8 concurrent sessions, on the v0 binary,
[`results/isolation/2026-11-30-n8-final.txt`](results/isolation/)): all 7 checks pass. No
session finds another's files or tmpfs contents, or sees another's processes. A connection
to 172.16.0.2:8080 in each session reaches only its own listener, even though every guest has
that same IP. The host's own IP does not answer a session, on TCP 22 or by ping. It is the
one outside address the check probes; nothing is routed out of a netns. /dev/urandom output and kernel
UUIDs differ across all clones. Each session has its own pid, uid and gid (read from
/proc), netns, cgroup and rootfs inode. Teardown leaves no jail, netns, cgroup or process
behind. Today's binary runs these 7 and a `listeners` check. With egress on,
`warmpool isolation -egress` adds 6 more, and all 14 pass against a real agent-gateway
(8 sessions, x86_64 nested KVM in CI,
[`results/isolation/2026-12-01-egress/`](results/isolation/2026-12-01-egress/)). Each
session reaches only the allowlisted host, with TLS end to end, and the model API with its
own key. Another session's key gets 403 `wrong_session`, and so does a key taken from a
saved template. Processes that were running when a template was saved keep the old
session's key in their env. In a clone, their calls get 403 `wrong_session`, or 401 once
the old session is gone, until they are restarted. New execs get the clone's own key
([`docs/design/egress.md`](docs/design/egress.md), section 6.2). A flood of denials or of
slow bodies stays bounded. Destroy leaves no socket in a session's netns, even with
tunnels open.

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

1. **Snapshot restore instead of booting** (2.6 s → 0.41 s at p50,
   [`results/latency-final2/`](results/latency-final2/)). Restoring is cheap: at p50, jail
   1.6 ms, netns 5.1-6.1 ms, jailer and Firecracker spawn 13.9-14.5 ms, snapshot load
   9.4-12.6 ms. What is left is the guest touching memory after resume.
2. **userfaultfd with working-set prefetch** (0.41 → 0.21 s, the same run). Plain uffd
   *lost* to the File backend under nesting: 1.6 s vs 0.75 s
   ([`results/latency-2026-11-29/`](results/latency-2026-11-29/)). Each fault is a round
   trip to a userspace thread on a contended L1, while File-backend faults stay in the
   kernel. Prefetching the ~2,000 pages recorded at template build time (2,025 in v2)
   removes all but ~12 uffd faults per claim
   ([`results/latency-2026-11-29-v2/`](results/latency-2026-11-29-v2/)).
3. **Prewarm pool VMs.** KVM tracepoints showed what remained: KVM maps each page into
   the guest's stage-2 tables on first touch, one exit per page, even when uffd has already
   placed the page. Under nesting each exit costs about 100 µs, by the estimate in
   DECISIONS.md ("Prewarm"); no run measures one exit's cost. Prewarm resumes each restored
   pool VM, runs the warm-up commands, and pauses it, so those exits happen before the
   claim. Claim + first exec went from 1,654 to 74 stage-2 faults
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
nothing: 203 vs 206 ms at p50
([`results/latency-2026-11-29-v2/`](results/latency-2026-11-29-v2/)). Settling the guest
before the snapshot and best-of-N template selection were both reverted
([`results/variance-2026-11-30/`](results/variance-2026-11-30/)).

### Caveats

- **Nested virtualization.** Every number here ran under nested KVM, and how much the
  nesting adds to these paths is not measured. A shell loop takes 1.2-1.6x as long in a
  guest as in the Lima VM itself, in three paired runs
  ([`results/nested-cpu/`](results/nested-cpu/)). Each stage-2 exit costs about 100 µs
  here by an estimate (DECISIONS.md, "Prewarm"); no run
  measures one exit, here or on bare metal. These caveats assume that the order of the
  paths holds on bare metal. That is not measured: the bare-metal x86 runs that
  [STATUS.md](STATUS.md) lists have not run yet (#4).
- **Paused warm pools were bimodal per daemon run** (~75 ms or ~145-185 ms;
  [`results/variance-2026-11-30/`](results/variance-2026-11-30/)). Each template's working
  set was recorded without a pause, so every claim faulted in the timer work that the pool's
  pause deferred. A slow template took 50 to 100 more faults at about 0.57 ms each. The
  recording now pauses as a pool VM does. In a same-host A/B on x86 nested KVM, a claim's
  faults fell from 78-141 to 2-3, and its p50 by 5 to 11 ms, to within 0.8 ms across templates
  ([`results/bimodal-x86-2026-12-01/`](results/bimodal-x86-2026-12-01/)). The Mac is not
  measured again yet.
- **macOS Hypervisor.framework aborts the Lima VM under sustained nested-KVM load**
  (`VcpuStateManager::set_pstate` assertion; #10). It killed this VM 6 times during the
  first matrix, whose chunks started at a Mac load of 48-145, median 109
  ([`results/latency-2026-11-29/`](results/latency-2026-11-29/),
  [`results/hvf-crash/`](results/hvf-crash/)). The load at each of those aborts was not
  recorded (#10). It killed the VM 6 times in the memory runs of 2026-11-30
  ([`results/memory-2026-11-30/`](results/memory-2026-11-30/)), 10 times in the pool burst
  runs at a load of about 18-30
  ([`results/pools-burst-2026-11-30/`](results/pools-burst-2026-11-30/)), and 11 times in
  #9's rerun on 2026-12-01, the last two at a load of 24-27
  ([`results/bimodal-2026-12-01/`](results/bimodal-2026-12-01/)). A low load does not
  prevent it. It hits other nested VMs on this Mac too. The bench harness detects it,
  restarts the VM and reruns the lost chunk.

## Why

- **An agent's code is untrusted.** Each session runs in its own Firecracker microVM, with
  its own guest kernel, under Firecracker's jailer. 8 concurrent sessions pass all 7
  isolation checks
  ([`results/isolation/2026-11-30-n8-final.txt`](results/isolation/2026-11-30-n8-final.txt)).
- **Boots stay off the request path.** A cold boot to the first exec took 2,726 ms at p50,
  and a pool hit 57 ms ([`results/latency-v0/`](results/latency-v0/), nested KVM). The pool
  restores and prewarms VMs before anyone asks for one.
- **Keys stay on the host.** With egress on, agent-gateway adds the real API key on the way
  out. A guest holds only a key that works for its own session
  ([`results/isolation/2026-12-01-egress/`](results/isolation/2026-12-01-egress/)).
- **Every step is measured.** warmpoold times each phase of a create, and every measured
  number in this README links its raw data under `results/`. Ideas that did not work stay,
  with their data.
- **Your own host.** warmpoold is one daemon on a Linux host with KVM. No hosted service
  sits behind it.

### Closest projects and how this differs

- **E2B infra** (Apache-2.0): production Firecracker sandboxes with snapshot restore and a
  Go uffd handler. This is the closest match and far more complete (orchestration, NBD
  rootfs, templates from Dockerfiles). warmpool is a small study on one host: one daemon,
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

Nothing in this repo backs these notes on other projects, and they may be out of date.

## Quickstart

There is no install command yet. Today a first session takes a Linux host with KVM, or the
Lima VM on a Mac, then `scripts/setup-host.sh`, a build from source, and the daemon run as
root. Milestone 4, "Install and operate" ([Roadmap](#roadmap)), replaces these steps with
one command, `sudo ./install.sh`, from a release. How long the steps take is not measured.

### What you need

- Linux with `/dev/kvm`, on bare metal or in a VM with nested virtualization. Only Ubuntu
  24.04 has run, on GitHub's x86_64 runners and in the Lima VM (aarch64), both nested.
- Root, and cgroup v2 with the memory, pids and cpu controllers.
- `ip`, GNU `cp` with `--reflink`, `mkfs.ext4` with `-d`, and `mkfs.xfs` (xfsprogs). The
  steps below also use `curl` and `jq`.
- Go 1.26.11 ([go.mod](go.mod)).
- Free uids from 30000 up: each microVM runs as uid 30000 + its slot.
- Room for a 16 GiB sparse XFS image (`WARMPOOL_XFS_SIZE` changes the size). `-state`,
  `-kernel` and `-rootfs` must be on that one filesystem, because templates are hard links
  and each rootfs is a reflink copy. `setup-host.sh` puts all three under `/srv/warmpool`.
- One warmpoold per host.

### On a Linux host

These steps follow CI's `kvm` job, which runs steps 2 to 4 on GitHub's `ubuntu-24.04`
runner (nested KVM, x86_64) on every pull request, then the KVM integration tests as root
([.github/workflows/ci.yml](.github/workflows/ci.yml)). That job starts no daemon. The
experiment jobs start one as root, with their own flags
([.github/workflows/experiment.yml](.github/workflows/experiment.yml)). The steps need Go
1.26.11 on your `PATH` ([go.dev/doc/install](https://go.dev/doc/install)).

1. Get the code and the packages.
   ```sh
   git clone https://github.com/dbabi/warmpool.git && cd warmpool
   sudo apt-get update && sudo apt-get install -y xfsprogs jq
   ```
2. Fetch the inputs into `/opt/warmpool`, each checked against the SHA-256 that CI pins.
   ```sh
   sudo install -d -o "$USER" /opt/warmpool && cd /opt/warmpool
   fetch() { curl -sSfL --retry 3 --retry-all-errors -o "$1" "$2" && echo "$3  $1" | sha256sum -c -; }
   fetch fc.tgz https://github.com/firecracker-microvm/firecracker/releases/download/v1.18.0/firecracker-v1.18.0-x86_64.tgz 1ac8eec866dd5eea14efecf6323e22b23eea24054545338a5b34bc5bca6623cd
   tar xzf fc.tgz
   fetch vmlinux https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15/x86_64/vmlinux-6.1.155 e20e46d0c36c55c0d1014eb20576171b3f3d922260d9f792017aeff53af3d4f2
   fetch alpine.tgz https://dl-cdn.alpinelinux.org/alpine/v3.24/releases/x86_64/alpine-minirootfs-3.24.4-x86_64.tar.gz cdaa38cb8de3537967ee5b6c9b6cd00cc962da2b018e6eea48696bb274923012
   cd -
   ```
   Each check prints `<file>: OK`. On aarch64, fetch the aarch64 files of the Mac steps
   below instead. They have no pinned hash yet.
3. Prepare the host as root. `setup-host.sh` picks the Firecracker build that matches
   `uname -m`.

   **Warning:** `setup-host.sh` changes the host. It makes a 16 GiB sparse file,
   `/var/lib/warmpool-xfs.img`, and loop-mounts it at `/srv/warmpool`. For the egress
   tests it also adds the system user `warmpool-gw`, a 1 GiB loop filesystem at
   `/var/lib/warmpool-gw`, a fake key in `/etc/warmpool-gw/anthropic.key`, and the line
   `10.255.255.1 wp-private.test` to `/etc/hosts`. The mounts do not come back after a
   reboot: run it again. Milestone 4 moves the test fixtures out.
   ```sh
   sudo scripts/setup-host.sh
   ```
   It prints `ok: reflink=1 at /srv/warmpool`.
4. Build the binaries and the base rootfs as root. `sudo` drops your `PATH`, so pass it
   on, as CI does.
   ```sh
   sudo env "PATH=$PATH" GOFLAGS=-buildvcs=false scripts/build.sh
   ```
   `build.sh` refuses to run while warmpoold runs. On a rebuild it deletes the template
   `base` if warmpoold built it from a cold boot, so the next start builds it again. It
   keeps every other template, with a warning: they hold the old agent and rootfs.
5. Start the daemon as root, in the foreground. These four flags give the measured best
   path; the binary's defaults do not ([DECISIONS.md](DECISIONS.md), "The warm pool holds
   restored microVMs").
   ```sh
   sudo bin/linux/warmpoold -prefetch -prewarm -pool-running -refill-delay 500ms
   ```

### On a Mac, in a Lima VM

`lima/warmpool.yaml` makes an Ubuntu 24.04 arm64 VM with nested virtualization, 4 vCPUs,
6 GiB of memory and a 30 GiB disk. Nested virtualization needs an M3 or later and macOS 15
or later. Only an Apple M5 Pro on macOS 26.7.3 has run it. The VM forwards no ports to the
Mac, so the API stays inside the VM. Under load, Hypervisor.framework can abort the VM (#10;
see [Caveats](#caveats)). Use the Mac to develop, and a Linux host for anything that must
stay up.

1. Install Lima and get the code.
   ```sh
   brew install lima
   git clone https://github.com/dbabi/warmpool.git && cd warmpool
   ```
2. Point the VM's mount at your clone. `lima/warmpool.yaml` mounts one fixed path, and
   `scripts/vm.sh` runs each command at the clone's own path inside the VM. Before
   `limactl create`, set `mounts[0].location` in `lima/warmpool.yaml` to the path that
   `pwd -P` prints in the clone. Milestone 4 makes the mount follow the clone.
3. Create and start the VM, then open a shell in it.
   ```sh
   limactl create --name=warmpool lima/warmpool.yaml && limactl start warmpool
   limactl shell warmpool
   ```
4. In the VM's shell, install the packages, Go and the inputs. `scripts/vm.sh` looks for Go
   at `/opt/warmpool/go`. These aarch64 downloads have no pinned SHA-256 yet; milestone 4
   adds the check.
   ```sh
   sudo apt-get update && sudo apt-get install -y xfsprogs jq
   sudo install -d -o "$USER" /opt/warmpool && cd /opt/warmpool
   curl -sSfL https://go.dev/dl/go1.26.11.linux-arm64.tar.gz | tar xz   # Go in /opt/warmpool/go
   curl -sSfLO https://github.com/firecracker-microvm/firecracker/releases/download/v1.18.0/firecracker-v1.18.0-aarch64.tgz
   tar xzf firecracker-v1.18.0-aarch64.tgz
   curl -sSfL -o vmlinux https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15/aarch64/vmlinux-6.1.155
   curl -sSfL -o alpine.tgz https://dl-cdn.alpinelinux.org/alpine/v3.24/releases/aarch64/alpine-minirootfs-3.24.4-aarch64.tar.gz
   exit
   ```
5. Back on the Mac, in the clone, prepare the VM, build, and start the daemon.
   `scripts/vm.sh` runs each command in the VM as root, and it fails while the VM is
   stopped (`limactl start warmpool` starts it). Read the warning in Linux step 3 first:
   `setup-host.sh` makes the same changes inside the VM.
   ```sh
   scripts/vm.sh scripts/setup-host.sh     # XFS reflink fs, firecracker+jailer, kernel
   scripts/vm.sh scripts/build.sh          # binaries + base rootfs
   scripts/vm.sh bin/linux/warmpoold -prefetch -prewarm -pool-running -refill-delay 500ms
                                           # builds template "base" on first start
   ```

### Your first session

On its first start, warmpoold builds template `base`: a cold boot, a snapshot, and a
recording of the guest's working set that includes a 6 s pause. Then it fills a pool of 4.
The API socket appears once the template exists. How long a first start takes is not
measured. Ctrl-C stops the daemon, and it destroys every session and pool VM on the way out.

In a second terminal, open a root shell where the daemon runs: `sudo -i` on a Linux host, or
`limactl shell warmpool sudo -i` on a Mac. The socket is root's: mode 0600, in a 0700
directory. Then:

```sh
S=/run/warmpool/warmpool.sock
curl -s --unix-socket $S http://localhost/v1/stats | jq .pool    # "ready": 4 once the pool is full
id=$(curl -s --unix-socket $S -XPOST http://localhost/v1/sessions | jq -r .id)
curl -s --unix-socket $S -XPOST http://localhost/v1/sessions/$id/exec -d '{"argv":["uname","-a"]}'
curl -s --unix-socket $S -XDELETE http://localhost/v1/sessions/$id
```

The exec prints JSON with `"exit_code":0` and the guest's `uname -a` in `stdout`. The delete
prints nothing; its status is 204. A create before the pool is full restores on demand,
which is slower ([Results](#results)).

### Tests, benchmarks and the isolation check

```sh
scripts/vm.sh go test -race ./...       # unit tests; WARMPOOL_INTEGRATION=1 (and WARMPOOL_RNG=1) add the KVM tests
scripts/bench-matrix.sh results/latency-new 100 10 cold restore-uffd-ws warm-best
scripts/isolation-run.sh results/isolation/run 8
```

These run from the Mac. `bench-matrix.sh` and `isolation-run.sh` stop a running warmpoold
and start their own. On a Linux host, `go test -race ./...` runs the unit tests, and CI's
`kvm` job shows the root command for the KVM tests
([.github/workflows/ci.yml](.github/workflows/ci.yml)). With warmpoold running, the
isolation check runs as root, as CI's experiment jobs run it
([.github/workflows/experiment.yml](.github/workflows/experiment.yml)). Put the host's own
IP address in place of `HOST_IP`:

```sh
sudo bin/linux/warmpool isolation -n 8 -host-ip HOST_IP -out results/isolation/run
```

With `-prewarm` (and working-set recording), warmpoold runs fixed warm-up commands inside
the `-template` template. For a template saved from a session, those run in the session's
own state, with host time bounds; see DECISIONS.md, "Prewarm".

## Features

### Built

| Feature | What it does |
|---|---|
| Templates | On its first start, warmpoold builds template `base`: a cold boot, a snapshot and a recording of the pages a session touches first. `POST /v1/sessions/{id}/snapshot` saves a running session as a new template. If a crash left the `-template` template broken, warmpoold moves it aside and builds it again. |
| Warm pool | Keeps microVMs restored from a template, prewarmed, and paused or running idle. A claim takes one, and a refill replaces it. A used VM is never put back. |
| Memory backends | warmpool's own userfaultfd handler maps zero pages without a copy and prefetches the recorded working set. Firecracker's File backend shares a template's pages across its VMs, for density ([Memory per pooled VM](#memory-per-pooled-vm)). |
| Isolation per session | Firecracker's jailer gives each microVM its own chroot, uid and cgroup. Each session also gets its own netns and a reflink copy of the rootfs ([Security model](#security-model)). |
| Fresh state per claim | Each claim sets the guest's clock and adds 64 random bytes with a forced reseed, so clones of one snapshot diverge ([DECISIONS.md](DECISIONS.md), "Fresh entropy and clock on every claim"). |
| Pools per template | Other templates get pools too, sized by hand or by demand, within one VM budget. With `-admit-wait`, creates wait in arrival order; by default a full create gets a 503 at once ([Architecture](#architecture)). |
| Brokered egress | Off by default. A session reaches allowlisted hosts and the model APIs through agent-gateway ([Architecture](#architecture)). |
| Isolation check | `warmpool isolation` runs 8 checks (v0's 7 plus `listeners`) with N concurrent sessions against a live daemon. `-egress` adds 6 more, 14 in all. |
| Benchmarks | `warmpool bench`, `burst`, `egress-bench`, `summarize` and `memprobe`. `scripts/bench-matrix.sh` runs interleaved matrices in the Lima VM. |
| Crash cleanup | A reaper kills a dead daemon's microVMs. A lock allows one daemon per host, and startup removes stale jails under its own state dir. |
| Several hosts (experimental) | `-listen-tls` serves the API over mutual TLS 1.3 on a private address, and `warmpool-scheduler` places sessions on hosts. It has run only against fake hosts in unit tests, and `scripts/build.sh` does not build it. |

#### The API

API (Unix socket `/run/warmpool/warmpool.sock`, mode 0600; optional TCP, loopback only; and,
for a scheduler across hosts, optional mutual TLS on a private address, with `-listen-tls`):

| method | path | |
|---|---|---|
| POST | `/v1/sessions` | `{"template":"base","mode":""\|"restore"\|"cold"}` → session (source `warm`/`restore`/`cold`, timed phases) |
| POST | `/v1/sessions/{id}/exec` | `{"argv":[...],"stdin":"","env":[],"dir":"","timeout_ms":0}`, up to 16 MiB (`stdin_b64`, base64, instead of `stdin` for bytes that are not UTF-8) → exit code, stdout, stderr. A stream that is not UTF-8, or is over 64 KiB and would be over twice its base64 as JSON text (many control bytes such as NUL), comes as `stdout_b64`/`stderr_b64` (base64, exact bytes) instead, and its text is `""`. `dir` defaults to `/`. A `timeout_ms` of 0 means the 10 min cap |
| PUT / GET | `/v1/sessions/{id}/files?path=/abs/path[&mode=644]` | raw body, up to 16 MiB. `path` must be UTF-8 (else 400). `mode` is octal, 0 to 777; without it an existing regular file keeps its mode and anything else gets 0644 |
| POST | `/v1/sessions/{id}/snapshot` | `{"template":"name"}`: saves the running session as a new template |
| DELETE | `/v1/sessions/{id}` | destroy |
| GET | `/v1/sessions`, `/v1/sessions/{id}`, `/v1/templates`, `/v1/stats`, `/healthz` | |

Exec output is cut at 8 MiB per stream, with `truncated` set
([internal/agentproto/proto.go](internal/agentproto/proto.go)). A session runs at most 2
agent calls at once, and more wait ([DECISIONS.md](DECISIONS.md), "Guest memory"). Error
bodies are JSON `{"error":...}`, except the 400 for a body that is not UTF-8 or not valid
JSON, the 403 for a foreign Host and the 413, which are plain text
([internal/api/api.go](internal/api/api.go)).

### Designed, not built

| Feature | Plan |
|---|---|
| One-command install | `sudo ./install.sh` from a signed release: a host check, upstream inputs pinned by SHA-256, systemd units that run the measured best flags, `-version` and `GET /metrics` (milestone 4). |
| Client, CLI and API reference | A public Go client, `warmpool create`, `exec`, `cp`, `ls` and `rm`, an OpenAPI spec, JSON errors with codes, session timeouts, `DELETE /v1/templates/{name}` and `-socket-group` (milestone 5). |
| Guest images | `warmpool image build` turns an OCI image into a template, so sessions run Python or Node (milestone 6). |
| Agent integrations | `warmpool mcp`, an MCP server over stdio, and Python and TypeScript SDKs with no dependencies (milestone 7). |
| Egress for real use | `install.sh --egress` with your own gateway config, a scan for the key inside sessions, and a run against a real vendor (milestone 8). |
| Release | Bare-metal benchmarks, an outside security review and a signed v1.0.0 (milestone 9). |

The plan with each milestone's issues and gate is [docs/design/PLAN.md](docs/design/PLAN.md).

## Architecture

warmpoold is one Go daemon per Linux host. It runs as root and starts each microVM through
Firecracker's jailer. Clients call it over HTTP on a Unix socket. The full design is in
[docs/design/ARCHITECTURE.md](docs/design/ARCHITECTURE.md).

### How it works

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
- **Rootfs**: `cp --reflink=always` on an XFS (reflink=1) filesystem, so the copy shares
  blocks until written. For the one image measured, the jail phase, which includes the
  copy, takes 1.5-1.9 ms at p50 ([`results/latency-v0/`](results/latency-v0/),
  [`results/latency-final2/`](results/latency-final2/)). How its time grows with the
  image's size is not measured.
- **Snapshots**: `POST /snapshot` pauses the VM, writes vmstate + memory, reflinks the disk
  while paused (memory and disk agree), then resumes.
- **Pools** (#8):
  - `-pool` sizes the default template's pool: 4 by default, and 0 turns it off.
  - `-pools name=n,...` gives other templates a pool each. It is off by default.
  - `-pool-auto` sizes every template's pool by demand: a miss raises a pool's target, and
    idle VMs and unused templates lower it, within `-pool-max` and `-pool-total`. It is
    off by default.
  - All pools share one refill cap and one refill hold.
  - `-max-vms` is one budget of microVMs for sessions and pools. A create that finds the
    budget full first takes another template's idle pool VM.
  - With `-admit-wait`, a create waits, first come first served, before it gets a 503
    with `Retry-After`. By default a full create gets the 503 at once.
  - `/v1/stats` reports every pool under `pools`.

Design decisions and their reasons: [DECISIONS.md](DECISIONS.md). Current state:
[STATUS.md](STATUS.md).

## Security model

Guests are untrusted. Whoever reaches the API is trusted: access to it is root-equivalent on
that host ([DECISIONS.md](DECISIONS.md), "Several hosts"). The rules, and what is built:

| Rule | Status |
|---|---|
| 1. Each session runs in its own microVM under Firecracker's jailer: its own chroot, uid and gid, and cgroup, plus Firecracker's seccomp filters. | Built. 8 concurrent sessions pass all 7 isolation checks ([`results/isolation/2026-11-30-n8-final.txt`](results/isolation/2026-11-30-n8-final.txt)). |
| 2. Each session has its own netns, and nothing is routed out of it. | Built. The check probes the host's own IP from each session, on TCP 22 and by ping. Other outside addresses rest on that routing ([DECISIONS.md](DECISIONS.md), "Same guest IP in every session; one netns each"). |
| 3. Clones of one snapshot share no kernel RNG state, and each gets the current clock. | Built. Each claim adds 64 random bytes, forces a reseed and sets the clock. Clones' `/dev/urandom` output and kernel UUIDs differ in every isolation run, and `TestCloneRNGWithoutInit` shows they differ even without that step ([`results/rng/`](results/rng/)). A process that was running when the template was saved keeps its own RNG state in every clone, such as Python's `random` or Node's `Math.random`. Restart such processes after a claim, or save templates with none running. No check covers this. |
| 4. The API is local by default: a root-only Unix socket, and optional TCP on loopback only. | Built. Tests refuse a foreign Host header, a cross-site POST and a non-loopback `-listen` ([internal/api/api_test.go](internal/api/api_test.go)). The TCP listener has no authentication, by design. |
| 5. Remote access needs a client certificate from one CA, over mutual TLS 1.3. | Built for the scheduler. A client with no certificate, another CA's or an expired one is refused ([internal/api/tls_test.go](internal/api/tls_test.go)). It has never run across real hosts. |
| 6. No real API key enters a guest. | Built, off by default (egress). Tested against a real agent-gateway with stand-ins and fake keys ([`results/isolation/2026-12-01-egress/`](results/isolation/2026-12-01-egress/)). A scan for the key inside sessions is planned (milestone 8). |
| 7. No session's own data is on a page that another session shares. | Built. With the File backend, VMs of one template share only pages that none of them has written. KSM was measured and removed, because it would merge equal pages across sessions. A guest can still time cache hits on shared template pages to learn which ones other VMs touch ([DECISIONS.md](DECISIONS.md), "Pooled VMs share template pages through the File backend"). |

Known limits of what is built today:

- warmpool has had no outside security review ([SECURITY.md](SECURITY.md)).
- There is no per-user or per-tenant authentication. The optional loopback TCP listener is
  open to every process on the host ([DECISIONS.md](DECISIONS.md), "API on a Unix socket").
- Sessions have no timeout. A session lives until its `DELETE` or a daemon restart, and a
  restart destroys every session.
- Every test ran under nested KVM. Nothing has run on bare metal (#4).

Report a vulnerability privately, as [SECURITY.md](SECURITY.md) says. The design is in
[docs/design/ARCHITECTURE.md](docs/design/ARCHITECTURE.md), and the egress threat model is in
[docs/design/egress.md](docs/design/egress.md), section 7.

## Roadmap

warmpool is built in milestones, in this order. Each one ends with a gate: checks that must
pass before the next one starts. [docs/design/PLAN.md](docs/design/PLAN.md) has every gate
and its evidence.

1. **Sandbox core and isolation check: done.** Snapshots, restore, a jail, netns and reflink rootfs per session, the API, and `warmpool isolation`. Tested under nested KVM only.
2. **Warm pools and claim latency: done.** The uffd handler, prewarm, a running pool, pools per template and one VM budget. #9's fix is measured on x86 only, and its Mac rerun moves to milestone 9.
3. **Brokered egress: done.** Egress through agent-gateway, off by default. One of the design's expectations missed narrowly (a pool miss's claim), and one by almost 3x (small model calls). #62 holds both, in milestone 8.
4. **Install and operate: not started, except the plan (#61).** One command, `sudo ./install.sh`, from a signed release, with systemd units and the measured best flags.
5. **Client, CLI and API reference: planned.** A public Go client, a CLI for sessions, an OpenAPI spec and session timeouts.
6. **Guest images with real runtimes: planned.** Templates from OCI images, so sessions run Python and Node.
7. **Agent integrations: planned.** An MCP server over stdio, and Python and TypeScript SDKs.
8. **Egress for real use: planned.** Your own gateway config and keys, and a run against a real vendor and the public registries.
9. **Benchmark and first release: planned.** Bare-metal x86_64 numbers, an outside security review and a signed v1.0.0.

## Contributing

Every change lands through a pull request, squash-merged on GitHub after CI passes.

1. Open an issue first, with the Task or Bug form.
2. Work on a branch named `issue-<n>-<slug>`, such as `issue-6-egress-measure`.
3. Open a pull request with the template: what changes, the tests and runs (each with its
   commit, and whether it was nested or bare metal), the `results/` path of every number
   it claims, and the risks.
4. CI must pass: lint (`gofmt`, `go vet`, `shellcheck`), `go test -race` on Linux and macOS,
   the root-only tests and the `kvm` job ([.github/workflows/ci.yml](.github/workflows/ci.yml)).
   Then the pull request is squash-merged.

A decision goes in [DECISIONS.md](DECISIONS.md), with its reason, newest last. v1's
defaults are in the plan's Defaults table. A measurement goes under `results/`, one directory per run, with its script and raw data.
Report a security problem privately ([SECURITY.md](SECURITY.md)), not in an issue.

### Code layout

```
cmd/warmpoold        daemon (Linux)
cmd/warmpool         bench | burst | isolation | egress-bench | summarize | memprobe
cmd/warmpool-agent   guest PID 1
cmd/warmpool-scheduler  sessions across several warmpoold hosts, over mutual TLS (experimental)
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
results/             raw data and scripts, one directory per run
```

## License

Apache-2.0. See [LICENSE](LICENSE).
