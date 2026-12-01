#!/usr/bin/env bash
# Offline tests for the Mac-side scripts (bench-matrix.sh, isolation-run.sh),
# build.sh's daemon guard and template cleanup, and vm.sh's repo path. The
# scripts run from a scratch copy of the repo reached through a symlink, with
# stub limactl, memory_pressure, pgrep, go and sleep first on PATH, stub
# scripts/vm.sh and scripts/build-rootfs.sh, and HOME in the scratch dir, so
# nothing touches Lima, a VM or the network. Like Lima, the stub limactl
# offers to start a stopped VM when run from a terminal; script(1) gives a
# run one. The copy is a git repo with results/ committed, as this one is.
# Run on the Mac: scripts/test-scripts.sh
set -euo pipefail
src="$(cd -P "$(dirname "$0")/.." && pwd -P)"
t=$(mktemp -d /tmp/warmpool-test.XXXXXX)
trap 'rm -rf "$t"' EXIT
t=$(cd -P "$t" && pwd -P)
repo=$t/real/repo # physical path; the scripts run from $t/link/repo
st=$t/state       # stub state: instances, up, crash-next, low-mem, meta.json, daemon, calls
mkdir -p "$t/bin" "$t/buildbin" "$t/fastbin" "$repo/scripts" "$repo/bin/linux" "$st" \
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
shell)
	# As Lima 2.3.0 from a terminal (--tty defaults to isatty(stdout)): ask
	# whether to start a stopped VM; Enter starts it.
	if [ ! -f "$T/up" ] && [ -t 0 ] && [ -t 1 ] && [ "$2" != --tty=false ]; then
		echo "limactl asked to start the VM; Enter started it" >> "$T/calls"
		touch "$T/up"
	fi
	[ -f "$T/up" ] ;;
stop) rm -f "$T/up" ;;
start) touch "$T/up"; echo 5001 > "$HOME/.lima/warmpool/vz.pid" ;;
*) exit 1 ;;
esac
EOF
cat > "$t/bin/memory_pressure" <<'EOF'
#!/bin/sh
echo "memory_pressure $*" >> "$T/calls"
free=80
if [ -f "$T/low-mem" ]; then # one low reading
	rm -f "$T/low-mem"
	free=10
fi
echo "System-wide memory free percentage: $free%"
EOF
# shellcheck disable=SC2016 # expands in the stub
printf '#!/bin/sh\necho "sleep $*" >> "$T/calls"\n' > "$t/fastbin/sleep" # only where a run must not wait
# shellcheck disable=SC2016 # expands in the stub
printf '#!/bin/sh\n[ -f "$T/daemon" ]\n' > "$t/buildbin/pgrep" # warmpoold "is running"
# shellcheck disable=SC2016 # expands in the stub
printf '#!/bin/sh\necho "go-stub $*" >> "$T/calls"\n' > "$t/buildbin/go"
# shellcheck disable=SC2016 # expands in the stub
printf '#!/bin/sh\necho "build-rootfs.sh $*" >> "$T/calls"\n' > "$repo/scripts/build-rootfs.sh"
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
*" cat /srv/warmpool/state/templates/base/meta.json "*)
	cat "$T/meta.json" ;;
esac
EOF
chmod +x "$t/bin/"* "$t/buildbin/"* "$t/fastbin/"* "$repo/scripts/vm.sh" "$repo/scripts/build-rootfs.sh"
meta() { # created working_set_pages: the meta.json of base in the stub VM
	printf '{\n  "name": "base",\n  "created": "%s",\n  "source": "boot",\n  "working_set_pages": %s\n}\n' "$1" "$2" > "$st/meta.json"
}
meta 2026-11-30T06:39:50.582149258Z 9
export PATH="$t/bin:$PATH" HOME="$t/home" T="$st" LOAD_MAX=100000
[ "$(command -v limactl)" = "$t/bin/limactl" ] || { echo "stub limactl is not first on PATH" >&2; exit 1; }

# Git runs in the scratch repo only (a git hook would point these elsewhere).
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
repo_git() { git -C "$repo" -c user.name=test -c user.email=test@invalid -c commit.gpgsign=false "$@"; }
printf '/bin/\n' > "$repo/.gitignore"
echo v1 > "$repo/src.txt" # stands in for the source
repo_git init -q -b main
repo_git add -A
repo_git commit -qm base

