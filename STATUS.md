# Status

Updated 2026-11-29 19:45 MST.

## Works (verified)
- Nested KVM in the Lima VM (vz, nestedVirtualization): /dev/kvm present, Firecracker v1.18.0
  and jailer run the CI 6.1 guest kernel.
- End to end, in `internal/vm/manager_linux_test.go` (WARMPOOL_INTEGRATION=1): cold boot,
  exec, snapshot to a template, restore through both the uffd and File backends, exec in
  the restored guest, writes isolated per session, teardown leaves no jail, netns or cgroup.
- warmpoold: builds template `base` (cold boot, snapshot, records the working set), fills a
  warm pool of paused restored VMs, and serves the API on `/run/warmpool/warmpool.sock`
  (0600, root). It has no TCP listener unless `-listen 127.0.0.1:...` is given.
- Unit tests (race detector): agentproto, agent (exec, reaper, files, init), fc client, uffd
  (against the real kernel, in the VM), pool, service, api, client, stats, vm layout/slots.

## In progress
- Latency matrix (`scripts/bench-matrix.sh results/latency-2026-11-29 100 10`): cold,
  restore {file, uffd, uffd+prefetch}, warm {file, uffd, uffd+prefetch}.
- Isolation check (`warmpool isolation -n 8`) is written but has not run yet.
- An adversarial code review workflow is running.

## Blocked / degraded
- **The existing `warmpool` Lima instance still forwards guest 127.0.0.1:18150-18159 to the
  Mac's 127.0.0.1.** Lima copies `lima/warmpool.yaml` into `~/.lima/warmpool/lima.yaml` only
  at `limactl create`, so the change that forwards nothing has not reached this instance
  (the review workflow does not run limactl). warmpoold's TCP listener has no
  authentication, so do not start warmpoold with `-listen` in this VM until it is updated
  (no script does). To update it, with nothing running in the VM: `limactl stop warmpool`,
  then `limactl edit warmpool` (replace its `portForwards` block with the one in
  `lima/warmpool.yaml`), then `limactl start warmpool`.
- **macOS Hypervisor.framework aborts the Lima VM under nested KVM load** (assertion in
  `VcpuStateManager::set_pstate`). It hit this VM 5 times so far and also other workflows'
  nested VMs. Hiding BTI/PAC from the guest did not help. Details: `results/hvf-crash/`.
  The bench harness restarts the VM and reruns lost chunks.
- The Mac is shared and heavily loaded (load average 30-280 on 18 cores from other
  workflows), so nested-VM latencies are noisy. Every chunk records the load, and chunks
  wait for load < 60 (up to 15 min).

## KVM runs for the owner's x86 PC (real KVM, no nesting)
1. `scripts/setup-host.sh` with the x86_64 Firecracker release in
   `/opt/warmpool/release-v1.18.0-x86_64` (it picks the `uname -m` build) and the x86_64 CI
   kernel at `/opt/warmpool/vmlinux` (or set FC_DIR and KERNEL).
2. `scripts/bench-matrix.sh` (without the Lima parts) for clean latency numbers.
3. A long stress run (`scripts/hvf-stress.sh` style) to confirm the crash is Mac-only.

## Next
- Finish the matrix and the isolation run, then put the numbers in README.md.
- Later (per BRIEF): egress through brokers, memory dedup, a scheduler.
