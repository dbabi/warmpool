# Memory per pooled microVM (#7)

`scripts/memory-run.sh` in the Lima VM (Ubuntu 24.04, kernel 6.8, 4 vCPUs, 5,910 MiB),
guests at warmpoold's defaults (`-mem 256 -vcpus 1`, as in the latency matrix):

| config | warmpoold flags |
|---|---|
| warm-best | `-backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms` |
| warm-best-ksm | warm-best plus `-ksm` |
| warm-file-running | `-backend file -prewarm -pool-running -refill-delay 500ms` |

Each config runs at `-pool 4` and `-pool 16` (`-max-sessions 16`). Before each start the
script stops ksmd (`/sys/kernel/mm/ksm/run` = 0), drops the page cache and probes; after
the pool fills it waits 10 s (with `-ksm`, until ksmd has finished two full scans) and
probes again. `warmpool memprobe` reads, per microVM cgroup under
`/sys/fs/cgroup/warmpool/`: `Rss`, `Pss` and `Anonymous` from the Firecracker process's
`smaps_rollup`, `memory.current`, and `anon` and `file` from `memory.stat`; and host-wide:
`MemAvailable`, the KSM counters, and ksmd's CPU time.

- `run1/`: build 26b1c80 plus the uncommitted probe, template created 2026-11-30T06:39Z
  (before ksmd's CPU time was recorded).
- `run2/`: commit 6624687, template created 2026-11-30T19:00:37Z.
- `table.py` prints the tables below: `python3 -I table.py run2/memprobe.jsonl`.

## run2

Per-VM columns are medians over the pool's VMs. "MiB/VM" is the drop in MemAvailable over
the pool divided by its VMs; "VMs per GiB" is pooled VMs divided by that drop.

| config | pool | RSS/VM MiB | PSS/VM MiB | cgroup/VM MiB | MemAvailable drop MiB | MiB/VM | VMs per GiB | KSM sharing MiB | ksmd CPU s |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| warm-best | 4 | 11.1 | 11.1 | 12.2 | 17 | 4.3 | 235 | 0 | 0.00 |
| warm-best | 16 | 11.1 | 11.1 | 12.2 | 198 | 12.3 | 83 | 0 | 0.00 |
| warm-best-ksm | 4 | 11.1 | 6.0 | 5.7 | 62 | 15.5 | 66 | 21 | 3.26 |
| warm-best-ksm | 16 | 11.1 | 4.5 | 5.3 | 55 | 3.4 | 297 | 106 | 4.82 |
| warm-file-running | 4 | 21.9 | 9.6 | 11.6 | 49 | 12.2 | 84 | 0 | 0.00 |
| warm-file-running | 16 | 22.0 | 6.5 | 6.6 | 101 | 6.3 | 161 | 0 | 0.00 |

## run1

| config | pool | RSS/VM MiB | PSS/VM MiB | cgroup/VM MiB | MemAvailable drop MiB | MiB/VM | VMs per GiB | KSM sharing MiB | ksmd CPU s |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| warm-best | 4 | 11.2 | 11.2 | 27.5 | 85 | 21.3 | 48 | 0 |  |
| warm-best | 16 | 11.2 | 11.2 | 28.2 | 232 | 14.5 | 71 | 0 |  |
| warm-best-ksm | 4 | 11.2 | 6.0 | 13.4 | 70 | 17.4 | 59 | 21 |  |
| warm-best-ksm | 16 | 11.3 | 4.7 | 21.4 | 100 | 6.3 | 164 | 107 |  |
| warm-file-running | 4 | 22.1 | 9.8 | 28.1 | 69 | 17.3 | 59 | 0 |  |
| warm-file-running | 16 | 22.3 | 6.7 | 22.8 | 139 | 8.7 | 118 | 0 |  |

Anonymous memory per VM (medians, from `memprobe.jsonl`), the part that is not page cache:

| config | smaps Anonymous MiB | cgroup anon MiB (run1 / run2) |
|---|---:|---:|
| warm-best, pool 4 and 16 | 8.7-8.8 | 8.8 / 8.7 |
| warm-best-ksm, pool 4 | 8.7 | 3.6 / 3.6 |
| warm-best-ksm, pool 16 | 8.7-8.9 | 2.4 / 2.2 |
| warm-file-running, pool 4 and 16 | 3.1-3.3 | 3.2-3.3 / 3.1 |

## Reading

- **uffd copies every page a guest touches.** A warm-best VM holds 8.7 MiB of anonymous
  memory, the prefetched working set (about 2,000 pages) and what prewarm wrote. Nothing
  shares it: PSS equals RSS.
- **KSM merges those copies, but costs 13x in claim latency (below).** At pool 16, 27,314 pages (106 MiB) map 2,106 shared pages
  (8 MiB), and the cgroup anon of a VM drops to 2.2 MiB. KSM pages stay "Anonymous" in each
  process's smaps, so RSS does not move; PSS and the cgroup charge (counted once, in the
  cgroup of the page that was kept) do. ksmd took 3.3 s of CPU to merge a pool of 4 (16 s
  from start to the probe) and 4.8 s for 16 (31 s), on the same 4 vCPUs as the guests.
