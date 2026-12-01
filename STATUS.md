# Status

Updated 2026-12-01 MST. v0 is done. Published at https://github.com/dbabi/warmpool; changes land
through squash-merged pull requests.

## v0 done criteria
- **Restore-to-first-exec p50 and p99 vs cold boot, raw data in `results/`:** yes.
  `results/latency-v0/` (shipped code, n = 100 per path, interleaved) and
  `results/latency-final2/`. Best path: 57 ms p50 vs 2,726 ms cold. README has the table and
  the caveats.
- **N concurrent sessions isolated (files, processes, network):** yes. 8 sessions, all 7
  checks pass on the final binary (`results/isolation/2026-11-30-n8-final.txt`).
- **Tests cover the pool logic:** yes (`internal/pool`: fill, FIFO, concurrency cap,
  backoff, refill hold, TryGet, Close, no leaks under concurrent Get).
- **README.md has the numbers:** yes.

## Works (verified)
- **Pools across templates (#8):** `-pools` gives other templates their own pool, and
  `-pool-auto` sizes every pool by demand within `-pool-max` and `-pool-total`. All pools
  share one refill cap and one refill hold. `-max-vms` is one VM budget for sessions and
  pools; a create first takes another template's idle pool VM, and with `-admit-wait`
  creates are admitted first come, first served. Every full 503 carries `Retry-After`. On a
  two-template burst, demand sizing took the second template from 0 to 16 of 20 warm hits
  (`results/pools-burst-2026-11-30/`). An adversarial review of this code found 15
  defects, all fixed (#46, #48, #50).
- **Several hosts (#42):** warmpoold has an opt-in mutual-TLS listener on a private
  address (`-listen-tls`), and `warmpool-scheduler` places sessions on hosts (warm hits
  first, then free VMs) and routes by the host in the session id. Unit-tested with fake
  hosts and a minted CA; not run across real hosts.
- **Egress (#6), built and measured:** the design is decided (`docs/design/egress.md`); tap0 has
  the same MAC in every netns (W1); `internal/egress`, the relay data path, is built and
  tested as root in scratch netns but not wired in (W2). Its Registrar, which keeps the
  gateway's sessions in sync over the admin socket, and the session key and env are
  unit-tested against a fake admin socket that speaks agent-gateway#15's wire format (W2b).
  warmpoold wires them in behind `-egress-gateway` (W3): each VM's endpoint is bound at
  refill and armed at the claim, each session gets a fresh key and its env, and
  `/v1/stats` has an `egress` block. It is off by default. KVM tests run real guests through
  the relay to a fake gateway (W4): 8 MiB each way intact, no listener before the claim,
  nothing left in a destroyed netns over 51 cycles, and a tunnel kept across a snapshot.
  With egress on, `warmpool isolation -egress` passes every check against a real
  agent-gateway at a pinned commit (W5, `results/isolation/2026-12-01-egress/`, on x86_64
  nested KVM in CI). Each of 8 sessions reaches only its allowlisted host, with TLS end to
  end. Another session's key gets 403 `wrong_session`, and so does a key taken from a saved
  template. A flood stays bounded, and nothing is left behind at Destroy. W6 measured the
  design's section 10 on x86_64 nested KVM in CI (`results/ab-egress-2026-12-01/`). Egress
  itself takes 27-47 µs at p50 on the claim path, but with it a claim's first exec comes
  0.43 ms later at p50 on a pool hit and 1.16 ms later on a pool miss. The pool miss
  narrowly fails the design's gate: the interval of C − B is [+0.397, +2.159] ms, over 2 ms.
  A small model call takes 0.85 ms more from the guest than from the host, against the
  0.1-0.3 ms expected. One session's tunnel moves 722 MB/s, and 4 or 8 together about
  1 GB/s, which is what the runner's 4 vCPUs allow. A snapshot stalls a tunnel only for its
  pause. Without W1, all 20 clones of a template waited 30 s for the host's first answer;
  with it, none waited. The two misses are follow-ups, and so are two fixes to the bench:
  10.3's tap-plus-relay baseline must run the same probe as the full path, and 10.2's first
  call needs a client that does not half-close. The Lima runs wait for #10.
- Memory per pooled VM is measured (#7, `results/memory-2026-11-30/`): uffd 8.7 MiB of
  private memory per VM, the File backend with a running pool 3.1 MiB at 1.7-1.9x the VMs
  per GiB for ~20 ms more at p50. KSM was measured and removed (DECISIONS.md).
- Nested KVM in the Lima VM (vz, nestedVirtualization); Firecracker v1.18.0 with the jailer;
  CI guest kernel 6.1.
- warmpoold API (Unix socket 0600; optional TCP is loopback-only): create, exec, file
  put/get, snapshot (session → new template), destroy, plus list, stats and templates.
- Template build (cold boot → snapshot → recorded working set); restore via a userfaultfd
  handler (zero pages, prefetch) or the File backend; prewarm; paused or running warm pool;
  refill hold; reflink CoW rootfs; per-session jail, uid, cgroup and netns; teardown with
  leak checks; a reaper that kills a dead daemon's microVMs.
- The live Lima instance forwards no ports to the Mac (`limactl edit` applied the
  `lima/warmpool.yaml` rule; checked in `~/.lima/warmpool/lima.yaml`).
- Tests: `go test -race ./...` on macOS and in the VM (uffd runs against the real kernel,
  600 consecutive runs clean). KVM integration tests (`WARMPOOL_INTEGRATION=1`, plus
  `WARMPOOL_RNG=1` for the RNG test): boot, snapshot, restore (both backends), prewarm
  paused or running (Firecracker's own state checked), RNG divergence of clones. They run
  in the Lima VM (aarch64) and in CI's `kvm` job on GitHub's x86_64 runner (nested KVM);
  CI also runs lint, race tests on Linux and macOS, and the root-only uffd tests.
- Three adversarial review rounds (108 + 45 + 47 agents): 31 + 11 + 14 confirmed
  findings, all fixed or answered (DECISIONS.md, commit log).

## Known issues / degraded
- **macOS Hypervisor.framework aborts the Lima VM under nested KVM at high host load**
  (`VcpuStateManager::set_pstate`). It killed this VM 9 times on 2026-11-29 (Mac load
  > 100), 0 times in the next 2,800 benchmark sessions, and 6 times on 2026-11-30 in the
  #7 runs (Mac load 40-120; `results/memory-2026-11-30/`), and 10 times in the #8
  burst runs, even at a Mac load of about 20: bursts of 8 concurrent creates with prewarm
  crashed it within minutes (`results/pools-burst-2026-11-30/crashes.log`). It also hits other
  workflows' nested VMs on this Mac. It is a platform bug; the bench harness restarts the
  VM and reruns lost chunks (`results/hvf-crash/`).
- **Paused warm pools were bimodal per daemon run** (~75 vs ~145-185 ms). The cause was
  the working set, recorded without a pause, and the fix is measured on x86 nested KVM only
  (#9, `results/bimodal-x86-2026-12-01/`).
- The shared Mac's load (1-minute load 20-90 during runs) sets the p99 tails. Rows are
  compared only within one interleaved run.

## On a bare-metal x86 host (real KVM, no nesting)
1. `scripts/setup-host.sh` with the x86_64 Firecracker release in
   `/opt/warmpool/release-v1.18.0-x86_64` (it picks the `uname -m` build) and the x86_64 CI
   kernel at `/opt/warmpool/vmlinux` (or set FC_DIR and KERNEL).
2. `scripts/bench-matrix.sh` configs (without the Lima parts) for bare-metal numbers. The
   expectation to test: stage-2 fault costs drop from ~100 µs to microseconds, so prewarm
   matters less.
3. `scripts/trace-faults.sh` there, and the pause-age experiment
   (`results/pause-age-2026-11-30/run.sh`).
4. A long stress run, to confirm the crash is Mac-only.

## Next
- Egress (#6) follow-ups: the two misses of the design's section 10 (the claim on a pool
  miss, and small model calls) and the two fixes to the bench. Each miss has a hypothesis
  and a next measurement in `results/ab-egress-2026-12-01/`. The Lima runs of W5 and W6
  wait for a VM that stays up (#10).
- The paused-pool bimodality (#9): found and fixed on x86 nested KVM in CI. The latency
  follows the template, through the pages its working set missed. Measuring the fix on the
  Mac waits for a Lima VM that stays up under prewarm (#10).
- Needs the owner: a bare-metal x86 host for every number above (#4), and a report of the
  Hypervisor.framework abort to Apple (#10).
