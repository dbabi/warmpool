# #9, step 2: template or daemon run? Stopped after 1 of 15 chunks

`run.sh` builds 3 templates (`bimodal-1` to `bimodal-3`). It then runs 5 rounds, and each round runs one chunk per template. Each chunk is a fresh daemon and 30 warm claims: `warmpoold -mem 256 -vcpus 1 -pool 4 -backend uffd -prefetch -prewarm -refill-delay 500ms`, then `warmpool bench -mode warm -n 30`. This splits the template from the daemon run (#9, Fix step 2).

## What ran

- Only `bimodal-1/chunk-0` finished. Ready to first exec was p50 47.9 ms (the bench's own summary), from 26.5 to 136.6 ms.
  - The new phase `paused` (step 1) is in every row: p50 2738 ms, from 2390 to 3329 ms.
  - Across the 30 claims, Pearson r between `paused` and ready to first exec is 0.41. That is not evidence for the time-paused hypothesis. The pauses span less than 1 s, and the three longest pauses are the first three claims after the daemon started. Those three are also the three slowest, so start-up effects and pause length cannot be told apart here.
  - `init` (p50 24.0 ms, 12.4 to 63.8) and the first exec (p50 21.1 ms) carry the variation. The resume call stays at 0.2 to 1.5 ms, as in #9.
- 47.9 ms is below both modes #9 reports (about 75 ms and 145 to 185 ms). This is one daemon run on one template, so it says nothing about the modes yet.
- `bimodal-2/chunk-0` has a `.env` and a daemon log, but no `.json`: the VM died during it.

## Why it stopped

The Lima VM died 11 times between 02:23Z and 03:33Z (`crashes.log`). It died every time within seconds to minutes of the workload starting, with `ha.stderr.log` reporting "The virtual machine is no longer live". That is the Hypervisor.framework abort of #10.

The last two deaths came at a Mac load of 24 to 27, 35 s and about 4 min after a start. So the trigger is this workload (uffd with prefetch, prewarm's pause and resume cycles, pool 4), not only the Mac's load, which was 60 to 100 for most of the hour. The templates were rebuilt once, after a crash during their first build left 0-byte metadata (#53, fixed in #54).

`bimodal-1/chunk-0` ran this change on 9716d73, before #54. Every later attempt also had #54's fsyncs, which change nothing on the claim path.

## To finish it

Run `scripts/vm.sh results/bimodal-2026-12-01/run.sh` again on a VM that stays up, or on bare metal (#4). It skips the templates and chunks that exist. For a clean series, delete `bimodal-*/chunk-*` and run all 15 chunks with one binary.