- **The File backend shares by construction.** Firecracker maps the template file
  `MAP_PRIVATE`, so a page the guest only reads stays in the file's page cache, mapped by
  every VM of the template, and a page it writes becomes private: 3.1 MiB anonymous per VM,
  RSS 22 MiB, PSS 6.5 MiB at pool 16.
- **MemAvailable is noisy at this scale.** The same config (warm-best, pool 4) dropped it
  by 85 MiB in run1 and 17 MiB in run2, less than the 35 MiB of anonymous memory its four
  VMs hold. At pool 16 both runs rank the configs the same way (warm-best 198-232 MiB,
  warm-file-running 101-139, warm-best-ksm 55-100). The cgroup's `file` charge (2.9-25 MiB
  per VM) is host page cache, mostly each VM's own rootfs copy (reflinked files share disk
  blocks, not page cache); it is reclaimable and depends on the template, and run1 and run2
  used different templates.

## Claim latency: `latency/`

One interleaved `scripts/bench-matrix.sh` run (`latency/ENV.txt`: commit 6624687, the same
template as run2), n = 100 per config in chunks of 10, round-robin. Ready to first exec, in ms:

| config | pool | p50 | p99 | create p50 | first exec p50 | init phase p50 |
|---|---:|---:|---:|---:|---:|---:|
| warm-best | 4 | 43.8 | 133.1 | 14.0 | 29.8 | 13.4 |
| warm-best-ksm | 4 | 567.6 | 3200.3 | 234.8 | 317.7 | 234.2 |
| warm-file-running | 4 | 62.3 | 124.0 | 17.0 | 46.3 | 16.5 |
| warm-best-p16 | 16 | 43.3 | 158.2 | 12.3 | 28.3 | 11.8 |
| warm-best-ksm-p16 | 16 | 798.6 | 3024.7 | 292.2 | 479.5 | 291.6 |
| warm-file-running-p16 | 16 | 67.2 | 156.2 | 19.1 | 43.6 | 18.5 |

The Mac's 1-minute load average before a chunk was 23-120 (median 40). The VM died 3 times
(`latency/crashes.log`); each lost chunk was rerun.

**Why KSM is slow: `kvm-exits/`.** `scripts/trace-faults.sh` with `PAUSE=20`, so ksmd has
20 s to merge the pool before the claim (one claim per config, kernel tracefs counts):

| | warm-best | warm-best-ksm |
|---|---:|---:|
| claim (Init) | 14.4 ms, 26 guest faults, 41 exits | 106.8 ms, 439 guest faults, 545 exits |
| exec 1 | 21.6 ms, 36 guest faults | 134.1 ms, 339 guest faults |
| exec 2 | 15.4 ms, 29 guest faults | 45.5 ms, 50 guest faults |

To merge a page, ksmd write-protects it and remaps it in the Firecracker process, and the
MMU notifier makes KVM drop its stage-2 mapping. The guest's next touch of the page faults
again, and a write also copies it. So merging undoes what prewarm is for: keeping stage-2
faults off the claim path (`../kvm-exits/`). 278 of the claim's 545 exits are instruction
aborts (`TRAPIABT_LOW`; 6 without KSM): guest code is the same in every VM, so its pages
merge.

## Crashes

The Lima VM died three times during these runs (`run1/crashes.log`, `run2/crashes.log`):
the Hypervisor.framework abort of `../hvf-crash/`. Lima logged "The virtual machine is no
longer live", and macOS wrote a report each time (10:32:43, 12:00:53 and 12:05:03 MST,
`set_pstate` in `handle_exception_exit`). The Mac's load average was 40-117. Two of the
three came while warm-best-ksm filled a pool of 16 (in two of its four attempts), one as
warm-best pool 4 started. `memory-run.sh` resumes from `memprobe.jsonl` after a restart,
so every row above comes from an uninterrupted pair of probes.
