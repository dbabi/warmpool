#!/usr/bin/env bash
# Build Linux binaries into bin/linux and the base rootfs. Run inside the VM
# as root (scripts/vm.sh scripts/build.sh).
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p bin/linux
CGO_ENABLED=0 go build -trimpath -o bin/linux/ ./cmd/warmpoold ./cmd/warmpool ./cmd/warmpool-agent
scripts/build-rootfs.sh /opt/warmpool/alpine.tgz bin/linux/warmpool-agent /srv/warmpool/images/rootfs.ext4
