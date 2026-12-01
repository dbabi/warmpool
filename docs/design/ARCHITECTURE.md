# warmpool: Architecture Design v1

**Status:** v0 is built and measured. Milestones 1 to 3 passed under nested KVM (§14). The v1 additions are designed, not built: milestones 4 to 9 (§10). The gates in `docs/design/PLAN.md` are the proof of each milestone.
**Date:** 2026-12-01.
**Changelog:** 2026-12-01, v1: first version, for #61. It gathers the decisions in `DECISIONS.md` (2026-11-29 to 2026-12-01), summarizes `docs/design/egress.md`, and adds the v1 design of `docs/design/PLAN.md`.
**Base:** warmpool `main` at `5dd45e7`. Firecracker v1.18.0 with its jailer. Firecracker's CI guest kernel 6.1.155. Alpine minirootfs 3.24.4. Go 1.26.11, with one module dependency, `golang.org/x/sys` (`go.mod`). agent-gateway at `751eca8`, for egress only (`scripts/gateway.sh`). Hosts run so far: Ubuntu 24.04 in a Lima `vz` VM on an Apple M5 Pro (arm64, kernel 6.8), and GitHub's `ubuntu-24.04` x86_64 runners (kernel 7.0).
**Reviews.** No external security review yet (`SECURITY.md`). Internal review rounds filed #47 and #49, and PRs #48 and #50 fixed what they found.

