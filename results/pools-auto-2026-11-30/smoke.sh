#!/bin/bash
# warmpool #8 step 3 smoke test, in the Lima VM: -pool-auto gives a saved
# template a pool on its first create, after recording its working set, sizes
# it by misses, and lowers it when its VMs go unclaimed.
set -euo pipefail
S=/run/warmpool/warmpool.sock
api() { curl -sf --unix-socket $S "$@"; }
start() { pkill -TERM -x warmpoold || true; for i in $(seq 50); do pgrep -x warmpoold >/dev/null || break; sleep 0.2; done
  setsid nohup bin/linux/warmpoold "$@" > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
  for i in $(seq 900); do api http://localhost/healthz >/dev/null 2>&1 && break; sleep 0.2; done; }
pool() { api http://localhost/v1/stats | grep -o "\"$1\":{[^}]*}" || echo "$1: no pool"; }
start -pool 1
id=$(api -X POST -d '{}' http://localhost/v1/sessions | grep -o '"id":"[^"]*"' | cut -d'"' -f4)
name=auto-smoke-$(date +%s)
api -X POST -d "{\"template\":\"$name\"}" http://localhost/v1/sessions/$id/snapshot >/dev/null
api -X DELETE http://localhost/v1/sessions/$id
start -pool 1 -pool-auto -pool-max 3 -pool-idle 20s -pool-forget 10m -prefetch -prewarm -pool-running -refill-delay 500ms
echo "template $name; before any create: $(pool $name)"
burst() { for i in $(seq "$1"); do (r=$(api -X POST -d "{\"template\":\"$name\"}" http://localhost/v1/sessions); echo "$r" | grep -o '"source":"[^"]*"'; api -X DELETE "http://localhost/v1/sessions/$(echo "$r" | grep -o '"id":"[^"]*"' | cut -d'"' -f4)") & done; wait; }
echo "burst of 4:"; burst 4 | sort | uniq -c
echo "after the burst: $(pool $name)"
for i in $(seq 300); do pool $name | grep -q '"ready":3' && break; sleep 0.2; done
echo "filled: $(pool $name)"
echo "burst of 2:"; burst 2 | sort | uniq -c
sleep 45
echo "45 s with no claim: $(pool $name)"
grep -E "working set|preparing" /tmp/warmpool-daemon.log | cut -c1-160
pkill -TERM -x warmpoold
