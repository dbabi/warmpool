#!/usr/bin/env bash
# W3 (#6) checks, run from the Mac in a checkout of this commit. Builds arm A
# (main before W3) and arm B (this commit) the same way, then runs in the
# Lima VM: the isolation check with egress off, the A/B (ab.sh) and the
# flag-on check (flag-on.sh). ab.sh resumes where a VM crash stopped it.
set -euo pipefail
cd -P "$(dirname "$0")/../.."
a=${A_REV:-8249d3d}
out=results/egress-wiring-2026-12-01
wt=$(mktemp -d /tmp/warmpool-abA.XXXXXX)
git worktree add -q --detach "$wt" "$a"
trap 'git worktree remove --force "$wt"' EXIT
build() { (cd "$1" && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -o "$2/" ./cmd/warmpoold ./cmd/warmpool); }
build "$wt" "$PWD/bin/ab-egress-A"
build "$PWD" "$PWD/bin/ab-egress-B"
cp bin/ab-egress-B/warmpoold bin/ab-egress-B/warmpool bin/linux/
echo "A: $(git rev-parse --short "$a"), B: $(git rev-parse --short HEAD), built with $(go version | cut -d' ' -f3) for linux/arm64 (CGO_ENABLED=0 -trimpath)" > $out/binaries.txt
scripts/isolation-run.sh $out/isolation-off 8
scripts/vm.sh $out/flag-on.sh | tee $out/flag-on.txt
scripts/vm.sh $out/ab.sh | tee -a $out/ab.txt # the heaviest last
