#!/usr/bin/env bash
# Same template, prewarm on: refill immediately vs hold 500ms, interleaved.
set -euo pipefail
cd /Volumes/workplace/warmpool
out=results/prewarm-refill-hold-2026-11-30
mkdir -p $out
cp /srv/warmpool/state/templates/base/meta.json $out/template.meta.json
for r in 1 2 3; do
  for v in nohold hold; do
    d=0s; [ $v = hold ] && d=500ms
    pkill -TERM -x warmpoold || true; for i in $(seq 50); do pgrep -x warmpoold >/dev/null || break; sleep 0.2; done
    setsid nohup bin/linux/warmpoold -mem 256 -vcpus 1 -pool 4 -backend uffd -prefetch -prewarm -refill-delay $d > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
    for i in $(seq 600); do curl -sf --unix-socket /run/warmpool/warmpool.sock http://localhost/healthz >/dev/null && break; sleep 0.2; done
    bin/linux/warmpool bench -mode warm -n 10 -out $out/$v/chunk-$r > /dev/null
    echo "round $r $v p50=$(python3 -c "import json;d=json.load(open('$out/$v/chunk-$r.json'))['summary'];print(round(d['ready_to_first_exec']['p50_ms'],1),'init',round(d['phase_init']['p50_ms'],1),'exec',round(d['first_exec']['p50_ms'],1))")"
  done
done
pkill -TERM -x warmpoold || true
