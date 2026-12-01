#!/usr/bin/env bash
# docs/design/egress.md, 10.2 to 10.7, in turn. Run as root, with Go on
# PATH, after scripts/setup-host.sh, scripts/build.sh and scripts/gateway.sh
# start:   OUT=<dir> results/ab-egress-2026-12-01/parts.sh
#   10.2  first-use.json      100 sessions from a warm-best pool
#   10.3  throughput.json     1, 4 and 8 sessions download BYTES (1 GiB) each, through the
#                             relay and the gateway, and straight to the gateway from the host
#         tap-relay.txt       the tap and the relay alone (TestEgressThroughput)
#   10.4  calls.json          1,000 small model calls, from the guest and from the host
#   10.5  idle.json           RSS with 0, 100 and 500 idle tunnels
#   10.6  snapshot.json       a slow stream through a tunnel across 5 snapshots
#   10.7  arp-w1.txt, arp-before-w1.txt   the first ping of 20 clones of a template
#         saved right after a ping, on main and with W1's MAC pin taken out
# Keys never reach these files: egress-bench redacts its JSON, as the
# isolation check does its evidence.
set -euo pipefail
cd "$(dirname "$0")/../.."
out=${OUT:-results/ab-egress-2026-12-01/parts}
bytes=${BYTES:-1073741824}
mkdir -p "$out"
S=/run/warmpool/warmpool.sock
api() { curl -sf --unix-socket $S "$@"; }
stop() { pkill -TERM -x warmpoold || true; for _ in $(seq 100); do pgrep -x warmpoold > /dev/null || return 0; sleep 0.2; done; }
# daemon LOG FLAGS...: warmpoold with egress on, once its pool and the gateway's sessions are ready.
daemon() {
	local log=$1 pool=0
	shift
	stop
	setsid nohup bin/linux/warmpoold -mem 256 -vcpus 1 -egress-gateway /run/warmpool-gw "$@" > "$log" 2>&1 < /dev/null &
	case " $* " in *" -pool 4 "*) pool=4 ;; esac
	for _ in $(seq 1500); do
		s=$(api http://localhost/v1/stats 2> /dev/null) || { sleep 0.2; continue; }
		grep -q "\"pool\":{\"target\":$pool,\"ready\":$pool" <<< "$s" && grep -q '"connected":true' <<< "$s" && return 0
		sleep 0.2
	done
	echo "warmpoold $* did not get ready" >&2
	return 1
}
# warmpoold logs no key. Redact its logs anyway, as the isolation check does.
trap 'find "$out" -name "*.daemon.log" -exec sed -i -E "s/sk-""ant-[A-Za-z0-9_-]+/[key]/g" {} +' EXIT
rc=0
# bench -part NAME ...: one part, with the load before and after it. A part
# that fails is noted, and the next one runs; the script then exits 1.
bench() {
	echo "$2 before: $(cat /proc/loadavg)" >> "$out/load.txt"
	bin/linux/warmpool egress-bench "$@" 2>&1 | tee -a "$out/summary.txt" || { echo "egress-bench $2 failed" | tee -a "$out/summary.txt"; rc=1; }
	echo "$2 after: $(cat /proc/loadavg)" >> "$out/load.txt"
}

# 10.2, from warm-best's pool, as a client's first session would come.
daemon "$out/first-use.daemon.log" -pool 4 -backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms
bench -part first-use -n 100 -out "$out/first-use"
# 10.3 to 10.6, with no pool, so no idle pool VM runs beside them.
daemon "$out/parts.daemon.log" -pool 0 -max-sessions 10 -backend uffd -prefetch
bench -part throughput -sessions 1,4,8 -bytes "$bytes" -limit 60s -out "$out/throughput"
bench -part calls -n 1000 -every 35ms -out "$out/calls"
bench -part idle -tunnels 0,100,500 -out "$out/idle"
bench -part snapshot -n 5 -out "$out/snapshot"
stop
if [ -f "$out/calls.json" ]; then
	python3 results/ab-egress-2026-12-01/analyze.py calls "$out/calls.json" 2>&1 | tee -a "$out/summary.txt" || rc=1
fi

# 10.3's first baseline, with no warmpoold: the KVM test's relay to a Unix sink.
install -d /srv/warmpool/tmp
WARMPOOL_INTEGRATION=1 WARMPOOL_EGRESS_BYTES=$bytes WARMPOOL_EGRESS_LIMIT=60s TMPDIR=/srv/warmpool/tmp \
	go test -count=1 -v -run '^TestEgressThroughput$' ./internal/vm/ > "$out/tap-relay.txt" 2>&1 || true
grep -h 'tap and relay' "$out/tap-relay.txt" | tee -a "$out/summary.txt" || { echo "tap and relay: no result (tap-relay.txt)" | tee -a "$out/summary.txt"; rc=1; }

# 10.7: main, then main with W1's one-line MAC pin (2b1810f, manager_linux.go)
# taken out, in a copy of the tree. Without it every clone fails its first
# ping, so that run fails, by design; it waits up to 70 s for an answer.
WARMPOOL_INTEGRATION=1 WARMPOOL_ARP_CLONES=20 TMPDIR=/srv/warmpool/tmp \
	go test -count=1 -v -run '^TestCloneReachesHostAfterSnapshot$' ./internal/vm/ > "$out/arp-w1.txt" 2>&1 || true
old=$(mktemp -d /tmp/warmpool-before-w1.XXXXXX)
git archive HEAD | tar -x -C "$old"
git show 2b1810f -- internal/vm/manager_linux.go | (cd "$old" && git apply -R)
(cd "$old" && WARMPOOL_INTEGRATION=1 WARMPOOL_ARP_CLONES=20 WARMPOOL_ARP_WAIT=70s TMPDIR=/srv/warmpool/tmp \
	go test -count=1 -v -run '^TestCloneReachesHostAfterSnapshot$' ./internal/vm/) > "$out/arp-before-w1.txt" 2>&1 || true
rm -rf "$old"
for f in arp-w1 arp-before-w1; do
	echo "$f: $(grep -c 'first ping exit 0' "$out/$f.txt") of $(grep -c 'first ping exit' "$out/$f.txt") clones answered at once" | tee -a "$out/summary.txt"
done
exit $rc
