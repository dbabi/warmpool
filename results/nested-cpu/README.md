# Nested CPU probe

`scripts/nested-cpu-probe.sh` runs a 300k-iteration shell loop on the Lima VM
(L1) and inside a throwaway Firecracker guest (L2), and prints guest
boot-to-init time.

- `before-nohz-full.txt`: three runs, 2026-11-29 18:33 MST. L1 loop 0.20-0.23 s,
  L2 loop 0.27-0.34 s (about 1.3-1.5x), boot to init 0.93-1.11 s.
- An earlier run the same evening measured a 1.4 s L2 loop and 5 s to init.
  At that time the Mac's load average was 75-83 on 18 cores (another
  workflow's test suite). The slowdown was host contention, not nested
  virtualization; the planned `nohz_full` experiment was dropped.
  Since then every benchmark records the Mac's load average.
