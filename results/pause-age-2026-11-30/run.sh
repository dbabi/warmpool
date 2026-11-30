#!/usr/bin/env bash
# Does time spent paused in the pool slow the claim? Pool of 1, refills held
# 60 s; claim after waiting W seconds once the pool is full.
set -euo pipefail
cd /Volumes/workplace/warmpool
S=/run/warmpool/warmpool.sock
api() { curl -sf --unix-socket "$S" "$@"; }
pkill -TERM -x warmpoold || true; for i in $(seq 50); do pgrep -x warmpoold >/dev/null || break; sleep 0.2; done
setsid nohup bin/linux/warmpoold -pool 1 -refill-delay 1s -backend uffd -prefetch ${EXTRA:-} > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
for rep in 1 2 3; do
  for w in 0.2 2 10 30; do
    for i in $(seq 600); do api http://localhost/v1/stats | grep -q '"ready":1' && break; sleep 0.1; done
    sleep "$w"
    s=$(date +%s%N)
    j=$(api -XPOST http://localhost/v1/sessions -d '{}')
    id=$(echo "$j" | sed 's/.*"id":"\([^"]*\)".*/\1/')
    api -XPOST "http://localhost/v1/sessions/$id/exec" -d '{"argv":["true"]}' > /dev/null
    e=$(date +%s%N)
    init=$(echo "$j" | python3 -c 'import json,sys; print([p["ns"] for p in json.load(sys.stdin)["machine"]["phases"] if p["name"]=="init"][0]/1e6)')
    echo "rep=$rep paused=${w}s init_ms=$init ready_to_first_exec_ms=$(( (e-s)/1000000 ))"
    api -XDELETE "http://localhost/v1/sessions/$id"
  done
done
pkill -TERM -x warmpoold || true
