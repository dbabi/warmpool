#!/usr/bin/env bash
# Run the isolation check against a fresh warmpoold in the Lima VM.
# Usage: [EGRESS=1] scripts/isolation-run.sh <out-prefix-inside-repo> [n] [warmpoold flags...]
# Extra flags follow -pool 4 -max-sessions n+2, so they can override them.
# EGRESS=1 also runs the test gateway (scripts/gateway.sh), gives warmpoold
# -egress-gateway and runs the egress checks (docs/design/egress.md, 9.4).
# The gateway's log goes to <out>.gateway.log, with keys redacted, as in
# <out>.daemon.log.
# Retries up to 3 times if the VM dies mid-run (results/hvf-crash/).
set -euo pipefail
# Physical paths: the VM mounts the repo by its real path, not via symlinks.
cd -P "$(dirname "$0")/.."
prefix=${1:?out prefix}
n=${2:-8}
shift $(( $# < 2 ? $# : 2 ))
mkdir -p "$(dirname "$prefix")"
abs="$(cd -P "$(dirname "$prefix")" && pwd -P)/$(basename "$prefix")"
flags="-pool 4 -max-sessions $((n + 2))"
iso="-n $n"
gw_start=: gw_stop=:
if [ "${EGRESS:-}" = 1 ]; then
	flags+=" -egress-gateway /run/warmpool-gw"
	iso+=" -egress -daemon-log /tmp/warmpool-daemon.log"
	gw_start="scripts/gateway.sh start || exit 1"
	gw_stop="scripts/gateway.sh log > $abs.gateway.log; scripts/gateway.sh stop > /dev/null"
fi
for a in "$@"; do flags+=" $(printf '%q' "$a")"; done
# `limactl start` on a missing instance creates one from Lima's default
# template (no nested virt, home mounted), so require ours to exist.
limactl list -q 2>/dev/null | grep -x warmpool > /dev/null ||
	{ echo "no Lima instance warmpool; create it: limactl create --name=warmpool lima/warmpool.yaml" >&2; exit 1; }
for try in 1 2 3; do
	# --tty=false: from a terminal, Lima would ask whether to start a stopped
	# VM, and Enter would start it with no memory check.
	if ! limactl shell --tty=false warmpool true > /dev/null 2>&1; then
		limactl stop -f warmpool > /dev/null 2>&1 || true
		# Shared-host rule: start the VM only with at least 25% of memory free.
		until [ "$(memory_pressure -Q | awk '/percentage/{print $5+0}')" -ge 25 ]; do sleep 10; done
		limactl start warmpool --tty=false > /dev/null 2>&1
	fi
	# The daemon's log never holds a key, but is redacted all the same.
	# shellcheck disable=SC2016 # expands in the VM
	if scripts/vm.sh bash -c '
		scripts/setup-host.sh > /dev/null
		pkill -TERM -x warmpoold || true; sleep 1
		'"$gw_start"'
		setsid nohup bin/linux/warmpoold '"$flags"' > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
		for i in $(seq 600); do curl -sf --unix-socket /run/warmpool/warmpool.sock http://localhost/v1/stats | grep -q "\"ready\":4" && break; sleep 0.2; done
		hostip=$(ip -4 -o addr show scope global | awk "{print \$4}" | cut -d/ -f1 | head -1)
		rm -f '"$abs"'.txt
		rc=0
		bin/linux/warmpool isolation '"$iso"' -host-ip "$hostip" -out '"$abs"' || rc=$?
		{ echo "warmpoold '"$flags"'"; sed -E "s/sk-""ant-[A-Za-z0-9_-]+/[key]/g" /tmp/warmpool-daemon.log; } > '"$abs"'.daemon.log
		pkill -TERM -x warmpoold || true
		'"$gw_stop"'
		exit $rc'; then
		exit 0
	fi
	# The check ran to the end and reported a failure: that is a result,
	# not a crash, so do not retry.
	if grep -q '^overall:' "$abs.txt" 2>/dev/null; then
		exit 1
	fi
	echo "isolation run failed (try $try)" >&2
done
exit 1
