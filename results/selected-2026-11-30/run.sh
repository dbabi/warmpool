#!/usr/bin/env bash
# Template-to-template variance: rebuild the base template 3 times, measure
# warm (uffd+prefetch+prewarm) claims against each.
set -euo pipefail
cd /Volumes/workplace/warmpool
out=results/selected-2026-11-30
mkdir -p $out
for t in 1 2 3; do
  pkill -TERM -x warmpoold || true; for i in $(seq 50); do pgrep -x warmpoold >/dev/null || break; sleep 0.2; done
  rm -rf /srv/warmpool/state/templates/base
  setsid nohup bin/linux/warmpoold -template-candidates 3 -settle 2s -mem 256 -vcpus 1 -pool 4 -backend uffd -prefetch -prewarm -refill-delay 500ms > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
  for i in $(seq 3000); do curl -sf --unix-socket /run/warmpool/warmpool.sock http://localhost/healthz >/dev/null && break; sleep 0.2; done
  cp /srv/warmpool/state/templates/base/meta.json $out/template-$t.meta.json
  bin/linux/warmpool bench -mode warm -n 50 -out $out/template-$t > /dev/null
  echo "template $t ws=$(grep -o '"working_set_pages": [0-9]*' $out/template-$t.meta.json) p50=$(python3 -c "import json;d=json.load(open('$out/template-$t.json'))['summary'];print(round(d['ready_to_first_exec']['p50_ms'],1), 'init', round(d['phase_init']['p50_ms'],1), 'exec', round(d['first_exec']['p50_ms'],1))")"
done
pkill -TERM -x warmpoold || true
