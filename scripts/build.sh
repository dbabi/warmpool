#!/usr/bin/env bash
# Build Linux binaries into bin/linux and the base rootfs. Run inside the VM
# as root (scripts/vm.sh scripts/build.sh).
#
# Templates hold a snapshot of the old agent and rootfs, and warmpoold reuses
# any template it finds, so a rebuild deletes them all; warmpoold builds
# "base" again on its next start. A running daemon would go on serving the
# old ones, so stop it first.
set -euo pipefail
cd "$(dirname "$0")/.."
if pgrep -x warmpoold > /dev/null; then
	echo "warmpoold is running; stop it first (pkill -x warmpoold)" >&2
	exit 1
fi
mkdir -p bin/linux
CGO_ENABLED=0 go build -trimpath -o bin/linux/ ./cmd/warmpoold ./cmd/warmpool ./cmd/warmpool-agent
scripts/build-rootfs.sh /opt/warmpool/alpine.tgz bin/linux/warmpool-agent /srv/warmpool/images/rootfs.ext4
rm -rf /srv/warmpool/state/templates