**Evidence.** Each number names its source: a path under `results/`, a test, or a `DECISIONS.md` entry, named by the start of its bold title. A code constant names its file. Every measured number comes from nested KVM, except the agent's memory probes, which ran on macOS (§3.1):
- "Mac" is the Lima VM on the M5 Pro, with 4 vCPUs (`results/latency-v0/ENV.txt`). Its guests have 1 vCPU and 256 MiB (`-mem 256 -vcpus 1` in `results/latency-v0/*/chunk-*.env`).
- "x86" is GitHub's runners: 4 vCPUs, nested under KVM or Hyper-V. Their CPU and hypervisor change from run to run (`results/bimodal-x86-2026-12-01/README.md`).
- Nothing is measured on bare metal (#4).

Rows compare only within one run (`DECISIONS.md`, "Measure under the shared host's load"). "Not measured" marks a claim with no data. "Designed, not built" marks v1 work. "Not built yet:" marks a place where the code lags this design.

## 0. Principles
1. **A sandbox is used once.** A claimed microVM never goes back to the pool, because a used sandbox is dirty (`DECISIONS.md`, "The warm pool holds restored microVMs"). Every session is a fresh restore of a template. **Limit:** a session lives until DELETE or shutdown. Timeouts come in milestone 5 (§10.2).
2. **Work moves off the claim path.** What can run before a client asks runs at refill: the restore, the prefetch, the prewarm and the egress bind. A claim does local work only: a resume if the VM is paused, Init, and the egress arm. It makes no network round trip (§6, §8).
3. **Each microVM has its own identity.** The jailer gives it its own chroot, uid and gid, cgroup and network namespace, under Firecracker's seccomp filters. Each session gets its own copy of the disk. No two live microVMs share a uid (`DECISIONS.md`, "Every microVM runs under the jailer").
4. **The guest is the attacker. API clients are trusted.** The API is local-only and root-equivalent by design, like the Docker socket (`DECISIONS.md`, "API on a Unix socket"). **Limit:** there is no per-user or per-tenant authentication. Whoever reaches the API controls every session on that host.
5. **No real secret enters a guest.** With egress on, a guest holds a placeholder key minted at its claim. agent-gateway holds the real keys, and warmpoold holds none (`DECISIONS.md`, "Egress: each session's tap").
6. **The root daemon parses as little guest input as it can.** The egress relay copies bytes and parses none. The host bounds what it keeps of an agent's reply (`DECISIONS.md`, "Agent calls end with their context").
7. **Teardown leaves nothing.** Destroy removes the process, the netns, the cgroup and the jail. A reaper kills a dead daemon's microVMs, and startup removes stale jails under its own state dir (`DECISIONS.md`, "A reaper kills a dead warmpoold's microVMs"). The isolation check counts what is left after every run (§7).
8. **Opt-in until measured.** The binary's defaults stay conservative: no prefetch, no prewarm, a paused pool, no refill hold, egress off. So tests and benches keep measuring what they did. **Exception (designed, not built):** milestone 4's installed unit sets the measured best flags (§10.1).
9. **Measure, and say where.** Every number names its run under `results/` and its platform. What was not measured says so.

## 1. System context

### 1.1 Who it is for, and for what
- **Users (the target):** people who run AI agents and want each agent's code to run in a fresh microVM on their own Linux host. The microVM starts from a snapshot, sees no other session (§7), and holds no real API key (§8).
- **Uses:** run code a model wrote; run a tool call or a test; put and get files; save a session as a template. With egress on, fetch from allowlisted hosts and call the Anthropic and OpenAI APIs through the gateway.
- **What it costs in time.** On the Mac, a pool hit reaches its first exec in 44.1 ms at p50, where a cold boot takes 2,549 ms (`results/latency-v0.1/`, n = 50). On x86, a pool hit takes 2.700 ms at p50 (`results/ab-egress-2026-12-01/w6a-x86_64/claim-analysis.txt`, arm B). Both are nested KVM.
- **Users today: not measured.** So far every issue, and every pull request but Dependabot's, came from the owner (the GitHub tracker). PLAN.md's kill test counts outside users in an 8-week window after milestone 8's pre-release.
- **What a user gets today:** an HTTP API on a root-only Unix socket, used with curl (`README.md`). There is no session CLI, no client that other code can import, and no packaged install yet (§10).

### 1.2 The system
```
 clients, as root on the host: curl and warmpool's benches today; the CLI, SDKs and MCP in v1
   │ HTTP on /run/warmpool/warmpool.sock (0600)          warmpool-scheduler (optional, experimental)
   │ optional: TCP on loopback only (-listen)              │ HTTPS with mutual TLS 1.3, to -listen-tls
   ▼                                                       ▼ on a private address
┌───────────────────────────────────────────────────────────────────────────────┐
│ warmpoold (root): the API, sessions, templates, pools, the VM budget,         │
│   the uffd page servers, and the egress relay and Registrar                   │
│ reaper process: when warmpoold exits, it writes cgroup.kill for every jail    │
│ per microVM: the jailer, then firecracker as uid 30000+slot, chrooted in      │
│   jail/firecracker/<id>/root, in cgroup warmpool/<id> and netns warmpool-<id> │
└───────────────────────────────────────────────────────────────────────────────┘
   │ hybrid vsock: CONNECT 52, then one JSON line each way   │ Unix sockets; the peer must have the gateway's uid
   ▼                                                         ▼
 guest: kernel 6.1, warmpool-agent as PID 1              agent-gateway, uid warmpool-gw (egress, opt-in):
   eth0 172.16.0.2 ─── tap0 172.16.0.1 in its netns        the real keys, the allowlist, the audit log
   egress: 172.16.0.1:18151 (proxy) and :18152 (model API),  │ HTTPS
   relayed by warmpoold to that session's gateway sockets    ▼
                                                          allowlisted hosts; the Anthropic and OpenAI APIs
 Disk: one XFS filesystem with reflink=1 at /srv/warmpool: bin/, images/, state/{lock, jail/, templates/}
```

### 1.3 What people use instead
The first three columns come from general knowledge (mid-2026). They were not checked for this file. Check each row against the project's own docs before you rely on it.

| Option | Examples | What it is | Where warmpool differs |
|---|---|---|---|
| Hosted sandbox services | E2B's cloud, Modal, Daytona's cloud, Vercel Sandbox, Cloudflare's Sandbox SDK, Fly Machines | A provider runs the hosts. The user calls an SDK or a REST API. | warmpool runs on the user's own Linux host with `/dev/kvm`, as root (§2). |
| Self-hosted sandbox stacks | E2B's infrastructure, Daytona self-hosted | Cluster software with SDKs, a CLI and image builds. | warmpool is one daemon per host. Its CLI, SDKs and image import are designed, not built (§10). |
| Hardened container runtimes | gVisor (`runsc`), Kata Containers | OCI runtimes for Docker, containerd or Kubernetes. Kata runs each pod in a VM. | warmpool is a session API, not a container runtime (`README.md`, "Closest projects"). |
| A container or VM per task, run by hand | Docker, a local VM | The agent's host starts and removes it. | warmpool restores from snapshots and keeps a warm pool (§5, §6). |
| Firecracker by itself | Firecracker, firecracker-containerd | The VMM, or a containerd runtime for it. | warmpool adds templates, the pool, its own uffd handler, jails, teardown and the API. |

### 1.4 What is new here, and its evidence
Whether the options above do the same was not checked. Each item says what warmpool does and where it is measured.
1. **Egress that never puts a real key in a guest, tied to the pool and to snapshots.** A pool VM has no key, and its endpoints are closed. The key is minted at the claim and works only on that session's endpoint. A key copied into a saved template is refused in a clone with 403 `wrong_session`. `warmpool isolation -egress` passed all 14 checks with 8 sessions against agent-gateway `751eca8` (`results/isolation/2026-12-01-egress/isolation-egress.txt`, x86). A proxy that adds credentials is not new by itself: agent-gateway is one.
2. **An isolation check that runs against the live daemon.** `warmpool isolation` creates N sessions at once and checks files, processes, network, RNG divergence, host separation and teardown (`cmd/warmpool/isolation.go`). 8 sessions passed all 7 checks (`results/isolation/2026-11-30-n8-final.txt`, Mac).
3. **Claim-path work moved before the claim, measured at the KVM level.** Prewarm cut a claim plus its first exec from 1,654 to 74 stage-2 faults (`results/kvm-exits/`, Mac). Recording the working set along a paused claim cut a claim's uffd faults from 78-141 to 2-3 (`results/bimodal-x86-2026-12-01/`, x86). The gain on bare metal is not measured, and `results/kvm-exits/README.md` expects it to be much smaller. Record-and-prefetch itself is prior art (REAP and FaaSnap, `README.md`).

## 2. Components and interfaces

### 2.1 Binaries
| Binary | Runs as, where | Does | State |
|---|---|---|---|
| `warmpoold` (`cmd/warmpoold`) | root, on Linux with `/dev/kvm`. Elsewhere it prints "warmpoold needs Linux with KVM" and exits 1 | the API, sessions, templates, pools, the VM budget, the uffd page servers, the egress relay. One per host | built |
| `warmpool-agent` (`cmd/warmpool-agent`) | PID 1 in each guest, with no flags | 5 ops on vsock port 52; mounts proc, sysfs, devtmpfs, devpts and capped tmpfs; reaps orphans; sets the hostname and brings up lo | built |
| `warmpool-scheduler` (`cmd/warmpool-scheduler`) | any host that holds a client certificate for the warmpoold hosts | the session API across several warmpoold hosts, over mutual TLS (§9) | built, experimental: never run across real hosts |
| `warmpool` (`cmd/warmpool`) | the daemon host; `isolation` needs root | `bench`, `burst`, `isolation`, `egress-bench`, `summarize`, `memprobe`, and the hidden `egress-probe`, the guest side of the egress checks | built. It has no session commands. Milestone 5 adds them (§10.2) |

**Platforms.** Linux with `/dev/kvm` and cgroup v2, as root, on bare metal or in a VM with nested virtualization. Only Ubuntu 24.04 has run: in the Lima VM (arm64) and on GitHub's runners (x86_64). On a Mac, the Lima VM (`lima/warmpool.yaml`: `vmType: vz`, `nestedVirtualization: true`) is a development path (`DECISIONS.md`, "KVM via nested virtualization in Lima"). The yaml asks for an M3 or later and macOS 15 or later. Only an M5 Pro on macOS 26.7.3 has run it (`results/hvf-crash/README.md`). Hypervisor.framework aborts that VM under sustained nested-KVM load (`results/hvf-crash/`, #10).

### 2.2 The HTTP API
- **Listeners.** The Unix socket `/run/warmpool/warmpool.sock`: root, 0600, in a 0700 dir. Optional TCP with `-listen`, loopback only and with no authentication. Optional mutual TLS with `-listen-tls`, for the scheduler (§9).
- **Checks on every route** (`api.Protect`). The Host must be `localhost`, `127.0.0.1`, `::1`, `warmpool` or the `-listen-tls` address, or the answer is 403. `http.CrossOriginProtection` refuses cross-site browser requests. Tests: `TestRejectsForeignHost`, `TestRejectsCrossSiteRequests`, `TestHostCheckAllowsTheTLSAddress`.

| Route | Body | Success | Errors |
|---|---|---|---|
| `GET /healthz` | | 200 `ok` | |
| `GET /v1/stats` | | 200 `{pool, pools, vms{budget, free, waiting}, sessions}`, plus `egress` with `-egress-gateway` | |
| `GET /v1/templates` | | 200, a list of `{name, vcpus, mem_mib, created, source, working_set_pages}` | |
| `GET /v1/sessions` | | 200, every session, with machine info from its creation | |
| `POST /v1/sessions` | `{"template":"", "mode":"" \| "restore" \| "cold"}`; may be empty | 201, the session | 400 bad mode or unknown field; 404 no such template; 503 with `Retry-After: 1` when full; 503 shutting down; 504 after 60 s; 499 client gone |
| `GET /v1/sessions/{id}` | | 200, with machine info read now | 404 |
| `DELETE /v1/sessions/{id}` | | 204 | 404 |
| `POST /v1/sessions/{id}/exec` | `{argv, env, dir, stdin or stdin_b64, timeout_ms}` | 200 `{exit_code, stdout, stderr, stdout_b64, stderr_b64, timed_out, truncated, duration_ns}` | 400: empty argv, both stdin forms, argv+env+dir over 2 MiB, or an agent error such as "not found in PATH" |
| `PUT /v1/sessions/{id}/files?path=&mode=` | raw bytes, at most 16 MiB | 204 | 400 bad path or mode; 413 too large |
| `GET /v1/sessions/{id}/files?path=` | | 200 `application/octet-stream`; regular files of at most 16 MiB | 400, also for a missing file |
| `POST /v1/sessions/{id}/snapshot` | `{"template":"name"}`, matching `^[a-z0-9-]{1,48}$` | 201 `{"template":name}` | 400: a bad or taken name, or the default template's name |

Every route with `{id}` answers 404 for an unknown session.

- **A session** is `{id (12 hex digits), template, source (warm, restore or cold), created, create_ns, machine}`. `machine` holds the pid, the uid, the timed phases (§3) and the uffd counters (`internal/service/service.go`).
- **Limits.** A JSON body is at most 16 MiB, or 413 (`api.MaxJSON`). A body that is not UTF-8, or has a lone surrogate escape, gets 400 (`TestPathsAndArgsMustBeUTF8`, `TestLoneSurrogate`). An exec's `timeout_ms` of 0, or of 10 min and over, means 10 min (`service.MaxExecTimeout`). Output is cut at 8 MiB per stream, with `truncated` set (`agentproto.MaxOutput`). A session runs at most 2 agent calls at once; more wait (`service.CallSlots`, `TestCallSlots`). File ops and snapshots are bounded to 1 min (`internal/service/service.go`).
- **Byte-exact I/O.** `stdin_b64` carries stdin that is not UTF-8. A stream that is not UTF-8, or is over 64 KiB and would be over twice its base64 as JSON text, comes back as `stdout_b64` or `stderr_b64` (`DECISIONS.md`, "Exec I/O is byte-exact"; `TestExecBinaryIO`). Any accepted body fits the agent's 48 MiB message (`TestMaxJSONFitsAgentMessage`).
- **Error bodies are mixed.** `writeErr` sends JSON `{"error": ...}`. `http.Error` sends plain text for a 400 on bad JSON or UTF-8, for the 403 and for the 413 (`internal/api/api.go`). **Not built yet:** one JSON shape with a stable code, a 404 for a missing file, an OpenAPI spec and a template delete route (milestone 5, §10.2).

### 2.3 The agent protocol
- **Transport.** Firecracker's hybrid vsock. The host dials the jail's `/v.sock`, sends `CONNECT 52\n` and expects `OK ...\n`. Then it sends one JSON request line and reads one JSON reply line. One request per connection. The guest CID is 3 (`internal/vm/layout.go`, `GuestCID`).
- **Why one request per connection.** A snapshot restore resets every vsock connection, so this protocol needs no reconnect logic (`DECISIONS.md`, "Agent protocol").
- **Ops.** `ping`; `init {unix_nano, entropy}`; `exec {argv, env, dir, stdin, timeout_ms}`; `put {path, data, mode}`; `get {path}`. The reply is `{error, exit_code, stdout, stderr, truncated, timed_out, data}`. Byte fields are base64 in JSON.
- **Limits.** A message is at most 48 MiB, output 8 MiB per stream, and a file 16 MiB. The host keeps at most 64 KiB of a reply's error text. A reply over the caps is a protocol error (`TestCallRejectsOversizedReply`, `TestCallCutsLongError`, `TestReadTooLarge`).
- **Cancel.** If the host closes the connection before the reply, the agent kills the exec's process group and sends no reply (`TestServeConnStopsExecWhenHostLeaves`).
- **Exec.** Commands run as root in the guest, in `/` unless `dir` says otherwise. An `argv[0]` without `/` is resolved with PATH. The env is the base env (`PATH`, `HOME=/root`, `TERM=dumb`), then the session's egress env, then the request's env; the last value of a key wins (`TestExecEnvOverridesBase`, `TestEgressEnvPrecedence`). A signal gives exit code 128 + the signal.
- **No version field.** **Not built yet:** templates record the agent protocol, and warmpoold refuses a template whose protocol differs (milestone 4, §10.1).

### 2.4 The CLI
| Command | Does | State |
|---|---|---|
| `warmpool bench` | creates sessions in warm, restore or cold mode and times each phase; writes JSON and CSV | built |
| `warmpool burst` | concurrent creates across templates, in rounds | built |
| `warmpool isolation` | the isolation check of §7, and with `-egress` the checks of §8; root, on the daemon host | built |
| `warmpool egress-bench` | the egress measurements of `docs/design/egress.md`, section 10 | built |
| `warmpool summarize`, `memprobe` | p50/p90/p99 per CSV column; memory per pooled VM | built |
| `warmpool create`, `exec`, `cp`, `ls`, `rm`, `templates`, `snapshot`, `certs` | session commands; certificates for mutual TLS | designed, not built (milestone 5) |
| `warmpool image build` | an OCI image to a rootfs | designed, not built (milestone 6) |
| `warmpool mcp` | an MCP server over stdio | designed, not built (milestone 7) |

### 2.5 Flags
`warmpoold` (`cmd/warmpoold/main_linux.go`):

| Group | Flags (default) | Notes |
|---|---|---|
| API | `-socket` (`/run/warmpool/warmpool.sock`); `-listen` (""); `-listen-tls`, `-tls-cert`, `-tls-key`, `-tls-client-ca` ("") | `-listen` takes a loopback address only (`TestCheckLoopback`). `-listen-tls` takes a private IP literal only and needs all three TLS flags (`TestCheckPrivate`) |
| Paths | `-state` (`/srv/warmpool/state`); `-firecracker`, `-jailer` (`/srv/warmpool/bin/...`); `-kernel` (`/srv/warmpool/images/vmlinux`); `-rootfs` (`/srv/warmpool/images/rootfs.ext4`) | `-kernel` and `-rootfs` must be on the filesystem of `-state`: kernel and template files are hard links, and each rootfs is a reflink copy (`internal/vm/manager_linux.go`). The Firecracker binary's name must contain "firecracker" |
| Guest | `-mem` (256); `-vcpus` (1); `-template` (`base`); `-boot-args` ("") | every template must match `-mem` and `-vcpus` (`TestSameSize`) |
| Memory | `-backend` (`uffd`, or `file`); `-prefetch` (false); `-record-ws` (false) | §5 |
| Pool | `-pool` (4); `-pools` (""); `-prewarm` (false); `-pool-running` (false); `-pool-concurrency` (2); `-refill-delay` (0) | a `-pools` template must exist and must not be `-template` (`TestParsePools`) |
| Demand sizing | `-pool-auto` (false); `-pool-max` (4); `-pool-idle` (1m); `-pool-forget` (10m); `-pool-total` (0: `-pool` plus `-pools` plus `-pool-max`) | §6 |
| Admission | `-max-sessions` (16); `-max-vms` (0: `-max-sessions` plus every pool's target, or `-pool-total` with `-pool-auto`, plus `-pool-concurrency`); `-admit-wait` (0) | §6 |
| Egress | `-egress-gateway` ("": off); `-egress-user` (`warmpool-gw`) | the user must exist, must not be root, and must own the dir, which must not be a symlink or writable by group or others (`TestCheckEgress`, `TestCheckDir`) |

`warmpool-scheduler` (`cmd/warmpool-scheduler/main.go`): `-socket` (`/run/warmpool/scheduler.sock`); `-listen` (loopback only); `-hosts` (required: `name=https://ip:port,...`); `-tls-cert`, `-tls-key`, `-tls-ca` (all required); `-template` (`base`).

### 2.6 Disk and host-wide state
| Path | Owner, mode | Holds |
|---|---|---|
| `/srv/warmpool` | root | one XFS filesystem with `reflink=1`. Today it is a sparse loop image, `/var/lib/warmpool-xfs.img`, 16 GiB by default (`WARMPOOL_XFS_SIZE`, `scripts/setup-host.sh`) |
| `/srv/warmpool/bin/`, `images/` | root | `firecracker` and `jailer`; `vmlinux`, and `rootfs.ext4`: a 256 MiB ext4 of the Alpine minirootfs plus `/sbin/warmpool-agent` (`scripts/build-rootfs.sh`) |
| `<state>/lock` | root | the flock on the state dir. The reaper keeps it until its kills are done |
| `<state>/jail/` | root, 0700 | `firecracker/<id>/firecracker.log`, and `firecracker/<id>/root/` (0711), the chroot. It holds `vmlinux` and `vmstate` (hard links), `mem` (a hard link, File backend only), `rootfs.ext4` (a reflink copy owned by the VM's uid), `api.sock`, `v.sock` and `uffd.sock` |
| `<state>/templates/` | root, 0700 | `<name>/{meta.json, ws.json, vmstate, mem, rootfs.ext4}`. `ws.json` holds page offsets in first-fault order |
| `/run/warmpool/` | root, 0700 | `warmpool.sock` (0600), `warmpoold.lock` (one daemon per host), `scheduler.sock` |
| `/sys/fs/cgroup/warmpool/` | root | `+memory +pids +cpu` for its children. Each VM gets `warmpool/<id>` with `memory.max` of the guest memory plus 128 MiB, and `pids.max` of 64 (`internal/vm/manager_linux.go`) |
| netns `warmpool-<id>` | root | `lo`, and `tap0` at 172.16.0.1/30 (§7) |
| `/run/warmpool-gw/` | `warmpool-gw`, 0700 | the gateway's `admin.sock`, and `s/wp-<id>/{proxy,gw}.sock` for each session (egress only) |
| `/var/lib/warmpool-gw/` | `warmpool-gw`, 0700 | the gateway's audit log, on its own 1 GiB XFS loop image |
| `/etc/warmpool-gw/` | `root:warmpool-gw`, 0750 | `gateway.json`, and `anthropic.key` (0400). Every key so far is fake, made by `scripts/setup-host.sh` |
| `/opt/warmpool/` | | the inputs: the Firecracker release, `vmlinux`, `alpine.tgz`; `agent-gateway/`, built at the pin. On the Mac, Go at `/opt/warmpool/go` (`scripts/vm.sh`) |

## 3. microVM lifecycle and the jailer
Each phase is timed and returned in the session's `machine.phases` (`internal/vm/manager_linux.go`). Mac rows are `results/latency-v0.1/` (n = 50): `warm-best.json` for a pool VM, `cold.json` for a cold boot, `restore-uffd-ws.json` for `resume`. x86 rows are arm C of `results/ab-egress-2026-12-01/w6a-x86_64/claim-analysis.txt`. All are nested KVM.

| Phase | When | What runs | p50 |
|---|---|---|---|
| `jail` | every VM | the jail dir; hard links of the kernel and template files; a reflink copy of the rootfs | 1.6 ms (Mac) |
| `netns` | every VM | `ip netns add`, then one `ip -batch` for lo and tap0 with its pinned MAC and 172.16.0.1/30 | 5.3 ms (Mac) |
| `egress-bind` | every VM, egress on | two sockets bound in the netns, not listening | 0.047 ms (x86) |
| `spawn` | every VM | the jailer, then Firecracker as the VM's uid | 11.7 ms (Mac) |
| `configure+start` | cold boot | machine config, boot source, drives, network, vsock, entropy, start | 13.0 ms (Mac) |
| `agent` | cold boot | from the start until the agent answers | 2,421 ms (Mac) |
| `load` | restore | `PUT /snapshot/load`, and the uffd handshake on the uffd backend | 9.9 ms (Mac) |
| `prewarm` | refill, with `-prewarm` | resume, the warm-up commands, then a pause unless `-pool-running` | 506 ms (Mac), off the claim path |
| `paused`, `resume` | a paused pool VM's claim | the time it waited paused (#9); then `PATCH /vm` to resume | resume 1.0 ms (Mac, an on-demand restore) |
| `init` | every claim | the clock, 64 credited random bytes and a CRNG reseed | 13.0 ms (Mac, a pool hit) |
| `egress` | every claim, egress on | two `listen()` calls and their accept loops. The key and the queued gateway add run just before it, untimed (`cmd/warmpoold/launcher_linux.go`) | 0.031 ms (x86) |
| destroy | DELETE | §3.2 | 9.3 ms (Mac) |

### 3.1 Decisions
- **Firecracker v1.18.0 and its CI guest kernel 6.1.155 (decided 2026-11-29).** It was the latest release, and the Firecracker team tests that kernel. vsock, virtio-rng, userfaultfd and ext4 are built in, so no initrd is needed (`DECISIONS.md`, "Firecracker v1.18.0 and its CI guest kernel").
- **Every microVM runs under the jailer (decided 2026-11-29).** Each gets a chroot, a uid and gid of 30000 + its slot, its own cgroup v2 and its own netns. Firecracker's seccomp filters apply. A slot allocator gives out the uids, so no two live microVMs share one. Integration tests use uids from 31000, the cgroup `warmpool-test` and the netns prefix `wptest-`, so a test's leftovers never look like the daemon's. `jail/` and `templates/` are 0700 root (`TestMakeDirsRootOnly`). In the isolation runs, 8 sessions had 8 distinct pids, uids, netns, cgroups and rootfs inodes (`results/isolation/2026-11-30-n8-final.txt`, host-separation). Source: `DECISIONS.md`, "Every microVM runs under the jailer".
- **Limits per VM (code).** `memory.max` is the guest memory plus 128 MiB, and `pids.max` is 64. No `cpu.max` is set, so a session's CPU is bounded only by its vCPU count (`-vcpus`, 1 by default) and Firecracker's own threads (`internal/vm/manager_linux.go`). A test of these limits under load: not measured.
- **Guest userland: the Alpine minirootfs plus the Go agent as PID 1 (decided 2026-11-29).** It uses 29 MiB, has a busybox shell, and runs no init system that could perturb measurements (`DECISIONS.md`, "Guest userland"). The image is a fixed 256 MiB ext4. **Not built yet:** images with Python or Node (milestone 6, §10.3).
- **One reaper in PID 1 (decided 2026-11-29).** PID 1's `wait4(-1)` would steal exit statuses from os/exec. So one Reaper claims every status under one lock. A pid that `wait4` frees is settled before a new child can reuse it (`DECISIONS.md`, "Single reaper as PID 1"; `TestReaperPidReuse`, `TestReaperStatusDuringStart`, `TestReaperDropsOrphans`).
- **Exec returns 200 ms after its main process exits, even if a pipe is still open (decided 2026-11-29).** `sh -c 'cmd &'` leaves a child that holds stdout open. Exec does not wait for it. Later output is drained and dropped, not cut off, so the job does not die of SIGPIPE (`DECISIONS.md`, "Exec waits a short grace period"; `TestExecBackgroundChildHoldingPipe`, `TestExecBackgroundChildKeepsWriting`).
- **Fresh entropy and clock on every claim (decided 2026-11-29).** Clones of one snapshot wake with the same RNG state and the snapshot's clock. Init adds 64 credited random bytes with `RNDADDENTROPY`, forces a reseed with `RNDRESEEDCRNG`, and sets `CLOCK_REALTIME`, before the session is handed out. Guests also get virtio-rng. VMGenID reseeds the guest too, but Init does not depend on it (`DECISIONS.md`, "Fresh entropy and clock on every claim"). Evidence: 16 of 16 values distinct across 8 clones (`results/isolation/2026-11-30-n8-final.txt`, rng-divergence); `TestCloneRNGWithoutInit`; `results/rng/2026-11-29-clones.txt`; `TestAddEntropyRoot`, in CI's root job.
- **At most two agent calls per session (decided 2026-11-30).** The agent is PID 1, and the kernel never OOM-kills PID 1. One call costs the agent up to about 60 MiB, so two take about half of a 256 MiB guest. JSON bodies are capped at 16 MiB, and argv, env and dir at 2 MiB together (`DECISIONS.md`, "Guest memory"; `TestCallSlots`). The per-call cost was measured on macOS with `TestMemProbe`, and no results file holds that run. The caps assume `-mem 256`.
- **The agent caps its heap at half the guest's RAM (decided 2026-11-30).** Four rounds of two 16 MiB calls reached +163 to 184 MiB without the cap, and +120 to 125 MiB with it, on macOS, with `TestMemProbe` (`DECISIONS.md`, "Guest memory" and "The agent caps its heap").
- **The agent stops an exec when the host hangs up (decided 2026-11-30).** Retried long execs no longer stack up in the guest beyond the host's 2 slots (`DECISIONS.md`, "The agent stops an exec"; `TestServeConnStopsExecWhenHostLeaves`).
- **tmpfs gets a quarter of the guest's RAM (decided 2026-11-30).** `/tmp` 20%, `/dev/shm` 4%, `/run` 1%. The OOM killer cannot free tmpfs pages, and a guest with no user process left to kill panics. A full tmpfs fails writes with ENOSPC (`DECISIONS.md`, "tmpfs gets a quarter").
- **Agent calls end with their context (decided 2026-11-30).** A cancel also interrupts the vsock handshake, so Destroy no longer waits out an exec's 10 min deadline. A timeout maps to 504 and a client that left to 499 (`DECISIONS.md`, "Agent calls end with their context"; `TestCallAgentEndsWithCtx`).
- **Host-side tools shell out to `ip` and `cp` (decided 2026-11-29).** This avoids a netlink dependency. The netns phase, which holds both `ip` execs, takes 5.3 ms at p50 at refill (`results/latency-v0.1/warm-best.json`, Mac).
- **A reaper, a lock per state dir, and stale-jail cleanup (decided 2026-11-29).** The jailer's setuid clears Pdeathsig, so each Manager starts a reaper process. It waits for EOF on a pipe that only warmpoold holds, then writes `cgroup.kill` for every jail under the state dir. A restarted daemon waits for the old reaper's lock. Then it removes the jails left under its own state dir, each with its netns and cgroup (`DECISIONS.md`, "A reaper kills a dead warmpoold's microVMs"; `TestReaperKillsOwnMicroVMsOnExit`, `TestLockStateDirWaitsForHolder`, `TestCleanupStaleOnlyOwnJails`). One daemon runs per host: a second one waits on `/run/warmpool/warmpoold.lock` (`TestLockHostWaitsForHolder`).

### 3.2 Teardown
Destroy kills Firecracker, closes the egress endpoint, deletes the netns, then removes the cgroup, retrying for about 100 ms while killed tasks exit. It removes the jail dir last. If the netns or the cgroup is left, it keeps the jail dir, so the next start tries again (`DECISIONS.md`, "A reaper kills a dead warmpoold's microVMs"). Destroy takes 9.3 ms at p50 (`results/latency-v0.1/warm-best.json`, Mac). The isolation check's `teardown` step finds 0 jails, cgroups, netns or processes of destroyed sessions (`results/isolation/2026-11-30-n8-final.txt`). Bench runs do no leak check.

**Not built yet:** session timeouts (milestone 5, §10.2). Sessions do not survive a restart, by decision (§15).

## 4. Templates and snapshots
| Kind | Made by | `source` in `meta.json` | On `scripts/build.sh` |
|---|---|---|---|
| `base`, the default `-template` | warmpoold at its first start: a cold boot, one exec of `true`, a snapshot, then the working-set recording | `boot` | deleted; warmpoold builds it again from the new image |
| a client snapshot | `POST /v1/sessions/{id}/snapshot` | `session <id> from <template>`, or `session <id> from a cold boot` | kept, with a warning that it holds the old agent and rootfs |
| an image template | `POST /v1/templates` from an image (milestone 6) | `boot: <image>` | designed, not built |

**First start.** warmpoold takes the host lock and the state-dir lock, starts the reaper and removes stale jails. It moves a broken `-template` aside. It loads `-template`, or builds it within 2 min, or exits. It checks the `-pools` templates. Only then does it bind its listeners, so a socket that answers means the template exists. Pools may still be filling (`cmd/warmpoold/main_linux.go`). The first start's total time: not measured.

**The working-set recording** restores the template paused, runs Prewarm, pauses 6 s, resumes, then runs Init and the warm-up commands, each with a 30 s agent timeout. It saves the faulted pages to `ws.json` (`cmd/warmpoold/main_linux.go`; §5).

### 4.1 Decisions
- **A snapshot pauses, saves, then resumes (code).** `POST /snapshot` pauses the VM and writes its state and memory. It reflinks the disk while the VM is paused, so memory and disk agree. Then it resumes the VM. It runs alone on its session, within 1 min (`internal/vm/manager_linux.go`; `TestSnapshotIsExclusive`, `TestSnapshotWaitIsBounded`).
- **A template is fsynced before it is published, and a broken `-template` is moved aside (#53).** It is written to `.tmp-<name>-*` and renamed after fsync. A `-template` that does not load at start is moved to `.broken-<name>-<unix>` and built again. A broken `-pools` template stops warmpoold at start. Any other template fails only when it is restored (`cmd/warmpoold/main_linux.go`; `TestQuarantineTemplate`, `TestWriteJSONReplacesAndLeavesNoTemp`).
- **A client's saved state cannot become every pool VM (decided 2026-11-29, #25).** A client snapshot may not take the default template's name. warmpoold warns at start when a pool template was saved from a session (`DECISIONS.md`, "Prewarm"; `TestSnapshotRefusesTheDefaultTemplateName`, `TestTemplateWarning`).
- **A rebuild deletes only `base` (decided 2026-11-30).** Templates hold a snapshot of the agent and rootfs they were built from. Client templates cannot be rebuilt, so `build.sh` keeps them (`DECISIONS.md`, "A rebuild deletes only the base template").
- **Bench chunks record their template (decided 2026-11-30).** Three snapshots built from the same binaries gave 184, 100 and 107 ms at p50 on a paused pool (`results/template-variance-2026-11-30/`, Mac). #9 later traced that spread to the working set (§5). So a bench stops when its template changes (`DECISIONS.md`, "Bench chunks record their template").
- **Tried and reverted: settling before the snapshot, and best-of-N templates (decided 2026-11-29).** Neither removed the paused pool's slow mode. Both came in 3e6974b and were reverted in e150cdb (`DECISIONS.md`, "Tried and reverted"; `results/variance-2026-11-30/`).
- **What a template holds.** A template saved from a session holds that session's memory and disk. So `templates/` is 0700 root (`DECISIONS.md`, "Every microVM runs under the jailer"). Prewarm runs fixed commands inside a saved template's state, with host time bounds (`DECISIONS.md`, "Prewarm").

**Not built yet:**
- No route deletes a template. Saved templates stay on the state filesystem until removed by hand (milestone 5).
- `meta.json` records no Firecracker, kernel or agent version, so a template from another build fails only at restore, or restores with an old agent (milestone 4).
- Templates are not copied between hosts (§15).

## 5. Memory
Ready to first exec, Mac (nested KVM), one interleaved run, n = 100 per row (`results/latency-v0/`):

| Path | p50 | p99 |
|---|---|---|
| cold boot | 2,726 ms | 6,331 ms |
| on-demand restore, File backend | 445 ms | 1,874 ms |
| on-demand restore, uffd + working-set prefetch | 236 ms | 715 ms |
| warm pool, File backend, paused | 598 ms | 1,481 ms |
| warm pool, uffd + prefetch + prewarm, paused | 90 ms | 532 ms |
| **warm pool, uffd + prefetch + prewarm, running, 500 ms refill hold** ("warm-best") | **57 ms** | **612 ms** |

On the final v0.1 code, at p50 / p99 (`results/latency-v0.1/`, Mac, n = 50): warm-best 44.1 / 91.2 ms; an on-demand restore with prefetch 218.0 / 371.5 ms; a cold boot 2,548.9 / 2,858.5 ms. On x86: warm-best 2.700 ms and an on-demand restore with prefetch 37.003 ms at p50 (`results/ab-egress-2026-12-01/w6a-x86_64/claim-analysis.txt`, arm B). No cold boot is benchmarked on x86.

Memory per pooled VM, Mac (nested KVM), at `-pool 16` (`results/memory-2026-11-30/`, two memory runs and one latency run):

| Config | Anonymous per VM | PSS per VM | VMs per GiB | Ready p50 |
|---|---|---|---|---|
| warm-best (uffd) | 8.7 MiB | 11.1 MiB | 71-83 | 43.3 ms |
| File backend, prewarm, running pool, 500 ms hold | 3.1 MiB | 6.5 MiB | 118-161 | 67.2 ms |
| warm-best with KSM (measured, then removed) | 2.2-2.4 MiB (cgroup) | 4.5-4.7 MiB | 164-297 | 798.6 ms |

### 5.1 Decisions
- **warmpool has its own userfaultfd handler in Go, and keeps the File backend (decided 2026-11-29).** The handler maps the template's memory file shared and read-only, so all clones share one page cache. It serves faults with `UFFDIO_COPY` and maps zero pages with `UFFDIO_ZEROPAGE`, which costs no copy (`DECISIONS.md`, "Memory: userfaultfd handler"; `TestServesFaultsFromFile`, `TestPrefetch`, `TestPrefetchDuplicateHitsEEXIST`, in CI's root job). Plain uffd lost to the File backend under nesting: 1,609 against 754 ms at p50, at a Mac load of about 109 (`results/latency-2026-11-29/`). **To revert:** `-backend file`.
- **Working-set prefetch (decided 2026-11-29).** A template's first-touched pages are recorded once, about 2,000 of them (`results/latency-2026-11-29/`). A restore copies them in right after the uffd handshake. About 12 uffd faults remain per claim (`results/latency-2026-11-29-v2/`, Mac). Source: `DECISIONS.md`, "Working-set prefetch". **To revert:** drop `-prefetch`.
- **Prewarm (decided 2026-11-29).** KVM maps each page into the guest's stage-2 tables on first touch, one exit per page, even when the page is already in Firecracker's memory. Prewarm resumes each pool VM, runs the warm-up commands, then pauses it, so those exits happen before the claim. A claim plus first exec fell from 1,654 to 74 stage-2 faults, and the claim from 149 to 27 ms in that trace (`results/kvm-exits/`, Mac). The cost is about 0.5 s of guest CPU per refill, off the claim path (`DECISIONS.md`, "Prewarm"). **To revert:** drop `-prewarm`.
- **Keep pool VMs running (decided 2026-11-29).** A pool VM paused for 2 s or more took 103-190 ms in its first agent call, against 63-69 ms after 0.2 s. A resumed guest finds that its clock jumped, and runs its deferred timer work inside the claim. A running pool VM's Init took 8-25 ms after any wait (`results/pause-age-2026-11-30/`, Mac). The cost is idle vCPU threads and a few timer wakeups per second per pool VM (`DECISIONS.md`, "Keep pool VMs running"). **To revert:** drop `-pool-running`.
- **Hold refills after a hit (decided 2026-11-29).** With prewarm, a refill runs guest code beside the claimed VM. A 500 ms hold brought the first exec from 63-99 ms back to 46-60 ms (`results/prewarm-refill-hold-2026-11-30/`, Mac). Without prewarm the hold changed nothing: 203 ms at p50 with it, 206 ms without (`results/latency-2026-11-29-v2/`, Mac). A miss, or a hit that empties the pool, refills at once (`DECISIONS.md`, "Hold refills after a hit"). **To revert:** `-refill-delay 0`.
- **A miss restores without prewarm, and pool creates are bounded (decided 2026-11-29).** Prewarm would put about 0.5 s on the request path. Each pool create runs under `CreateTimeout` (60 s), and each warm-up exec under 30 s, so a hung guest cannot pin the refill workers (`DECISIONS.md`, "Pool misses restore without prewarm").
- **The working set is recorded along a paused pool VM's claim (decided 2026-12-01, #9).** The old recording resumed at once, so a paused pool VM's claim faulted in the timer work its pause had deferred. In a same-host A/B, a claim's faults fell from 124, 78 and 141 to 3, 3 and 2. Ready to first exec fell by 9.06, 5.05 and 11.13 ms at p50, and every 95% interval was below 0. The three templates landed within 0.8 ms of each other (`results/bimodal-x86-2026-12-01/`, x86). A recording takes about 7 s longer, once (`DECISIONS.md`, "The working set is recorded along a paused pool VM's claim"). The Mac is not measured again (#10).
- **The File backend with a running pool is the density config, and KSM is dropped (decided 2026-11-30, #7).** The File backend leaves a page in the template file's page cache, shared by every VM of the template, until a guest writes it. It gives 1.7-1.9x the VMs per GiB for 18-24 ms more at p50, with the same p99. KSM made claims 13x slower at pool 4: 567.6 against 43.8 ms at p50. A merge drops the stage-2 mapping that prewarm built, so a claim took 439 guest faults instead of 26. KSM also merges equal pages across sessions, so a guest that times its writes could learn what another session holds. The `-ksm` flag of 6624687 is removed (`DECISIONS.md`, "Pooled VMs share template pages"; `results/memory-2026-11-30/`).

### 5.2 Not measured
- **The cost of one fault.** No run timed one directly, and the estimates differ. `DECISIONS.md` gives about 90 µs per uffd fault ("Working-set prefetch") and about 100 µs per stage-2 exit ("Prewarm"). Correlations over the uffd faults left at a claim give 37 µs a fault on x86 and about 0.57 ms on the Mac (`results/bimodal-x86-2026-12-01/README.md`). Milestone 9 measures a stage-2 fault on bare metal.
- **A slow mode in a running pool.** Every variance run used a paused pool (`results/variance-2026-11-30/`). So `DECISIONS.md`'s "The running pool does remove the slow mode" ("Tried and reverted") has no variance run behind it. The closest data: warm-best ran 25 chunks in three Mac matrices, each its own daemon run. 24 had p50s of 37-79 ms, and one had 133 ms (`warm-best/chunk-*.json` in `results/latency-final2/`, `results/latency-v0/` and `results/latency-v0.1/`; #9).
- **Any of this on bare metal** (#4), and any template but `base` (milestone 6).

## 6. The warm pool and admission
| Bound | Flag (default) | Counts | When it is full |
|---|---|---|---|
| session places | `-max-sessions` (16) | live sessions | 503 with `Retry-After: 1`, or with `-admit-wait` a wait in arrival order |
| the VM budget | `-max-vms` (0: `-max-sessions` plus every pool's target, or `-pool-total`, plus `-pool-concurrency`) | one unit each: a session's VM, a ready pool VM, a pool create in flight, a create's restore | a create first takes another template's oldest idle pool VM; then 503 or a wait |
| the microVM cap | the budget plus 1 | every Firecracker, since a working-set recording runs outside the budget. Uids run from 30000 to 30000 + cap − 1 | `vm.ErrNoSlots`: 503 with `Retry-After: 1` |
| refills in flight | `-pool-concurrency` (2), shared by all pools | restores for pools | a refill waits |
| the refill hold | `-refill-delay` (0), shared by all pools | the time after a hit in any pool | a pool that missed, or that a hit emptied, refills at once |
| pool targets | `-pool` (4) for `-template`; `-pools name=n,...` | fixed targets, or floors with `-pool-auto` | |
| demand sizing | `-pool-auto` (off), `-pool-max` (4), `-pool-idle` (1m), `-pool-forget` (10m), `-pool-total` | §6.1 | a miss that would pass `-pool-total` raises nothing |
| calls per session | `service.CallSlots` (2) | agent calls in flight | a third call waits |

With the defaults, the budget is 16 + 4 + 2 = 22 units, and the microVM cap is 23, so uids 30000 to 30022 are taken (`cmd/warmpoold/main_linux.go`; `DECISIONS.md`, "One VM budget").

```
POST /v1/sessions {"template": T, "mode": ""}
  │ admission: a session place, then a VM unit, first come first served
  ├─ pool hit ─► resume, if paused ─► Init (clock, entropy) ─► Arm egress ─► 201
  │     ▲ refill: held by -refill-delay after a hit; at most -pool-concurrency at once, across pools
  │     │   jail + reflink ─► netns + tap0 ─► egress bind ─► jailer + firecracker ─► snapshot load
  │     │   ─► uffd: prefetch the working set, then serve faults ─► prewarm ─► pause, or keep running
  └─ pool miss ─► the same restore, on the request and without prewarm ─► Init ─► Arm egress ─► 201
```
An error in Init or Arm destroys the VM and fails the create (`TestInitFailureDestroys`, `TestArm`). A session is listed only after both succeed.

### 6.1 Decisions
- **The pool is generic, FIFO, bounded and single-use (decided 2026-11-29).** No item ages forever. Refills run with bounded concurrency and back off from 50 ms to 5 s on failure. A claimed VM is never returned (`DECISIONS.md`, "The warm pool holds restored microVMs"; `internal/pool/pool_test.go`: `TestFillsToTarget`, `TestConcurrencyCap`, `TestBackoffOnFailure`, `TestConcurrentGetNoLeaks`, `TestRefillDelayAfterHit`).
- **The binary's pool defaults stay conservative (decided 2026-11-29).** No prefetch, no prewarm, a paused pool, no hold. The measured best flags are `-backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms` (`DECISIONS.md`, "The warm pool holds restored microVMs"). **Designed, not built:** the installed unit runs those flags (§10.1).
- **Each template can have its own pool (decided 2026-11-30, #8 step 1).** `-pools name=n,...`. A `-pools` template must exist at start, because only a client snapshot makes one. A second template's pool served 2 of 2 creates as hits (`results/pools-2026-11-30/`, Mac; `TestEachTemplateClaimsFromItsOwnPool`). Source: `DECISIONS.md`, "Each template can have its own warm pool".
- **All pools share one refill cap and one hold (decided 2026-11-30, #8 step 2).** One template's refill must not run beside a VM that another pool handed out moments before (`DECISIONS.md`, "Pools share one refill cap"; `TestPoolsShareOneRefillCap`, `TestSharedCapAcrossPools`, `TestSharedHoldAcrossPools`).
- **Pool targets can follow demand (decided 2026-11-30, #8 step 3).** With `-pool-auto`, a miss raises its template's target by one, up to `-pool-max`. A pool VM unclaimed for `-pool-idle` lowers it by one. A template with no create for `-pool-forget` falls to its floor. In a two-template burst, the second template got 16 warm hits of 20 creates, against 0 of 20 with a fixed `-pool 4`. With the fixed pool, its 20 misses took 625.6 ms at p50. With `-pool-auto`, its 4 misses took 470.7 ms (`results/pools-burst-2026-11-30/`, Mac). Source: `DECISIONS.md`, "Pool targets can follow demand"; `TestAutoRaisesOnMissesUpToTheCeiling`, `TestAutoLowersIdlePoolsToTheirFloor`, `TestAutoForgetsUnusedTemplates`. **To revert:** drop `-pool-auto`.
- **One VM budget, eviction, and admission in arrival order (decided 2026-11-30, #8 step 4).** Pools must not take the slots sessions need. A refill takes a unit only when one is free and no create waits. A create that finds no unit takes another template's oldest idle pool VM. Every full 503 carries `Retry-After: 1` (`DECISIONS.md`, "One VM budget"; `TestAdmissionIsFIFO`, `TestAdmissionWaitIsBounded`, `TestBudgetEvictsAnotherTemplatesIdleVM`, `TestPoolsYieldToWaitingCreates`, `TestWriteErrCodes`).

### 6.2 Known limits
- A client that forgets DELETE holds its place until shutdown. Once 16 such sessions exist (the default `-max-sessions`), every create gets 503. **Not built yet:** session timeouts (milestone 5).
- Concurrency costs latency. Under 4 concurrent creates, a pool hit took 98-137 ms at p50, against 43 ms for one create at a time (`results/pools-burst-2026-11-30/README.md`, Mac).
- The Lima VM died 10 times during the burst runs (`results/pools-burst-2026-11-30/crashes.log`, #10).

## 7. Networking and isolation
| Item | Value | Source |
|---|---|---|
| netns | `warmpool-<id>`, with only `lo` and `tap0` | `internal/vm/manager_linux.go` |
| `tap0` | 172.16.0.1/30, MAC 06:00:ac:10:00:01 in every netns | `internal/vm/layout.go` (`HostIP`, `HostMAC`) |
| the guest's `eth0` | 172.16.0.2, MAC 06:00:ac:10:00:02, from the snapshot's `ip=` argument | `internal/vm/layout.go` (`GuestIP`, `GuestMAC`) |
| routes in or out | none: no NAT and no forwarding | `DECISIONS.md`, "Same guest IP in every session" |
| listeners in a session's netns | none. With egress on, 172.16.0.1:18151 and 172.16.0.1:18152, from the claim | `DECISIONS.md`, "The listener rule gains the session endpoints" |
| DNS in the guest | none | `docs/design/egress.md`, section 3.1 |

### 7.1 Decisions
- **The same guest IP in every session, and one netns each (decided 2026-11-29).** The `ip=` kernel argument is baked into the snapshot, so every clone is 172.16.0.2. Isolation comes from the netns, not the address (`DECISIONS.md`, "Same guest IP in every session").
- **tap0's MAC is pinned (decided 2026-11-30; W1, 2b1810f; `docs/design/egress.md`, section 6.3).** A snapshot keeps the guest's neighbor table. With a random tap MAC per netns, a clone sent to a MAC that was gone. Before W1, 0 of 20 clones got an answer to their first ping, and each waited 30.1-30.2 s. On W1, 20 of 20 got one at once (`results/ab-egress-2026-12-01/w6b-x86_64/parts/arp-before-w1.txt`, `arp-w1.txt`, x86). On the Mac, 5 of 5 clones got an answer after the pin (`results/arp-mac-2026-11-30/`). CI runs `TestCloneReachesHostAfterSnapshot` on every PR.
- **The listener rule (decided 2026-11-29, extended 2026-11-30).** On the shared Mac, the shared-host rule keeps warmpool's own listeners on 127.0.0.1:18150-18159 or Unix sockets. The code takes any loopback port for `-listen` (`api.CheckLoopback`). With `-listen-tls` (§9), warmpoold also listens on that private address. With egress on, it also listens on the two endpoints inside each session's netns. Only that session's guest, and root processes that enter the netns, can reach them (`DECISIONS.md`, "Shared-host rules" and "The listener rule gains the session endpoints"). `warmpool isolation -egress` lists the listeners in the host netns and in every session's (`results/isolation/2026-12-01-egress/isolation-egress.txt`, listeners).
- **Netns work switches its thread back (decided 2026-11-30).** Go parks the main thread instead of ending it, and a thread parked in a session's netns keeps that netns alive. This showed up in 1 of 5 `-race` runs (`DECISIONS.md`, "Netns work switches the thread back").

### 7.2 The isolation check
`warmpool isolation -n N` (`cmd/warmpool/isolation.go`):

| Check | What passes |
|---|---|
| `concurrent-create` | N sessions are created at once |
| `files` | each session reads its own token and finds no other session's, in a grep of `/root`, `/tmp`, `/dev/shm`, `/etc`, `/var` and `/home` |
| `processes` | `ps` in each session lists only its own marker process |
| `network` | 172.16.0.2:8080 returns the session's own token; the tap answers ping; one outside address (`-host-ip`, else 8.8.8.8) is blocked on TCP 22 and by ping; the only neighbor is the tap |
| `rng-divergence` | 16 bytes of `/dev/urandom` and a kernel UUID per session, all distinct |
| `host-separation` | distinct pids, uids and gids, netns, cgroups and rootfs inodes, from `/proc` |
| `teardown` | destroyed sessions leave no jail, cgroup, netns or process |
| `listeners` | added for egress (W5): the listeners of §7.1 and nothing else |

Runs, each with 8 sessions:
- 7 of 7 on the Mac, on the v0 binary (`results/isolation/2026-11-30-n8-final.txt`).
- 7 of 7 on the Mac with the File backend and a running pool, with `-pools`, and with the pinned tap MAC (`results/isolation/2026-11-30-n8-file-running.txt`, `-n8-pools.txt`, `-n8-tap-mac.txt`).
- 8 of 8 on x86 with egress off (`results/isolation/2026-12-01-egress/isolation-off.txt`), and 14 of 14 with egress on (§8).

**What it does not show.** The `network` check probes one outside address per session. That nothing else is reachable rests on the design: nothing is routed out. No check looks for timing or cache side channels between sessions. The guest probes use busybox's `nc`, `ps` and `grep`, so the check needs a busybox guest. **Not built yet:** probes that need no busybox (milestone 6).

## 8. Brokered egress
This section summarizes `docs/design/egress.md`, the full design. Its section 10 holds W6's measured numbers. Where the two differ, `egress.md` is right.

**Status.** Built, off by default, and measured on x86 (W0-W6, #6). Every run used stand-ins on 127.0.0.1:18153-18154 and fake keys. None reached a real vendor or a public registry.

### 8.1 The path
| Endpoint, in each session's netns | Serves |
|---|---|
| `172.16.0.1:18151` | a CONNECT proxy, for TLS to allowlisted `host:port` entries |
| `172.16.0.1:18152` | the Anthropic and OpenAI APIs |

1. At refill, warmpoold binds both sockets in the netns and does not listen. A pool VM's connect gets a RST.
2. At the claim, after Init, warmpoold mints the session's key and queues the session's add on the gateway. Then it calls `listen()` and returns the env (`cmd/warmpoold/launcher_linux.go`). Every later exec gets that env before its own.
3. The relay copies each accepted connection byte for byte to `/run/warmpool-gw/s/wp-<id>/proxy.sock` or `gw.sock`. The path comes from the VM id, never from guest bytes. After each dial, `SO_PEERCRED` must show the gateway's uid, never 0.
4. agent-gateway checks that the request carries that socket's key, applies the allowlist, swaps in the real key, and calls out. The guest needs no DNS: the host name travels in the CONNECT line, and the base URLs are IP literals.
5. The Registrar keeps the gateway's sessions in sync over `admin.sock` (`hello`, `session.list`, `session.add`, `session.revoke`), and re-adds every key after a gateway restart.

**The env** (`internal/egress/key.go`): `HTTPS_PROXY` and `https_proxy`, `NO_PROXY` and `no_proxy`, `ANTHROPIC_BASE_URL`, `ANTHROPIC_API_KEY`, `OPENAI_BASE_URL`, `OPENAI_API_KEY`, `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1` and `DISABLE_UPDATES=1`. The key is 108 characters in the shape of an Anthropic key, and no vendor accepts it. It is never logged or returned by the API, and it is revoked at Destroy (`docs/design/egress.md`, section 5).

**Identity comes from the endpoint.** The netns names the session, the relay's path names its sockets, and the gateway accepts only that session's key on them. A key copied into a saved template meets the clone's own socket and gets 403 `wrong_session` (`docs/design/egress.md`, sections 5.1 and 6.2).

**Caps** (`internal/egress/relay.go`). Per session: 64 proxy connections, 16 model-API connections, and 32 new connections a second with a burst of 64. In total: 512 relayed connections and 64 refusals in flight. Over a cap, the guest gets `503` with `X-Warmpool-Denial: conns` (`TestConnCapAnswers503`, `TestRefusalPoolFullClosesWithoutAnswer`, `TestBucketWaitsPastTheRate`).

**Teardown** (`docs/design/egress.md`, section 4.5). Every in-netns socket has `SOCK_CLOEXEC`. A guest-side close is abortive unless the guest's FIN came first. Destroy closes the endpoint before it removes the netns. In 9 destroyed netns with tunnels open, 0 threads, descriptors or sockets were left (`results/isolation/2026-12-01-egress/isolation-egress.txt`, teardown-sockets). 51 KVM teardown cycles left nothing (`TestEgressTeardown`).

### 8.2 Decisions
- **Egress goes through each session's tap, relayed to agent-gateway (decided 2026-11-30, #6 W0).** No guest change is needed. The netns names the session. Root parses nothing and holds no real key (`DECISIONS.md`, "Egress: each session's tap"). Rejected, with reasons in `docs/design/egress.md`, section 3.4: vsock; a route or NAT with a filter; a broker inside warmpoold; passing sockets with `SCM_RIGHTS`; one gateway per session; shared listeners with identity from the key alone; one shared socket with a session line. **To revert:** omit `-egress-gateway`, which is the default.
- **agent-gateway's features are hard prerequisites (decided 2026-11-30).** warmpoold adds no session to a gateway whose `hello` lacks `admin`, `session_sockets`, `deny_bounds`, `body_shares` or `own_addrs`. The relay bounds connections, not requests. Without those features, one guest could fill the audit disk or stall every session's model calls (`DECISIONS.md`, "agent-gateway prerequisites are hard ones"). Against a gateway that lacks them, the guest's CONNECT got `503 gateway_unavailable` after 2,044 ms (`results/egress-wiring-2026-12-01/`, x86; `TestRegistrarAddsNothingWithoutAFeature`).
- **The listener rule and the netns thread** are in §7.1.

### 8.3 Measured (W6)
x86 nested KVM in CI, `results/ab-egress-2026-12-01/` (run 46599037737). Arm A is warmpoold before W3, B the new binary with egress off, and C with egress on.

| Part (`egress.md`, section 10) | Result | The design's pass or expectation |
|---|---|---|
| 10.1 claim path | warm-best passes all three conditions: B − A = +0.013 ms [−0.093, +0.092], an `egress` p99 of 0.058 ms, C − B = +0.432 ms [+0.367, +0.546]. A pool miss fails one: C − B = +1.155 ms [+0.397, +2.159]. Egress itself takes 27-47 µs at p50 | B − A holds 0; `egress` p99 under 1 ms; C − B holds 0 or stays under 2 ms |
| 10.2 first use | 0 ready waits in 100 sessions. The time to the first answer was not measured: a bench defect | no wait in over 99% of sessions |
| 10.3 throughput | 722 MB/s for one session, 1,010 and 970 MB/s for 4 and 8. The tap-plus-relay baseline is not valid: a bench defect | the relay adds under 10% |
| 10.4 small calls | +0.853 ms at p50 [+0.826, +0.881]: a miss | 0.1-0.3 ms |
| 10.5 memory | warmpoold +31.8 MiB with 100 idle tunnels, +86.9 MiB with 500; the gateway +2.5 and +20.5 MiB | none |
| 10.6 snapshot | a tunnel stalls as long as the pause, 1,006-2,577 ms for pauses of 1,005-2,574 ms, then goes on | none |
| 10.7 ARP | §7.1 | none |

Issue #62 holds the two misses and three bench defects: 10.2's first call, 10.3's baseline, and 10.5's RSS, which the run did not split into file and anonymous pages. Each miss has a hypothesis and a next measurement (`results/ab-egress-2026-12-01/README.md`, "Misses"). The Lima runs wait for #10.

### 8.4 What does not work, and residual risks
- **Does not work:** DNS (the guest has no resolver), UDP, ICMP past 172.16.0.1, plain HTTP, and programs that ignore `HTTPS_PROXY` (`README.md`, "How it works"). One gateway policy covers every session (`docs/design/egress.md`, section 2).
- **Residual risks** (`docs/design/egress.md`, section 7.10):
  1. The relay bounds connections. Only the gateway bounds requests.
  2. Colluding sessions can delay other sessions' model calls by the bounded wait for a body slot.
  3. Domain fronting, and writes to allowlisted hosts.
  4. After a warmpoold crash, orphan sockets keep dead netns alive for about 100 s.
  5. A gateway restart cuts every session's tunnels.
- **Also residual, from the gateway's policy:** `server_tools` (such as `web_fetch`), `url_images`, `url_documents` and `mcp_servers` let the vendor fetch public hosts for a guest, past the allowlist. agent-gateway leaves them off by default (`internal/schema/policy.go` at 751eca8). Milestone 8's docs say so, and its example config leaves them off (§10.5).
- **Not built yet:** a user's own gateway config and a gateway unit, a scan for the upstream key inside sessions, and one run against a real vendor (milestone 8, §10.5). `scripts/gateway.sh start` installs the test config `scripts/gateway.json`, with its `unsafe_test_hosts`, on every start.

## 9. Several hosts
**Status:** built and unit-tested with fake hosts and a minted CA (`internal/sched/sched_test.go`, `internal/api/tls_test.go`). It has never run across real hosts (`STATUS.md`). v1 ships it as experimental (PLAN.md, Defaults).

| Piece | Does | Evidence |
|---|---|---|
| `warmpoold -listen-tls` | serves the API over TLS 1.3 on a private IP literal, to clients whose certificate `-tls-client-ca` signed. A client without one never reaches the HTTP handler | `TestMTLSRefusesClientsWithoutTheCA` (no certificate, another CA's, an expired one); `TestCheckPrivate` |
| `warmpool-scheduler` | serves the session API on its own Unix socket (0600) and optional loopback TCP. It is a TLS 1.3 client that trusts only `-tls-ca` | `cmd/warmpool-scheduler/main.go` |
| placement | among the up hosts that list the template: first a host with a ready pool VM, then the most free VM units, then the host picked least recently. It lowers its own counts until the next poll | `TestPickPrefersAReadyPoolVM`, `TestPickMostFreeThenLeastRecent` |
| health | it polls each host's `/v1/stats` and `/v1/templates` every 1 s, with a 2 s timeout. 3 failed polls in a row mark a host down | `TestPickSkipsHostsThatAreDownOrLackTheTemplate`, `TestEachSkipsDownHostsAndRunsAtOnce` |
| routing | a session id is `<host>.<id>`, so later calls need no table. Host names match `^[a-z0-9-]{1,32}$` | `TestRoutesByHostInTheSessionID`, `TestNewRefusesBadHostNames` |
| errors | 503 with `Retry-After: 1` when no up host has the template; 404 for an id with no known host; 502 when a host call fails | `TestNoHostIs503WithRetryAfter`; `internal/sched/sched.go` |

- **Several hosts (decided 2026-11-30, #8 step 6, #42).** Mutual TLS is a standard mechanism, and the local API stays local-only. The scheduler's certificate is root-equivalent on every host, as the Unix socket is on one, so the CA signs nothing else. A snapshot stays on its host, templates are not copied, and the scheduler is one process (`DECISIONS.md`, "Several hosts").
- **Known gaps.** The scheduler answers `/v1/stats` and `/v1/templates` keyed by host, unlike warmpoold (`internal/sched/sched.go`). `scripts/build.sh` does not build it. No script makes the CA and the certificates.
- **Designed, not built (milestone 5):** `warmpool certs` makes them, and the CLI and the client dial `-listen-tls`. A client certificate then counts as root on its host, and `DECISIONS.md` must record the new rule for what the CA signs. It must also record whether 100.64.0.0/10 counts as private: `CheckPrivate` refuses it today (§10.2). Client certificates last 30 days by default, a guess, because nothing can revoke one (§11.2). `warmpool-scheduler` drops `-listen`: that loopback TCP has no authentication, while the scheduler's certificate is root on every host.

## 10. v1 additions (designed, not built)
Everything in this section is designed, not built. `docs/design/PLAN.md` holds each item's done-when and estimate. Each subsection names the gap it closes, the design, and the guesses in it.

### 10.1 Install and operate (milestone 4)
**The gap.** The only complete Linux install is CI's `kvm` job (`.github/workflows/ci.yml`). README's Linux steps are manual: five steps from source, and step 5 runs the daemon in the foreground. There are no releases, no systemd units and no `-version` flag. `scripts/setup-host.sh` mounts a loop image by hand, so nothing comes back after a reboot.
- **Releases.** A workflow for tags `v*` builds `warmpoold`, `warmpool`, `warmpool-agent` and `warmpool-scheduler` for linux/amd64 and linux/arm64, with `CGO_ENABLED=0 -trimpath`. `-ldflags -X` stamps the tag and commit, and `-version` prints them. A tarball per architecture holds the binaries, `install.sh` and the systemd units. `SHA256SUMS` sits beside the two tarballs and lists both. Every release is signed with minisign, from v0.2.0 on: `SHA256SUMS.minisig` sits beside `SHA256SUMS`. README's one command checks the signature and the sums before `install.sh` runs as root (PLAN.md, Defaults).
- **What a release holds (PLAN.md, Defaults, 2026-12-01).** warmpool's four binaries, `install.sh` and the units, and from milestone 8 agent-gateway built at its pin, because agent-gateway has no releases. Both projects are the owner's, under Apache-2.0. `install.sh` fetches Firecracker, the kernel and Alpine from upstream, pinned by SHA-256 as CI's `kvm` job does. So warmpool redistributes no other project's binary.
- **`install.sh`**, as root, in this order:
  1. A preflight: root, `/dev/kvm`, cgroup v2 with the memory, pids and cpu controllers, `ip`, GNU `cp`, `mkfs.ext4 -d`, `mkfs.xfs`, and free uids from 30000. An existing state dir, or a mount that `--state-fs` names, must be on XFS with `reflink=1`. Each failure names the gap and changes nothing.
  2. The host's risks, in the same preflight: SMT (`/sys/devices/system/cpu/smt/active`), every entry under `/sys/devices/system/cpu/vulnerabilities/` that says `Vulnerable`, and active swap. It names each, and refuses until `--accept-host-risks` is given (§11.2).
  3. Memory: each microVM may take `-mem` plus 128 MiB. The preflight multiplies that by the microVM cap, the VM budget plus 1 (§6), and compares it with MemTotal less 1 GiB. It lowers `-max-sessions` in the unit until the cap fits, and prints the value. The 1 GiB reserve is a guess.
  4. The pinned inputs.
  5. The XFS (`reflink=1`) state filesystem at `/srv/warmpool`: a sparse loop file, `/var/lib/warmpool-xfs.img`, of `WARMPOOL_XFS_SIZE` (16 GiB by default), mounted by a systemd mount unit. Or the XFS mount that `--state-fs` names. It warns when the loop file is larger than the free space under it.
  6. The base rootfs, with `scripts/build-rootfs.sh`.
  7. `warmpoold.service`, a tmpfiles.d entry for `/run/warmpool`, and `/etc/default/warmpoold`.
  8. It starts the unit, waits for a full pool, and prints the time taken. A second run changes nothing.

  `install.sh --uninstall` removes every unit, mount and file it added. It keeps the state image, with its templates, unless `--purge` is given.
- **The installed flags (PLAN.md, Defaults, 2026-12-01).** `WARMPOOL_FLAGS` holds the measured best path: `-backend uffd -prefetch -prewarm -pool-running -refill-delay 500ms` (`results/latency-v0/`, `results/latency-v0.1/`, Mac). The binary keeps its own defaults. Milestone 9 checks the choice on bare metal (#4). **To revert:** empty `WARMPOOL_FLAGS`.
- **Test fixtures move out of `setup-host.sh`.** Today it always adds the user `warmpool-gw`, a 1 GiB loop filesystem, a fake key and an `/etc/hosts` line. They move to `scripts/test-fixtures.sh`, which CI runs and `install.sh` never does.
- **Version stamps.** `meta.json` gains `firecracker`, `kernel_sha256` and `agent_proto`, and `internal/agentproto` gains a version constant. warmpoold compares them at start and at each restore. A `base` that differs is rebuilt. Any other template is refused only for a field that stops a restore, with an error that names the field and both values: another `agent_proto`, or a snapshot that this Firecracker cannot load. Another Firecracker version that loads it, or another kernel, gives a warning: a restore does not read the kernel file, which only a cold boot uses (`internal/vm/manager_linux.go`). A template without the fields loads with a warning. So an upgrade that fixes a security bug breaks only the templates it must.
- **Patch releases for upstream fixes.** SECURITY.md names who watches the advisories of Firecracker, the guest kernel, Alpine, Go and agent-gateway. A fix in one of them ships as a patch release that bumps its pin. Its notes list which templates must be saved again.
- **`GET /metrics`** serves the `/v1/stats` counters as Prometheus text on its own loopback listener, which answers only `/metrics` and `/healthz`. A scraper then needs no access to the API, which is root-equivalent on every listener (§11.2). The unit sends warmpoold's stderr to journald.
- **Firecracker's log has a cap.** Its stdout and stderr, the guest's serial output among them, go to a pipe that warmpoold drains. `firecracker.log` keeps at most 1 MiB per VM, and `logTail` reads only its last 2,000 bytes (§11.2). The cost of draining a guest that writes without end: not measured.
- **The uffd handshake cannot crash warmpoold.** The region check becomes `r.Offset <= len`, then `r.Size <= len - r.Offset`, so it cannot overflow. A page size that is not a power of two, or is larger than its region, is refused. `faultErr` returns an error for every panic instead of re-panicking (§11.2).
- **The VMs' sum is bounded.** warmpoold sets `memory.max` on `warmpool/` to MemTotal less 1 GiB, so an OOM kills a session's Firecracker, not warmpoold, the gateway or another host process. Every drive gets a Firecracker `rate_limiter`, at cold boot and at restore. Its values come from a run in milestone 4: not measured yet.
- **The Mac dev VM** mounts the clone wherever it is, and README's Mac steps check every download.
- **A Linux Quickstart in README**, which CI extracts and runs as written. CI's `kvm` job installs with `install.sh` from a release built in the job, then runs `warmpool isolation`.
- **Not measured yet:** the install time, and the first start's time. Both go to `results/install-<date>/`. **Not checked:** whether the unit needs settings for warmpoold's own cgroup tree under `/sys/fs/cgroup/warmpool`.

### 10.2 Client, CLI and API reference (milestone 5)
**The gap.** The Go client is under `internal/`, so no other module can import it, and it lacks List, Templates, a file mode and TLS (`internal/client/client.go`). Users need curl.
- **A public client**, `github.com/dbabi/warmpool/client`, with its own exported types. The benches keep using it.
- **A CLI**: `warmpool create`, `exec`, `cp`, `ls`, `rm`, `templates` and `snapshot`. `exec` prints stdout and stderr when the call returns, and exits with the guest's exit code. Nothing streams in v1. `-addr` takes the socket path, `host:port`, or `https://ip:port` with `-cert`, `-key` and `-ca`. A file moves in one call of at most 16 MiB, so `cp -r` moves a directory as a tar, in parts of at most 16 MiB through PUT or GET, and runs `tar` in the guest with exec. No route is added.
- **One error shape.** Every error is JSON with `error` and a stable `code`: `bad_request`, `not_found`, `too_large`, `forbidden_host`, `full`, `timeout`. A missing file gets 404.
- **An OpenAPI 3.1 spec** in `docs/api/openapi.yaml`. A test fails when a route, method or status is in the handlers and not the spec, or the other way round.
- **Session timeouts.** `-session-idle` (no call on the session for that long) and `-session-max` (its age). The binary's default is off. The installed unit sets 30 min and 24 h. Both values are guesses, not measured. `GET /v1/sessions/{id}` reports when the session expires.
- **`DELETE /v1/templates/{name}`.** It refuses with 409 the default template, a `-pools` template, and a template with a pool or a restore in flight. Running sessions keep working, because their jails hold hard links (`DECISIONS.md`, "Copy-on-write rootfs via XFS reflink").
- **`-socket-group NAME`** makes the socket's dir 0750 and the socket 0660, for one group. Membership counts as root on the host, and README says so where it shows the flag. README does not suggest the group for an agent's user: an agent that runs host commands could then drive every session (§11.2).
- **`warmpool certs init|server|client`**, with Go's `crypto/x509`, so no dependency is added (§9). A client certificate lasts 30 days unless `-days` says otherwise. The docs give the steps to replace a client certificate and the CA, and say that a new CA means a warmpoold restart, which destroys every session (§12).

### 10.3 Guest images with real runtimes (milestone 6)
**The gap.** The guest is the Alpine minirootfs with busybox, as a fixed 256 MiB ext4, with no Python or Node (`scripts/build-rootfs.sh`). Guests have no egress by default, so nothing can be installed in a session.
- **`warmpool image build --from IMAGE@sha256:... --size 2G --name NAME`.** It exports the image's filesystem with docker or podman (create, then export, so layers and whiteouts are already applied). `--from-tar FILE` takes an export made elsewhere. It adds `/sbin/warmpool-agent` and `/etc/hostname`, then runs `mkfs.ext4 -d`, and writes `/srv/warmpool/images/NAME.ext4`. Shelling out adds no Go dependency, as with `ip` and `cp` (`DECISIONS.md`, "Host-side tools shell out"). warmpool ships no image.
- **The unpack runs unprivileged.** The export's tar is unpacked, and `mkfs.ext4 -d` runs, as an unprivileged uid in a user namespace with its own uid range. So a crafted tar's links, device nodes and `../` paths act only inside the build dir, not on the host as root (§11.2). docker or podman still parse the image as root. A build microVM is the other option, not chosen.
- **`POST /v1/templates {name, image}`** takes an image name that matches `^[a-z0-9-]{1,48}$` and names a file under the root-owned `/srv/warmpool/images/`. A path gets 400, so an API client cannot boot a host file, such as a block device, as a guest's disk. It cold-boots the image, runs the warm-up commands, snapshots with the source `boot: <image>`, and records the working set along a paused claim, as at start (#9). It takes one unit of the VM budget and has the start build's 2 min bound.
- **The agent on Debian-based images.** `python:3.12-slim` and `node:22` may expect `/etc/resolv.conf`, CA certificates for HTTPS through the proxy, and a locale. Each is checked and fixed in those two images.
- **A disk reservation.** At each create and refill, the free space of the state filesystem, less the full disk size of every live VM, must still hold the new disk. Otherwise the create gets 503 with `Retry-After`. Why: a guest that fills its disk makes its reflink copy take the image's full size. 16 sessions of the 256 MiB base need at most 4 GiB of the 16 GiB default. 16 sessions of a 2 GiB image would need 32 GiB. This is reasoning, not measured. CI's jobs make an 8 GiB state filesystem today (`WARMPOOL_XFS_SIZE=8G` in `.github/workflows/ci.yml` and `experiment.yml`). 8 sessions of a 2 GiB image would not fit, so the milestone 6 kvm job sets `WARMPOOL_XFS_SIZE` to hold 8 sessions of each image at its `--size` plus every pool. On a sparse loop image, the reservation trusts the image's free space, not the disk under it. So the runner's disk must hold what the guests really write, which is not measured.
- **Isolation probes that need no busybox:** warmpool's own static guest binary, `egress-probe`, gains listen, connect, ps and grep probes.
- **Latency of Python and Node templates**, n = 100, interleaved with `base`, in `results/images-<date>/`. Reported, not gated.
- **One real task per image, gated.** Whether a typical agent task fits in a 256 MiB, 1 vCPU guest with no swap is not measured. So each image gets a small project baked in: an install from a local wheel or tarball, then its tests, at the installed guest size. The peak memory goes to `results/images-<date>/`. If a task does not fit, README gives the `-mem` it needs.
- **The guest size stays one per daemon**, `-mem 256 -vcpus 1`: the size every number was measured at, and the size the agent's call caps assume (`DECISIONS.md`, "Guest memory").

### 10.4 Agent integrations (milestone 7)
**The gap.** An agent needs curl or its own client. The repo has no SDK and no MCP server.
- **`warmpool mcp`** speaks MCP's JSON-RPC over stdin and stdout, and calls the API through the public client. Its tools are `create_session`, `exec`, `write_file`, `read_file`, `list_sessions` and `destroy_session`. It acts only on the sessions it created: it keeps their ids, refuses any other id, and `list_sessions` lists only those. `create_session` takes only the template names given on its command line. So guest output that steers the model cannot reach another session through these tools (§11.2). It opens no listener, so the listener rule does not change. CI checks that with `strace -f -e trace=listen`: a one-time `ss` would show only one moment. It reaches the socket as root or as a `-socket-group` member, and both count as root. Its docs say that an agent which also runs host commands can then drive every session. At stdin's EOF it destroys the sessions it created.
- **A Python SDK** (`sdk/python`), standard library only: `http.client` over an `AF_UNIX` socket, or `ssl` with a client certificate.
- **A TypeScript SDK** (`sdk/typescript`), Node built-ins only: `http` with `socketPath`, or `https` with a client certificate. Both SDKs follow `docs/api/openapi.yaml`.
- **One conformance suite**, written once as JSON request and response pairs. The Go client and both SDKs replay it against a fake server and against a live warmpoold. It covers status and error codes, byte-exact `stdin_b64` and `stdout_b64`, the 8 MiB cut with `truncated`, and timeouts.
- **Examples:** an MCP client config, and a short Python and TypeScript example, each run in CI. An example that needs a real model key is shown but not run. Publishing to PyPI and npm waits for the owner (PLAN.md, Needs you, item 4).

### 10.5 Egress for real use (milestone 8)
- **#62:** the two misses of §8.3 and the three bench defects.
- **`install.sh --egress`** makes the gateway's user and dirs, and installs a systemd unit for agent-gateway. The release tarball holds agent-gateway built at the pin (it has no releases), so the host needs no Go or git. It writes an example config with no test hosts: the vendor base URLs, key files the user fills in, and an empty allowlist. `scripts/gateway.sh` keeps its test mode for CI and stops overwriting the config.
- **The gateway's own dials are filtered.** A compromised gateway would otherwise reach whatever the host netns reaches (§11.2). Its unit sets `IPAddressDeny=localhost link-local multicast` plus the private ranges, and `IPAddressAllow=127.0.0.53` for the stub resolver. warmpoold refuses `-listen` together with `-egress-gateway`. `scripts/gateway.sh`'s test mode keeps loopback for its stand-ins.
- **A scan for the upstream key.** `warmpool isolation -egress` searches each session's exec env, every `/proc/*/environ` and its filesystem for the key's bytes. It first plants the key in one session, so the check cannot pass blind.
- **One real run**, with the owner's key, on the bare-metal host (PLAN.md, Needs you, item 1): a model call, `pip install` from PyPI and `npm install` from the npm registry, through the proxy. Its timings and audit lines go to `results/egress-real-<date>/`, with the key redacted. The key is new, has a low spend limit, and is revoked after the run (PLAN.md, Needs you, item 5).
- **Docs:** how to add a key and an allowlist entry, and that a gateway restart cuts every tunnel. They tell users to set a spend limit at the vendor, because nothing caps a session's spend (§11.2). If agent-gateway gains a per-session request budget, `install.sh --egress` sets it. They also say that `server_tools`, `url_images`, `url_documents` and `mcp_servers` let the vendor fetch past the allowlist (§8.4), and the example config leaves them off.

### 10.6 Benchmark and first release (milestone 9)
- **Bare metal (#4):** #4's 13 configurations at n = 100 on an x86_64 host, in `results/x86-<date>/`, and the cost of one stage-2 fault. `DECISIONS.md` keeps or changes the installed flags with those numbers. A stress run of 255 rounds of 11 sessions, 2,805 in all, must leave no netns, cgroup, jail or Firecracker process (#4's done-when). After a reboot of that host, the installed mount, unit and pool must come back, so the x86_64 install is tested across a reboot too. #9's step 2 reruns there.
- **An outside security review** of the guest boundary, the API, egress, `install.sh`, image build, `warmpool mcp` and the scheduler. First, `SECURITY.md` lists every listener: today it names neither `-listen-tls` nor the egress endpoints. Each finding is fixed with a test that fails on the old code, or answered in `SECURITY.md`.
- **v1.0.0**, signed as every release is (§10.1), with `CHANGELOG.md` and a promise for `/v1`: within v1, no field is removed or renamed. The owner holds the key and publishes (PLAN.md, Needs you, item 3).
- **The Quickstart, run by someone other than the owner** on a clean host, as written, with the time from download to first exec in `results/quickstart-<date>/`.
- **README shows bare-metal numbers** beside the nested ones, each with its `results/` path.

## 11. Security model

### 11.1 Who is trusted
- **The attacker** is the guest: any code in it, whether a prompt steers it or not.
- **Trusted:** API clients, which are root-equivalent; root on the host; whoever writes the gateway's config. An agent that drives the API is such a client, but it reads guest output, so a guest can steer it (§11.2).
- **Assumed compromisable:** agent-gateway, because it parses every guest request (`docs/design/egress.md`, section 7.1).
- **Outside warmpool's control:** KVM, Firecracker, the host kernel and the CPU.

### 11.2 Threats and controls
| Threat | Control | Evidence |
|---|---|---|
| Guest code breaks out of the VMM | Firecracker under its jailer: a chroot that holds only that VM's files, its own uid and gid, cgroup and netns, and seccomp. `jail/` and `templates/` are 0700 root. **Residual:** a bug in KVM, Firecracker or the host kernel; no external review has checked this setup | host-separation (`results/isolation/2026-11-30-n8-final.txt`); `TestMakeDirsRootOnly`; `SECURITY.md` |
| A session reads another session's files or processes | Each session is its own VM, with its own reflink copy of the disk | `files`, `processes`: 8 of 8 (`results/isolation/2026-11-30-n8-final.txt`) |
| A session reaches another session, the host or the internet | Its own netns with only lo and tap0, and nothing routed in or out. Every guest is 172.16.0.2, so an address names no other session. **Residual:** the check probes one outside address; the rest rests on the design | `network`: 8 of 8 (same file); `DECISIONS.md`, "Same guest IP in every session" |
| Clones share RNG state or a stale clock | Init at every claim: 64 credited bytes, a forced reseed, the wall clock. virtio-rng at boot. **Residual:** only the kernel's RNG is reseeded. A process that was running when a template was saved keeps its user-space RNG state in every clone: Python's `random`, Node's `Math.random`, and OpenSSL's DRBG until its next reseed. Two clones can then give two clients the same "random" values. README tells users to restart such processes after a claim, or to save templates with none running. This is reasoning, not tested | `rng-divergence`: 16 of 16 distinct, from `/dev/urandom` and kernel UUIDs only; `TestCloneRNGWithoutInit`; `results/rng/` |
| A session learns another's memory through shared pages | uffd shares only the zero page. KSM was removed because it merges equal pages across sessions. **Residual:** the File backend shares unwritten template pages, so a guest can time cache hits on them (Flush+Reload) to learn which pages others touch. No session's own data sits on a shared page. No test covers this | `DECISIONS.md`, "Pooled VMs share template pages" |
| A guest reads another guest's data through the CPU, or session memory reaches swap | Nothing today checks the host settings that isolation between VMs depends on. With SMT on, a guest on one hyperthread can probe its sibling through MDS- or L1TF-class channels where the kernel reports `Vulnerable`. With swap on, session memory can land on the host's disk. **Designed, not built (milestone 4):** the preflight names SMT, every `Vulnerable` CPU entry and active swap, and refuses until `--accept-host-risks` is given (§10.1). **Residual:** on a host that accepts them, nothing stops these | Not tested |
| A guest exhausts host memory or processes | `memory.max` of the guest memory plus 128 MiB, and `pids.max` of 64, per VM | `internal/vm/manager_linux.go`. Not tested by a run |
| Guests together exhaust host memory | Nothing bounds the sum today: `warmpool/` has no `memory.max`, and the host requirements name no RAM. With the defaults, the 22 units of the VM budget at 256 + 128 MiB each can take 8.25 GiB, more than the 6 GiB Lima VM. Then the kernel's OOM killer can pick another session's Firecracker or the gateway. **Designed, not built (milestone 4):** install.sh fits the microVM cap in MemTotal less 1 GiB, and `warmpool/` gets `memory.max` (§10.1) | `setupCgroup` (`internal/vm/manager_linux.go`). Not measured |
| A guest exhausts host CPU | Its vCPU count. **Residual:** no `cpu.max`; Firecracker's own threads are not bounded | `internal/vm/manager_linux.go`. Not measured |
| A guest starves other sessions' disk I/O | Nothing today: the delegated controllers are memory, pids and cpu, and no drive has a `rate_limiter`. One guest that writes its disk in a loop can slow every restore and the host's own I/O. **Designed, not built (milestone 4):** a `rate_limiter` on every drive (§10.1) | `internal/vm/manager_linux.go`. Not measured |
| Guests fill the host's disk | Each disk is a reflink copy of a fixed-size image, so it grows at most to that size. **Residual:** nothing reserves that space, so many sessions together can fill the state filesystem. Not measured. Milestone 6 adds a reservation (§10.3) | `scripts/build-rootfs.sh` |
| A guest fills the state filesystem through Firecracker's log | Nothing today. Every guest boots with `console=ttyS0` (`bootArgs`, `internal/vm/layout.go`). The jailer's stdout and stderr, and with them the guest's serial output, are appended to `jail/firecracker/<id>/firecracker.log` with no cap (`spawn`, `internal/vm/manager_linux.go`). Root in a guest can write to `/dev/ttyS0` until the state filesystem is full. Then every refill, create and snapshot fails, until that session is deleted, and sessions have no timeout yet. **Designed, not built (milestone 4):** a pipe that warmpoold drains, with at most 1 MiB kept per VM (§10.1) | Not measured: how fast it fills |
| A guest kills its own agent by filling memory | 2 calls per session, body caps, a soft heap cap, tmpfs caps. **Residual:** root in the guest can still mount a bigger tmpfs and lose its own session | `TestCallSlots`; `DECISIONS.md`, "Guest memory", "tmpfs gets a quarter" |
| A subverted agent attacks warmpoold through its replies | One reply per connection; a 48 MiB message cap; output and file caps; 64 KiB of error text kept; a reply over the caps is a protocol error | `TestCallRejectsOversizedReply`, `TestCallCutsLongError`, `TestReadTooLarge` |
| A jailed Firecracker attacks warmpoold or later restores | After a guest escapes into its VMM (row 1), that Firecracker still runs in its jail. warmpoold copies files out of a jail with `O_NOFOLLOW`, as regular files only, into a new inode (`cloneFromJail`). It reads at most 64 KiB of a Firecracker API reply (`internal/fc/client.go`). The uffd handler checks the handshake's regions against the memory file. **Residual:** a template saved from such a session holds a vmstate that its VMM wrote. Every restore of it, pool refills included, feeds that vmstate to a fresh Firecracker. So a client template is only as trustworthy as the VMM of its session. **Not built yet:** the region check `r.Offset+r.Size > len(h.mem)` can overflow, and the page size is not checked. The first fault then slices the memory file out of range, `faultErr` re-panics, and warmpoold exits with every session (`internal/uffd/uffd_linux.go`). Milestone 4 fixes both (§10.1) | `TestCloneFromJail`. No test sends a bad handshake |
| A saved template's code runs in a pool VM before any claim | Prewarm runs fixed commands, bounded by the host. Egress endpoints stay closed until the claim. A client snapshot cannot take the default template's name, and warmpoold warns when a pool template came from a session. **Residual:** with `-pool-running`, that code runs while the VM waits | `DECISIONS.md`, "Prewarm"; `TestEgressClosedBeforeClaim`; `TestSnapshotRefusesTheDefaultTemplateName`; `TestTemplateWarning` |
| A web page or DNS rebinding drives the API | The Host must be a loopback name; `CrossOriginProtection`; `-listen` takes loopback only | `TestRejectsForeignHost`, `TestRejectsCrossSiteRequests`, `TestCheckLoopback` |
| Another local user drives the API | The socket is 0600 root, in a 0700 dir. **Residual:** `-listen` has no authentication, so every process on the host can use it. Any root process controls every session | `DECISIONS.md`, "API on a Unix socket" |
| The agent that drives `warmpool mcp` or an SDK obeys guest output | Nothing built: every API client is trusted (§11.1), and guest output goes straight to the model. **Designed, not built (milestone 7):** `warmpool mcp` acts only on the sessions it created, and takes template names only from its command line (§10.4). README does not suggest `-socket-group` for an agent's user (§10.2). **Residual:** an agent that runs host commands as root or as a group member can drive every session and template through the socket. A session-only socket is not designed (§15) | Not tested |
| A crafted OCI image attacks the host at build | **Designed, not built (milestone 6):** the export is unpacked, and `mkfs.ext4 -d` runs, as an unprivileged uid in a user namespace, so its links, device nodes and paths act only inside the build dir. `POST /v1/templates` takes an image name under the root-owned `images/` dir, never a path (§10.3). **Residual:** docker or podman parse the image as root | Not tested |
| A remote client drives a host's API | `-listen-tls`: TLS 1.3, client certificates from one CA, private IP literals only. **Residual:** a client certificate is root on that host. Nothing revokes one: `mtlsConfig` checks only that the CA signed it, and reads its files once at start. So a copied certificate stays root until it expires, and a new CA needs a restart, which destroys every session (§12). warmpool-scheduler's optional `-listen` is loopback TCP with no authentication, while its certificate is root on every host. Never run across real hosts. **Designed, not built (milestone 5):** 30-day client certificates, the rotation steps, and a scheduler without `-listen` (§9, §10.2) | `TestMTLSRefusesClientsWithoutTheCA`, `TestCheckPrivate`; `mtlsConfig` (`internal/api/tls.go`); `cmd/warmpool-scheduler/main.go` |
| A guest steals a real API key | No real key enters a guest. Its placeholder works only on its own endpoint | `egress-api`, `egress-identity` (`results/isolation/2026-12-01-egress/isolation-egress.txt`) |
| A guest spends the real key | The relay caps connections. At the pinned commit, the gateway caps model requests in flight per session (`session_requests`) and output tokens per request (`policy.models`). **Residual:** nothing caps the number of requests or the total spend, and the installed unit lets a session live 24 h (§10.2). A prompt-injected guest can make large model calls in a loop all day, on the user's key. Milestone 8's docs tell users to set a spend limit at the vendor (§10.5) | agent-gateway `internal/config/config.go` at 751eca8 |
| A guest uses egress to reach the host, a private network or a metadata service | The gateway dials only public answers of allowlisted names, refuses IP literals, the host's own addresses and the vendors' hosts, and checks the TLS server name. **Residual:** domain fronting; writes to allowlisted hosts; vendor-side fetches if the config turns on server tools (§8.4) | `egress-proxy` (same file); `docs/design/egress.md`, sections 7.3-7.6 |
| A guest floods shared egress resources | The relay's caps, the gateway's bounds on denials and body slots, and an audit log on its own 1 GiB filesystem | `egress-floods`: the audit log grew 2,763 bytes, and another session's call answered in 1 ms; `egress-body-slots` (same file) |
| A compromised gateway attacks warmpoold or the host | Every relay and admin dial checks `SO_PEERCRED` for the gateway's uid, never 0. That check covers warmpoold's dials only. The gateway holds no socket in any session's netns, and `/run/warmpool` is 0700 root, so it cannot open the API socket. **Residual:** it can use the real keys and read every session's model traffic. It runs in the host netns with no address filter (`scripts/gateway.sh`). So it can reach the metadata service at 169.254.169.254, the host's LAN and every loopback service, `-listen` included, which is root-equivalent. **Designed, not built (milestone 8):** its unit denies loopback, link-local, multicast and private addresses except 127.0.0.53, and warmpoold refuses `-listen` with `-egress-gateway` (§10.5) | `TestPeerCheck`, `TestEgressRootPeer`, `TestRegistrarChecksThePeer` |
| Tampered inputs | CI pins Firecracker, the kernel and Alpine by SHA-256, and README's x86_64 steps check each against those pins. **Residual:** README's aarch64 downloads, Go's among them, have no checksums, and no release is signed yet. Milestone 4 adds both: every release is signed from v0.2.0 (§10.1) | `.github/workflows/ci.yml`; `README.md`, "Quickstart" |
| A saved template leaks a session's data | Templates are 0700 root. A key saved in a template is refused in its clones. **Residual:** whoever restores a template sees the saved session's memory and disk, by design | `TestMakeDirsRootOnly`; `egress-identity` |

### 11.3 What does not hold
1. There is no per-user or per-tenant authentication. One root-equivalent API runs per host (§0, item 4).
2. No external security review has happened (`SECURITY.md`). There are no fuzz tests.
3. The File backend's shared pages leave a Flush+Reload channel on template pages (§11.2).
4. Nothing reserves disk space for guests, caps Firecracker's log, bounds the VMs' memory together, or limits their disk I/O (§11.2). Milestones 4 and 6 add these.
5. Egress does not stop domain fronting or writes to allowlisted hosts (§8.4).
6. A compromised gateway can reach the metadata service, the host's LAN and every loopback service, `-listen` included (§11.2). Milestone 8 adds the filter.
7. An agent that reads guest output and holds the API can be steered to act on every session (§11.2).
8. Every result is from nested KVM, on Ubuntu 24.04 only. No run used bare metal or another distribution. No run used SELinux or an AppArmor profile for warmpool, and no results file records the host's AppArmor state.

## 12. Failure modes
| Failure | What users see | Recovery |
|---|---|---|
| warmpoold exits, crashes or is killed | The socket stops answering. Every session and pool VM dies: the reaper writes `cgroup.kill` for every jail. Sessions are lost | Start warmpoold again. It waits for the reaper's lock, removes what is left under its state dir, and refills its pools (`TestReaperKillsOwnMicroVMsOnExit`, `TestCleanupStaleOnlyOwnJails`) |
| warmpoold gets SIGINT or SIGTERM | Requests in flight get up to 10 s. Then every session and pool is destroyed | Start it again. Clients create new sessions |
| A second warmpoold starts | It waits for the host lock and serves nothing | Stop one (`TestLockHostWaitsForHolder`) |
| The host reboots | The loop mounts are gone, and so is `/run/warmpool-gw`. warmpoold does not start by itself | Run `scripts/setup-host.sh`, then start warmpoold. **Designed, not built:** the mount unit and the service bring it back (§10.1) |
| The first start's template build fails | warmpoold exits within 2 min, and the socket never appears | Fix the kernel, the rootfs or Firecracker, and start again |
| A template on disk does not load | The `-template` template is moved to `.broken-<name>-<unix>` and built again. A broken `-pools` template stops warmpoold at start. Any other template fails at its restore | None for `base`. Save a client template again, or drop it from `-pools` (`cmd/warmpoold/main_linux.go`; `TestQuarantineTemplate`) |
| A template's size differs from `-mem` or `-vcpus` | warmpoold refuses it at start or at restore | Run with the template's size, or save it again (`TestSameSize`) |
| Templates after a rebuild | `base` is rebuilt. Other templates keep the old agent and rootfs, with a warning | Save them again from a new session. **Designed, not built:** version stamps name the field that differs, and refuse only one that stops a restore (§10.1) |
| A pool create fails or hangs | The pool backs off from 50 ms to 5 s. A create is bounded to 60 s, and each warm-up exec to 30 s. Creates still work as misses | None needed (`TestBackoffOnFailure`, `TestWarmFailureDestroysPoolItem`) |
| The pool is empty | The create restores on demand: 218 ms at p50 on the Mac (`results/latency-v0.1/`), 37.0 ms on x86 (`results/ab-egress-2026-12-01/`, arm B) | None needed. With `-pool-auto`, misses raise the pool's target |
| Session places or the VM budget are full | 503 with `Retry-After: 1`. With `-admit-wait`, a wait in arrival order first | Retry, delete sessions, or raise `-max-sessions` or `-max-vms` |
| A client forgets DELETE | The session holds its place until shutdown. Once `-max-sessions` are held, every create gets 503 | List with `GET /v1/sessions` and delete. **Designed, not built:** session timeouts (§10.2) |
| A create takes over 60 s | 504 | Retry |
| The client goes away during a call | 499. The agent kills the exec's process group | None needed |
| An exec reaches its timeout (at most 10 min) | `timed_out` is true, and the process group is killed | Run long jobs in the background (`cmd &`) |
| Output over 8 MiB a stream | `truncated` is true | Write it to a file and GET it, up to 16 MiB |
| A third call on one session | It waits for one of the 2 slots, until its context ends | None needed (`TestCallSlots`) |
| The guest panics, for example when the agent fills memory | Every later call on the session fails (`DECISIONS.md`, "Guest memory") | DELETE the session and create another |
| A guest's tmpfs is full | Writes fail with ENOSPC in the guest | Delete files, or write large files to the rootfs |
| The state filesystem is full | Not measured | Delete sessions, and client templates by hand. **Designed, not built:** a cap on Firecracker's log (§10.1), a disk reservation (§10.3) and `DELETE /v1/templates` (§10.2) |
| The Lima VM dies (Mac only) | Every session and pool VM is gone | `limactl start warmpool`, then start warmpoold. `scripts/bench-matrix.sh` and `scripts/isolation-run.sh` do this by themselves (`results/hvf-crash/`, #10) |
| The gateway is down, lacks a feature or restarts | Egress connections wait up to 2 s, then get `503 gateway_unavailable`. A gateway restart cuts every tunnel | The Registrar reconnects and syncs. Each case is in `docs/design/egress.md`, section 8 |
| The gateway hangs | Open connections stall until the gateway's own timeouts. The relay's caps bound what a session holds. Admin calls time out after 2 s | The Registrar reconnects. Restart the gateway (`docs/design/egress.md`, section 8) |
| A host behind the scheduler fails 3 polls | New creates go to other hosts. Calls on its sessions get 502 | None needed. It is up at its next good poll |
| No up host has the template | 503 with `Retry-After: 1` from the scheduler | Retry, or save the template on a host |

## 13. Layout
The repository at `main` `5dd45e7`, plus this branch's `docs/design/`:
```
cmd/warmpoold/           the daemon, Linux only: flags and startup, the launcher, startup checks
cmd/warmpool-agent/      the guest's PID 1
cmd/warmpool-scheduler/  sessions across several warmpoold hosts, over mutual TLS
cmd/warmpool/            bench | burst | isolation | egress-bench | summarize | memprobe, and the hidden egress-probe
internal/agent/          the guest side: exec with a PID 1 reaper, files, clock, entropy
internal/agentproto/     the host-guest wire protocol and its caps
internal/api/            HTTP handlers, the Host and cross-origin checks, the loopback and mutual TLS listeners
internal/client/         the Go client the benches use (internal; milestone 5 makes it public)
internal/egress/         the relay, the gateway Registrar, the session key and env
internal/fc/             the Firecracker API client
internal/pool/           the generic warm pool
internal/sched/          placement and routing across hosts
internal/service/        sessions over pools, the VM budget, admission
internal/stats/          p50/p90/p99 summaries
internal/uffd/           the userfaultfd page server
internal/vm/             jailer, netns, reflink, boot, restore, snapshot, destroy, the reaper, teardown
scripts/                 host setup, rootfs build, the Lima wrapper, the bench matrix, isolation runs, the gateway, probes
lima/warmpool.yaml       the Mac's development VM
results/                 raw data, one dir per run, with its script or the scripts/ command that made it; COMMITS.md maps rewritten hashes
docs/design/             ARCHITECTURE.md (this file), PLAN.md (order of work, gates), egress.md (egress design)
.github/workflows/       ci.yml (every PR and push to main), experiment.yml (exp-* branches only)
mascot/                  images and their build script
DECISIONS.md  STATUS.md  SECURITY.md  README.md  LICENSE  go.mod
```
- **CI** (`.github/workflows/ci.yml`) runs lint, race tests on Linux and macOS, the root-only uffd, entropy and egress tests, and the `kvm` job on x86 nested KVM. The `kvm` job installs pinned inputs, runs `setup-host.sh` and `build.sh` as root, and requires 9 named KVM tests to pass. It never starts warmpoold, runs the isolation check or a bench, or runs the scheduler. `experiment.yml` runs those end-to-end runs, on `exp-*` branches only.
- **Planned (designed, not built):** `client/`, `docs/api/openapi.yaml`, `sdk/python/`, `sdk/typescript/`, `scripts/test-fixtures.sh`, `CHANGELOG.md`, and `install.sh` with the systemd units. PLAN.md does not set the repo path of the last two yet.

## 14. Build order and gates (about 164 hours of estimated work left, 1 engineer)
**Milestones 1 to 3 results (2026-12-01).** All three passed under nested KVM. `docs/design/PLAN.md`, "Where we are", lists every gate item with its evidence. Milestone 1 passed at `f562fae` (isolation) and `4dd4629` (#53), on the Mac and in CI's `kvm` job. Milestone 2 passed at `ed986f1`; #9's fix is measured on x86 only. Milestone 3 passed at `5dd45e7`, on x86; two of section 10's expectations missed and moved to #62. They took about 31 hours by the clock, from `5f3d188` (2026-11-29 18:24 MST) to `5dd45e7` (2026-12-01 00:59 MST), by `git log`.

Not run: anything on bare metal (#4); the Lima runs of W4, W5 and W6, and #9's Mac rerun (#10); the scheduler across real hosts; an outside review; fuzzing; egress to a real vendor or a public registry.

PLAN.md keeps each gate word for word, and this table does not copy it, so the two cannot drift. The main check is the gate's bold item. The estimates are PLAN.md's guesses at the pace of milestones 1 to 3, not measurements. They leave out waits outside the repo: the bare-metal host, the review, the registries and Apple.

| Milestone | Build | Main check of the gate | State | Estimate |
|---|---|---|---|---|
| 1. Sandbox core and isolation check | the agent as PID 1 on vsock; Firecracker under its jailer; a jail, uid, cgroup, netns and reflink rootfs per session; boot, snapshot, restore; teardown, the reaper, the host lock; the API; `warmpool isolation` (§3, §4, §7) | 8 sessions pass all 7 checks of `warmpool isolation` | passed | built before the tracker existed |
| 2. Warm pools and claim latency | the uffd handler and prefetch; the pool; prewarm, a running pool, a refill hold; the File backend for density, KSM removed; pools per template, demand sizing, one budget, FIFO admission; the scheduler; #9's fix (§5, §6, §9) | restore to first exec at p50 and p99 against a cold boot, with raw data under `results/` | passed | built |
| 3. Brokered egress | W0-W6 of `docs/design/egress.md` (§8) | `warmpool isolation -egress` passes every check against a real agent-gateway | passed | built |
| 4. Install and operate | §10.1 | `sudo ./install.sh` from a release whose signature and `SHA256SUMS` verify ends with the unit running, `/healthz` ok and a full pool of 4 | not started, except the plan (#61) | about 41 h |
| 5. Client, CLI and API reference | §10.2 | a Go module outside this repo imports `github.com/dbabi/warmpool/client` | not started | about 31 h |
| 6. Guest images with real runtimes | §10.3 | in sessions of `python:3.12-slim` and `node:22` templates, `python3 -c 'import ssl, sqlite3'` and `node -e "require('crypto')"` exit 0 | not started | about 26 h |
| 7. Agent integrations | §10.4 | `warmpool mcp` calls no `listen()` through a scripted MCP session | not started | about 25 h |
| 8. Egress for real use | §10.5 | a scan of each session's env, processes and files finds no upstream key, and finds a planted one | not started | about 20 h |
| 9. Benchmark and first release | §10.6 | on a bare-metal x86_64 host, the 95% interval of a pool hit with the installed flags minus an on-demand restore at p50 lies below 0, and so does that of the restore minus a cold boot | not started; needs a bare-metal host (#4) | about 21 h |

The gates of milestones 4 to 9 each end with "milestones 1 to N−1 still pass", and PLAN.md says which runs that means. PLAN.md's kill test decides whether warmpool goes on: outside users in an 8-week window after milestone 8's pre-release, and the bare-metal order of milestone 9's main check.

## 15. Out of scope for v1 (decided)
- Sessions that survive a warmpoold restart or crash. The reaper kills every microVM when warmpoold exits, on purpose (`DECISIONS.md`, "A reaper kills a dead warmpoold's microVMs"; §12).
- More than one warmpoold per host (`DECISIONS.md`, "API on a Unix socket").
- Per-user or per-tenant authentication: one root-equivalent API runs per host (PLAN.md, Defaults).
- Streaming exec output: exec returns when the call ends, and nothing streams in v1 (§10.2).
- A guest size per template or per session: one `-mem` and `-vcpus` per daemon (PLAN.md, Defaults).
- Templates copied between hosts, a highly available scheduler, and the scheduler as a supported setup: it ships as experimental (§9).
- In egress: DNS, UDP, ICMP and plain HTTP out of the guest; TLS interception; per-session allowlists; vsock egress; bandwidth limits per session; decoy canaries in guests (`docs/design/egress.md`, section 2).
- KSM (§5.1).
- Shipping guest images: warmpool ships none, and imports an image that docker or podman already has (§10.3).
- A hosted service: v1 is self-hosted (PLAN.md, "What we're building").
- macOS as a host: the Mac is a development path (§2.1).

**Open, not decided:**
- Ports from the host into a session.
- The final values of the session timeouts, which start as guesses (§10.2).
- Whether 100.64.0.0/10 counts as private for `-listen-tls` (§9).
- The package names on PyPI and npm (PLAN.md, Needs you, item 4).
- A session-only socket: create, exec, files and delete on the caller's own sessions, matched by `SO_PEERCRED` uid, with no snapshot or template routes (§11.2).
