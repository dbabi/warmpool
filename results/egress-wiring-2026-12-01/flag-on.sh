#!/usr/bin/env bash
# W3 (#6), egress on with a gateway that lacks features: warmpoold adds no
# session, a guest's connection to the proxy endpoint gets 503
# gateway_unavailable after the 2 s ready wait, and /v1/stats says why.
# The stand-in runs as warmpool-gw, the gateway's user (design 4.7). Run in
# the Lima VM: scripts/vm.sh <this file>.
set -euo pipefail
cd "$(dirname "$0")/../.."
out=${OUT:-results/egress-wiring-2026-12-01/flag-on}
mkdir -p "$out"
S=/run/warmpool/warmpool.sock
api() { curl -sf --unix-socket $S "$@"; }
id -u warmpool-gw > /dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin warmpool-gw
install -d -o warmpool-gw -g warmpool-gw -m 0700 /run/warmpool-gw
install -o warmpool-gw -m 0500 results/egress-wiring-2026-12-01/standin-admin.py /run/warmpool-gw/standin-admin.py
rm -f /run/warmpool-gw/calls.txt
setpriv --reuid=warmpool-gw --regid=warmpool-gw --clear-groups python3 /run/warmpool-gw/standin-admin.py /run/warmpool-gw/admin.sock /run/warmpool-gw/calls.txt &
standin=$!
trap 'kill $standin 2> /dev/null || true; pkill -TERM -x warmpoold || true' EXIT
pkill -TERM -x warmpoold || true
sleep 1
setsid nohup bin/linux/warmpoold -pool 1 -egress-gateway /run/warmpool-gw > "$out/daemon.log" 2>&1 < /dev/null &
for _ in $(seq 600); do api http://localhost/v1/stats 2> /dev/null | grep -q '"ready":1' && break; sleep 0.2; done
api -X POST -d '{}' http://localhost/v1/sessions > "$out/create.json"
id=$(python3 -c "import json,sys;print(json.load(open(sys.argv[1]))['id'])" "$out/create.json")
# The proxy endpoint, as a guest's HTTPS_PROXY client would use it.
api -X POST -d '{"argv":["sh","-c","printf \"CONNECT registry.npmjs.org:443 HTTP/1.1\\r\\nHost: registry.npmjs.org:443\\r\\n\\r\\n\" | nc -w 5 172.16.0.1 18151"]}' \
	"http://localhost/v1/sessions/$id/exec" > "$out/connect.json"
# The exec env, with the session's key replaced: it must not be kept.
api -X POST -d '{"argv":["env"]}' "http://localhost/v1/sessions/$id/exec" |
	python3 -c 'import json,re,sys;d=json.load(sys.stdin);print(re.sub(r"sk-" r"ant-[A-Za-z0-9_-]+","[key]",d["stdout"]),end="")' | grep -E 'PROXY|_BASE_URL|_API_KEY|DISABLE' | sort > "$out/env.txt"
api http://localhost/v1/stats > "$out/stats.json"
api -X DELETE "http://localhost/v1/sessions/$id"
sleep 0.5
api http://localhost/v1/stats > "$out/stats-after.json"
cp /run/warmpool-gw/calls.txt "$out/admin-calls.txt"
python3 - "$out" << 'PY'
import json, sys
out = sys.argv[1]
c = json.load(open(f"{out}/connect.json"))
st = json.load(open(f"{out}/stats.json"))["egress"]
after = json.load(open(f"{out}/stats-after.json"))["egress"]
calls = open(f"{out}/admin-calls.txt").read().split()
phases = {p["name"]: p["ns"] / 1e6 for p in json.load(open(f"{out}/create.json"))["machine"]["phases"]}
checks = {
    "the connect got 503 gateway_unavailable": c["stdout"].startswith("HTTP/1.1 503") and "X-Warmpool-Denial: gateway_unavailable" in c["stdout"],
    "after the 2 s ready wait": c["duration_ns"] >= 2e9,
    "only hellos reached the stand-in": set(calls) == {"hello"},
    "stats name the missing features": st["gateway"].get("error") == "the gateway lacks session_sockets, deny_bounds, body_shares, own_addrs" and not st["gateway"]["connected"],
    "one endpoint armed, one refusal, one ready wait of about 2 s": st["relay"]["armed"] == 1 and st["relay"]["refused"].get("gateway_unavailable") == 1 and st["relay"]["ready_waits"] == 1 and st["relay"]["ready_wait_max_ns"] >= 1.9e9,
    "nothing armed after the delete": after["relay"]["armed"] == 0 and after["relay"]["open"] == 0,
    "the phases egress-bind and egress were recorded": "egress-bind" in phases and "egress" in phases,
}
for k, v in checks.items():
    print(("PASS " if v else "FAIL ") + k)
print(f"connect: {c['duration_ns'] / 1e6:.0f} ms, {c['stdout'].splitlines()[0] if c['stdout'] else c}")
print(f"phases (ms): {phases}")
print(f"stand-in calls: {len(calls)} hellos")
sys.exit(0 if all(checks.values()) else 1)
PY
