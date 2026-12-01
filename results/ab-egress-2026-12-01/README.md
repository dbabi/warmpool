# Egress, measured (#6, W6)

The measurements of `docs/design/egress.md`, section 10, for W6 (section 11, step 12). They
ran on x86_64 nested KVM in CI, run 46599037737
(https://github.com/dbabi/warmpool/actions/runs/46599037737), at 66eab21 with agent-gateway
751eca8. The two jobs of `.github/workflows/experiment.yml` ran on two runners, each with 4
vCPUs and 16 GB:

- `w6a` (10.1): an Intel Xeon 6975P-C under KVM, kernel 7.0.0-1018-aws. Its artifact is
  `w6a-x86_64/`. `claim/` is the output of `claim.sh`, and `claim-analysis.txt` is
  `analyze.py claim` on it.
- `w6b` (10.2 to 10.7): an AMD EPYC 9V74 under Hyper-V, kernel 7.0.0-1020-azure. Its artifact
  is `w6b-x86_64/`. `parts/` is the output of `parts.sh`: `summary.txt`, `load.txt`, one JSON
  per part, `tap-relay.txt` and the two ARP logs.

The runners differ, so compare numbers only within one job. The 1-minute load stayed at
0.25-1.10 in `w6a` (each chunk's `.env`) and 0.58-3.84 in `w6b` (`load.txt`). The Lima runs
wait for a VM that stays up (#10).

- `claim.sh`: 10.1, the claim path with egress off and on.
- `parts.sh`: 10.2 to 10.7. It runs `warmpool egress-bench` (`cmd/warmpool/egressbench.go`)
  for 10.2 to 10.6, and KVM tests for 10.3's first baseline and for 10.7.
- `analyze.py`: 10.1's table, bootstrap intervals and pass conditions (`analyze.py claim
  DIR`), and 10.4's (`analyze.py calls FILE.json`).

Every run uses the stand-ins on 127.0.0.1:18153-18154 and fake keys made at run time. No
probe leaves the runner. Keys are redacted from every file the scripts write, and no file
here holds one.

## Summary

| Part | Result | The design's pass or expectation |
|---|---|---|
| 10.1 claim path | **Fails** (`overall: pass=false`). `warm-best` passes all three conditions. `restore-uffd-ws` fails one: C − B = +1.155 ms [+0.397, +2.159] | B − A holds 0; `egress` p99 under 1 ms; C − B holds 0 or stays under 2 ms |
| 10.2 first use | 0 ready waits in 100 sessions. The time to the first answer was **not measured**: 92 of 100 first calls got no answer, a defect of the bench | no wait in over 99% of sessions, none over 5 ms |
| 10.3 throughput | 722, 1,010 and 970 MB/s through the relay and the gateway (1, 4 and 8 sessions); 1,102, 2,339 and 2,355 MB/s from the host straight to the gateway. **No valid** tap-plus-relay baseline | the relay adds under 10% |
| 10.4 small calls | **Misses**: +0.853 ms at p50 [+0.826, +0.881] | 0.1-0.3 ms |
| 10.5 memory | warmpoold +31.8 MiB with 100 idle tunnels and +86.9 MiB with 500; the gateway +2.5 and +20.5 MiB | none |
| 10.6 snapshot | the tunnel stalls as long as the pause: 1,006-2,577 ms for pauses of 1,005-2,574 ms | none |
| 10.7 ARP | before W1, 0 of 20 clones got an answer to the first ping, and each waited 30.1-30.2 s for one; on W1, 20 of 20 at once | none |

The section "Misses" at the end gives each miss's likely cause and the next measurement.

## 10.1 Claim path, egress off and on

- **Arms.** A: warmpoold at 8249d3d, before W3. B: this commit, with egress off. C: this
  commit, with `-egress-gateway /run/warmpool-gw` and the gateway of `scripts/gateway.sh`
  running. All are built on the runner.
- **Configurations.** `warm-best` (`-mem 256 -vcpus 1 -pool 4 -backend uffd -prefetch
  -prewarm -pool-running -refill-delay 500ms`) and `restore-uffd-ws` (`-pool 0 -backend uffd
  -prefetch`, so every claim is a pool miss).
- **Method.** One template, built once by arm B. 10 rounds. In each round, each
  configuration runs its three arms in an order that rotates by round. Each chunk is one
  warmpoold and 10 claims of `warmpool bench`, so n = 100 per arm and configuration. Arm C's
  chunks start once the Registrar is connected. Each chunk's `.env` has the load before and
  after it.
- **Report.** `analyze.py claim` prints ready to first exec, create, destroy, and the
  phases `egress-bind` and `egress` (p50, p90, p99). It then prints the 95% bootstrap
  intervals of B − A and C − B at p50 (10,000 resamples), and the three pass conditions:
  B − A holds 0; C's `egress` phase has a p99 under 1 ms; C − B holds 0 or stays under 2 ms.

### Result

All values are in ms (`w6a-x86_64/claim-analysis.txt`). Every `warm-best` claim was a pool
hit, and every `restore-uffd-ws` claim a restore.

| Configuration | Arm | ready p50 | p90 | p99 | create p50 | destroy p50 | `egress-bind` p50 / p99 | `egress` p50 / p99 |
|---|---|---|---|---|---|---|---|---|
| warm-best | A | 2.687 | 2.875 | 3.123 | 1.040 | 19.427 | | |
| | B | 2.700 | 2.910 | 3.104 | 1.051 | 19.477 | | |
| | C | 3.134 | 3.529 | 3.970 | 1.094 | 19.050 | 0.047 / 0.087 | 0.031 / 0.058 |
| restore-uffd-ws | A | 37.124 | 40.163 | 43.444 | 30.089 | 17.868 | | |
| | B | 37.003 | 41.202 | 43.718 | 29.967 | 17.163 | | |
| | C | 38.076 | 43.089 | 46.626 | 30.750 | 17.509 | 0.038 / 0.069 | 0.027 / 0.170 |

The pass conditions:
- `warm-best` passes all three. B − A = +0.013 ms [−0.093, +0.092] holds 0. The `egress`
  phase has a p99 of 0.058 ms. C − B = +0.432 ms [+0.367, +0.546] stays under 2 ms.
- `restore-uffd-ws` passes two. B − A = −0.118 ms [−0.980, +0.544] holds 0. The `egress`
  phase has a p99 of 0.170 ms. But C − B = +1.155 ms [+0.397, +2.159] neither holds 0 nor
  stays under 2 ms.

So 10.1 fails, narrowly, on the pool miss only. In `egress-bind` (at the refill) and
`egress` (at the claim), egress itself costs what the design expected: 27-47 µs at p50.

Where C's extra time goes, from the medians of every claim (`claim/*/*/chunk-*.csv`):
- **The first exec.** It takes +0.41 ms in `warm-best` and +0.44 ms in `restore-uffd-ws`,
  and it is slower in every round of both. In `warm-best`, create adds only +0.04 ms.
- **4 more uffd faults a claim**, at the median of both configurations. Most of C's claims
  have 19-22 faults in `warm-best` (B: 15-18), and 6 in `restore-uffd-ws` (B: 2).
- **Create, in `restore-uffd-ws`.** It adds +0.81 ms at p50. By round, C − B of the chunk
  p50s of create runs from −0.91 to +3.21 ms. The chunk p50s of B alone span 28.9-33.5 ms.

## 10.2 First use

`egress-bench -part first-use -n 100`, against `warm-best` with egress on. For each session
it waits for a full pool, creates the session, and runs one exec. The exec sends a model
call by hand through busybox `nc` to 172.16.0.1:18152, and the vendor stand-in answers at
once. Then it destroys the session.

It reports the create, the exec, and the time from Create to the call's answer. It also
reports the relay's ready waits (first connections that came before the gateway's ack),
read from `/v1/stats` before and after. Expected: no wait in over 99% of sessions, and no
wait over 5 ms.

### Result

- 100 sessions, all pool hits. Create took 1.25 ms at p50 and 14.7 ms at p99.
- **Ready waits: 0.** No first connection of the 100 came before the gateway's ack.
- **Only 8 of the 100 first calls got the stand-in's 200.** The stand-in saw 21 requests,
  all with the fake upstream key and none with a session key. So the times in
  `first-use.json` (Create to the exec's end, 13.9 ms at p50) are not times to a first
  answer, and that part of 10.2 is not measured.
- Likely cause, a defect of the bench (hypothesis): busybox `nc` half-closes the connection
  when its input ends, right after the request. agent-gateway's HTTP server then cancels the
  request as it does for a client that left, and sends no answer (`client_gone` in
  agent-gateway's `internal/gateway/gateway.go`). The fix: make the call with a client that
  keeps its side open until the answer, such as busybox `wget --post-data`. Then rerun 10.2.

## 10.3 Tunnel throughput and its CPU cost

`egress-bench -part throughput -sessions 1,4,8 -bytes 1073741824 -limit 60s`. With k = 1, 4
and 8, k sessions at once download 1 GiB each from the TLS stand-in (`GET /bytes`), through
the CONNECT proxy:

- **guest**: `egress-probe` in the guest, through tap0, the relay and the session's
  `proxy.sock`;
- **host**: the same probe code in the bench, straight to the session's `proxy.sock`. This
  is the baseline of the gateway alone.

A download stops at 60 s and counts the bytes that came. CPU seconds per GiB come from
`/proc/<pid>/stat`, for warmpoold, the gateway, the k Firecracker processes and the bench.

The other baseline is the tap plus the relay, with no gateway and no warmpoold:
`TestEgressThroughput` (`internal/vm/egress_linux_test.go`), the KVM test's relay to a Unix
sink, with the same bytes and limit. Expected: the relay adds under 10% to the time of the
tap plus the gateway. Nested numbers are upper bounds.

### Result

Every download got its full 1 GiB well inside the 60 s, and no run had an error.

| Sessions | guest: the tap, the relay and the gateway | host: the gateway alone | each guest download |
|---|---|---|---|
| 1 | 722 MB/s | 1,102 MB/s | 722 MB/s |
| 4 | 1,010 MB/s | 2,339 MB/s | 252-259 MB/s |
| 8 | 970 MB/s | 2,355 MB/s | 121-133 MB/s |

CPU seconds per GiB. The bench runs the TLS stand-in, and on the host path the client too.

| Path, sessions | warmpoold (the relay) | the gateway | Firecracker | the bench |
|---|---|---|---|---|
| guest, 1 | 0.46 | 0.48 | 1.77 | 0.63 |
| guest, 4 | 0.42 | 0.55 | 2.45 | 0.69 |
| guest, 8 | 0.42 | 0.56 | 2.67 | 0.68 |
| host, 1 | 0.00 | 0.76 | 0.06 | 1.61 |
| host, 4 | 0.00 | 0.45 | 0.00 | 1.20 |
| host, 8 | 0.00 | 0.45 | 0.00 | 1.20 |

Through the relay and the gateway, one session gets 66% of the gateway alone, and 4 or 8
sessions get 41-43%. The guest path uses 3.3-4.3 CPU s per GiB in all, of which the relay
uses 0.42-0.46 s (10-14%) and Firecracker the most. At 4.1-4.3 CPU s per GiB, 4 vCPUs allow
about 1 GB/s, which is where 4 and 8 sessions top out.

**The tap-plus-relay baseline is not valid.** `TestEgressThroughput` reached 88, 253 and
252 MB/s with 1, 4 and 8 guests (`tap-relay.txt`), slower than the full path through the
gateway. Its guests read with busybox `nc` into `wc -c`. Firecracker used 12.7-16.2 CPU s
per GiB there, against 1.8-2.7 with the probe. So it measured the guest's `nc`, not the tap
and the relay, and the design's comparison has no valid baseline. The fix: run the same
probe in the KVM test. Its guests run `egress-probe download`, against a fake gateway that
answers the CONNECT and serves the stand-in's TLS `/bytes`.

## 10.4 Small-request overhead

`egress-bench -part calls -n 1000 -every 35ms`, in one session. The guest makes 1,000 model
calls with a tiny body, through the relay. Then the bench makes the same 1,000 calls from
the host, straight to the session's `gw.sock`. Both send one call every 35 ms, so the
relay's 32 new connections a second never make a call wait. Each call is a new connection,
because the gateway serves one request per connection on session sockets. `analyze.py
calls` prints p50, p90 and p99 of each, and the p50 added, with its bootstrap interval.
Expected: 0.1-0.3 ms added under nesting.

### Result

All 2,000 calls got a 200 (`calls.json`).

| From | p50 | p90 | p99 |
|---|---|---|---|
| the guest, through the tap and the relay | 2.090 ms | 2.569 ms | 3.113 ms |
| the host, straight to `gw.sock` | 1.238 ms | 1.446 ms | 1.678 ms |

Added at p50: **+0.853 ms [+0.826, +0.881]**, against the expected 0.1-0.3 ms. A miss.

## 10.5 Memory

`egress-bench -part idle -tunnels 0,100,500`, across 8 sessions. Each step opens idle TLS
tunnels to the stand-in until that many are open, with no session over 63, under the
relay's and the gateway's 64 a session. After each step the bench reads the RSS of
warmpoold and of the gateway (`VmRSS`), and the relay's open count from `/v1/stats`.

### Result

| Idle tunnels | the relay's open count | warmpoold | the gateway |
|---|---|---|---|
| 0 | 0 | 724,364 KiB | 16,216 KiB |
| 100 | 100 | 756,884 KiB (+31.8 MiB) | 18,812 KiB (+2.5 MiB) |
| 500 | 500 | 813,344 KiB (+86.9 MiB) | 37,200 KiB (+20.5 MiB) |

From 100 to 500 tunnels, warmpoold grows by about 141 KiB a tunnel, and the gateway by
about 46 KiB.

warmpoold's 724,364 KiB with no tunnel is not tunnel cost. Most likely it is the uffd
handlers' mappings: each of the 8 sessions has a handler that maps the template's 256 MiB
memory file shared (`internal/uffd`). The pages a handler touched count in warmpoold's RSS
once per session, though the page cache holds one copy. This run did not split RSS into
file and anonymous pages, so the next one should (`RssFile`, `RssAnon`).

## 10.6 Snapshot with a tunnel open

`egress-bench -part snapshot -n 5`, in one session. In the background, the guest reads a
stream (16 KiB every 10 ms) through a tunnel for 12 s. After 3 s, the bench calls `POST
/snapshot`, which pauses the VM. The probe records the longest gap between two reads of the
stream (the stall) and the longest gap of a 1 ms ticker (the pause, as the guest saw it).
Round 0 is a control with no snapshot. The bench deletes the templates it saves.

### Result

| Round | `POST /snapshot` | the ticker's longest gap | the stream's longest gap | bytes in 12 s |
|---|---|---|---|---|
| control | none | 2 ms | 11 ms | 19,283,968 |
| 1 | 2,577 ms | 2,574 ms | 2,577 ms | 18,169,856 |
| 2 | 1,014 ms | 1,011 ms | 1,013 ms | 19,283,968 |
| 3 | 1,008 ms | 1,005 ms | 1,007 ms | 19,267,584 |
| 4 | 1,042 ms | 1,039 ms | 1,042 ms | 19,267,584 |
| 5 | 1,009 ms | 1,005 ms | 1,006 ms | 19,267,584 |

The tunnel stalls as long as the pause, within 4 ms, and then goes on. After each pause of
about 1 s, the stream caught up: in 12 s it delivered as many bytes as the control, less
one 16 KiB write at most. The first snapshot took 2.6 s, and the next four about 1.0 s each.

## 10.7 ARP, before and after W1

`results/arp-mac-2026-11-30/` has 1 clone on the old code and 5 on W1. The design asks for
20 of each, so `parts.sh` runs `TestCloneReachesHostAfterSnapshot` with
`WARMPOOL_ARP_CLONES=20` twice: on this commit, and on a copy of the tree with W1's batch
line (2b1810f, `internal/vm/manager_linux.go`) reversed. On the old code,
`WARMPOOL_ARP_WAIT=70s` pings once a second after a failed first ping, to time how long a
clone waits for its first answer.

### Result

- **Before W1** (`arp-before-w1.txt`): 0 of 20 clones got an answer to the first ping within
  its 2 s. After that ping, each clone still held the template's tap MAC
  (`66:1f:0e:bd:39:fc`) for 172.16.0.1, in state REACHABLE. Each got its first answer after
  30.1-30.2 s. All clones restore one snapshot, so this is one draw of the guest's random
  reachable time, not 20. The design put the worst case at about 50 s (section 6.3). The
  test fails here, as it should on this code.
- **On W1** (`arp-w1.txt`): 20 of 20 clones got an answer to the first ping at once, from
  `06:00:ac:10:00:01` (`vm.HostMAC`). The exec and the ping took 10-33 ms, and ping reported
  2.5-8.7 ms.

## Misses: likely causes and next measurements

Each cause below is a hypothesis. This run did not test any of them.

1. **10.1, `restore-uffd-ws`: C − B = +1.155 ms [+0.397, +2.159].**
   - *The first exec* (+0.44 ms here and +0.41 ms in `warm-best`, in every round).
     Hypothesis: C's first exec touches 4 guest pages outside the recorded working set,
     because the template was recorded with no broker env and C's exec carries about 0.8
     KiB more of it. At about 37 µs a fault on x86 nested KVM (#9,
     `results/bimodal-x86-2026-12-01/`), that is about 0.15 ms. The rest may be the
     gateway's `session.add`, which the claim queues, running beside the first exec. Next:
     record the working set with the broker env in the warm-up execs, and time a second
     exec in arms B and C.
   - *Create* (+0.81 ms at p50, −0.91 to +3.21 ms by round). Hypothesis: the gateway's add
     for this session and its revoke of the last one compete with the restore for the
     runner's 4 vCPUs. In this configuration every claim follows a Destroy at once. Next:
     read the gateway's CPU seconds per add and revoke from `/proc`, and rerun
     `restore-uffd-ws` with the gateway on a vCPU of its own (a cpuset). Run more rounds,
     because the chunk p50s of create span 4.6 ms within arm B alone.
2. **10.4: +0.853 ms at p50, against 0.1-0.3 ms.** Hypothesis: each call is a new TCP
   connection, so it sends about 10 packets through virtio-net and the tap, and each packet
   exits through two hypervisors on this runner (Hyper-V, then KVM). The guest's own HTTP
   client, on 1 nested vCPU, may cost part of it too. Next: count one call's packets on
   tap0 (tcpdump in the session's netns), time a TCP round trip from the guest to an echo
   endpoint on 172.16.0.1, and time the guest's calls against a server in the guest itself.
3. **10.3: no valid baseline**, a defect of the bench. The fix: the same probe in the KVM
   test (10.3's result). Then the design's 10% comparison can be made.
4. **10.2: no time to a first answer**, a defect of the bench. The fix: a first call from a
   client that does not half-close (10.2's result). Then rerun 10.2.
