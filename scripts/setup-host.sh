#!/usr/bin/env bash
# Prepare the Linux host (the Lima VM) for warmpool. Idempotent. Run as root.
#  - XFS (reflink=1) loop filesystem at /srv/warmpool for instant CoW rootfs
#  - Firecracker + jailer copied to /srv/warmpool/bin (the jailer copies its
#    exec file into each jail and names the jail dir after it)
#  - guest kernel at /srv/warmpool/images/vmlinux
#  - for egress (docs/design/egress.md, 4.7): the user warmpool-gw, its
#    /run/warmpool-gw, its audit log on a 1 GiB XFS loop filesystem at
#    /var/lib/warmpool-gw, /etc/warmpool-gw with a fake upstream key made
#    here (never committed), and the /etc/hosts name wp-private.test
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

# Egress. A system uid is below 1000, so it never meets the microVM uids
# (30000 + slot). warmpoold checks that warmpool-gw owns /run/warmpool-gw.
GW=warmpool-gw
GW_IMG=/var/lib/warmpool-gw.img
id -u "$GW" > /dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin "$GW"
[ "$(id -u "$GW")" -lt 1000 ] || { echo "$GW has uid $(id -u "$GW"), want below 1000" >&2; exit 1; }
install -d -o "$GW" -g "$GW" -m 0700 /run/warmpool-gw
# Whatever the gateway writes, its audit log cannot take more than 1 GiB.
if ! mountpoint -q /var/lib/warmpool-gw; then
	if [ ! -f "$GW_IMG" ]; then
		truncate -s 1G "$GW_IMG"
		mkfs.xfs -q "$GW_IMG"
	fi
	mkdir -p /var/lib/warmpool-gw
	mount -o loop "$GW_IMG" /var/lib/warmpool-gw
fi
chown "$GW:$GW" /var/lib/warmpool-gw
chmod 0700 /var/lib/warmpool-gw
install -d -o root -g "$GW" -m 0750 /etc/warmpool-gw
key=/etc/warmpool-gw/anthropic.key
if [ ! -s "$key" ]; then
	# Fake, in the shape of an Anthropic key, so the redaction of results
	# catches it too. The prefix is split, as in internal/egress/key.go.
	(umask 0377 && printf 'sk-ant-%s-%sAA\n' api03 "$(head -c 72 /dev/urandom | base64 -w0 | tr '+/' '-_' | cut -c1-93)" > "$key")
fi
chown "$GW:$GW" "$key"
chmod 0400 "$key"
# A name with a private answer, for the proxy's non_public refusal (9.4).
grep -qx '10.255.255.1 wp-private.test' /etc/hosts || echo '10.255.255.1 wp-private.test' >> /etc/hosts
echo "ok: $(xfs_info "$STATE" | grep -o 'reflink=[01]') at $STATE"
