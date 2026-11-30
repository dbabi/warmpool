#!/usr/bin/env bash
# Run a command inside the warmpool Lima VM, in this repo, as root, with Go
# on PATH. Usage: scripts/vm.sh <command...>
set -euo pipefail
repo="$(cd "$(dirname "$0")/.." && pwd)"
q=""
for a in "$@"; do q+=" $(printf '%q' "$a")"; done
exec limactl shell --workdir "$repo" warmpool -- sudo env \
	PATH=/opt/warmpool/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
	GOPATH=/opt/warmpool/gopath GOCACHE=/opt/warmpool/gocache GOPROXY=direct GOFLAGS=-buildvcs=false \
	bash -c "cd $(printf '%q' "$repo") &&$q"
