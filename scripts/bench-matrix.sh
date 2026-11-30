#!/usr/bin/env bash
# Run the latency benchmark matrix from the Mac.
#
# Each configuration runs in chunks: start warmpoold in the Lima VM, run
# `warmpool bench` for one chunk, stop the daemon. The Mac's load average is
# recorded around every chunk (the host is shared, and contention shows up
# directly in nested-VM latency). If the VM dies (macOS Hypervisor.framework
# abort, see results/hvf-crash/), the crash is logged, the VM is restarted
# and the chunk is rerun. Chunks are merged with `warmpool summarize`.
# Rerunning into the same out dir resumes; it stops if a chunk of the same
# configuration came from another build or config, or if any chunk there ran
# on another template snapshot.
#
# Usage: scripts/bench-matrix.sh <out-dir-inside-repo> [n] [chunk] [configs...]
set -euo pipefail
# Physical paths: the VM mounts the repo by its real path, not via symlinks.
cd -P "$(dirname "$0")/.."
out=${1:?out dir}
n=${2:-100}
chunk=${3:-10}
shift $(( $# < 3 ? $# : 3 ))
# The source this run measures, taken before anything is written to $out.
# results/ is committed data, so changes there do not make it -dirty.
rev="$(git rev-parse --short HEAD)$(git diff --quiet HEAD -- . ':(exclude)results' || echo -dirty)"
mkdir -p "$out"
out=$(cd -P "$out" && pwd -P)
case "$out" in "$PWD"/*) ;; *) echo "out dir must be inside the repo (shared with the VM)" >&2; exit 2 ;; esac

# with_timeout SECONDS CMD...: macOS has no timeout(1), and limactl ignores
# SIGALRM, so a watchdog SIGKILLs the command (an ssh into a dead VM hangs).
# The watchdog also kills it early when Lima logs that the VM died.
HA_LOG=~/.lima/warmpool/ha.stderr.log
with_timeout() {
	local t=$1
	shift
	"$@" &
	local pid=$!
	local from
	from=$(( $(wc -c < "$HA_LOG" 2>/dev/null || echo 0) + 1 ))
	# Off stdout, or $(vm ...) would wait for the watchdog's sleep to end.
	(
		for _ in $(seq $(( t / 5 ))); do
			sleep 5
			kill -0 "$pid" 2>/dev/null || exit 0
			if tail -c +"$from" "$HA_LOG" 2>/dev/null | grep -q "no longer live"; then
				break
			fi
		done
		kill -9 "$pid" 2>/dev/null
	) > /dev/null 2>&1 &
	local dog=$!
	local rc=0
	wait "$pid" 2>/dev/null || rc=$?
	kill "$dog" 2>/dev/null || true
	wait "$dog" 2>/dev/null || true
	return "$rc"
}

# wait_quiet: the Mac is shared; skip extreme load spikes by waiting (up to
# 5 min) for the 1-minute load average to drop under LOAD_MAX. Every chunk
# records the load it actually ran under.
wait_quiet() {
	for _ in $(seq 10); do
		[ "$(sysctl -n vm.loadavg | awk '{print int($2)}')" -lt "${LOAD_MAX:-150}" ] && return 0
		sleep 30
	done
	echo "$(date -u +%FT%TZ) load still $(sysctl -n vm.loadavg) after 5 min; running anyway" >> "$out/crashes.log"
}
vm() { with_timeout "${VM_TIMEOUT:-600}" scripts/vm.sh "$@"; }

# vm_up: the VM answers. Remember the process that runs it (macOS crash
# reports name it as responsiblePid) and when it last answered.
seen=$(mktemp /tmp/warmpool-seen.XXXXXX)
trap 'rm -f "$seen"' EXIT
vz_pid=""
vm_up() {
	vz_pid=$(cat ~/.lima/warmpool/vz.pid 2>/dev/null || true)
	touch "$seen"
}

# crash_report: the name of this VM's crash report, waiting up to a minute
# for ReportCrash to write it. Other workflows' Lima VMs crash too, so only a
# report newer than the VM's last answer that names its process counts.
crash_report() {
	local f
	if [ -n "$vz_pid" ]; then
		for _ in $(seq 12); do
			f=$(find ~/Library/Logs/DiagnosticReports -maxdepth 1 -name 'com.apple.Virtualization.VirtualMachine-*.ips' -newer "$seen" \
				-exec grep -lE "\"responsiblePid\" : $vz_pid([^0-9]|\$)" {} + 2>/dev/null | sort | tail -1 || true)
			[ -z "$f" ] || { basename "$f"; return 0; }
			sleep 5
		done
	fi
	echo none
}

# ensure_vm [start]: make sure the VM answers, restarting it if not. A VM
# that stops answering during the run is logged as a crash (counted at the
# end). One that is down at the start may just be stopped (the shared-host rule), so
# the first call passes "start" and that is not counted.
ensure_vm() {
	# `limactl start` on a missing instance creates one from Lima's default
	# template (no nested virt, home mounted), so require ours to exist.
	limactl list -q 2>/dev/null | grep -x warmpool > /dev/null ||
		{ echo "no Lima instance warmpool; create it: limactl create --name=warmpool lima/warmpool.yaml" >&2; exit 1; }
	if with_timeout 30 limactl shell warmpool true 2>/dev/null; then
		vm_up
		return 0
	fi
	if [ "${1:-}" = start ]; then
		echo "$(date -u +%FT%TZ) VM not running at start; starting it" | tee -a "$out/crashes.log" >&2
	else
		echo "$(date -u +%FT%TZ) VM unresponsive; report: $(crash_report)" | tee -a "$out/crashes.log" >&2
	fi
	for attempt in 1 2 3 4; do
		limactl stop -f warmpool > /dev/null 2>&1 || true
		until [ "$(memory_pressure -Q | awk '/percentage/{print $5+0}')" -ge 25 ]; do sleep 10; done
		if limactl start warmpool --tty=false > /dev/null 2>&1 && with_timeout 30 limactl shell warmpool true; then
			vm_up
			echo "$(date -u +%FT%TZ) VM restarted (attempt $attempt)" >> "$out/crashes.log"
			vm scripts/setup-host.sh > /dev/null
			return 0
		fi
		sleep 20
	done
	echo "VM did not come back" >&2
	exit 1
}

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

# chunk_id FLAGS...: what chunks must share to be merged: the daemon flags and
# the binaries they ran (the agent is also in the rootfs). Every chunk in the
# out dir must also share the template snapshot, which is known once
# warmpoold has started (same_template).
chunk_id() {
	echo "config: warmpoold $*"
	echo "build: $( (cd bin/linux && shasum -a 256 warmpoold warmpool warmpool-agent) | shasum -a 256 | cut -c1-16)"
}

# template_id FLAGS...: which snapshot warmpoold restores from (it builds the
# template when it is missing): its created time. With -prefetch also the
# size of the working set it prefetches. No other config reads the working
# set, and warmpoold records a missing one only with -prefetch, so for the
# others a new size is the same snapshot.
# shortcut: reads the default -state and -template; parse them from the
# flags if a matrix line sets either.
template_id() {
	local keys=created
	case " $* " in *" -prefetch "*) keys='created|working_set_pages' ;; esac
	vm cat /srv/warmpool/state/templates/base/meta.json | grep -oE "\"($keys)\": *\"?[^\",}]*" |
		sed 's/[" ]//g; s/:/=/' | paste -sd ' ' -
}

# same_template LINE: an out dir measures one template snapshot, so LINE must
# match the template line of every finished chunk 0 there, of any config.
# Rebuilds from the same binaries differ by up to 2x in warm latency
# (results/template-variance-2026-11-30). A chunk from before this check has
# no template line, so its out dir takes no new chunk. Stops the daemon and
# exits if the template differs.
same_template() {
	local f ref now
	for f in "$out"/*/chunk-0.csv; do
		[ -f "$f" ] || continue
		ref=$(grep '^template: ' "${f%.csv}.env" || echo "template: not recorded")
		now=$1
		# Only -prefetch chunks record the working set: compare it when both did.
		if [[ $ref != *" working_set_pages="* || $now != *" working_set_pages="* ]]; then
			ref=${ref% working_set_pages=*} now=${now% working_set_pages=*}
		fi
		[ "$ref" = "$now" ] && continue
		echo "${f%.csv}.env ran on another template (${ref#template: }; now: ${now#template: }); use a new out dir" >&2
		stop_daemon
		exit 1
	done
}

run_chunk() { # dir k mode iters flags...
	local dir=$1 k=$2 mode=$3 iters=$4 tpl
	shift 4
	{
		chunk_id "$@"
		echo "source: $rev"
		echo "mac_load_before: $(sysctl -n vm.loadavg)"
	} > "$dir/chunk-$k.env"
	start_daemon "$@" &&
		tpl="template: $(template_id "$@")" &&
		echo "$tpl" >> "$dir/chunk-$k.env" &&
		same_template "$tpl" &&
		vm bin/linux/warmpool bench -mode "$mode" -n "$iters" -out "$dir/chunk-$k" > /dev/null &&
		echo "mac_load_after: $(sysctl -n vm.loadavg)" >> "$dir/chunk-$k.env" &&
		vm bash -c 'cat /tmp/warmpool-daemon.log' > "$dir/chunk-$k.daemon.log" &&
		stop_daemon
}

# chunk_once NAME MODE ITERS FLAGS...: run the next chunk of a configuration
# (resuming from the chunks already on disk). Returns 1 when it is complete.
# Exits if a chunk on disk has another chunk_id: merging it would mix builds.
chunk_once() {
	local name=$1 mode=$2 iters=$3
	shift 3
	local dir="$out/$name" k=0 done_n=0 id
	id=$(chunk_id "$@")
	mkdir -p "$dir"
	while [ -f "$dir/chunk-$k.csv" ]; do
		if [ "$(grep -E '^(config|build): ' "$dir/chunk-$k.env" 2>/dev/null)" != "$id" ]; then
			echo "$dir/chunk-$k.env: not from this build and config; use a new out dir" >&2
			exit 1
		fi
		done_n=$(( done_n + $(tail -n +2 "$dir/chunk-$k.csv" | wc -l) ))
		k=$((k + 1))
	done
	[ "$done_n" -lt "$iters" ] || return 1
	local c=$(( iters - done_n < chunk ? iters - done_n : chunk ))
	local tries=0
	echo "== $name chunk $k ($mode, $done_n/$iters done, warmpoold $*)"
	wait_quiet
	until ensure_vm && run_chunk "$dir" "$k" "$mode" "$c" "$@"; do
		rm -f "$dir/chunk-$k.csv" "$dir/chunk-$k.json"
		tries=$((tries + 1))
		echo "$(date -u +%FT%TZ) $name chunk $k failed (try $tries)" >> "$out/crashes.log"
		[ "$tries" -lt 5 ] || { echo "$name chunk $k failed 5 times" >&2; exit 1; }
	done
	return 0
}

summarize_config() {
	local name=$1
	vm bin/linux/warmpool summarize -out "$out/$name.json" "$out/$name"/chunk-*.csv > /dev/null
	python3 -c "import json;s=json.load(open('$out/$name.json'))['summary']['ready_to_first_exec_ms'];print('   $name ready_to_first_exec p50 %.1f ms  p99 %.1f ms  (n=%d)'%(s['p50_ms'],s['p99_ms'],s['n']))"
}

ensure_vm start
# One entry per run (a resumed run adds one); each chunk-k.env names its build.
{
	echo "date: $(date -u +%FT%TZ)"
	echo "mac: $(sysctl -n machdep.cpu.brand_string), $(sysctl -n hw.ncpu) cpus, macOS $(sw_vers -productVersion)"
	# shellcheck disable=SC2016 # expands in the VM
	vm bash -c 'echo "vm: $(uname -r), $(nproc) vcpus, $(free -m | awk "/Mem/{print \$2}") MiB"; /srv/warmpool/bin/firecracker --version | head -1'
	echo "commit: $rev"
} >> "$out/ENV.txt"
vm scripts/setup-host.sh > /dev/null
touch "$out/crashes.log"

common=(-mem 256 -vcpus 1)
# name mode iterations flags (one configuration per line)
matrix() {
	cat <<M
cold cold $n ${common[*]} -pool 0
restore-file restore $n ${common[*]} -pool 0 -backend file
restore-uffd restore $n ${common[*]} -pool 0 -backend uffd
restore-uffd-ws restore $n ${common[*]} -pool 0 -backend uffd -prefetch
warm-file warm $n ${common[*]} -pool 4 -backend file
warm-uffd warm $n ${common[*]} -pool 4 -backend uffd
warm-uffd-ws warm $n ${common[*]} -pool 4 -backend uffd -prefetch
warm-file-hold warm $n ${common[*]} -pool 4 -backend file -refill-delay 500ms
warm-uffd-ws-hold warm $n ${common[*]} -pool 4 -backend uffd -prefetch -refill-delay 500ms
warm-file-prewarm warm $n ${common[*]} -pool 4 -backend file -prewarm
warm-uffd-ws-prewarm warm $n ${common[*]} -pool 4 -backend uffd -prefetch -prewarm
warm-best warm $n ${common[*]} -pool 4 -backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms
warm-best-ksm warm $n ${common[*]} -pool 4 -backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms -ksm
warm-file-running warm $n ${common[*]} -pool 4 -backend file -prewarm -pool-running -refill-delay 500ms
warm-best-p16 warm $n ${common[*]} -pool 16 -backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms
warm-best-ksm-p16 warm $n ${common[*]} -pool 16 -backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms -ksm
warm-file-running-p16 warm $n ${common[*]} -pool 16 -backend file -prewarm -pool-running -refill-delay 500ms
M
}
want() { [ ${#configs[@]} -eq 0 ] && return 0; local x; for x in "${configs[@]}"; do [ "$x" = "$1" ] && return 0; done; return 1; }
configs=("$@")
# Round-robin: one chunk per configuration per round, so every configuration
# runs under the same mix of host load over time.
progress=1
while [ "$progress" = 1 ]; do
	progress=0
	while read -r name mode iters flags; do
		want "$name" || continue
		# shellcheck disable=SC2086 # flags are words
		if chunk_once "$name" "$mode" "$iters" $flags < /dev/null; then progress=1; fi
	done < <(matrix)
done
while read -r name _; do
	want "$name" && summarize_config "$name" < /dev/null
done < <(matrix)
echo "crashes: $(grep -c unresponsive "$out/crashes.log" || true)"
