#!/usr/bin/env bash
# A/B: pre-merge vs merged warmpoold, same template, interleaved chunks.
set -euo pipefail
cd /Volumes/workplace/warmpool
out=results/ab-prewarm-2026-11-30
mkdir -p $out
for r in 1 2 3 4 5; do
  for v in old new; do
    b=bin/linux/warmpoold; [ $v = old ] && b=bin/linux-old/warmpoold
    pkill -TERM -x warmpoold || true; for i in $(seq 50); do pgrep -x warmpoold >/dev/null || break; sleep 0.2; done
    setsid nohup $b -mem 256 -vcpus 1 -pool 4 -backend uffd -prefetch -prewarm > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
    for i in $(seq 600); do curl -sf --unix-socket /run/warmpool/warmpool.sock http://localhost/healthz >/dev/null && break; sleep 0.2; done
    bin/linux/warmpool bench -mode warm -n 10 -out $out/$v/chunk-$r > /dev/null
    echo "round $r $v $(python3 -c "import json;print(json.load(open('$out/$v/chunk-$r.json'))['summary']['ready_to_first_exec']['p50_ms'])")"
  done
done
pkill -TERM -x warmpoold || true
