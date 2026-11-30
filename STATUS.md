# Status

Updated 2026-11-30 MST. v0 is done. Published at https://github.com/dbabi/warmpool; changes land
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
  #7 runs (Mac load 40-120; `results/memory-2026-11-30/`). It also hits other
  workflows' nested VMs on this Mac. It is a platform bug; the bench harness restarts the
  VM and reruns lost chunks (`results/hvf-crash/`).
- **Paused warm pools are bimodal per daemon run** (~75 vs ~145-185 ms). The running pool
  avoids it. The root cause is open (`results/variance-2026-11-30/`).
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
- Egress through brokers like [agent-gateway](https://github.com/dbabi/agent-gateway)'s (today guests have no egress at all).
- Memory per pooled VM on bare metal: whether the File backend's ~20 ms claim cost (#7)
  shrinks when stage-2 faults are cheap.
- A scheduler across hosts and templates.
