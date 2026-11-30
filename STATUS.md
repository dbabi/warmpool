# Status

## Works
- Nested KVM in the Lima VM (vz, nestedVirtualization): /dev/kvm present, Firecracker v1.18.0 boots the CI 6.1 kernel.
- Guest agent (PID 1, vsock), wire protocol, Firecracker API client, userfaultfd handler: unit tests pass (`scripts/vm.sh go test -race ./...`).

## Next
- Pool logic, VM manager (jailer, netns, reflink rootfs), HTTP API, rootfs build, benchmarks.

## Blocked
- Nothing.
