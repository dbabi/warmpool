# #9: the paused pool's slow mode follows the template, and it is the working set

#9 asked whether a paused warm pool's slow mode follows the template or the daemon run. On the Mac (nested KVM under Hypervisor.framework), a fresh template landed at about 75 or about 145-185 ms p50. The Lima VM now dies under this workload (#10, `results/bimodal-2026-12-01/`). So step 2 ran on CI's x86_64 nested KVM, through `.github/workflows/experiment.yml`.

## Step 2: the template decides, through its working set

`before/` is `results/bimodal-2026-12-01/run.sh` on main (adb501c, run 46575045966): 3 fresh templates × 5 daemon runs of 30 warm claims, with `-mem 256 -vcpus 1 -pool 4 -backend uffd -prefetch -prewarm -refill-delay 500ms`. The runner was an Intel Xeon Platinum 8573C under Hyper-V (`before/runner.txt`).

| Template | Ready p50 | `init` p50 | uffd faults at the claim, p50 | Each daemon run: ready p50 / faults p50 |
|---|---|---|---|---|
| bimodal-1 | 11.01 ms | 6.30 ms | 95 | 11.0/95, 10.2/95, 11.1/95, 11.4/95, 10.6/95 |
| bimodal-2 | 13.67 ms | 8.55 ms | 152 | 14.0/153, 13.7/153, 13.5/152, 13.4/151, 13.6/152 |
| bimodal-3 | 13.99 ms | 9.34 ms | 175 | 14.5/174, 14.3/176, 14.2/176, 13.6/176, 13.5/172 |

- **No daemon run changed a template's latency.** Each template's 5 runs stay within 1.3 ms of each other.
- **The template sets the faults a claim still takes after the prefetch.** Each template's daemon runs share one fault count (95, 151-153, 172-176), with no overlap between templates. The pages copied and prefetched are about the same for all three.
- **The faults set the latency.** Over the 450 claims, Pearson r between a claim's faults and its `init` is 0.73, at 37 µs a fault (`analyze.py before`).

The Mac's runs of 2026-11-30 show the same split, at about 15 times the cost a fault (`analyze.py` on the four runs below):

| Run | Fast templates: ready p50, faults | Slow template: ready p50, faults |
|---|---|---|
| `results/template-variance-2026-11-30` | 101 ms, 52; 114 ms, 48 | 185 ms, 92 |
| `results/template-variance-2026-11-30-settle2s` | 72 ms, 42; 78 ms, 41 | 185 ms, 100 |
| `results/recommended-2026-11-30` | 75 ms, 94 | 145 ms, 144; 144 ms, 124 |
| `results/selected-2026-11-30` | 79 ms, 94; 79 ms, 105 | 179 ms, 193 |

Over those 480 claims, r is 0.64, at 569 µs a fault. So the Mac's 2x is the same thing: 50 to 100 more faults at about 0.57 ms each.

## The cause, and the fix

`recordWorkingSet` (`cmd/warmpoold/main_linux.go`) recorded a template's working set from a restore that resumed at once: Init and the warm-up commands, with no pause. A paused pool VM's claim differs: the VM sits paused (2.4 to 3.3 s in these runs), then resumes, and the guest runs the timer work it deferred while its clock stood still (see `Prewarm`). Those pages were never recorded, so every claim faulted them in. Which pages that is depends on the guest's timer state at its snapshot, which is why it differs by template.

The fix records along a paused pool VM's own path, in four steps:
1. restore paused;
2. Prewarm;
3. a 6 s pause, longer than the guest's 5 s writeback period;
4. resume, Init and the warm-up commands.

## After the fix

`after/` is the same run on the fix (018b1a8, run 46576111661). The runner was an Intel Xeon 6975P-C under KVM, another kind (`after/runner.txt`), so only the fault counts compare directly with `before/`:

| Template | Ready p50 | `init` p50 | Faults at the claim, p50 | Each daemon run: ready p50 / faults p50 |
|---|---|---|---|---|
| bimodal-1 | 6.68 ms | 3.54 ms | 3 | 6.7/4, 6.8/3, 6.6/3, 6.6/3, 6.7/3 |
| bimodal-2 | 4.18 ms | 2.35 ms | 1 | 4.2/1 in all 5 |
| bimodal-3 | 6.84 ms | 3.60 ms | 6 | 6.8/6, 6.9/6, 6.8/6, 7.1/5, 6.8/6 |

The working sets grew from about 1,900 to about 2,130 pages (`after/bimodal/*/build.daemon.log`). A claim now takes 1 to 6 faults instead of 95 to 175.

## Same host

`ab/` is `ab.sh` (run 46577055406) on one runner, an AMD EPYC 7763 under Hyper-V (`ab/runner.txt`). Arm A is main (f3aa855), and arm B is the fix (a0f692e), both built on the runner (`ab/binaries.txt`). Each chunk started its arm's warmpoold with `-record-ws`, so the template's working set was recorded that arm's way. Then the chunk took 30 warm claims: 3 templates × 5 rounds × 2 arms, with the arms' order alternating by round (`ab/ab.txt`). `analyze.py -ab ab/ab/A ab/ab/B`:

| Template | A ready p50 | B ready p50 | B − A, 95% bootstrap | Faults at the claim, A → B |
|---|---|---|---|---|
| bimodal-1 | 15.12 ms | 6.06 ms | −9.06 ms [−10.22, −7.98] | 124 → 3 |
| bimodal-2 | 10.35 ms | 5.29 ms | −5.05 ms [−6.29, −4.42] | 78 → 3 |
| bimodal-3 | 17.24 ms | 6.11 ms | −11.13 ms [−13.99, −8.44] | 141 → 2 |

The fix also takes out most of the swing between daemon runs. Each arm's per-run ready p50, by template:
- A: bimodal-1 10.2 to 18.5 ms, bimodal-2 9.8 to 17.7 ms, bimodal-3 14.4 to 25.6 ms;
- B: 5.7 to 6.4 ms, 5.1 to 5.6 ms and 5.9 to 6.3 ms.

With the fix, the three templates land within 0.8 ms of each other.

## Files

- `before/`, `after/`, `ab/`: the runs' outputs: per chunk a CSV and JSON, the env (`before/`, `after/`) and the daemon log. `ab/templates/` holds the templates' build logs.
- `analyze.py`: the tables above. `analyze.py DIR...` summarizes by template, and `analyze.py -ab A B` compares two arms.
- `ab.sh`: the same-host A/B. The CI job also builds both arms.

A rerun on the Mac waits for a Lima VM that stays up (#10).
