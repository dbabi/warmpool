#!/usr/bin/env bash
# Count KVM exits by type in the L1 host while one session is claimed and
# runs its first execs, for a warm restored VM and for a cold-booted one.
# Uses tracefs (kvm:kvm_exit, kvm:kvm_guest_fault, kvm:kvm_access_fault,
# kvm:kvm_wfx_arm64, kvm:kvm_mmio). Run inside the VM as root.
# Usage: [PAUSE=seconds] trace-faults.sh <out.txt> [warmpoold flags...]
set -euo pipefail
cd "$(dirname "$0")/.."
out=$1
shift
T=/sys/kernel/tracing
S=/run/warmpool/warmpool.sock
api() { curl -sf --unix-socket "$S" "$@"; }

pkill -TERM -x warmpoold || true
sleep 1
# A long refill hold keeps background restores out of the trace.
setsid nohup bin/linux/warmpoold -pool 2 -refill-delay 60s "$@" > /tmp/warmpool-daemon.log 2>&1 < /dev/null &
for _ in $(seq 600); do api http://localhost/v1/stats 2>/dev/null | grep -q '"ready":2' && break; sleep 0.2; done

echo 16384 > "$T/buffer_size_kb"
for e in kvm_exit kvm_guest_fault kvm_access_fault kvm_wfx_arm64 kvm_mmio kvm_userspace_exit; do
	echo 1 > "$T/events/kvm/$e/enable"
done

step() { # label command...: run one step and count events it caused
	local label=$1
	shift
	echo > "$T/trace"
	local s e
	s=$(date +%s%N)
	"$@" > /tmp/warmpool-step.out
	e=$(date +%s%N)
	{
		printf '%-22s %7.1f ms  ' "$label" "$(echo "$s $e" | awk '{print ($2-$1)/1e6}')"
		grep -v '^#' "$T/trace" | grep -oE ' kvm_[a-z_0-9]+:' | sort | uniq -c | awk '{printf "%s=%s ", $2, $1}' || true
		# exits by exception class (DABT_LOW/IABT_LOW: stage-2 faults; WFx: idle; IRQ: interrupts)
		grep -v '^#' "$T/trace" | grep ' kvm_exit:' | grep -oE '(IRQ|TRAP|SERROR): HSR_EC: 0x[0-9a-f]+ \([A-Z_0-9]+\)' |
			sed -E 's/: HSR_EC: 0x[0-9a-f]+ \(([A-Z_0-9]+)\)/:\1/' | sort | uniq -c | sort -rn | head -5 | awk '{printf "%s=%s ", $2, $1}' || true
		echo
	} | sed 's/://g' | tee -a "$out"
}

: > "$out"
echo "# $(date -u +%FT%TZ) warmpoold $*" >> "$out"
id=""
create() { id=$(api -XPOST http://localhost/v1/sessions -d "{\"mode\":\"$1\"}" | sed 's/.*"id":"\([^"]*\)".*/\1/'); echo "$id"; }
ex() { api -XPOST "http://localhost/v1/sessions/$id/exec" -d '{"argv":["true"]}'; }

# PAUSE: seconds the pooled VM stays paused before the claim.
sleep "${PAUSE:-0}"
step "warm: claim" create ""
step "warm: exec 1" ex
step "warm: exec 2" ex
step "warm: exec 3" ex
api -XDELETE "http://localhost/v1/sessions/$id"
step "cold: boot" create cold
step "cold: exec 1" ex
step "cold: exec 2" ex
api -XDELETE "http://localhost/v1/sessions/$id"

for e in kvm_exit kvm_guest_fault kvm_access_fault kvm_wfx_arm64 kvm_mmio kvm_userspace_exit; do
	echo 0 > "$T/events/kvm/$e/enable"
done
echo > "$T/trace"
pkill -TERM -x warmpoold || true
