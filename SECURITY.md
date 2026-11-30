# Security

warmpool runs untrusted code in Firecracker microVMs, so isolation bugs matter here.

## Reporting

Report a vulnerability privately with GitHub's **Report a vulnerability** button on this
repository's Security tab (private vulnerability reporting). Do not open a public issue or
pull request for it.

Useful in a report: the commit, the host (bare metal or nested, kernel, Firecracker version),
warmpoold's flags, and steps or a test that shows the problem. A guest-to-host or
session-to-session escape, a way for a session to see another's files, processes or network,
a way to reach the API without root, and a leak of state between pooled VMs are all in scope.

## What warmpool relies on

- Firecracker under its jailer: chroot, a uid/gid and cgroup per microVM, Firecracker's
  seccomp filters ([DECISIONS.md](DECISIONS.md)).
- One network namespace per session, with nothing routed out of it.
- An API on a root-only Unix socket. The optional TCP listener binds loopback only and has
  no authentication, by design.

warmpool is v0 and has had no external security review. Its numbers and tests come from a
nested-KVM development setup ([README.md](README.md)).
