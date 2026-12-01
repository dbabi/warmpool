#!/usr/bin/env bash
# #9: the working-set recording of main (arm A) against the one that pauses
# like a pool VM (arm B), on one host. Each chunk starts an arm's warmpoold with
# -record-ws, so the template's working set is recorded that arm's way, then
# takes 30 warm claims. 3 templates x 5 rounds x 2 arms, the arms' order
# alternating by round. Run as root after run.sh built the templates:
#   OUT=<dir> results/bimodal-x86-2026-12-01/ab.sh
set -euo pipefail
cd "$(dirname "$0")/../.."
out=${OUT:-results/bimodal-x86-2026-12-01/ab}
S=/run/warmpool/warmpool.sock
api() { curl -sf --unix-socket $S "$@"; }
flags="-mem 256 -vcpus 1 -pool 4 -backend uffd -prefetch -prewarm -refill-delay 500ms"
stop() { pkill -TERM -x warmpoold || true; for _ in $(seq 100); do pgrep -x warmpoold > /dev/null || return 0; sleep 0.2; done; }
for r in 0 1 2 3 4; do
	order="A B"
	[ $((r % 2)) = 1 ] && order="B A"
	for k in 1 2 3; do
		for v in $order; do
			t=bimodal-$k
			mkdir -p "$out/$v/bimodal/$t"
			[ -f "$out/$v/bimodal/$t/chunk-$r.json" ] && continue
			stop
			# shellcheck disable=SC2086 # flags are words
			setsid nohup "bin/ab-ws-$v/warmpoold" $flags -record-ws -template "$t" > "$out/$v/bimodal/$t/chunk-$r.daemon.log" 2>&1 < /dev/null &
			for _ in $(seq 1500); do api http://localhost/v1/stats 2> /dev/null | grep -q '"pool":{"target":4,"ready":4' && break; sleep 0.2; done
			bin/linux/warmpool bench -mode warm -n 30 -template "$t" -out "$out/$v/bimodal/$t/chunk-$r" > /dev/null
			echo "round $r $t $v: p50 $(grep -A3 '"ready_to_first_exec"' "$out/$v/bimodal/$t/chunk-$r.json" | grep -o '"p50_ms": [0-9.]*' | head -1)"
		done
	done
done
stop
