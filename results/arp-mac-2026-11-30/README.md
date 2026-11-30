# A clone's first packets to the host, before and after pinning tap0's MAC (#6, W1)

`TestCloneReachesHostAfterSnapshot` (`internal/vm/arp_linux_test.go`) in the Lima VM (nested
KVM, kernel 6.8; guest kernel 6.1): a cold-booted guest pings 172.16.0.1, the VM is saved as
a template, and a clone restored from it (uffd) runs one `true` and then
`ping -c 1 -W 2 172.16.0.1`.

    scripts/vm.sh bash -c 'WARMPOOL_INTEGRATION=1 TMPDIR=/srv/warmpool/tmp go test -count=1 -v -run "^TestCloneReachesHostAfterSnapshot$" ./internal/vm/'

- `before.txt`: the code at dc0bc99, where `ip tuntap add` gives tap0 a random MAC in each
  netns. The run used the same test; a test-only file supplied the `HostMAC` constant that
  the old code lacks. The ping got no answer within its 2 s deadline (exit 1). After it,
  the guest's neighbor entry for 172.16.0.1 still held the template's tap MAC
  (`42:23:3b:7f:b2:cb`), in state REACHABLE. Frames sent to that MAC reach the clone's tap0,
  which has another MAC, and are dropped. The guest only asks again once the entry goes
  stale (15-45 s of reachable time, then delay and probes).
- `after-1.txt` to `after-5.txt`: tap0 gets `06:00:ac:10:00:01` (`vm.HostMAC`) in every
  netns, in the same `ip -batch`. All 5 clones got an answer: the exec took 66-126 ms, and
  ping reported 14.8-29.7 ms.

The design's target of 100 ms for the first ping (`docs/design/egress.md`, test 19) counted
the exec as well. Under nesting the exec alone takes most of that, so the test checks for an
answer from the pinned MAC instead.

Today no guest talks to 172.16.0.1 before a snapshot, so this only matters once guests do
(egress, #6). `scripts/isolation-run.sh results/isolation/2026-11-30-n8-tap-mac 8` passes
all 7 checks with the pinned MAC.