fails=0
check() { # what, then a command that must succeed
	local what=$1
	shift
	if "$@"; then
		echo "ok   $what"
	else
		echo "FAIL $what"
		awk '{ print "     | " $0 }' "$t/out" # ends the last line even without a newline (^D from run_tty)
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
run_tty() { # as run, with stdin and stdout on a terminal
	local s=$1
	shift
	rc=0
	(cd "$t/link/repo" && script -q /dev/null "scripts/$s" "$@" < /dev/null) > "$t/out" 2>&1 || rc=$?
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
check "isolation-run: default warmpoold flags" has "warmpoold -pool 4 -max-sessions 4 >" "$st/calls"
run isolation-run.sh results/iso 2 -backend file -prewarm
check "isolation-run: passes extra warmpoold flags through" has "warmpoold -pool 4 -max-sessions 4 -backend file -prewarm >" "$st/calls"
check "isolation-run: no gateway without EGRESS=1" lacks "gateway.sh" "$st/calls"
: > "$st/calls"
EGRESS=1 run isolation-run.sh results/iso 2 -prewarm
check "isolation-run EGRESS=1: runs" [ "$rc" = 0 ]
check "isolation-run EGRESS=1: starts the test gateway, then warmpoold with -egress-gateway, extra flags last" \
	awk '/scripts\/gateway.sh start/ { g = NR } /warmpoold -pool 4 -max-sessions 4 -egress-gateway \/run\/warmpool-gw -prewarm >/ { w = NR }
		END { exit !(g && w && g < w) }' "$st/calls"
check "isolation-run EGRESS=1: runs the egress checks" has "isolation -n 2 -egress -daemon-log /tmp/warmpool-daemon.log -host-ip" "$st/calls"
check "isolation-run EGRESS=1: keeps the gateway's log, then stops the gateway" \
	has "scripts/gateway.sh log > $repo/results/iso.gateway.log; scripts/gateway.sh stop" "$st/calls"

# A stopped VM, too little free memory at first (the shared-host rule), and a run
# from a terminal, where Lima would offer to start the VM.
rm -f "$st/up"
touch "$st/low-mem"
: > "$st/calls"
PATH="$t/fastbin:$PATH" run_tty isolation-run.sh results/iso 2
check "isolation-run: starts a stopped VM" [ "$rc" = 0 ]
check "isolation-run: does not let Lima start it" lacks "limactl asked to start" "$st/calls"
check "isolation-run: waits for 25% free memory, then starts the VM" \
	[ "$(grep -E '^(memory_pressure|sleep|limactl start)' "$st/calls" | tr '\n' ,)" = \
		"memory_pressure -Q,sleep 10,memory_pressure -Q,limactl start warmpool --tty=false," ]
check "vm.sh: does not let Lima start a stopped VM either" grep -q 'limactl shell --tty=false ' "$src/scripts/vm.sh"
: > "$st/calls" # the checks below look for their own calls

rm -f "$st/up"
m=$repo/results/m
run bench-matrix.sh results/m 2 1 cold
check "bench-matrix: runs" [ "$rc" = 0 ]
check "bench-matrix: starts a stopped VM" has "limactl start warmpool" "$st/calls"
check "bench-matrix: logs a VM stopped at start" has "VM not running at start" "$m/crashes.log"
check "bench-matrix: does not count it as a crash" has "crashes: 0"
check "bench-matrix: paths given to the VM are physical" has "-out $m/cold/chunk-0" "$st/calls"
check "bench-matrix: the chunk records its build" has "build: " "$m/cold/chunk-0.env"
check "bench-matrix: the chunk records its template, not the working set (no -prefetch)" \
	grep -qx "template: created=2026-11-30T06:39:50.582149258Z" "$m/cold/chunk-0.env"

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

# Provenance. Runs add to out dirs under results/, which is committed: that
# must not make the source -dirty. A change to the source must. Each run
# adds one chunk of one iteration.
p=$repo/results/p
run bench-matrix.sh results/p 1 1 cold
repo_git add results
repo_git commit -qm results
sha=$(repo_git rev-parse --short HEAD)
run bench-matrix.sh results/p 2 1 cold
check "provenance: runs into a committed out dir" [ "$rc" = 0 ]
check "provenance: ENV.txt names the commit, clean" [ "$(grep '^commit: ' "$p/ENV.txt" | tail -1)" = "commit: $sha" ]
check "provenance: the new chunk names the commit, clean" grep -qx "source: $sha" "$p/cold/chunk-1.env"
run bench-matrix.sh results/p 3 1 cold
check "provenance: uncommitted results are not -dirty" grep -qx "source: $sha" "$p/cold/chunk-2.env"
echo v2 > "$repo/src.txt"
run bench-matrix.sh results/p 4 1 cold
check "provenance: a source change is -dirty" grep -qx "source: $sha-dirty" "$p/cold/chunk-3.env"
check "provenance: ENV.txt says so too" [ "$(grep '^commit: ' "$p/ENV.txt" | tail -1)" = "commit: $sha-dirty" ]

# Same binaries, but warmpoold rebuilt base (build.sh deleted it): an out dir
# measures one snapshot, so no config may add a chunk.
n=$(benches)
meta 2026-11-30T07:00:00.000000001Z 9
run bench-matrix.sh results/p 5 1 cold
check "rebuilt template: exits 1" [ "$rc" = 1 ]
check "rebuilt template: says why" has "cold/chunk-0.env ran on another template"
check "rebuilt template: runs no chunk" [ "$(benches)" = "$n" ]
check "rebuilt template: stops the daemon" has "daemon still running" <(tail -n 1 "$st/calls")
run bench-matrix.sh results/p 1 1 restore-file
check "rebuilt template: a config new to the out dir exits 1 too" [ "$rc" = 1 ]
check "rebuilt template: it runs no chunk" [ "$(benches)" = "$n" ]
# warmpoold recorded a missing working set (it does only with -prefetch, the
# only reader): the snapshot is the same, so only -prefetch chunks compare it.
meta 2026-11-30T06:39:50.582149258Z 10
run bench-matrix.sh results/p 5 1 cold
check "new working set: cold takes the chunk" [ "$rc" = 0 ]
check "new working set: cold runs it" [ "$(benches)" = $((n + 1)) ]
run bench-matrix.sh results/p 1 1 restore-uffd-ws
check "-prefetch: joins the out dir on the same snapshot" [ "$rc" = 0 ]
check "-prefetch: records the working set" \
	grep -qx "template: created=2026-11-30T06:39:50.582149258Z working_set_pages=10" "$p/restore-uffd-ws/chunk-0.env"
n=$(benches)
meta 2026-11-30T06:39:50.582149258Z 11
run bench-matrix.sh results/p 2 1 restore-uffd-ws
check "new working set, -prefetch: exits 1" [ "$rc" = 1 ]
check "new working set, -prefetch: runs no chunk" [ "$(benches)" = "$n" ]
meta 2026-11-30T06:39:50.582149258Z 9
sed -i '' '/^template: /d' "$m"/cold/chunk-*.env # as written before the template check
run bench-matrix.sh results/m 1 1 restore-file
check "out dir from before the template check: exits 1" [ "$rc" = 1 ]
check "out dir from before the template check: says why" has "(not recorded; now: created="
check "out dir from before the template check: runs no chunk" [ "$(benches)" = "$n" ]
rm "$st/meta.json"
run bench-matrix.sh results/q 1 1 cold
check "unreadable template: exits 1" [ "$rc" = 1 ]
check "unreadable template: no chunk runs on an unknown template" [ "$(benches)" = "$n" ]
meta 2026-11-30T06:39:50.582149258Z 9

# build.sh and the templates in its state dir: base, built from a cold boot;
# coldpy, a client's snapshot of a cold-mode session (compact JSON); oldpy,
# one saved before that source existed, which still says "boot"; and py,
# saved from a session restored from a template.
tpl=$t/wpstate/templates
mkdir -p "$tpl/base" "$tpl/coldpy" "$tpl/oldpy" "$tpl/py"
printf '{\n  "name": "base",\n  "source": "boot",\n  "working_set_pages": 9\n}\n' > "$tpl/base/meta.json"
printf '{"name":"coldpy","source":"session 0a1d from a cold boot"}' > "$tpl/coldpy/meta.json"
printf '{"name":"oldpy","source":"boot"}' > "$tpl/oldpy/meta.json"
printf '{\n  "name": "py",\n  "source": "session 0a1b from base"\n}\n' > "$tpl/py/meta.json"
build() {
	rc=0
	(cd "$t/link/repo" && PATH="$t/buildbin:$PATH" WARMPOOL_STATE="$t/wpstate" exec scripts/build.sh) > "$t/out" 2>&1 || rc=$?
}
touch "$st/daemon"
build
check "build.sh: refuses while warmpoold runs: exits 1" [ "$rc" = 1 ]
check "build.sh: refuses while warmpoold runs: says so" has "warmpoold is running; stop it first"
check "build.sh: refuses while warmpoold runs: builds nothing" lacks "go-stub" "$st/calls"
check "build.sh: refuses while warmpoold runs: deletes no template" [ -f "$tpl/base/meta.json" ]
rm "$st/daemon"
build
check "build.sh: runs" [ "$rc" = 0 ]
check "build.sh: builds the binaries and the rootfs" has "build-rootfs.sh /opt/warmpool/alpine.tgz" "$st/calls"
check "build.sh: deletes base, built from a cold boot" [ ! -e "$tpl/base" ]
check "build.sh: says so" has "removed template base"
check "build.sh: keeps a cold-mode session's snapshot" [ -f "$tpl/coldpy/meta.json" ]
check "build.sh: warns that it holds the old agent (compact JSON)" \
	has "warning: kept template coldpy (source: session 0a1d from a cold boot): it holds the old agent and rootfs"
check "build.sh: keeps any other template, also one that says boot" [ -f "$tpl/oldpy/meta.json" ]
check "build.sh: keeps a template saved from a session" [ -f "$tpl/py/meta.json" ]
check "build.sh: warns that the kept template holds the old agent" \
	has "warning: kept template py (source: session 0a1b from base): it holds the old agent and rootfs"
mkdir "$tpl/base"
printf '{\n  "name": "base",\n  "source": "session 0a1c from py"\n}\n' > "$tpl/base/meta.json"
build
check "build.sh: keeps a base saved from a session" [ -f "$tpl/base/meta.json" ]
printf '{\n  "name": "base",\n  "source": "session 0a1e from a cold boot"\n}\n' > "$tpl/base/meta.json"
build
check "build.sh: keeps a base saved from a cold-mode session" [ -f "$tpl/base/meta.json" ]

[ "$fails" = 0 ] || { echo "$fails failed" >&2; exit 1; }
echo "all passed"
