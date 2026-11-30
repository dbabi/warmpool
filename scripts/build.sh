#!/usr/bin/env bash
# Build Linux binaries into bin/linux and the base rootfs. Run inside the VM
# as root (scripts/vm.sh scripts/build.sh).
#
# Templates hold a snapshot of the old agent and rootfs, and warmpoold reuses
# any template it finds. So a rebuild deletes "base", warmpoold's default
# -template, when it was built from a cold boot: warmpoold builds it again
# from the new image on its next start. Every other template stays, with a
# warning: it may be a session a client saved, which cannot be rebuilt, and
# meta.json cannot tell (a saved cold-mode session says "source": "boot"
# too). A running daemon would go on serving the old ones, so stop it
# first. WARMPOOL_STATE is warmpoold's -state dir.
set -euo pipefail
cd "$(dirname "$0")/.."
if pgrep -x warmpoold > /dev/null; then
	echo "warmpoold is running; stop it first (pkill -x warmpoold)" >&2
	exit 1
fi
mkdir -p bin/linux
CGO_ENABLED=0 go build -trimpath -o bin/linux/ ./cmd/warmpoold ./cmd/warmpool ./cmd/warmpool-agent
scripts/build-rootfs.sh /opt/warmpool/alpine.tgz bin/linux/warmpool-agent /srv/warmpool/images/rootfs.ext4
# shortcut: a cold-mode session saved as "base" (possible only while
# warmpoold runs another -template) is also "boot" (vm.Machine.Snapshot), so
# it is deleted too; keep it once meta.json tells it apart from a cold boot.
for d in "${WARMPOOL_STATE:-/srv/warmpool/state}"/templates/*; do
	[ -f "$d/meta.json" ] || continue
	src=$(sed -n 's/.*"source": *"\([^"]*\)".*/\1/p' "$d/meta.json")
	if [ "${d##*/}" = base ] && [ "$src" = boot ]; then
		rm -rf "$d"
		echo "removed template base (built from a cold boot)"
	else
		echo "warning: kept template ${d##*/} (source: ${src:-unknown}): it holds the old agent and rootfs" >&2
	fi
done
