# Demand-sized pools in the Lima VM (#8, step 3)

`smoke.sh` (`scripts/vm.sh results/pools-auto-2026-11-30/smoke.sh`; output in `smoke.txt`)
saves a session as a new template, then restarts warmpoold with `-pool 1 -pool-auto
-pool-max 3 -pool-idle 20s -prefetch -prewarm -pool-running -refill-delay 500ms`:

1. Before any create, the template has no pool.
2. A burst of 4 creates is all on-demand restores. The template gets a pool on its first
   create, but the pool stays at target 0 while warmpoold records the working set (1,974
   faults). The 4 misses ask for min(4, `-pool-max` 3) VMs.
3. Once the template is prepared, the pool fills to 3. A burst of 2 creates is then 2 pool hits.
4. With no claims for 45 s, each VM unclaimed for 20 s lowers the target by one, down to
   the template's floor of 0.
