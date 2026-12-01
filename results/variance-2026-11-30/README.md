# Run-to-run variance of warm claims (2026-11-30, nested KVM)

Matrix v3 measured a 77.5 ms p50 for warm + uffd + prefetch + prewarm. The final matrix
on the merged binary measured 144 ms for the same configuration. These experiments look
for the cause. Each directory has its `run.sh`, per-chunk CSVs and summaries. All runs:
1 vCPU, 256 MiB, pool 4.

| experiment | what varies | warm ready→first exec p50 |
|---|---|---|
| `../ab-prewarm-2026-11-30` | pre-merge vs merged warmpoold, same template, 5 interleaved rounds × 10 | old 142.5 ms, new 156.0 ms (round medians overlap: old 108-165, new 121-172) |
| `../template-variance-2026-11-30` | 3 fresh template builds × 30 claims | 184, 100, 107 ms |
| `../template-variance-2026-11-30-settle2s` | same, guest idles 2 s before the snapshot | 72, 78, 185 ms |
| `../prewarm-refill-hold-2026-11-30` | one template, refill at once vs 500 ms hold, 3 rounds × 10 | no hold 167-197 ms, hold 142-151 ms (first exec 63-99 → 46-60 ms) |
| `../recommended-2026-11-30` | 3 fresh templates, settle 2 s + refill hold 500 ms, 50 claims each | 145, 75, 144 ms |
| `../selected-2026-11-30` | 3 runs of best-of-3 template selection (5 trial claims each) | 79, 77, 179 ms |

Findings:

1. **The merge is not the cause.** Within the A/B, the two binaries' round medians
   overlap.
2. **Latency is bimodal per daemon run:** about 75 ms or about 145-185 ms, and stable for
   the 30-50 claims of a run. The slow mode spends roughly twice as long in both `init` and
   the first exec.
3. **It is not a property of the template alone.** Trial claims on one VM at a time rated
   every candidate 37-45 ms (`selected-*/daemon-selection.log`), yet the chosen candidate
   ran at 179 ms in the pool. The same template also gave per-run medians from 108 to
   172 ms in the A/B. The slow mode appears only with the pool running.
4. **With prewarm on, a refill competes with the claimed VM.** Refill prewarm runs guest
   code (resume plus warm-up execs) right after the claim. Holding refills for 500 ms
   (`-refill-delay 500ms`) brings the first exec back to 46-60 ms. Without prewarm,
   refills keep their vCPUs paused, and the hold had no effect (v2).
5. Settling the guest before the snapshot and best-of-N template selection did not remove
   the slow mode. Both were tried and reverted (commits 3e6974b, e150cdb).

**Update, 2026-12-01: the cause is found** (#9, `results/bimodal-x86-2026-12-01/`).
- Each template's working set was recorded from a restore that resumed at once. A paused pool VM instead sits paused, then wakes and runs the timer work it deferred. Those pages were not in the working set, so every claim faulted them in, and how many depended on the template: 41 to 105 in the fast runs here, 92 to 193 in the slow ones.
- Point 3 fits this. Trial claims resumed right after prewarm, with no pause, so every candidate looked fast.
- The recording now pauses as a pool VM does.

What follows is the analysis as it stood before.

The cause is open. The leading suspects are L1 scheduling interactions: 4 L1 vCPUs shared
by the claimed VM's vCPU thread, the paused pool VMs' uffd handlers and warmpoold, on a
Mac at load 20-40. Next step on a bare-metal x86 host: repeat with vCPU-thread pinning and
`perf sched`, without nesting.
