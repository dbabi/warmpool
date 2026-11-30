# Latency matrix v1: nested KVM on an Apple M5 Pro

Command: `scripts/bench-matrix.sh results/latency-2026-11-29 100 10` (round-robin chunks of
10, one chunk per configuration per round, so all configurations see the same host-load mix).
Binary: commit 5e54ac4 (tree identical to 2f3ac06, recorded in ENV.txt before the author
rewrite).

Each iteration measures from the client's `POST /v1/sessions` until the result of the
first `exec ["true"]` arrives. That span is `ready_to_first_exec`: create (server-side
restore or boot, resume, init) plus the first exec round trip. Destroy is timed separately.
Warm runs wait for the pool to be full before each claim, so every sample is a pool hit.
Guests have 1 vCPU and 256 MiB.

| path | n | ready→first exec p50 | p99 | create p50 | first exec p50 |
|---|---|---|---|---|---|
| cold boot (kernel → agent) (`cold`) | 50 | 2355 ms | 11409 ms | 2299 ms | 55 ms |
| restore on demand, File backend (`restore-file`) | 100 | 754 ms | 1903 ms | 443 ms | 289 ms |
| restore on demand, uffd (`restore-uffd`) | 100 | 1609 ms | 3570 ms | 1058 ms | 503 ms |
| restore on demand, uffd + prefetch (`restore-uffd-ws`) | 100 | 362 ms | 1122 ms | 172 ms | 150 ms |
| warm pool hit, File backend (`warm-file`) | 100 | 799 ms | 4921 ms | 535 ms | 244 ms |
| warm pool hit, uffd (`warm-uffd`) | 100 | 2076 ms | 4131 ms | 1552 ms | 481 ms |
| warm pool hit, uffd + prefetch (`warm-uffd-ws`) | 100 | 358 ms | 7181 ms | 144 ms | 176 ms |

Host conditions: the Mac's 1-minute load average at chunk start was median 109, range
48-145, on 18 cores, from other workflows' VMs (`*/chunk-*.env`). The Lima VM died 7 times
from the macOS Hypervisor.framework abort (`crashes.log`, `../hvf-crash/`); lost chunks
were rerun.

What the phases show (`<config>.json`, `phase_*` p50):

- Restore mechanics are cheap: jail 1.5-1.9 ms, netns 8-11 ms, jailer+Firecracker spawn
  15-32 ms, snapshot load 18-28 ms. The time goes to guest memory faults after resume:
  `init` (the first agent call) costs 90 ms with prefetch, 311 ms with the File backend
  and 960 ms with plain uffd.
- Plain uffd loses to the File backend here. Every fault is a round trip to a userspace
  handler thread in the L1 VM, which competes for 4 vCPUs on a host at load ~110, while the
  File backend's faults stay in the L1 kernel. Prefetching the recorded working set (2,025
  pages, 7.9 MiB of the 256 MiB snapshot) removes most faults and beats both.
- Cold boot spends 2.24 s waiting for the kernel and the agent; its first exec is the
  fastest (55 ms), because a booted guest has every page resident.
- Warm-pool hits were not faster than on-demand restores in v1. The claim triggers an
  immediate refill restore that competes for CPU with the claimed VM's init and first
  exec. v2 (`../latency-2026-11-29-v2/`) measures a refill hold after hits.
- p99 tails follow host load spikes; compare p50s across configurations.

Files: `<config>/chunk-*.csv` (one row per iteration, including per-phase times),
`chunk-*.env` (warmpoold flags, Mac load before and after), `chunk-*.daemon.log`,
`<config>.json` (merged summary from `warmpool summarize`), `ENV.txt`.
