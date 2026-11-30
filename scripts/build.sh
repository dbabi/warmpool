#!/usr/bin/env bash
# Build Linux binaries into bin/linux and the base rootfs. Run inside the VM
# as root (scripts/vm.sh scripts/build.sh).
#
# Templates hold a snapshot of the old agent and rootfs, and warmpoold reuses
# any template it finds. So a rebuild deletes the ones built from a cold boot,
# which hold only the image: warmpoold builds its -template ("base" by
# default) again on its next start. Templates saved from a session cannot be
# rebuilt, so they stay, with a warning. A running daemon would go on serving
# the old ones, so stop it first. WARMPOOL_STATE is warmpoold's -state dir.
set -euo pipefail
cd "$(dirname "$0")/.."
if pgrep -x warmpoold > /dev/null; then
	echo "warmpoold is running; stop it first (pkill -x warmpoold)" >&2
	exit 1
fi
mkdir -p bin/linux
CGO_ENABLED=0 go build -trimpath -o bin/linux/ ./cmd/warmpoold ./cmd/warmpool ./cmd/warmpool-agent
scripts/build-rootfs.sh /opt/warmpool/alpine.tgz bin/linux/warmpool-agent /srv/warmpool/images/rootfs.ext4
# shortcut: a snapshot of a cold-mode session is also "boot"
# (vm.Machine.Snapshot), so it is deleted too; keep it once meta.json tells
# it apart from warmpoold's own builds.
for d in "${WARMPOOL_STATE:-/srv/warmpool/state}"/templates/*; do
	[ -f "$d/meta.json" ] || continue
	src=$(sed -n 's/.*"source": *"\([^"]*\)".*/\1/p' "$d/meta.json")
	if [ "$src" = boot ]; then
		rm -rf "$d"
		echo "removed template ${d##*/} (built from a cold boot)"
	else
		echo "warning: kept template ${d##*/} (source: ${src:-unknown}): it holds the old agent and rootfs" >&2
	fi
done
