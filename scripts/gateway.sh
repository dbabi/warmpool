#!/usr/bin/env bash
# Run agent-gateway for warmpool's egress (docs/design/egress.md, 4.7): as
# the user warmpool-gw, in the cgroup warmpool-gw, built from a pinned
# commit into /opt/warmpool/agent-gateway. Run as root on the Linux host
# (the Lima VM or a CI runner), after scripts/setup-host.sh.
#
#	scripts/gateway.sh start   build the pin if needed, check the config, serve
#	scripts/gateway.sh stop    stop the gateway this script started, and only it
#	scripts/gateway.sh log     print its stderr, read as warmpool-gw, keys redacted
#
# The config is scripts/gateway.json, the test config of the design's 9.4:
# unsafe_test_hosts answer registry.test, other.test and api.test with
# 127.0.0.1, where `warmpool isolation -egress` runs its stand-ins (ports
# 18153 and 18154). It holds no key: the upstream key is the fake one that
# setup-host.sh made.
set -euo pipefail
cd "$(dirname "$0")/.."
# agent-gateway main with #82 (session sockets) and #97 (deny bounds): every
# feature warmpoold requires. hello lists deny_bounds only with session_dir and
# audit_max_bytes, which gateway.json sets.
AGW_REV=${AGW_REV:-751eca857f2689e12c32f41361fabb08f59f9bc5}
GW=warmpool-gw
DIR=/opt/warmpool/agent-gateway
BIN=$DIR/agent-gateway
CONF=/etc/warmpool-gw/gateway.json
ADMIN=/run/warmpool-gw/admin.sock
LOG=/var/lib/warmpool-gw/gateway.log
PIDFILE=/run/warmpool-gw.pid # root's, outside the gateway's dir: stop trusts it
CG=/sys/fs/cgroup/warmpool-gw
# memory.max from the caps, which the config leaves at their defaults: 6
# bodies (max_bodies) of 32 MiB (max_body_bytes), each also gunzipped; 2
# buffered replies of 64 MiB (max_reply_bytes); and 128 MiB for the rest,
# 512 session-socket connections with two 32 KiB copy buffers and the runtime.
MEM_MIB=$((6 * 32 * 2 + 2 * 64 + 128))

die() {
	echo "gateway.sh: $*" >&2
	exit 1
}

as_gw() { setpriv --reuid="$GW" --regid="$GW" --clear-groups --no-new-privs "$@"; }

build() {
	[[ $AGW_REV =~ ^[0-9a-f]{40}$ ]] || die "AGW_REV must be a full commit id, not $AGW_REV"
	if [ -x "$BIN" ] && [ "$(cat "$DIR/rev" 2> /dev/null)" = "$AGW_REV" ]; then
		return
	fi
	rm -rf "$DIR/src"
	mkdir -p "$DIR"
	git init -q "$DIR/src"
	git -C "$DIR/src" fetch -q --depth 1 https://github.com/dbabi/agent-gateway "$AGW_REV"
	git -C "$DIR/src" checkout -q --detach FETCH_HEAD
	(cd "$DIR/src" && CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=${AGW_REV:0:7}" -o "$BIN" ./cmd/agent-gateway)
	echo "$AGW_REV" > "$DIR/rev"
}

stop() {
	[ -f "$PIDFILE" ] || return 0
	pid=$(cat "$PIDFILE")
	# Only the gateway this script started: after a crash, the pid may be another process's.
	if [ "$(readlink "/proc/$pid/exe" 2> /dev/null)" = "$BIN" ]; then
		kill -TERM "$pid" 2> /dev/null || true
		for _ in $(seq 150); do # serve drains for at most 10 s
			kill -0 "$pid" 2> /dev/null || break
			sleep 0.1
		done
		kill -KILL "$pid" 2> /dev/null || true
		echo "stopped agent-gateway (pid $pid)"
	fi
	rm -f "$PIDFILE"
	rmdir "$CG" 2> /dev/null || true
}

start() {
	[ -d /etc/warmpool-gw ] && [ -d /run/warmpool-gw ] || die "run scripts/setup-host.sh first"
	stop
	build
	install -o root -g "$GW" -m 0640 scripts/gateway.json "$CONF"
	as_gw "$BIN" check -config "$CONF"
	mkdir -p "$CG"
	[ -f "$CG/cpu.max" ] && [ -f "$CG/memory.max" ] || die "$CG has no cpu or memory controller"
	echo "100000 100000" > "$CG/cpu.max" # 1 CPU
	echo $((MEM_MIB << 20)) > "$CG/memory.max"
	# The subshell joins the cgroup, then becomes the gateway, so the pidfile
	# has the gateway's pid. warmpool-gw opens the log, so the file is its
	# own. HUP stays ignored, so the end of a shell session does not stop it.
	(
		trap '' HUP
		echo "$BASHPID" > "$CG/cgroup.procs"
		# shellcheck disable=SC2016 # expands in sh, as warmpool-gw
		exec setpriv --reuid="$GW" --regid="$GW" --clear-groups --no-new-privs \
			sh -c 'exec "$0" serve -config "$1" >> "$2" 2>&1' "$BIN" "$CONF" "$LOG"
	) < /dev/null > /dev/null 2>&1 &
	pid=$!
	echo "$pid" > "$PIDFILE"
	for _ in $(seq 100); do
		if ss -Hxlp 2> /dev/null | grep -F "$ADMIN " | grep -q "pid=$pid,"; then
			echo "agent-gateway ${AGW_REV:0:7} serves $ADMIN (pid $pid; cgroup $GW: 1 CPU, memory.max $MEM_MIB MiB)"
			return
		fi
		kill -0 "$pid" 2> /dev/null || break
		sleep 0.1
	done
	log | tail -n 20 >&2
	stop
	die "agent-gateway did not come up"
}

# As the gateway's user: root reading a path in the gateway's dir would
# follow a link the gateway put there.
log() { as_gw cat "$LOG" 2> /dev/null | tail -c 8388608 | sed -E 's/sk-''ant-[A-Za-z0-9_-]+/[key]/g' || true; }

[ "$(id -u)" = 0 ] || die "run as root"
case ${1:-} in
start) start ;;
stop) stop ;;
log) log ;;
*) die "usage: scripts/gateway.sh start|stop|log" ;;
esac
