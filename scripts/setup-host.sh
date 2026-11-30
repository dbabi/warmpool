#!/usr/bin/env bash
# Prepare the Linux host (the Lima VM) for warmpool. Idempotent. Run as root.
#  - XFS (reflink=1) loop filesystem at /srv/warmpool for instant CoW rootfs
#  - Firecracker + jailer copied to /srv/warmpool/bin (the jailer copies its
#    exec file into each jail and names the jail dir after it)
#  - guest kernel at /srv/warmpool/images/vmlinux
set -euo pipefail

STATE=/srv/warmpool
IMG=/var/lib/warmpool-xfs.img
SIZE=${WARMPOOL_XFS_SIZE:-16G}
ARCH=$(uname -m) # aarch64 or x86_64, as in Firecracker's release file names
FC_DIR=${FC_DIR:-/opt/warmpool/release-v1.18.0-$ARCH}
KERNEL=${KERNEL:-/opt/warmpool/vmlinux}

[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }
[ -c /dev/kvm ] || { echo "no /dev/kvm" >&2; exit 1; }

if ! mountpoint -q "$STATE"; then
	if [ ! -f "$IMG" ]; then
		truncate -s "$SIZE" "$IMG"
		mkfs.xfs -q -m reflink=1 "$IMG"
	fi
	mkdir -p "$STATE"
	mount -o loop "$IMG" "$STATE"
fi
mkdir -p "$STATE/bin" "$STATE/images"
install -m 0755 "$FC_DIR"/firecracker-v*-"$ARCH" "$STATE/bin/firecracker"
install -m 0755 "$FC_DIR"/jailer-v*-"$ARCH" "$STATE/bin/jailer"
install -m 0644 "$KERNEL" "$STATE/images/vmlinux"
echo "ok: $(xfs_info "$STATE" | grep -o 'reflink=[01]') at $STATE"
