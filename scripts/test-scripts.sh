#!/usr/bin/env bash
# Offline tests for the Mac-side scripts (bench-matrix.sh, isolation-run.sh),
# build.sh's daemon guard and vm.sh's repo path. The scripts run from a
# scratch copy of the repo reached through a symlink, with stub limactl,
# memory_pressure, pgrep and go first on PATH, a stub scripts/vm.sh, and HOME
# in the scratch dir, so nothing touches Lima, a VM or the network.
# Run on the Mac: scripts/test-scripts.sh
set -euo pipefail
src="$(cd -P "$(dirname "$0")/.." && pwd -P)"
t=$(mktemp -d /tmp/warmpool-test.XXXXXX)
trap 'rm -rf "$t"' EXIT
t=$(cd -P "$t" && pwd -P)
repo=$t/real/repo # physical path; the scripts run from $t/link/repo
st=$t/state       # stub state: instances, up, crash-next, calls
mkdir -p "$t/bin" "$t/buildbin" "$repo/scripts" "$repo/bin/linux" "$st" \
	"$t/home/.lima/warmpool" "$t/home/Library/Logs/DiagnosticReports"
ln -s "$t/real" "$t/link"
cp "$src"/scripts/{bench-matrix,isolation-run,build}.sh "$repo/scripts/"
for b in warmpoold warmpool warmpool-agent; do echo v1 > "$repo/bin/linux/$b"; done
: > "$st/calls"
: > "$t/home/.lima/warmpool/ha.stderr.log"

cat > "$t/bin/limactl" <<'EOF'
#!/bin/sh
echo "limactl $*" >> "$T/calls"
case $1 in
list) cat "$T/instances" ;;
shell) [ -f "$T/up" ] ;;
stop) rm -f "$T/up" ;;
start) touch "$T/up"; echo 5001 > "$HOME/.lima/warmpool/vz.pid" ;;
*) exit 1 ;;
esac
EOF
printf '#!/bin/sh\necho "System-wide memory free percentage: 80%%"\n' > "$t/bin/memory_pressure"
printf '#!/bin/sh\nexit 0\n' > "$t/buildbin/pgrep" # warmpoold "is running"
# shellcheck disable=SC2016 # expands in the stub
printf '#!/bin/sh\necho "go-stub $*" >> "$T/calls"\n' > "$t/buildbin/go"
cat > "$repo/scripts/vm.sh" <<'EOF'
#!/bin/sh
# Stub of the VM side of bench-matrix.sh and isolation-run.sh.
echo "vm.sh $*" >> "$T/calls"
case " $* " in
*" bench "*)
	if [ -f "$T/crash-next" ]; then # the VM dies; macOS reports it, and another VM's crash
		rm -f "$T/crash-next" "$T/up"
		pid=$(cat "$HOME/.lima/warmpool/vz.pid")
		r=$HOME/Library/Logs/DiagnosticReports/com.apple.Virtualization.VirtualMachine
		printf '{}\n{\n  "responsiblePid" : %s,\n}\n' "$pid" > "$r-2099-01-01-000001.ips"
		printf '{}\n{\n  "responsiblePid" : %s0,\n}\n' "$pid" > "$r-2099-01-01-000002.ips"
		exit 1
	fi
	while [ $# -gt 0 ]; do
		case $1 in -n) n=$2 ;; -out) out=$2 ;; esac
		shift
	done
	{ echo iter,source,ready_to_first_exec_ms; seq "$n" | sed 's/$/,cold,1.0/'; } > "$out.csv" ;;
*" summarize "*)
	while [ "$1" != -out ]; do shift; done
	echo '{"summary":{"ready_to_first_exec_ms":{"p50_ms":1,"p99_ms":1,"n":1}}}' > "$2" ;;
esac
EOF
chmod +x "$t/bin/"* "$t/buildbin/"* "$repo/scripts/vm.sh"
export PATH="$t/bin:$PATH" HOME="$t/home" T="$st" LOAD_MAX=100000
[ "$(command -v limactl)" = "$t/bin/limactl" ] || { echo "stub limactl is not first on PATH" >&2; exit 1; }

fails=0
check() { # what, then a command that must succeed
	local what=$1
	shift
	if "$@"; then
		echo "ok   $what"
	else
		echo "FAIL $what"
		sed 's/^/     | /' "$t/out"
		fails=$((fails + 1))
	fi
}
has() { grep -qF -- "$1" "${2:-$t/out}"; }
lacks() { ! has "$@"; }
benches() { grep -c ' bench ' "$st/calls" || true; }
rc=0
run() { # script args...: run a scratch script via the symlink; output in $t/out
	local s=$1
	shift
	rc=0
	(cd "$t/link/repo" && "scripts/$s" "$@") > "$t/out" 2>&1 || rc=$?
}
: > "$t/out"

