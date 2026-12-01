#!/usr/bin/env bash
# #9: is the paused pool's slow mode a property of the template or of the
# daemon run? Run in the Lima VM: scripts/vm.sh results/bimodal-2026-12-01/run.sh
# Three fresh templates (bimodal-1..3), then 5 rounds; each round runs one
# chunk per template, each chunk a fresh daemon and 30 warm claims. A rerun
# skips templates that exist and chunks that have their .json.
set -euo pipefail
cd "$(dirname "$0")/../.."
out=${OUT:-results/bimodal-2026-12-01}
S=/run/warmpool/warmpool.sock
api() { curl -sf --unix-socket $S "$@"; }
flags="-mem 256 -vcpus 1 -pool 4 -backend uffd -prefetch -prewarm -refill-delay 500ms"
stop() { pkill -TERM -x warmpoold || true; for _ in $(seq 100); do pgrep -x warmpoold > /dev/null || return 0; sleep 0.2; done; }
start() { # template, log
	stop
	# shellcheck disable=SC2086 # flags are words
	setsid nohup bin/linux/warmpoold $flags -template "$1" > "$2" 2>&1 < /dev/null &
	for _ in $(seq 1500); do api http://localhost/v1/stats 2> /dev/null | grep -q '"pool":{"target":4,"ready":4' && return 0; sleep 0.2; done
	echo "pool of $1 did not fill" >&2
	return 1
}
for k in 1 2 3; do
	t=bimodal-$k
	[ -f "/srv/warmpool/state/templates/$t/meta.json" ] && continue
	mkdir -p "$out/$t"
	start "$t" "$out/$t/build.daemon.log"
	cp "/srv/warmpool/state/templates/$t/meta.json" "$out/$t/template.meta.json"
	echo "built $t"
done
if [ -n "${TEMPLATES_ONLY:-}" ]; then # results/bimodal-x86-2026-12-01/ab.sh takes it from here
	stop
	exit 0
fi
for r in 0 1 2 3 4; do
	for k in 1 2 3; do
		t=bimodal-$k
		[ -f "$out/$t/chunk-$r.json" ] && continue
		start "$t" "$out/$t/chunk-$r.daemon.log"
		{ echo "config: warmpoold $flags -template $t"; echo "template: $(grep -o '"created": *"[^"]*"' "/srv/warmpool/state/templates/$t/meta.json")"; echo "vm_load_before: $(cat /proc/loadavg)"; } > "$out/$t/chunk-$r.env"
		bin/linux/warmpool bench -mode warm -n 30 -template "$t" -out "$out/$t/chunk-$r" > /dev/null
		echo "vm_load_after: $(cat /proc/loadavg)" >> "$out/$t/chunk-$r.env"
		echo "round $r $t: p50 $(grep -A3 '"ready_to_first_exec"' "$out/$t/chunk-$r.json" | grep -o '"p50_ms": [0-9.]*' | head -1)"
	done
done
stop
