# macOS Hypervisor.framework abort under nested KVM

**Symptom.** The Lima VM (vz, nestedVirtualization) dies while Firecracker guests run. Lima
logs "The virtual machine is no longer live". macOS writes a crash report for
`com.apple.Virtualization.VirtualMachine`: EXC_BREAKPOINT, "assertion failed", faulting
thread

    Hypervisor  Base::assertion_trap()
    Hypervisor  HvCore::Hypervisor::VcpuStateManager::set_pstate(Base::Bitfield<Arm::Pstate>)
    Hypervisor  HvCore::Hypervisor::VcpuStateManager::handle_exception_exit(EsrElx, VirtualAddress, PhysicalAddress)
    Hypervisor  Hv::Vcpu::handle_exception_exit()
    Hypervisor  Hv::Vcpu::run()

Host: Mac17,9 (Apple M5 Pro), macOS 26.7.3 (25G342), Virtualization.framework 259.7.3.

**Occurrences on 2026-11-29 (MST).**

| time | VM | what was running |
|---|---|---|
| 18:41:15 | warmpool | restore benchmark, about 25 min after first boot |
| 18:48:41 | warmpool (restart) | `hv_vm_create` asserted in `GuestHypervisorSpaceManager::create` (`deallocate_host_space`); a second start worked |
| 18:49:40 | another workflow's nested VM | unknown (not ours) |
| 18:50:38 | warmpool | about 50 s after restart: template build, then cold-boot benchmark |
| 18:51:25 | agent-identity-sandbox (another workflow) | unknown (not ours) |
| 18:53:21 | another workflow's nested VM | unknown (not ours) |
| 19:04:18 | warmpool | `hvf-stress.sh`, guests with `arm64.nobti arm64.nopauth`, 3 rounds (~20 s) |

Excerpts with host identifiers removed: `*-excerpt.txt`. The crash hits other workflows' nested
VMs too, so it is not specific to warmpool's guests.

**Hypothesis tested.** An L2 exception taken with a PSTATE bit that Apple's emulated EL2
rejects; BTYPE (BTI) or PAC state were the first suspects. Hiding both from the guest did not
help (`stress-nobti.log`).

**Later occurrences.** In the first latency matrix (2026-11-29 19:07-21:00 MST) the VM died
6 more times (`../latency-2026-11-29/crashes.log` has 7 "unresponsive" lines; the one at
03:33Z is a restart I interrupted, not a new crash), at intervals as short as 2 minutes when
the Mac's load average was above 100. That included chunks that only cold-boot guests
(pool 0, template already built), so the abort is not specific to snapshot restore. In
the later matrices (v2, v3, final, final2; Mac load 20-50) the VM did not crash at all
in 2,200 benchmark sessions.

**Effect on this project.** The benchmarks run in short chunks. `scripts/bench-matrix.sh`
detects a dead VM (it watches Lima's log for "no longer live" and kills the stuck ssh
within 5 s), restarts it and reruns the lost chunk, and counts crashes in the results.
The owner's x86 PC (real KVM) is the place for long runs.