# vm.sh's repo= line (not the script, which would exec limactl).
line=$(grep '^repo=' "$src/scripts/vm.sh")
# shellcheck disable=SC2016 # $repo expands in the child
check "vm.sh: a symlinked checkout maps to its physical path" \
	[ "$(cd "$t/link/repo" && bash -c "$line"'; echo "$repo"' scripts/vm.sh)" = "$repo" ]
# shellcheck disable=SC2016
check "vm.sh: also when called by a symlinked absolute path" \
	[ "$(bash -c "$line"'; echo "$repo"' "$t/link/repo/scripts/vm.sh")" = "$repo" ]

echo other-vm > "$st/instances"
run bench-matrix.sh results/m 2 1 cold
check "bench-matrix: no warmpool instance: exits 1" [ "$rc" = 1 ]
check "bench-matrix: no warmpool instance: says how to create it" has "limactl create --name=warmpool lima/warmpool.yaml"
run isolation-run.sh results/iso 2
check "isolation-run: no warmpool instance: exits 1" [ "$rc" = 1 ]
check "isolation-run: no warmpool instance: says how to create it" has "limactl create --name=warmpool lima/warmpool.yaml"
check "no warmpool instance: nothing is started" lacks "limactl start" "$st/calls"

echo warmpool > "$st/instances"
touch "$st/up"
run isolation-run.sh results/iso 2
check "isolation-run: runs" [ "$rc" = 0 ]
check "isolation-run: -out is the physical path" has "-out $repo/results/iso " "$st/calls"

rm -f "$st/up"
m=$repo/results/m
run bench-matrix.sh results/m 2 1 cold
check "bench-matrix: runs" [ "$rc" = 0 ]
check "bench-matrix: starts a stopped VM" has "limactl start warmpool" "$st/calls"
check "bench-matrix: logs a VM stopped at start" has "VM not running at start" "$m/crashes.log"
check "bench-matrix: does not count it as a crash" has "crashes: 0"
check "bench-matrix: paths given to the VM are physical" has "-out $m/cold/chunk-0" "$st/calls"
check "bench-matrix: the chunk records its build" has "build: " "$m/cold/chunk-0.env"

n=$(benches)
run bench-matrix.sh results/m 2 1 cold
check "resume, same build: accepted" [ "$rc" = 0 ]
check "resume, same build: no chunk rerun" [ "$(benches)" = "$n" ]
check "resume: ENV.txt keeps both runs" [ "$(grep -c '^date: ' "$m/ENV.txt")" = 2 ]

echo v2 > "$repo/bin/linux/warmpoold"
run bench-matrix.sh results/m 4 1 cold
check "resume, other build: exits 1" [ "$rc" = 1 ]
check "resume, other build: says why" has "not from this build and config"
check "resume, other build: runs no chunk" [ "$(benches)" = "$n" ]

c=$repo/results/c
echo 4242 > "$HOME/.lima/warmpool/vz.pid"
old=$HOME/Library/Logs/DiagnosticReports/com.apple.Virtualization.VirtualMachine-2099-12-31-235959.ips
printf '{}\n{\n  "responsiblePid" : 4242,\n}\n' > "$old" # same pid, but from long ago
touch -t 200001010000 "$old"
touch "$st/up" "$st/crash-next"
run bench-matrix.sh results/c 2 1 cold
check "crash: the run completes" [ "$rc" = 0 ]
check "crash: counted" has "crashes: 1"
check "crash: cites this VM's report, not another VM's or an old one" \
	has "report: com.apple.Virtualization.VirtualMachine-2099-01-01-000001.ips" "$c/crashes.log"
check "crash: the chunk is rerun" [ -f "$c/cold/chunk-0.csv" ]

rc=0
(cd "$t/link/repo" && PATH="$t/buildbin:$PATH" exec scripts/build.sh) > "$t/out" 2>&1 || rc=$?
check "build.sh: refuses while warmpoold runs: exits 1" [ "$rc" = 1 ]
check "build.sh: refuses while warmpoold runs: says so" has "warmpoold is running; stop it first"
check "build.sh: refuses while warmpoold runs: builds nothing" lacks "go-stub" "$st/calls"

[ "$fails" = 0 ] || { echo "$fails failed" >&2; exit 1; }
echo "all passed"
