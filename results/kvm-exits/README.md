# Where post-restore latency goes: KVM stage-2 faults

`scripts/trace-faults.sh <out> <warmpoold flags>` enables the tracefs events kvm_exit,
kvm_guest_fault, kvm_mmio, kvm_wfx_arm64 and kvm_userspace_exit in the L1 (Lima) kernel,
then counts the events each step causes: claiming a warm-pool VM, its first three execs,
cold-booting a VM, and that VM's first two execs. Pool refills are held for 60 s
(`-refill-delay 60s`), so background restores stay out of the trace.

`2026-11-29-uffd-ws.txt` (uffd backend + working-set prefetch, no prewarm):

| step | wall | KVM exits | stage-2 faults |
|---|---|---|---|
| warm claim (resume + init) | 149 ms | 1,135 | 1,063 (541 data, 524 instruction aborts) |
| warm exec 1 | 258 ms | 737 | 591 |
| warm exec 2, 3 | 75, 43 ms | 110, 113 | 37, 35 |
| cold-booted VM, exec 1, 2 | 77, 27 ms | 281, 132 | 99, 51 |

With prefetch, uffd saw only about 12 faults per claim (`../latency-2026-11-29-v2/`). The
pages were already in Firecracker's memory. KVM still maps each page into the guest's
stage-2 tables on first touch, one exit per page, and under nested virtualization each exit
goes L2 → L0 (macOS) → L1 KVM → L0 → L2. So ~1,650 lazily mapped pages cost ~400 ms, which
uffd cannot see.

`2026-11-29-uffd-ws-prewarm.txt` (same, plus `-prewarm`: each pool VM is resumed, runs the
warm-up commands and is paused again before it waits in the pool):

| step | wall | KVM exits | stage-2 faults |
|---|---|---|---|
| warm claim | 27 ms | 103 | 49 |
| warm exec 1 | 33 ms | 76 | 25 |
| warm exec 2, 3 | 35, 22 ms | 35, 31 | 17, 16 |

Prewarm moves the stage-2 work off the claim path. The claimed VM's first exec now does
less work than a cold-booted VM's (25 vs 117 faults). Latency effect over 100 claims each:
ready-to-first-exec p50 200 → 77.5 ms (`../latency-2026-11-29-v3/`).

On bare-metal KVM each stage-2 fault costs microseconds, not ~100 µs, so the gain there
should be much smaller. That is one of the x86 runs listed in STATUS.md.
