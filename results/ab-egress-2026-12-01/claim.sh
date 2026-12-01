#!/usr/bin/env bash
# docs/design/egress.md, 10.1: the claim path with egress off and on. Arm A
# is warmpoold before W3 (8249d3d), arm B main with egress off, arm C main
# with egress on (-egress-gateway) and scripts/gateway.sh's gateway running.
# Both configs of the design, warm-best and restore-uffd-ws (a pool miss),
# on one template, in interleaved chunks of 10 claims: each round runs each
# config's arms in an order that rotates by round. ROUNDS=10 is n = 100 per
# arm and config. One warmpoold per chunk. A chunk already written is kept,
# so a rerun resumes. Run as root, with bin/ab-egress-A/warmpoold and
# bin/ab-egress-B/warmpoold built and the gateway started:
#   OUT=<dir> results/ab-egress-2026-12-01/claim.sh
set -euo pipefail
cd "$(dirname "$0")/../.."
out=${OUT:-results/ab-egress-2026-12-01/claim}
rounds=${ROUNDS:-10}
S=/run/warmpool/warmpool.sock
api() { curl -sf --unix-socket $S "$@"; }
stop() { pkill -TERM -x warmpoold || true; for _ in $(seq 100); do pgrep -x warmpoold > /dev/null || return 0; sleep 0.2; done; }
common="-mem 256 -vcpus 1"
declare -A flags=(
	[warm-best]="$common -pool 4 -backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms"
	[restore-uffd-ws]="$common -pool 0 -backend uffd -prefetch"
)
declare -A mode=([warm-best]=warm [restore-uffd-ws]=restore)
# start ARM CONFIG LOG: one warmpoold, ready for the config's claims.
start() {
	local bin=bin/ab-egress-$1/warmpoold f=${flags[$2]}
	if [ "$1" = C ]; then
		bin=bin/ab-egress-B/warmpoold
		f+=" -egress-gateway /run/warmpool-gw"
	fi
	stop
	# shellcheck disable=SC2086 # flags are words
	setsid nohup "$bin" $f > "$3" 2>&1 < /dev/null &
	for _ in $(seq 1500); do
		s=$(api http://localhost/v1/stats 2> /dev/null) || { sleep 0.2; continue; }
		if [ "$2" = warm-best ] && ! grep -q '"pool":{"target":4,"ready":4' <<< "$s"; then sleep 0.2; continue; fi
		# Arm C: the gateway's sessions too, so no claim waits for the Registrar to connect.
		if [ "$1" = C ] && ! grep -q '"connected":true' <<< "$s"; then sleep 0.2; continue; fi
		return 0
	done
	echo "warmpoold ($1, $2) did not get ready" >&2
	return 1
}
# The one template, built once by arm B: arms A and C use it as it is.
mkdir -p "$out"
# warmpoold logs no key. Redact its logs anyway, as the isolation check does.
trap 'find "$out" -name "*.daemon.log" -exec sed -i -E "s/sk-""ant-[A-Za-z0-9_-]+/[key]/g" {} +' EXIT
if [ ! -f "$out/template.txt" ]; then
	start B warm-best "$out/template.daemon.log"
	stop
	sed -n 's/.*"created": *"\([^"]*\)".*/created \1/p' /srv/warmpool/state/templates/base/meta.json > "$out/template.txt"
fi
arms=(A B C)
for r in $(seq "$rounds"); do
	order="${arms[r % 3]} ${arms[(r + 1) % 3]} ${arms[(r + 2) % 3]}"
	for cfg in warm-best restore-uffd-ws; do
		for v in $order; do
			d=$out/$cfg/$v
			mkdir -p "$d"
			[ -f "$d/chunk-$r.json" ] && continue
			start "$v" "$cfg" "$d/chunk-$r.daemon.log"
			{
				echo "load before: $(cat /proc/loadavg)"
				echo "template: $(cat "$out/template.txt")"
			} > "$d/chunk-$r.env"
			bin/linux/warmpool bench -mode "${mode[$cfg]}" -n 10 -out "$d/chunk-$r" > /dev/null
			echo "load after: $(cat /proc/loadavg)" >> "$d/chunk-$r.env"
			echo "round $r $cfg $v: p50 $(grep -A3 '"ready_to_first_exec"' "$d/chunk-$r.json" | grep -o '"p50_ms": [0-9.]*' | head -1)"
		done
	done
done
stop
