#!/usr/bin/env bash
# Each mutant breaks one Registrar rule; the named test must fail.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
f=internal/egress/registrar.go
cp $f /tmp/warmpool-registrar.go.orig
m() { # name, test regexp, python replace old, new
	python3 - "$f" "$3" "$4" <<'PY'
import sys
p, old, new = sys.argv[1:4]
s = open(p).read()
assert s.count(old) == 1, ("mutant site not unique", old, s.count(old))
open(p, "w").write(s.replace(old, new))
PY
	if go test -count=1 -run "$2" ./internal/egress > /tmp/warmpool-mutant.log 2>&1; then r="SURVIVED"; else r="caught by $(grep -m1 -oE -- '--- FAIL: [A-Za-z0-9]+' /tmp/warmpool-mutant.log | cut -d' ' -f3)"; fi
	echo "$1: $r"
	cp /tmp/warmpool-registrar.go.orig $f
}
m "sync keeps unknown wp-* sessions" Registrar 'if strings.HasPrefix(s.Name, ownPrefix) && snap[s.Name] == nil {' 'if false {'
m "sync revokes wpt-* too" Registrar 'ownPrefix   = "wp-"' 'ownPrefix   = "wp"'
m "a drop keeps Ready closed" Registrar 'w.acked, w.ready = false, make(chan struct{})' 'w.acked = false'
m "no feature check" Registrar 'if miss := missing(r.required(), hello.Features); len(miss) > 0 {' 'if miss := missing(r.required(), hello.Features); false {'
m "no call timeout" Registrar 'case <-t.C:
			return reply{}, errTimeout' 'case <-make(chan time.Time):
			return reply{}, errTimeout'
m "no 64 KiB reply limit" Registrar 'br := bufio.NewReaderSize(c, maxReply)' 'br := bufio.NewReaderSize(c, 1<<20)'
m "no peer check" Registrar 'if err != nil || uid == 0 || uid != r.GatewayUID {' 'if false {'
m "no revokes at stop" Registrar 'case ok && (ctx.Err() == nil || o.w == nil): // at shutdown only revokes go out' 'case ok && ctx.Err() == nil:'
m "no bound on the stop" Registrar 'stop := context.AfterFunc(ctx, func() { time.AfterFunc(flushWait, func() { c.Close() }) })' 'stop := func() bool { return true }'
m "the key in the log" Registrar 'strings.ReplaceAll(rep.Error, o.w.key, "[key]")' 'rep.Error'
m "revokes jump the queue" Registrar 'o, r.ops = r.ops[0], r.ops[1:]' 'o, r.ops = r.ops[len(r.ops)-1], r.ops[:len(r.ops)-1]'
go test -count=1 ./internal/egress > /dev/null && echo "unmutated: ok"
