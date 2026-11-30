#!/usr/bin/env bash
# Run the latency benchmark matrix from the Mac. For each configuration it
# starts warmpoold in the Lima VM, runs `warmpool bench`, stops the daemon,
# and records the Mac's load average around the run (the host is shared, and
# contention shows up directly in nested-VM latency).
# Usage: scripts/bench-matrix.sh <out-dir> [n]
set -euo pipefail
cd "$(dirname "$0")/.."
out=${1:?out dir}
n=${2:-100}
mkdir -p "$out"
out=$(cd "$out" && pwd)
case "$out" in "$PWD"/*) ;; *) echo "out dir must be inside the repo (shared with the VM)" >&2; exit 2 ;; esac
vm() { scripts/vm.sh "$@"; }

start_daemon() { # args: warmpoold flags
	vm bash -c "pkill -TERM -x warmpoold || true; for i in \$(seq 50); do pgrep -x warmpoold >/dev/null || break; sleep 0.2; done
		setsid nohup bin/linux/warmpoold $* > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
		for i in \$(seq 600); do [ -S /run/warmpool/warmpool.sock ] && curl -sf --unix-socket /run/warmpool/warmpool.sock http://localhost/healthz >/dev/null && exit 0; sleep 0.2; done
		echo 'daemon did not start' >&2; tail -20 /tmp/warmpool-daemon.log >&2; exit 1"
}
stop_daemon() {
	# shellcheck disable=SC2016 # expands in the VM
	vm bash -c 'pkill -TERM -x warmpoold || true; for i in $(seq 100); do pgrep -x warmpoold >/dev/null || exit 0; sleep 0.2; done; echo "daemon still running" >&2'
}

run() { # name mode iterations daemon-flags...
	local name=$1 mode=$2 iters=$3
	shift 3
	echo "== $name ($mode, n=$iters, warmpoold $*)"
	start_daemon "$@"
	{
		echo "config: warmpoold $*"
		echo "mac_load_before: $(sysctl -n vm.loadavg)"
	} > "$out/$name.env"
	vm bin/linux/warmpool bench -mode "$mode" -n "$iters" -out "$out/$name" > /dev/null
	echo "mac_load_after: $(sysctl -n vm.loadavg)" >> "$out/$name.env"
	vm bash -c 'cat /tmp/warmpool-daemon.log' > "$out/$name.daemon.log"
	stop_daemon
	grep -A7 '"ready_to_first_exec"' "$out/$name.json" | grep -E 'p50|p99'
}

{
	echo "date: $(date -u +%FT%TZ)"
	echo "mac: $(sysctl -n machdep.cpu.brand_string), $(sysctl -n hw.ncpu) cpus, macOS $(sw_vers -productVersion)"
	# shellcheck disable=SC2016 # expands in the VM
	vm bash -c 'echo "vm: $(uname -r), $(nproc) vcpus, $(free -m | awk "/Mem/{print \$2}") MiB"; /srv/warmpool/bin/firecracker --version | head -1'
	echo "commit: $(git rev-parse --short HEAD)"
} > "$out/ENV.txt"

vm scripts/setup-host.sh > /dev/null
common=(-mem 256 -vcpus 1)
run cold            cold    "$((n / 2))" "${common[@]}" -pool 0
run restore-file    restore "$n" "${common[@]}" -pool 0 -backend file
run restore-uffd    restore "$n" "${common[@]}" -pool 0 -backend uffd
run restore-uffd-ws restore "$n" "${common[@]}" -pool 0 -backend uffd -prefetch
run warm-file       warm    "$n" "${common[@]}" -pool 4 -backend file
run warm-uffd       warm    "$n" "${common[@]}" -pool 4 -backend uffd
run warm-uffd-ws    warm    "$n" "${common[@]}" -pool 4 -backend uffd -prefetch
