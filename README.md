# warmpool

Firecracker microVM sandboxes that start from snapshots, with a warm pool of pre-restored
VMs and a userfaultfd memory handler that loads guest memory lazily.

A single Go daemon (`warmpoold`) does the following:

- builds a base template once: cold-boots the guest, waits for its agent, snapshots it, and
  records the pages a session touches first
- keeps a warm pool of microVMs restored from that snapshot and paused
- gives each session its own jail (chroot, uid, cgroup), network namespace and reflink
  copy-on-write rootfs
- serves guest memory through its own userfaultfd handler (or Firecracker's File backend,
  for comparison), with zero-page mapping and working-set prefetch
- tears everything down: process, uffd handler, netns, jail and cgroup, verified after
  every run

API (Unix socket `/run/warmpool/warmpool.sock`, mode 0600; optional TCP, loopback only):

| method | path | |
|---|---|---|
| POST | `/v1/sessions` | `{"template":"base","mode":""\|"restore"\|"cold"}` → session (source `warm`/`restore`/`cold`, timed phases) |
| POST | `/v1/sessions/{id}/exec` | `{"argv":[...],"stdin":"","env":[],"timeout_ms":0}`, up to 16 MiB (`stdin_b64`, base64, instead of `stdin` for bytes that are not UTF-8) → exit code, stdout, stderr. A stream that is not UTF-8, or is over 64 KiB and would be over twice its base64 as JSON text (many control bytes such as NUL), comes as `stdout_b64`/`stderr_b64` (base64, exact bytes) instead, and its text is `""` |
| PUT / GET | `/v1/sessions/{id}/files?path=/abs/path` | raw body, up to 16 MiB |
| POST | `/v1/sessions/{id}/snapshot` | `{"template":"name"}`: saves the running session as a new template |
| DELETE | `/v1/sessions/{id}` | destroy |
| GET | `/v1/sessions`, `/v1/templates`, `/v1/stats`, `/healthz` | |

```sh
S=/run/warmpool/warmpool.sock
id=$(curl -s --unix-socket $S -XPOST http://localhost/v1/sessions | jq -r .id)
curl -s --unix-socket $S -XPOST http://localhost/v1/sessions/$id/exec -d '{"argv":["uname","-a"]}'
curl -s --unix-socket $S -XDELETE http://localhost/v1/sessions/$id
```

## Results

NUMBERS_GO_HERE

## How it works

```
POST /v1/sessions
   │
   ├─ pool hit ──► resume paused VM ─► init (clock + 64 B entropy) ─► session
   │                 ▲
   │   pool refill: reflink rootfs ─► netns + tap0 ─► jailer+firecracker ─► snapshot/load (paused)
   │                                                                          │
   │                                     uffd handler ◄── uffd fd + regions ──┘
   │                                     (prefetch recorded working set, then serve faults:
   │                                      UFFDIO_COPY from the shared mmap of the memory
   │                                      file, UFFDIO_ZEROPAGE for zero pages)
   └─ miss ──► the same restore path, on the request
```

- **Guest**: Firecracker CI kernel 6.1, Alpine minirootfs, `warmpool-agent` as PID 1 on
  vsock port 52 (one JSON request per connection, which survives restore's vsock reset).
- **Per session**: jailer chroot `/srv/warmpool/state/jail/firecracker/<id>/root`, uid
  `30000+slot`, cgroup `warmpool/<id>` (memory.max, pids.max), netns `warmpool-<id>` with
  `tap0` 172.16.0.1/30. Every guest is 172.16.0.2. Nothing is routed out of the netns, so
  guests have no egress.
- **Rootfs**: `cp --reflink=always` on an XFS (reflink=1) filesystem, so the copy takes
  constant time and shares blocks until written.
- **Snapshots**: `POST /snapshot` pauses the VM, writes vmstate + memory, reflinks the disk
  while paused (memory and disk agree), then resumes.

Design decisions and their reasons: [DECISIONS.md](DECISIONS.md). Current state:
[STATUS.md](STATUS.md).

## Closest projects and how this differs

- **E2B infra** (Apache-2.0): production Firecracker sandboxes with snapshot restore and a
  Go uffd handler. This is the closest match and far more complete (orchestration, NBD
  rootfs, templates from Dockerfiles). warmpool is a small, single-host study: one binary,
  every phase timed, warm-pool vs on-demand restore vs cold boot and uffd vs File backend
  measured side by side, and an isolation check that runs against the live daemon.
- **Kata Containers VM templating/factory**: pre-created VM templates and a cache of VMs
  for container workloads (OCI runtime). warmpool is an API sandbox, not a container runtime.
- **firecracker-containerd**: a containerd runtime for Firecracker; it has no snapshot pool.
- **Firecracker's example uffd handlers** (Rust, in the Firecracker repo): the protocol
  reference that `internal/uffd` follows.
- **REAP (Ustiugov et al., ASPLOS '21) and FaaSnap**: record-and-prefetch of a snapshot's
  working set. warmpool's prefetch is the same idea applied to a warm pool, where the
  prefetch finishes before the VM is claimed.

## Layout

```
cmd/warmpoold        daemon (Linux)
cmd/warmpool         bench | isolation | summarize
cmd/warmpool-agent   guest PID 1
internal/pool        generic warm pool (fill to target, bounded refill, backoff, FIFO)
internal/service     sessions over pool + launcher interfaces
internal/api         HTTP handlers, loopback/Host checks
internal/vm          jailer, netns, reflink, boot/restore/snapshot/destroy
internal/uffd        userfaultfd page server
internal/fc          Firecracker API client
internal/agent       guest agent (exec with a PID 1 reaper, files, clock, entropy)
scripts/             Lima VM setup, rootfs build, bench matrix, stress/probe tools
results/             raw data for every number above
```

## Running it

On an M3+ Mac (macOS 15+) or any Linux host with /dev/kvm:

```sh
limactl create --name=warmpool lima/warmpool.yaml && limactl start warmpool   # Mac only
scripts/vm.sh scripts/setup-host.sh     # XFS reflink fs, firecracker+jailer, kernel
scripts/vm.sh scripts/build.sh          # binaries + base rootfs
scripts/vm.sh bin/linux/warmpoold       # builds template "base" on first start
scripts/vm.sh go test -race ./...       # unit tests; WARMPOOL_INTEGRATION=1 adds KVM tests
scripts/bench-matrix.sh results/latency-new 100 20
scripts/vm.sh bin/linux/warmpool isolation -n 8 -out results/isolation/run
```

`setup-host.sh` expects the Firecracker v1.18.0 aarch64 release in
`/opt/warmpool/release-v1.18.0-aarch64`, the CI kernel at `/opt/warmpool/vmlinux` and an
Alpine minirootfs at `/opt/warmpool/alpine.tgz`. The download commands are in STATUS.md.

License: Apache-2.0.
