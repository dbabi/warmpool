# A two-template burst: a fixed pool against demand sizing (#8, step 5)

`run.sh`, in the Lima VM (`scripts/vm.sh results/pools-burst-2026-11-30/run.sh`), at
b161624 with the steps 1-4 code. All configs share `-mem 256 -vcpus 1 -backend uffd
-prefetch -prewarm -pool-running -refill-delay 500ms -max-sessions 16`:

| config | pool flags |
|---|---|
| fixed | `-pool 4`: a pool for `base` only, as before #8 |
| fixed-both | `-pool 4 -pools alt-smoke=4` |
| auto | `-pool 4 -pool-auto -pool-max 4` |

Each chunk starts a fresh daemon, waits for `base`'s pool of 4, then runs `warmpool burst
-templates base,alt-smoke -size 4 -rounds 5 -gap 3s`. A round is 4 concurrent creates, 2 of
each template; it holds them until all four have run their first exec, destroys them, then
waits 3 s. Configs run interleaved, one chunk each per round, for 2 rounds: 20 creates per
config and template. `alt-smoke` is a template saved from a session of `base`, so each
claim reads its saved state. `table.py` prints the table from the chunk CSVs.

| config | template | creates | hits | misses | errors | ready p50 ms | ready p99 ms | hit p50 ms | miss p50 ms |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| fixed | alt-smoke | 20 | 0 | 20 | 0 | 625.6 | 7901.0 |  | 625.6 |
| fixed | base | 20 | 20 | 0 | 0 | 133.1 | 634.4 | 133.1 |  |
| fixed-both | alt-smoke | 20 | 20 | 0 | 0 | 98.4 | 188.5 | 98.4 |  |
| fixed-both | base | 20 | 20 | 0 | 0 | 137.1 | 220.7 | 137.1 |  |
| auto | alt-smoke | 20 | 16 | 4 | 0 | 145.3 | 498.9 | 108.4 | 470.7 |
| auto | base | 20 | 20 | 0 | 0 | 123.2 | 606.7 | 123.2 |  |

- **A fixed pool helps only its own template.** With `-pool 4`, every `alt-smoke` create is an
  on-demand restore (p50 626 ms). One took 7.9 s, the p99, in a round that ran during VM
  instability (below).
- **Demand sizing turns the second template's burst into hits after one round.** The 4
  misses are the first round of each chunk: those misses create `alt-smoke`'s pool and
  raise its target to 2. Every later round hit. Hits took 108 ms p50 against 98 ms for a
  pool that was full from the start.
- **The cost of fixed pools is VMs held while nobody asks.** fixed-both holds 8 pool VMs at
  all times. auto holds `alt-smoke`'s VMs only while it is in use: with the default
  `-pool-idle 60s` they go one by one once they sit unclaimed
  (`results/pools-auto-2026-11-30/`).
- Under 4 concurrent creates, a hit takes 98-137 ms p50, against 43 ms for one create at a
  time (`results/memory-2026-11-30/`): the creates share the 4 vCPUs.

## Crashes

The Lima VM died 10 times during these runs (`crashes.log`), each time the
Hypervisor.framework abort of `../hvf-crash/`. The Mac's 1-minute load was about 18-30.
- Bursts of 8 concurrent creates crashed it 5 times in 3 minutes, always in the first chunk.
- With bursts of 4 it crashed 5 more times over the 6 chunks, so the run has 2 rounds
  instead of 4.

`run.sh` resumes at the first chunk without a `.json`, so every chunk above ran without a
crash.
