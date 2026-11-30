#!/usr/bin/env bash
# #8, step 5: a two-template burst, fixed -pool 4 against demand sizing.
# Run in the Lima VM: scripts/vm.sh results/pools-burst-2026-11-30/run.sh
# Interleaved: each round runs one chunk of every config, each chunk with a
# fresh daemon. A rerun skips chunks that have their .json.
set -euo pipefail
cd "$(dirname "$0")/../.."
out=results/pools-burst-2026-11-30
S=/run/warmpool/warmpool.sock
api() { curl -sf --unix-socket $S "$@"; }
common="-mem 256 -vcpus 1 -backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms -max-sessions 16"
configs() {
	cat <<C
fixed -pool 4
fixed-both -pool 4 -pools alt-smoke=4
auto -pool 4 -pool-auto -pool-max 4
C
}
for k in 0 1; do
	while read -r name flags; do
		[ -f "$out/$name/chunk-$k.json" ] && continue
		mkdir -p "$out/$name"
		pkill -TERM -x warmpoold || true
		for _ in $(seq 50); do pgrep -x warmpoold > /dev/null || break; sleep 0.2; done
		# shellcheck disable=SC2086 # flags are words
		setsid nohup bin/linux/warmpoold $common $flags > "$out/$name/chunk-$k.daemon.log" 2>&1 < /dev/null &
		for _ in $(seq 900); do api http://localhost/v1/stats 2> /dev/null | grep -q '"pool":{"target":4,"ready":4' && break; sleep 0.2; done
		sleep 2 # every fixed pool full too
		{ echo "config: warmpoold $common $flags"; echo "vm_load_before: $(cat /proc/loadavg)"; } > "$out/$name/chunk-$k.env"
		bin/linux/warmpool burst -templates base,alt-smoke -size 4 -rounds 5 -gap 3s -out "$out/$name/chunk-$k" > /dev/null
		echo "vm_load_after: $(cat /proc/loadavg)" >> "$out/$name/chunk-$k.env"
		api http://localhost/v1/stats >> "$out/$name/chunk-$k.env"
		echo "chunk $k $name done"
	done < <(configs)
done
pkill -TERM -x warmpoold || true
