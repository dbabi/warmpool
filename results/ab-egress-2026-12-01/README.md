# Egress, measured (#6, W6)

The measurements of `docs/design/egress.md`, section 10, for W6 (section 11, step 12). They
run on x86_64 nested KVM in CI: `.github/workflows/experiment.yml`, jobs `w6a` (10.1) and
`w6b` (10.2 to 10.7), on a push to an `exp-6-w6*` branch. The Lima runs wait for a VM that
stays up (#10).

- `claim.sh`: 10.1, the claim path with egress off and on.
- `parts.sh`: 10.2 to 10.7. It runs `warmpool egress-bench` (`cmd/warmpool/egressbench.go`)
  for 10.2 to 10.6, and KVM tests for 10.3's first baseline and for 10.7.
- `analyze.py`: 10.1's table, bootstrap intervals and pass conditions (`analyze.py claim
  DIR`), and 10.4's (`analyze.py calls FILE.json`).

Every run uses the stand-ins on 127.0.0.1:18153-18154 and fake keys made at run time. No
probe leaves the runner. Keys are redacted from every file the scripts write.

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

## 10.2 First use

`egress-bench -part first-use -n 100`, against `warm-best` with egress on. For each session
it waits for a full pool, creates the session, and runs one exec. The exec sends a model
call by hand through busybox `nc` to 172.16.0.1:18152, and the vendor stand-in answers at
once. Then it destroys the session.

It reports the create, the exec, and the time from Create to the call's answer. It also
reports the relay's ready waits (first connections that came before the gateway's ack),
read from `/v1/stats` before and after. Expected: no wait in over 99% of sessions, and no
wait over 5 ms.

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

## 10.4 Small-request overhead

`egress-bench -part calls -n 1000 -every 35ms`, in one session. The guest makes 1,000 model
calls with a tiny body, through the relay. Then the bench makes the same 1,000 calls from
the host, straight to the session's `gw.sock`. Both send one call every 35 ms, so the
relay's 32 new connections a second never make a call wait. Each call is a new connection,
because the gateway serves one request per connection on session sockets. `analyze.py
calls` prints p50, p90 and p99 of each, and the p50 added, with its bootstrap interval.
Expected: 0.1-0.3 ms added under nesting.

## 10.5 Memory

`egress-bench -part idle -tunnels 0,100,500`, across 8 sessions. Each step opens idle TLS
tunnels to the stand-in until that many are open, with no session over 63, under the
relay's and the gateway's 64 a session. After each step the bench reads the RSS of
warmpoold and of the gateway (`VmRSS`), and the relay's open count from `/v1/stats`.

## 10.6 Snapshot with a tunnel open

`egress-bench -part snapshot -n 5`, in one session. In the background, the guest reads a
stream (16 KiB every 10 ms) through a tunnel for 12 s. After 3 s, the bench calls `POST
/snapshot`, which pauses the VM. The probe records the longest gap between two reads of the
stream (the stall) and the longest gap of a 1 ms ticker (the pause, as the guest saw it).
Round 0 is a control with no snapshot. The bench deletes the templates it saves.

## 10.7 ARP, before and after W1

`results/arp-mac-2026-11-30/` has 1 clone on the old code and 5 on W1. The design asks for
20 of each, so `parts.sh` runs `TestCloneReachesHostAfterSnapshot` with
`WARMPOOL_ARP_CLONES=20` twice: on this commit, and on a copy of the tree with W1's batch
line (2b1810f, `internal/vm/manager_linux.go`) reversed. On the old code,
`WARMPOOL_ARP_WAIT=70s` pings once a second after a failed first ping, to time how long a
clone waits for its first answer.
