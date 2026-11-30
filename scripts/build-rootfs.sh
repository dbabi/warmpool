#!/usr/bin/env bash
# Build the base guest rootfs: Alpine minirootfs plus warmpool-agent as
# /sbin/warmpool-agent (the kernel's init). Run as root on the Linux host.
# Usage: build-rootfs.sh <alpine-minirootfs.tar.gz> <agent-binary> <out.ext4>
set -euo pipefail
[ $# -eq 3 ] || { echo "usage: $0 alpine.tgz agent out.ext4" >&2; exit 2; }
tarball=$1 agent=$2 out=$3
work=$(mktemp -d /tmp/warmpool-rootfs.XXXXXX)
trap 'rm -rf "$work"' EXIT
tar xzf "$tarball" -C "$work"
install -m 0755 "$agent" "$work/sbin/warmpool-agent"
echo warmpool > "$work/etc/hostname"
mkdir -p "$work/root"
# 256 MiB: Alpine is ~8 MiB, the rest is room for sessions to write.
rm -f "$out"
mkfs.ext4 -q -F -L warmpool -d "$work" "$out" 256M
echo "ok: $out ($(du -h --apparent-size "$out" | cut -f1) apparent, $(du -h "$out" | cut -f1) used)"
