#!/usr/bin/env bash
# Run the isolation check against a fresh warmpoold in the Lima VM.
# Usage: scripts/isolation-run.sh <out-prefix-inside-repo> [n]
# Retries up to 3 times if the VM dies mid-run (results/hvf-crash/).
set -euo pipefail
cd "$(dirname "$0")/.."
prefix=${1:?out prefix}
n=${2:-8}
mkdir -p "$(dirname "$prefix")"
abs="$(cd "$(dirname "$prefix")" && pwd)/$(basename "$prefix")"
for try in 1 2 3; do
	if ! limactl shell warmpool true 2>/dev/null; then
		limactl stop -f warmpool > /dev/null 2>&1 || true
		limactl start warmpool --tty=false > /dev/null 2>&1
	fi
	# shellcheck disable=SC2016 # expands in the VM
	if scripts/vm.sh bash -c '
		scripts/setup-host.sh > /dev/null
		pkill -TERM -x warmpoold || true; sleep 1
		setsid nohup bin/linux/warmpoold -pool 4 -max-sessions '"$((n + 2))"' > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
		for i in $(seq 600); do curl -sf --unix-socket /run/warmpool/warmpool.sock http://localhost/v1/stats | grep -q "\"ready\":4" && break; sleep 0.2; done
		hostip=$(ip -4 -o addr show scope global | awk "{print \$4}" | cut -d/ -f1 | head -1)
		rm -f '"$abs"'.txt
		rc=0
		bin/linux/warmpool isolation -n '"$n"' -host-ip "$hostip" -out '"$abs"' || rc=$?
		cp /tmp/warmpool-daemon.log '"$abs"'.daemon.log
		pkill -TERM -x warmpoold || true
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
