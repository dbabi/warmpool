#!/usr/bin/env bash
# Memory per pooled microVM, for a set of warmpoold configurations and pool
# sizes (#7). Run inside the VM as root: scripts/vm.sh scripts/memory-run.sh
# <out-dir-in-repo> [pool sizes...]. For each configuration and size it
# starts warmpoold, waits for the pool to fill (and, with -ksm, for ksmd to
# finish two full scans), probes every microVM with `warmpool memprobe`
# (which also records ksmd's CPU time, so after minus before is its cost),
# and stops the daemon. MemAvailable is probed before each start too.
# Rerunning into the same out dir skips pairs that already have an "after"
# probe, so a run the macOS Hypervisor.framework abort cut short (#10) resumes
# once the VM is back. MEM_CONFIGS="name ..." limits the configurations.
set -euo pipefail
cd "$(dirname "$0")/.."
out=${1:?out dir}
shift
sizes=("$@")
[ ${#sizes[@]} -gt 0 ] || sizes=(4 16)
mkdir -p "$out"
S=/run/warmpool/warmpool.sock
stop() {
	pkill -TERM -x warmpoold || true
	for _ in $(seq 100); do pgrep -x warmpoold > /dev/null || return 0; sleep 0.2; done
	echo "warmpoold did not stop" >&2
	exit 1
}
ready() { curl -sf --unix-socket "$S" http://localhost/v1/stats | grep -o '"ready":[0-9]*' | cut -d: -f2; }
configs() {
	cat <<C
warm-best -backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms
warm-best-ksm -backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms -ksm
warm-file-running -backend file -prewarm -pool-running -refill-delay 500ms
C
}
while read -r name flags; do
	[ -z "${MEM_CONFIGS:-}" ] || [[ " $MEM_CONFIGS " == *" $name "* ]] || continue
	for n in "${sizes[@]}"; do
		grep -qF "\"label\":\"$name pool=$n after\"" "$out/memprobe.jsonl" 2>/dev/null && continue
		stop
		echo 0 > /sys/kernel/mm/ksm/run # each run starts with ksmd off; -ksm turns it on
		sync
		echo 1 > /proc/sys/vm/drop_caches # shared-host rule: own VM only
		sleep 2
		bin/linux/warmpool memprobe -label "$name pool=$n before" -out "$out/memprobe.jsonl"
		# shellcheck disable=SC2086 # flags are words
		setsid nohup bin/linux/warmpoold $flags -pool "$n" -max-sessions 16 > "$out/$name-pool$n.daemon.log" 2>&1 < /dev/null &
		for _ in $(seq 1800); do [ "$(ready 2>/dev/null || echo 0)" = "$n" ] && break; sleep 0.2; done
		[ "$(ready)" = "$n" ] || { echo "$name pool=$n: pool did not fill" >&2; exit 1; }
		if [[ $flags == *-ksm* ]]; then
			s0=$(cat /sys/kernel/mm/ksm/full_scans)
			for _ in $(seq 240); do [ $(( $(cat /sys/kernel/mm/ksm/full_scans) - s0 )) -ge 2 ] && break; sleep 0.5; done
		else
			sleep 10
		fi
		bin/linux/warmpool memprobe -label "$name pool=$n after" -out "$out/memprobe.jsonl"
	done
done < <(configs)
stop
echo 0 > /sys/kernel/mm/ksm/run
echo "done: $out/memprobe.jsonl"
