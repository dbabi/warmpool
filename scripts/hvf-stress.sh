#!/usr/bin/env bash
# Repro harness for the macOS Hypervisor.framework crash seen under nested
# KVM (assertion in VcpuStateManager::set_pstate). Runs cold boots and
# snapshot restores through warmpoold for a fixed time and appends a
# heartbeat to a log in the repo, so if the Lima VM dies the log shows how
# long it lived. Run inside the VM as root.
# Usage: hvf-stress.sh <log> <seconds> [warmpoold flags...]
set -euo pipefail
cd "$(dirname "$0")/.."
log=$1 secs=$2
shift 2
pkill -TERM -x warmpoold || true
sleep 1
setsid nohup bin/linux/warmpoold -pool 2 "$@" > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
for _ in $(seq 600); do curl -sf --unix-socket /run/warmpool/warmpool.sock http://localhost/healthz >/dev/null && break; sleep 0.2; done
echo "$(date -u +%FT%TZ) start flags=$* guest_cpu=$(bin/linux/warmpool bench -mode restore -n 1 -warmup 0 >/dev/null && echo ok)" >> "$log"
end=$(( $(date +%s) + secs ))
i=0
while [ "$(date +%s)" -lt "$end" ]; do
	bin/linux/warmpool bench -mode restore -n 5 -warmup 0 > /dev/null
	bin/linux/warmpool bench -mode warm -n 5 -warmup 0 > /dev/null
	bin/linux/warmpool bench -mode cold -n 1 -warmup 0 > /dev/null
	i=$((i + 1))
	echo "$(date -u +%FT%TZ) round=$i ok (11 microVMs per round)" >> "$log"
done
echo "$(date -u +%FT%TZ) done rounds=$i survived=${secs}s" >> "$log"
pkill -TERM -x warmpoold || true
