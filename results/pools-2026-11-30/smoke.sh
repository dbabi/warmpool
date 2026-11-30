#!/bin/bash
# warmpool #8 smoke test: a saved template gets its own warm pool via -pools.
set -euo pipefail
S=/run/warmpool/warmpool.sock
api() { curl -sf --unix-socket $S "$@"; }
start() { pkill -TERM -x warmpoold || true; for i in $(seq 50); do pgrep -x warmpoold >/dev/null || break; sleep 0.2; done
  setsid nohup bin/linux/warmpoold "$@" > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
  for i in $(seq 900); do api http://localhost/healthz >/dev/null 2>&1 && break; sleep 0.2; done; }
start -pool 1
id=$(api -X POST -d '{}' http://localhost/v1/sessions | grep -o '"id":"[^"]*"' | cut -d'"' -f4)
api -X POST -d '{"argv":["sh","-c","echo from-alt > /root/marker"]}' http://localhost/v1/sessions/$id/exec >/dev/null
api -X POST -d '{"template":"alt-smoke"}' http://localhost/v1/sessions/$id/snapshot; echo
api -X DELETE http://localhost/v1/sessions/$id
start -pool 1 -pools alt-smoke=2 -prefetch -prewarm -pool-running -refill-delay 500ms
for i in $(seq 600); do api http://localhost/v1/stats | grep -q '"alt-smoke":{"target":2,"ready":2' && break; sleep 0.2; done
echo "stats: $(api http://localhost/v1/stats)"
for i in 1 2; do
  r=$(api -X POST -d '{"template":"alt-smoke"}' http://localhost/v1/sessions)
  id=$(echo "$r" | grep -o '"id":"[^"]*"' | cut -d'"' -f4)
  echo "create alt-smoke: source=$(echo "$r" | grep -o '"source":"[^"]*"' | cut -d'"' -f4) marker=$(api -X POST -d '{"argv":["cat","/root/marker"]}' http://localhost/v1/sessions/$id/exec | grep -o '"stdout":"[^"]*"')"
  api -X DELETE http://localhost/v1/sessions/$id
done
echo "stats: $(api http://localhost/v1/stats)"
grep -E 'working set|pool [0-9]+ for|warning' /tmp/warmpool-daemon.log | cut -c1-200
pkill -TERM -x warmpoold
