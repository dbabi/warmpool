# A warm pool for a second template (#8, step 1)

`smoke.sh`, run in the Lima VM (`scripts/vm.sh results/pools-2026-11-30/smoke.sh`, output in
`smoke.txt`):
1. A session of `base` writes `/root/marker` and is saved as template `alt-smoke`.
2. warmpoold restarts with `-pool 1 -pools alt-smoke=2 -prefetch -prewarm -pool-running
   -refill-delay 500ms`.
3. Startup warns that `alt-smoke` was saved from a session. It records the template's
   working set (2,024 faults) before its pool fills, because `-prefetch` is on and a
   snapshot writes none.
4. Two auto-mode creates of `alt-smoke` are both pool hits (`source: warm`) and read the
   saved marker. `/v1/stats` reports `pools.alt-smoke` with 2 hits, while `pool`, the default
   template's, has none.

`scripts/isolation-run.sh results/isolation/2026-11-30-n8-pools 8 -pools alt-smoke=2`: all 7
checks pass. The teardown check counts the 6 VMs of both pools.
