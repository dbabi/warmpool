#!/usr/bin/env bash
# W3 (#6), egress off: warmpoold from main before W3 (arm A) against W3's
# (arm B), warm-best, one template, interleaved chunks of 10 with the order
# rotating each round, n = 50 per arm. Both binaries are built the same way
# on the Mac (run.sh). Run in the Lima VM: scripts/vm.sh <this file>.
set -euo pipefail
cd "$(dirname "$0")/../.."
out=${OUT:-results/egress-wiring-2026-12-01/ab}
mkdir -p "$out/A" "$out/B"
S=/run/warmpool/warmpool.sock
flags="-mem 256 -vcpus 1 -pool 4 -backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms"
stop() { pkill -TERM -x warmpoold || true; for _ in $(seq 100); do pgrep -x warmpoold > /dev/null || return 0; sleep 0.2; done; }
for r in 1 2 3 4 5; do
	order="A B"
	[ $((r % 2)) = 0 ] && order="B A"
	for v in $order; do
		[ -f "$out/$v/chunk-$r.json" ] && continue
		stop
		# shellcheck disable=SC2086 # flags are words
		setsid nohup "bin/ab-egress-$v/warmpoold" $flags > "$out/$v/chunk-$r.daemon.log" 2>&1 < /dev/null &
		for _ in $(seq 1500); do curl -sf --unix-socket $S http://localhost/v1/stats 2> /dev/null | grep -q '"pool":{"target":4,"ready":4' && break; sleep 0.2; done
		echo "load before: $(cat /proc/loadavg)" > "$out/$v/chunk-$r.env"
		bin/linux/warmpool bench -mode warm -n 10 -out "$out/$v/chunk-$r" > /dev/null
		echo "load after: $(cat /proc/loadavg)" >> "$out/$v/chunk-$r.env"
		echo "round $r $v: p50 $(grep -A3 '"ready_to_first_exec"' "$out/$v/chunk-$r.json" | grep -o '"p50_ms": [0-9.]*' | head -1)"
	done
done
stop
for v in A B; do bin/linux/warmpool summarize -out "$out/$v.json" "$out/$v"/chunk-*.csv > /dev/null; done
