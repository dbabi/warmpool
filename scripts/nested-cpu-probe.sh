#!/usr/bin/env bash
# Measure guest CPU speed under nested KVM: boot a throwaway Firecracker
# guest whose init runs a fixed shell loop and prints guest uptime before
# and after; compare with the same loop on the host. Run as root.
# Usage: nested-cpu-probe.sh [taskset-cpulist]
set -euo pipefail
FC=${FC:-/srv/warmpool/bin/firecracker}
KERNEL=${KERNEL:-/srv/warmpool/images/vmlinux}
ALPINE=${ALPINE:-/opt/warmpool/alpine.tgz}
pin=${1:-}
work=$(mktemp -d /tmp/warmpool-probe.XXXXXX)
trap 'rm -rf "$work"' EXIT
mkdir "$work/root"
tar xzf "$ALPINE" -C "$work/root"
cat > "$work/root/probe.sh" <<'P'
#!/bin/sh
mount -t proc p /proc
s=$(cut -d' ' -f1 /proc/uptime)
i=0; while [ $i -lt 300000 ]; do i=$((i+1)); done
e=$(cut -d' ' -f1 /proc/uptime)
echo "PROBE guest_loop_s=$(echo "$e $s" | awk '{print $1-$2}') boot_to_init_s=$s"
reboot -f
P
chmod +x "$work/root/probe.sh"
mkfs.ext4 -q -F -d "$work/root" "$work/rootfs.ext4" 64M
cat > "$work/vm.json" <<J
{"boot-source":{"kernel_image_path":"$KERNEL","boot_args":"console=ttyS0 reboot=k panic=1 quiet init=/probe.sh"},
"drives":[{"drive_id":"rootfs","path_on_host":"$work/rootfs.ext4","is_root_device":true,"is_read_only":false}],
"machine-config":{"vcpu_count":1,"mem_size_mib":128}}
J
hs=$(date +%s.%N)
sh -c 'i=0; while [ $i -lt 300000 ]; do i=$((i+1)); done'
he=$(date +%s.%N)
echo "host_loop_s=$(echo "$he $hs" | awk '{print $1-$2}')"
cmd=("$FC" --no-api --config-file "$work/vm.json")
[ -n "$pin" ] && cmd=(taskset -c "$pin" "${cmd[@]}")
timeout 120 "${cmd[@]}" 2>&1 | grep PROBE
echo "cmdline: $(cat /proc/cmdline)"
