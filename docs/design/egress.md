# Brokered egress for warmpool sessions

Design for issue #6. Status: decided (W0, DECISIONS.md, 2026-11-30); built in the steps of section 11, and measured in W6 (section 10).

Sources: warmpool at `6624687`, agent-gateway at `7bd9083` (GitHub main), and agentbox at `fb5f5e8` (a local read-only checkout). Line numbers refer to those commits. Nothing was run or measured for this document. Every number marked "expected" is a target for section 10. This design started from the "tap-first" draft for #6. Section 12 lists what review of that draft changed.

## 1. Problem

Guests have no egress. Each session's network namespace gets `lo`, `tap0` and 172.16.0.1/30, and nothing else: no route out, no NAT, no forwarding (`internal/vm/manager_linux.go:185-194`). The `ip=` kernel argument in every snapshot makes the guest 172.16.0.2, with 172.16.0.1 as its gateway (`internal/vm/layout.go:116-124`). DECISIONS.md:71-74 calls brokered egress a later item. STATUS.md:59 lists it first under Next.

So a session cannot fetch a package, clone a repository or call a model. Data reaches a guest only through the API.

A plain route or NAT out of the namespace is not the fix. It gives every guest whatever the host can reach, unless a filter is perfect. A real API key would also have to sit inside the guest.

Three properties of warmpool shape the design:

1. **A pooled VM exists before any client claims it.** warmpoold restores it and, with `-prewarm`, runs guest code in it before the claim (`internal/service/service.go:148-163`). A session begins at the claim, in `Create` (`:200-264`), and ends in `Destroy` (`:522-546`).
2. **A template saved from a session holds that session's memory and disk** (DECISIONS.md:64-66). Any value the guest holds, such as a key, is then in every session made from that template.
3. **The claim path is short.** The best warm path takes 44.1 ms p50 and 91.2 ms p99 from ready to first exec. Its init phase takes 13.0 ms p50 (`results/latency-v0.1/warm-best.json`, n = 50). Every session pays for work added there.

## 2. Goals and non-goals

### Goals

1. A session can open TLS tunnels to allowlisted `host:port` entries, and can call the Anthropic and OpenAI APIs.
2. No real secret ever enters a guest. agent-gateway holds the real keys. warmpoold never reads them.
3. A session's identity comes from the endpoint its connection arrived on, not from a value the guest sends. A placeholder key works only on its own session's endpoint. This also holds for a key copied into a saved template.
4. Egress is off by default, like `-prewarm` and `-pool-running` (DECISIONS.md:100-101). With egress off, warmpoold opens no endpoint and adds no env, and `warmpool isolation` passes as it does today.
5. The claim path gets no network round trip. Its added cost is measured and published.
6. Teardown leaves no socket, namespace or gateway session behind. A check from outside warmpoold proves it.
7. One session cannot exhaust what all sessions share: connections, the audit disk, body slots and the host's disk.

### Non-goals

- DNS, UDP, ICMP or plain HTTP out of the guest. Programs that ignore `HTTPS_PROXY` get no egress.
- TLS interception, or any look inside a tunnel past its first ClientHello.
- Per-session allowlists or policies (agent-gateway#16). One gateway policy covers every session.
- vsock egress, several hosts, and bandwidth limits per session.
- Real vendor keys in tests. Tests use stand-ins and fake keys (DECISIONS.md:11-13).
- Decoy canaries planted in guests. agent-gateway supports extra canaries per session, and warmpool can plant them later.

## 3. The data path

### 3.1 The chosen path

Each guest reaches two endpoints on the gateway address it already has, over the tap it already has:

| Endpoint | Serves |
|---|---|
| `172.16.0.1:18151` | the CONNECT proxy |
| `172.16.0.1:18152` | the model API |

warmpoold creates both sockets inside the session's network namespace at refill, right after it builds the namespace. They stay bound but not listening until the claim, so a SYN from the guest gets a RST.

At the claim, after Init, warmpoold does four things:

1. It mints the session's placeholder key.
2. It calls `listen()` on both sockets.
3. It queues the session's registration with agent-gateway.
4. It returns the broker env. From then on it puts that env in front of every exec's env.

warmpoold copies each accepted connection byte for byte to that session's own Unix sockets on agent-gateway. agent-gateway runs beside warmpoold as its own unprivileged user. It holds the real keys, checks that a request's key belongs to the socket's session, and applies all policy.

```
guest process     env from its exec (section 5.4):
  |                 HTTPS_PROXY=http://wp:<key>@172.16.0.1:18151
  |                 ANTHROPIC_BASE_URL=http://172.16.0.1:18152/anthropic  ANTHROPIC_API_KEY=<key>
  | TCP from eth0, 172.16.0.2 (virtio-net)
Firecracker, jailed, in netns warmpool-<id>
  | tap0 172.16.0.1/30, MAC pinned to 06:00:ac:10:00:01 (section 6.3)
kernel TCP of that netns
  | 172.16.0.1:18151 and :18152: sockets warmpoold made in this netns at refill,
  | bound but not listening; listening from the claim on
warmpoold relay: byte copy, per-session caps, parses nothing
  | Unix: /run/warmpool-gw/s/wp-<id>/proxy.sock or gw.sock
  | the path comes from the VM id; the peer must have the uid of warmpool-gw
agent-gateway, uid warmpool-gw: the real keys and the audit log
  | proxy: CONNECT only; this socket's key only; allowlist; DNS in-process;
  |        every answer public; dials only those answers; SNI = CONNECT host
  | model API: this socket's key only; closed schemas; canaries;
  |            real key swapped in; pinned HTTPS to the vendor
an allowlisted registry, or the vendor

control: warmpoold -> /run/warmpool-gw/admin.sock: hello, session.add, session.revoke, session.list
```

The guest needs no DNS. The host name travels in the CONNECT line, and the model API's base URL is an IP literal. Nothing is routed out of the namespace, as today. Egress happens only as brokered connections to 172.16.0.1.

### 3.2 Why this path

1. **No guest change.** The `ip=` argument already makes 172.16.0.1 an on-link gateway (`internal/vm/layout.go:116-124`). `HTTPS_PROXY` and a base URL are all an unmodified client needs. Today's templates, and the templates clients saved, work as they are.
2. **The namespace names the session.** There is one guest per namespace (the `network` check, `cmd/warmpool/isolation.go:169-192`), so a connection's endpoint says which session sent it. No guest-sent value is trusted for identity.
3. **The root daemon parses nothing.** All HTTP and TLS parsing, the policy and the real keys are in agent-gateway, an unprivileged process the owner already maintains.
4. **Tunnels should survive a session snapshot.** The tap, the namespace and the guest's TCP state stay in place. This is a hypothesis, and section 9.3 tests it. vsock would not survive: Firecracker resets it while it saves (`internal/service/service.go:500-503`).
5. **The claim does local work only,** with no round trip (section 6.5).

### 3.3 The shared-host listener rule

The rule names only 127.0.0.1:18150-18159 and Unix sockets (DECISIONS.md:10-11). These endpoints are neither, so the rule changes in writing. Nothing relies on reading it loosely.

The change keeps the rule's intent:

1. **A socket made in netns `warmpool-<id>` exists only there.** Only the one guest behind tap0, and root processes that enter the namespace, can reach it. The Lima VM's own namespace, other sessions and the Mac cannot reach it. Nothing is routed in or out, and `lima/warmpool.yaml:17-28` forwards no port at all.
2. **That is narrower than loopback.** Every process in the Lima VM can reach 127.0.0.1.
3. **Both sockets bind 172.16.0.1 only,** never 0.0.0.0 or `::`.
4. **The ports come from the rule's own range,** so 18150-18159 stays the one list of warmpool ports.
5. **agent-gateway still listens on Unix sockets only** (agent-gateway DECISIONS.md:41-43). warmpool's gateway config has no TCP listener.
6. **Every `warmpool isolation -egress` run lists the listeners** in the host namespace and in every session namespace (section 9.4).

Proposed new text for DECISIONS.md:10-11:

> Its own listeners use 127.0.0.1:18150-18159 or Unix sockets. With egress on, warmpoold also listens on 172.16.0.1:18151 and 172.16.0.1:18152 inside each session's network namespace, and nowhere else. Only that session's guest can reach them: the namespace holds only lo and tap0, and nothing is routed in or out. `warmpool isolation -egress` lists the listeners in the host namespace and in every session namespace.

### 3.4 Rejected alternatives

| Option | Why not |
|---|---|
| vsock: the guest connects to the host's CID 2 on port P, and Firecracker hands that to the Unix socket `<chroot>/v.sock_P` | The guest needs a TCP forwarder, for example in the agent. The agent runs inside the snapshot, so that means a rebuilt image and new templates (DECISIONS.md:317-319), and every template a client saved lacks it. Firecracker resets vsock at `POST /snapshot`, which cuts every tunnel (`internal/service/service.go:500-503`). Its one advantage: it fits today's listener rule. |
| A route or NAT out of the namespace, with an nftables filter | Filters match addresses, but allowlists name hosts, and CDNs share addresses. The guest would need DNS. A real key would have to be in the guest, or the host would have to intercept TLS. |
| A broker inside warmpoold, adapted from agent-gateway's code | The root daemon would parse guest HTTP and TLS records and hold the real keys. It also duplicates code the owner maintains in agent-gateway. |
| Passing the in-namespace sockets to the gateway (SCM_RIGHTS) | The unprivileged gateway would then hold the sockets that keep each namespace alive, so teardown would depend on it (section 4.5). agentbox's rule is that no server accepts file descriptors from a client (agentbox `docs/wiki/Architecture.md:276`). It saves one copy; section 10.3 measures the copy first. |
| One gateway process per session, inside its namespace | One process start and its memory per pooled VM, and the real keys in N processes. |
| Today's shared gateway listeners, with identity from the key alone | Any session's key works on any listener (agent-gateway `internal/egress/proxy.go:92`, `internal/gateway/gateway.go:109`). A key copied into a saved template would then work from every clone. Issue #6 rules this out. |
| One shared gateway socket, with a session line that warmpoold writes before the guest's bytes | It saves the socket files, but needs a new parser in the gateway, and revoke is no longer just unlinking a socket and closing what it accepted. agentbox's per-task sockets are the tested model (agentbox `internal/broker/broker.go:149-221`). |

## 4. Components

### 4.1 warmpool: new package `internal/egress`

About 450 lines plus tests, in pure Go. It reuses, with attribution, agentbox's `peerUID` (`internal/broker/peer_linux.go:10-32`) and refusal drain (`internal/broker/conn.go:95-106`). It also reuses agent-gateway's tunnel copy (`internal/egress/proxy.go:259-302`) and key shape (`internal/canary/canary.go:22-44`). All of these are Apache-2.0, from the same owner.

- **`Bind(nsPath) (*Endpoint, error)`** runs at refill. A new goroutine calls `runtime.LockOSThread`, notes its own netns, and then:
  1. opens `/var/run/netns/warmpool-<id>` and calls `setns(CLONE_NEWNET)`;
  2. creates two sockets with `socket(AF_INET, SOCK_STREAM|SOCK_NONBLOCK|SOCK_CLOEXEC)`;
  3. binds them to 172.16.0.1:18151 and 172.16.0.1:18152, and does not call `listen()`;
  4. switches the thread back to the host netns, then unlocks it. If that fails, the thread stays locked and ends with the goroutine.

  `SOCK_CLOEXEC` matters. warmpoold execs `jailer`, `ip` and `cp` all the time, and a child that inherits one of these sockets would keep the namespace alive.
- **`(*Endpoint).Arm(relay, name)`** runs at the claim. It calls `listen(fd, 128)` and `net.FileListener` on both sockets, then starts one accept loop per port.
- **The relay** handles each accepted connection:
  1. It waits until the gateway has acknowledged the session's add, for at most 2 s.
  2. It dials `<dir>/s/<name>/proxy.sock` or `gw.sock`, with a 2 s timeout. `<name>` is `wp-<vm id>`, so the path never comes from guest bytes. If the dial fails, it waits for the next ack within the same 2 s and dials once more.
  3. It checks the peer. The peer's `SO_PEERCRED` uid must equal the gateway uid (section 4.4). Otherwise it closes that connection, counts `peer`, logs `ALERT` (rate-limited) and answers 503.
  4. It copies both ways. An EOF on one side half-closes the other side. An error ends both. Each guest connection gets its own gateway connection, and none is reused.
  5. It closes by the rules of section 4.5.

  The relay sets no idle timers of its own. The gateway's timers bound idle connections: 30 s for a request head, 2 min idle on the model API, 5 min on a tunnel (agent-gateway `cmd/agent-gateway/main.go:151`, `internal/config/config.go:206`).
- **Caps.** Per session: 64 proxy connections, 16 model-API connections, and new connections at 32 per second with a burst of 64. 64 proxy connections is agentbox's number: npm keeps up to 15 tunnels open per registry (agentbox `internal/proxy/proxy.go:48-51`). In total: 512 relayed connections and 64 refusals in flight (as agentbox `internal/broker/conn.go:41-42`).
  - Over a connection cap, warmpoold writes a fixed `HTTP/1.1 503` with `X-Warmpool-Denial: conns` and `Connection: close`. It then drains at most 1 s or 1 MiB of input, and closes.
  - Over 64 refusals in flight, it closes without an answer.
  - Over the rate, the session's accept loop waits for a token. The kernel's backlog of 128 then holds further SYNs inside that namespace, at no cost to warmpoold.
  - warmpoold writes no log line per refusal. It counts refusals, and logs at most one line per session per 10 s. Otherwise its own log would become the disk-filler of agent-gateway#28.
- **`(*Endpoint).Close()`**: see section 4.5.
- **`Registrar`**: one goroutine, one admin connection, and the wanted state as a map from name to key. That map is its only state.
  - `Add` and `Revoke` change the map, queue the call and return at once.
  - Each connect checks the peer uid, then sends `hello`. The reply must list every required feature (section 4.6). Otherwise the Registrar adds nothing, and every relay answers `503 gateway_unavailable`. If the reply reports test hosts, warmpoold logs a warning.
  - After `hello` comes a full sync. The Registrar calls `session.list`, revokes every listed `wp-*` session that is not wanted, and adds every wanted session with its key.
  - `Ready(name)` is closed when the gateway acknowledges the add. It is replaced by an open one when the admin connection drops.
  - Reconnects back off from 50 ms to 2 s. A call times out after 2 s, and a timeout counts as a drop. Replies are read through a 64 KiB limit, as agentbox's resolver client does (`internal/dial/dial.go:64`).
- **`Mint()`** returns a key in the shape agent-gateway mints: `sk-ant-api03-`, then 93 characters of the URL-safe alphabet from `crypto/rand`, then `AA`. That is 108 characters in all (agent-gateway `internal/canary/canary.go:22-44`).
- **`Env(key)`** returns the env of section 5.4.

### 4.2 warmpool: `internal/vm`

1. `Config.Egress bool`. With false, none of the following runs.
2. `prepare` pins tap0's MAC. `link set tap0 address 06:00:ac:10:00:01` goes into the existing `ip -batch` (`internal/vm/manager_linux.go:189-190`), before `link set tap0 up`. The address becomes a constant beside `GuestMAC` (`internal/vm/layout.go:25`). This is one more netlink op in the same exec. It lands alone, first (section 6.3).
3. After the netns phase (`internal/vm/manager_linux.go:194`), `prepare` calls `egress.Bind` and records the phase `egress-bind`. An error fails `prepare`, which destroys the half-built VM (`:156-160`).
4. `(*Machine).Arm(relay, name)` wraps `Endpoint.Arm` and records the phase `egress`.
5. `destroy` calls `ep.Close()` after it kills Firecracker (`:662-669`) and before `removeJail` (`:679`).

### 4.3 warmpool: `internal/service`

1. The `Machine` interface (`internal/service/service.go:19-30`) gains `Arm(ctx) ([]string, error)`. Fakes, and machines with egress off, return `nil, nil`.
2. `Create` calls `Arm` right after Init (`:244-247`), before the session exists (`:248`). An Arm error destroys the VM, as an Init error does.
3. `Session` keeps the env. `Exec` puts it in front of `r.Env` (`:466-467`).
4. The `MaxArgs` check (`:450-456`) counts the env too, which is about 0.8 KiB. Otherwise a request that fits today could pass the guest's 2 MiB execve limit (DECISIONS.md:305-307).

### 4.4 warmpool: `cmd/warmpoold`

1. Two new flags: `-egress-gateway DIR` and `-egress-user NAME`. `-egress-gateway` defaults to "", which means off. `-egress-user` defaults to `warmpool-gw`. The admin socket is `DIR/admin.sock`. Session sockets are `DIR/s/<name>/{proxy,gw}.sock`.
2. With egress on, startup fails unless all of these hold:
   - the user exists, and its uid is not 0;
   - `DIR` is a directory and not a symlink (by `lstat`);
   - `DIR` is owned by that uid, with no group or other write bit.

   `/run/warmpool` is 0700 root (`cmd/warmpoold/main_linux.go:111`), so the gateway's dir cannot be under it.
3. warmpoold does not wait for the gateway, never starts it, and never reads a key file.
4. The launcher's machine adapter (`cmd/warmpoold/launcher_linux.go:22-54`) changes:
   - `Arm` mints the key, calls `Machine.Arm`, queues `Registrar.Add`, and returns `Env(key)`.
   - `Destroy` runs the vm `Destroy`, then queues `Registrar.Revoke`. It does not wait for the ack, because by then the endpoint is closed.
5. `/v1/stats` (`internal/api/api.go:57-59`) gains an `egress` block. It shows whether the gateway is connected, its version and features, armed endpoints, open connections, refusals by reason, and the count and maximum of Ready waits.
6. At shutdown, after `svc.Close()`, the Registrar sends the queued revokes for at most 1 s.

### 4.5 Netns lifetime and teardown

A socket holds a reference to its network namespace. So a namespace outlives `ip netns del` (`internal/vm/teardown.go:56`) while any socket in it is open. That includes a socket the kernel keeps after `close()`. If its guest is dead, an orphan in FIN_WAIT_1, CLOSING or LAST_ACK resends its FIN for `tcp_orphan_retries`, which is about 100 s by default. Today's teardown check counts only `/var/run/netns/warmpool-*` names (`cmd/warmpool/isolation.go:361`), so it would not see such a namespace.

The rules:

1. **One owner.** Only warmpoold, and the Firecracker inside the namespace, hold sockets in a session namespace. The gateway holds none, because its side is Unix sockets. This is one reason why passing the sockets to the gateway was rejected (section 3.4).
2. **No inheritance, no stray thread.** Every in-namespace socket has `SOCK_CLOEXEC`. After the bind, the Bind thread switches back to the host netns before it unlocks. Leaving it locked so that Go ends it is not enough: Go never ends the process's main thread, it only parks it, and a main thread parked in a session's netns keeps that netns alive (section 12, item 6). No other goroutine runs on a thread in a session namespace.
3. **Every socket is tracked**: the two listeners, and the guest side of each relayed connection.
4. **A graceful close happens only after the guest's FIN.** The relay closes a guest-side socket gracefully only after it has read the guest's EOF. Just before that `close()`, it sets `TCP_USER_TIMEOUT` to 5 s. So the LAST_ACK orphan that can follow lives at most 5 s if the guest dies. A guest that never closes keeps its socket, within its caps, until Destroy.
5. **Every other close is abortive.** `SO_LINGER` is on with 0 s, so `close()` sends a RST and frees the socket at once. That covers errors, refusals after their drain, and `ep.Close()`.
6. **Destroy runs in this order:**
   1. Kill Firecracker (existing code, `internal/vm/manager_linux.go:662-669`).
   2. `ep.Close()`. It cancels the endpoint's waits and dials, and closes both listeners, which resets any connection not yet accepted. It closes every tracked guest-side socket abortively: the guest is dead, so a FIN would only make an orphan. It closes every gateway-side socket. Then it waits at most 1 s for the copy goroutines.
   3. `removeJail` (`:679`). `ip netns del` now drops the last reference, so the namespace and tap0 go at once.
   4. Queue the gateway revoke. Isolation never depends on the revoke, because the endpoint is already gone.
7. **A crash.** If warmpoold dies, the kernel closes its file descriptors with plain closes. Some sockets then become orphans in namespaces whose guests the reaper kills next (`internal/vm/reaper.go:39-58`). They are gone within about 100 s. Startup cleanup removes the names (`internal/vm/teardown.go:21-34`). The Registrar's first sync revokes every `wp-*` session.
8. **An independent check** (`teardown-sockets`, section 9.4) does not trust warmpoold's counters:
   - It reads the orphan count in `/proc/net/sockstat`.
   - It scans every process's threads and file descriptors for the namespace inode of a destroyed session.
   - It checks every socket of warmpoold and of the gateway with `pidfd_getfd` (Linux 5.6+) and `ioctl(SIOCGSKNS)` (Linux 4.9+).

   The descriptor scans cannot see orphans. The orphan count can.

### 4.6 agent-gateway prerequisites

warmpool imports none of agent-gateway's `internal/` packages. The gateway runs as a separate binary. warmpool needs five changes in agent-gateway, each as its own PR there. All five are hard prerequisites. The gateway's `hello` reply names one feature for each of them, and warmpoold registers no session with a gateway that lacks any of them.

**G1 = agent-gateway#15, amended (feature `admin`)**

- An admin Unix socket. A caller's `SO_PEERCRED` uid must be in `admin_uids` (for warmpool: `[0]`).
- `hello` returns `{"proto":1, "version":..., "features":[...], "test_hosts":n}`.
- `session.add{name, key, canaries}`. The caller picks the key. The gateway checks it with `canary.Valid` (agent-gateway `internal/canary/canary.go:48-58`) and refuses a real key. The same name with the same key again is a no-op ack.
  - #15 asks for `session.mint` instead. A key that the gateway mints would be lost when the gateway restarts, while the guests' env still holds it. With a key the caller picks, warmpoold re-adds the same key.
- `session.revoke{name}` and `session.list`. TTL 0 (no expiry) is allowed for a caller that revokes.
- The session store becomes mutable. Today it is fixed at start (agent-gateway `internal/session/session.go:53-97`).
- The audit log forbids each added key (`audit.Forbid`), and drops it when the key's tombstone expires. Today only the keys known at start are forbidden (agent-gateway `cmd/agent-gateway/main.go:117-122`). Each audit write scans every forbidden value (`internal/audit/audit.go:68-75`), so the list must stay bounded by live and recent sessions.
- `listen` and `sessions` may be empty when `admin_listen` is set. Today both are required (`internal/config/config.go:133-135`, `:194-196`).
- Done when: tests cover add, re-add of the same key after a restart, revoke, list, and a refused admin peer.

**G2, a new issue (feature `session_sockets`): per-session sockets**

- At add, the gateway creates `<session_dir>/<name>/gw.sock` and `proxy.sock`. The dir is 0700, and the sockets are 0600 under umask 0177 (as `cmd/agent-gateway/main.go:186-207`). Names must match `^[a-z0-9-]{1,48}$`.
- A session socket accepts a connection only from a peer uid in `relay_uids` (for warmpool: `[0]`).
- A request on a session socket must carry that session's key, compared in constant time.
  - The key of another live or recently revoked session gets `403 wrong_session` and an alert record.
  - Any other key gets 401, or 407 on the proxy.
  - Today any session's key works on any listener (`internal/egress/proxy.go:92`, `internal/gateway/gateway.go:109`).
- Session sockets serve one request per connection, as agentbox's brokers do (`internal/broker/broker.go:258-260`). Then every request costs the guest a new connection, so the relay's per-session rate cap also bounds the gateway's requests and denials per session.
- Per-socket caps match the relay's. One more cap covers all session sockets together. Today `max_conns` applies per listener (`cmd/agent-gateway/main.go:154`).
- Revoke unlinks both sockets, closes every connection they accepted, then acks.
- The model for all of this is agentbox's per-task sockets (`internal/broker/broker.go:149-221`, `internal/broker/conn.go:44-75`).
- Done when: tests show `wrong_session` on both sockets, a revoke that closes live connections, and a refused peer outside `relay_uids`.

**G3 = agent-gateway#28, plus an audit size cap (feature `deny_bounds`)**

- Denial records are bounded per session socket: a token bucket, then one `"suppressed": n` record per second.
- The gateway sends `Connection: close` after any denial.
- The stderr `DENY` line gets the same bound (`internal/gateway/gateway.go:337`, `:340`).
- The audit log rotates. `audit_max_bytes` and `audit_keep` cap its total size.
- Why: #28 measured about 30,000 denials per second, about 15.6 GB per hour, from one keep-alive connection with no key. The relay cannot bound that, because it counts connections, not requests.
- Done when: #28's `TestDenyFloodBounded` passes, and a rotation test shows the cap.

**G4 = agent-gateway#29 (feature `body_shares`)**

- Each session gets a share of the body slots, as agentbox's keys broker does: 6 in total, 2 per agent (agentbox `internal/keys/keys.go:64-100`).
- The wait for a slot is bounded to a few seconds. After that the answer is `503 overloaded_error` with `x-should-retry: true`.
- `body_timeout_s` runs from the request's arrival, not from when it gets a slot.
- Why: today there are 6 global slots (`internal/gateway/gateway.go:53`, `:120-131`), fewer than the 8 requests one session may have in flight (`internal/config/config.go:211`). So one session's slow bodies can stall every session's model calls for up to 60 s.
- Done when: #29's `TestCrossSessionBodySlots` passes.

**G5, a new issue (feature `own_addrs`): the host's own addresses, and more denied prefixes**

- Refuse an answer that is one of the host's addresses, or that lies in the network of one of its global addresses, as agentbox's resolver does (agentbox `internal/rootd/resolve/check.go:96-118`).
- Refuse answers in `deny_prefixes` from the config.
- Why: today only special-purpose ranges are refused (agent-gateway `internal/egress/check.go:18-25`, `:52-72`). On a host with a public address, a name that resolves to that address reaches the host's own listeners. Azure's platform address 168.63.129.16 is also public, and GitHub's runners run on Azure. In the Lima VM every address is private, so G5 changes nothing there.
- Done when: tests with a fake interface list and with a denied prefix pass.

**Already done: agent-gateway#36.** Since `7bd9083`, the proxy checks each tunnel's TLS server name against the CONNECT host (agent-gateway `internal/egress/proxy.go:153-199`, agent-gateway DECISIONS.md:70-85).

### 4.7 Ops

- A system user `warmpool-gw` with a uid below 1000, so it never meets the microVM uids (30000 + slot, or 31000 + slot in tests).
- `/run/warmpool-gw`, owned by `warmpool-gw`, mode 0700.
- `/var/lib/warmpool-gw` for the audit log, on its own 1 GiB XFS loop image, made the way `/srv/warmpool` is (`scripts/setup-host.sh:19-26`). Whatever the gateway does, its log cannot take more than 1 GiB of the project's 30 GB (DECISIONS.md:11).
- Key files owned by `warmpool-gw`, mode 0400. Tests use fake keys only.
- `scripts/gateway.sh start|stop` runs agent-gateway, built from a pinned commit, as `warmpool-gw`. It runs in its own cgroup `warmpool-gw`, with `cpu.max` set to 1 CPU and a `memory.max` sized from its caps. The script keeps a pidfile, and `stop` kills only that pid (the shared-host rule, DECISIONS.md:10).
- The gateway's config for warmpool:

```json
{
  "admin_listen": "unix:/run/warmpool-gw/admin.sock",
  "admin_uids": [0],
  "session_dir": "/run/warmpool-gw/s",
  "relay_uids": [0],
  "audit_log": "/var/lib/warmpool-gw/audit.jsonl",
  "audit_max_bytes": 67108864,
  "audit_keep": 8,
  "upstreams": {"anthropic": {"key_file": "/etc/warmpool-gw/anthropic.key"}},
  "proxy": {"allow": ["registry.npmjs.org:443", "proxy.golang.org:443", "sum.golang.org:443"]},
  "caps": {"session_conns": 64},
  "deny_prefixes": ["168.63.129.16/32"]
}
```

  The new fields come from G1 (`admin_listen`, `admin_uids`), G2 (`session_dir`, `relay_uids`), G3 (`audit_max_bytes`, `audit_keep`) and G5 (`deny_prefixes`). `listen`, `proxy_listen` and `sessions` stay empty. `session_conns` is raised from its default of 32 to match the relay's cap of 64.

### 4.8 Isolation check and scripts

- `warmpool isolation -egress` adds the checks of section 9.4. It starts two stand-ins itself: a TLS server for `registry.test` on 127.0.0.1:18153, and a fake vendor API on 127.0.0.1:18154.
- A hidden subcommand, `warmpool egress-probe`, is the guest side of those checks. The check copies the CLI into each guest with a file PUT. The CLI is static (`CGO_ENABLED=0`, `scripts/build.sh:21`): 11.5 MiB on amd64 and 10.6 MiB on arm64 with the probe in it, under the 16 MiB PUT cap (`internal/api/api.go:44`).
- `scripts/isolation-run.sh` already passes extra warmpoold flags (`:3-4`, `:11-13`). With `EGRESS=1` it also starts the test gateway with `scripts/gateway.sh`, and passes `-egress` to the check.
- `scripts/setup-host.sh` creates the user, the dirs and the loop image. For the private-address check it also adds one `/etc/hosts` line in warmpool's own Lima VM: `10.255.255.1 wp-private.test`.

## 5. Per-session identity and credentials

### 5.1 Three layers, each enforced by a different part

1. **The namespace (the kernel).** A connection can arrive only at the endpoint in its own guest's namespace. There is one guest per namespace, and the `network` check proves it on every run (`cmd/warmpool/isolation.go:169-192`).
2. **The relay (warmpoold).** An endpoint relays only to `<dir>/s/wp-<id>/...`, a path built from its own VM id, and only to a peer with the gateway's uid.
3. **The session socket (agent-gateway, G2).** On a session socket, only that session's key passes.

The kernel supplies the identity in layers 1 and 2. The key is not what authenticates a session; the endpoint is. Layer 3 adds a check of what the guest sends, and it turns key replay into a refusal with an alert.

### 5.2 Key lifecycle

- **Minted at the claim, never before.** A pool VM has no key and no gateway session.
- **Shaped like an Anthropic key, but no vendor accepts it.** Secret scanners flag it. It is the session's first canary, so a request or reply that carries it is blocked (agent-gateway's model).
- **Reaches the guest only through exec env,** plus whatever the session writes down itself.
- **Kept in warmpoold's memory,** so that warmpoold can re-add it after a gateway restart. warmpoold never logs it and never returns it from the API.
- **Revoked at Destroy.** After a gateway restart, the Registrar adds it again, unchanged.

### 5.3 Names

Gateway session names are `wp-<vm id>`, with the 12 hex digits that warmpoold already uses (`internal/vm/layout.go:139-143`). So the `session` field in the gateway's audit log joins warmpool's session ids. Tests that use a real gateway name their sessions `wpt-<id>`. The daemon's sync never revokes those.

### 5.4 Env for each exec

This env goes in front of the request's own env:

```
HTTPS_PROXY=http://wp:<key>@172.16.0.1:18151
https_proxy=http://wp:<key>@172.16.0.1:18151
NO_PROXY=172.16.0.1,127.0.0.1,localhost
no_proxy=172.16.0.1,127.0.0.1,localhost
ANTHROPIC_BASE_URL=http://172.16.0.1:18152/anthropic
ANTHROPIC_API_KEY=<key>
OPENAI_BASE_URL=http://172.16.0.1:18152/openai/v1
OPENAI_API_KEY=<key>
CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
DISABLE_UPDATES=1
```

Precedence, from lowest to highest: the agent's base env (`cmd/warmpool-agent/main.go:30-34`), then this env, then the request's env. `dedupEnv` keeps the last value of each key (`internal/agent/agent.go:266`, `:401-414`). So a client can override any of it, for example with `HTTPS_PROXY=` to opt one exec out.

These are the variables of agent-gateway's quickstart (`examples/docker/agent-entry.sh:6-8`), with the tap address in place of its loopback forwarders. Codex also needs its provider `base_url` (agent-gateway README.md:61-63). The client writes that file.

No agent change is needed, and nothing about egress is baked into a snapshot. Prewarm and the working-set recording send no env (`internal/vm/manager_linux.go:449`, `cmd/warmpoold/main_linux.go:187`).

### 5.5 What never enters a guest

- **The real keys.** They live only in the gateway's memory and its key files.
- **Another session's key.** Each key reaches only its own session's execs.
- **Any gateway or warmpoold state.**

A real key that a client itself puts into a guest is the client's choice, and it still does not work there. The gateway answers a real key used as a session key with 401 (agent-gateway `docs/wiki/Security-Model.md:54`). The proxy refuses the vendors' hosts (agent-gateway `internal/egress/proxy.go:106-109`).

## 6. Snapshots and the warm pool

| Moment | Endpoint | Key | Gateway session |
|---|---|---|---|
| Refill: restore, prewarm, wait in the pool | bound, not listening: a SYN gets a RST | none | none |
| Claim: Resume, Init, Arm | listening; relayed once the add is acked | minted | add queued |
| Session snapshot (`POST /snapshot`) | unchanged; tunnels stall while the VM is paused | in the template's memory and disk | unchanged |
| A session made from that template | its own, new | its own, new | its own, new |
| Destroy | closed before `removeJail` | revoked | revoked |

### 6.1 Pool VMs

A pooled VM exists before any client, so it has no identity. Code from a client's saved template can run inside a pool VM. With `-prewarm`, the warm-up commands run in that template's state (DECISIONS.md:113-123). With `-pool-running`, its processes run while the VM waits. Such code meets a closed port. No key exists yet. No tunnel can open before Init has reseeded the guest's CRNG (`internal/agent/sys_linux.go:38-60`), because `listen()` comes after Init.

### 6.2 Templates saved from a session

A template saved from session S holds S's key in its memory and disk (DECISIONS.md:64-66): in the env of S's processes, and in any file or history that S wrote. A session C made from that template has a new namespace, a new endpoint and a new key.

- S's key on C's endpoint reaches C's socket. There it gets `403 wrong_session` while S lives or its tombstone lasts, and 401 after that. Each attempt writes an alert record.
- C's processes resumed from the template keep S's env, and they fail until they are restarted. The README will say so.
- C's guest may hold TCP state for S's old connections to 172.16.0.1. C's namespace has no matching socket, so the next segment gets a RST and fails at once.

### 6.3 ARP after a restore

`ip tuntap add` gives tap0 a random MAC in every namespace, because the batch sets none (`internal/vm/manager_linux.go:189-190`). A template saved after its guest talked to 172.16.0.1 holds a neighbor entry for S's tap MAC. In a clone, tap0 drops frames sent to the old MAC until the guest's entry goes stale and its probes fail. In the worst case that takes about 50 s: up to 45 s of reachable time, then 5 s of delay and 3 s of probes. This is a hypothesis to measure (section 10.7).

The fix is to pin tap0's MAC in the same batch, as `GuestMAC` is already pinned (`internal/vm/layout.go:25`). The same MAC in every namespace is fine, as the same IP is. This fix lands first, alone (step 7 in section 11).

### 6.4 Tunnels across a snapshot

`POST /snapshot` pauses the VM, writes its state and resumes it (`internal/vm/manager_linux.go:537-557`). The tap and the namespace stay. The paused guest stops acknowledging, the host side retransmits, and the tunnel should continue after the resume. This is the issue's hypothesis, and section 9.3 tests it. vsock would reset these connections (`internal/service/service.go:500-503`).

### 6.5 Claim-path cost

Today's best warm path (`results/latency-v0.1/warm-best.json`, n = 50):

| Phase | p50 | p99 |
|---|---|---|
| ready to first exec | 44.1 ms | 91.2 ms |
| init | 13.0 ms | 40.7 ms |
| netns (at refill) | 5.3 ms | 13.5 ms |
| prewarm (at refill) | 506 ms | 1,320 ms |
| destroy | 9.3 ms | 33.3 ms |

What egress adds (expected):

| Where | Work | Expected |
|---|---|---|
| Refill, off the claim path | one OS thread, `setns`, two sockets bound | about 0.1 ms |
| Claim | 93 random bytes, two `listen()`, two `FileListener` calls (each a dup and an epoll add), two goroutines, the env strings, one queued add | 10-50 µs, with no round trip |
| Pool miss | both of the above, on a path of 218 ms p50 (README.md:70-72) | about 0.1 ms |
| A session's first connection | waits for the add's ack | under 2 ms |
| Destroy | `ep.Close()` and a queued revoke | about 0.1 ms |
| Each exec | about 0.8 KiB more JSON | negligible |

The add goes out while Create returns. On this path a client's first exec takes 26.5 ms p50 end to end, so in the common case the add is acked before any guest process can connect. The relay still holds a first connection until the ack, so a fast client cannot race it. The bench records the phases `egress-bind` and `egress` without changes, because it collects every phase name (`cmd/warmpool/main.go:130-141`).

## 7. Security analysis

### 7.1 Threat model

- The attacker is the guest: any code in it, whether a prompt steers it or not.
- warmpoold's API clients are trusted. The API is local-only and root-equivalent by design (DECISIONS.md:168-175).
- agent-gateway is trusted with the real keys. But it parses every guest request, so it is the part most exposed to attack. The design assumes it can be compromised, and limits what that gives an attacker (section 7.9).

### 7.2 A guest trying to reach another session

- **Its packets reach only its own namespace.** There is one guest per namespace. The `network` check shows that each guest reaches only its own 172.16.0.2:8080 and has only the host tap as a neighbor (`cmd/warmpool/isolation.go:169-192`, `results/isolation/2026-11-30-n8-final.txt:4`).
- **Its endpoint relays only to its own session's sockets** (layer 2). Each guest connection gets its own gateway connection.
- **Another session's key is refused.** On its own endpoint it gets `403 wrong_session` (G2), also when the key came from a saved template (section 6.2).
- **The proxy cannot reach another guest.** 172.16.0.0/12 is refused (agent-gateway `internal/egress/check.go:21`), and no guest address is routed in the host namespace anyway.
- **Shared resources have per-session caps,** in the relay (section 4.1) and in the gateway: requests, tunnels, body slots and denial records (G2-G4).
- **Residual:** three sessions acting together can hold all 6 body slots. Other sessions then get a fast, retryable `503 overloaded_error` (G4), not a 60 s stall.

### 7.3 A guest trying to reach the host

- **Ports in the namespace.** Only two TCP sockets listen there, both bound to 172.16.0.1. Anything else gets a RST. The tap answers ping, as today.
- **The relay runs as root.** It copies bytes and parses none. Its only output to a guest is fixed refusal bytes. warmpoold already decodes guest-made JSON as root in every agent reply (`internal/agentproto/proto.go:156-199`, with the caps in DECISIONS.md:340-353). That is a larger surface than the relay adds.
- **The confused deputy.** Root warmpoold dials paths in a directory that the gateway's uid owns. `connect(2)` follows symlinks, and root passes any socket mode.
  - The attack, without a check: code that runs as the gateway user, after a gateway bug for example, links `proxy.sock` to `/run/warmpool/warmpool.sock`. The guest's bytes then reach warmpoold's own API as root. `Host: localhost` passes the Host check (`internal/api/api.go:240-256`), and a request with no Origin passes `CrossOriginProtection` (`:173-177`). So the guest could exec in every session.
  - The fix: after every relay dial and every admin dial, warmpoold reads `SO_PEERCRED`. It requires the gateway's uid, which it looked up once at start and which is never 0. For a client, `SO_PEERCRED` reports the process that called `listen()`. A link to a root-owned socket therefore shows uid 0 and is refused.
  - Startup also refuses a gateway dir that the gateway uid does not own, or that others can write (section 4.4).
  - agentbox does not need this check. Its socket clients are unprivileged task uids, and its servers check them (agentbox `internal/broker/conn.go:50-56`). Here the client is root, so the client must check.
- **Through the proxy.** A CONNECT target must be a host name, not an IP (agent-gateway `internal/egress/check.go:140-144`, `internal/egress/dial.go:75-77`). Every answer for it must be public (`internal/egress/dial.go:94-99`). Loopback, private, link-local and ULA answers are refused. That keeps out warmpoold's optional API on 127.0.0.1:18150, the stand-ins, Lima's own 192.168.5.0/24, and the Mac behind it. The host's own public addresses are G5.
- **The model-API port** reaches only the gateway's model routes. Any other path gets a 404 there (agent-gateway `internal/gateway/gateway.go:102-107`).
- **vsock.** A guest connection to the host's CID 2 on port P goes to `<chroot>/v.sock_P`, where nothing listens. Egress does not change this.
- **A VMM escape.** Code that runs as the microVM's uid in the namespace reaches the same two ports, with the same session identity. It cannot reach the gateway's dir: it is chrooted, and the dir is 0700.

### 7.4 Metadata endpoints

The proxy refuses link-local 169.254.0.0/16, which holds 169.254.169.254 and the other cloud metadata and DNS services. It refuses AWS's IPv6 metadata address fd00:ec2::254 (in fc00::/7) and Alibaba's 100.100.100.200 (in 100.64.0.0/10). All of these ranges are in agent-gateway `internal/egress/check.go:21-24`. A CONNECT cannot name an IP literal. Azure's 168.63.129.16 is a public address, so G5's `deny_prefixes` lists it. The guest itself has no route to any of them.

### 7.5 DNS rebinding

- The guest has no DNS. The model API's base URL is an IP literal.
- The gateway resolves names in-process. It refuses a name if any answer is not public. It then dials only those answers, as IP literals, within one budget (agent-gateway `internal/egress/dial.go:59-61`, `:70-105`, `:118-141`). A name that rebinds after the check cannot move the dial.
- warmpoold's TCP API keeps its Host check against rebinding (`internal/api/api.go:240-256`). The guest cannot reach it anyway.

### 7.6 SNI and shared CDNs

- agent-gateway#36 is done (`7bd9083`). A tunnel's first ClientHello must name the CONNECT host, and so must a second one after a HelloRetryRequest. Encrypted ClientHello, plain HTTP and other protocols are refused (agent-gateway `internal/egress/proxy.go:153-199`). So a CDN that routes by SNI serves only the allowlisted name.
- Residual: a Host header for another site inside the TLS (domain fronting) stays invisible. Whether it works is the CDN's call.
- Residual: a tunnel cannot see HTTP methods, so an allowlisted host can receive writes as well as reads (agentbox `docs/wiki/Architecture.md:734-740`). Allowlist only hosts you trust for both, and avoid hosts on CDNs that allow fronting.

### 7.7 Secrets in saved templates

- A template saved from S holds S's key, S's data and S's TCP state.
- It never holds a real key, because none ever enters a guest.
- In a clone, S's key meets the clone's own socket and is refused (section 6.2). S's own endpoint is in S's namespace, which the clone cannot reach.
- A pool VM made from such a template has no key until its claim, and then it gets its own.
- Templates stay 0700 root (DECISIONS.md:64-66), so the gateway's uid cannot read them.

### 7.8 Exhausting what sessions share

- **The audit disk.** One keep-alive connection with no key wrote about 15.6 GB per hour (agent-gateway#28). The relay alone cannot bound this. The bound has four parts:
  1. G2 serves one request per connection, so each denial costs the guest a new connection.
  2. The relay's rate cap allows at most 32 new connections per second per session, with a burst of 64.
  3. G3 puts a token bucket on denial records per session socket, and its rotation caps the log's total size.
  4. The 1 GiB loop filesystem is a hard cap, inside the 30 GB rule (DECISIONS.md:11).

  If a write still fails, the gateway refuses with `503 audit_unavailable` (agent-gateway `internal/gateway/gateway.go:164-171`, `internal/egress/proxy.go:143-148`). Egress then stops, and sessions run on.
- **Body slots**: G4 (section 4.6).
- **warmpoold**: per-session and global caps, a bounded refusal pool, and no log line per refusal.
- **The gateway's CPU and memory**: its own cgroup. Its canary scan runs at about 24 MB/s, so a 32 MiB body costs about 1.4 s of CPU (agent-gateway STATUS.md:26-27, :31).
- **The kernel**: a backlog of 128 per port, and socket buffers within the host's `tcp_mem`.

### 7.9 A compromised gateway

- It can use the real keys, which it holds. It can read and change every session's model traffic, and it can refuse service.
- It cannot reach warmpoold's API or any other root socket (the peer check). It cannot hold a socket in any session namespace, because it has none. It cannot change a VM's lifetime. It cannot read jails or templates, which are 0700 root.

### 7.10 Residual risks

1. The relay bounds connections, not requests. The gateway bounds requests and records (G2-G4). Without those changes, one guest could fill the audit disk and stall other sessions' model calls. That is why warmpoold refuses a gateway that lacks them.
2. Colluding sessions can delay other sessions' model calls by the bounded slot wait.
3. Domain fronting, and writes to allowlisted hosts (section 7.6).
4. After a warmpoold crash, orphan sockets keep dead namespaces alive for about 100 s (section 4.5).
5. A gateway restart cuts every session's tunnels and streams (section 8).

## 8. Failure modes

| Failure | What sessions see | Recovery |
|---|---|---|
| The gateway is not running when warmpoold starts | Sessions start. Egress connections wait up to 2 s, then get `503 gateway_unavailable`. | The Registrar connects when the gateway is up (backoff from 50 ms to 2 s) and syncs. Egress then works without a session restart. |
| The gateway lacks a required feature | The same 503. `/v1/stats` names the missing feature. | Upgrade the gateway. |
| The gateway dir is wrong at start (owner, mode or symlink) | warmpoold exits at start. | Fix the dir that `scripts/setup-host.sh` makes. |
| A dial finds the wrong peer uid | That connection gets a 503. warmpoold logs `ALERT` (rate-limited) and counts it. | Investigate: someone swapped the sockets in the gateway user's dir. |
| The gateway restarts | Every relayed connection ends, so tunnels and model streams are cut for all sessions. New connections wait for the re-add, which takes milliseconds. | The Registrar re-adds every session with its key. A gateway config change, such as a new allowlist entry, needs a restart today, so this is also its cost. |
| The gateway hangs | Connections stall until the gateway's own timeouts. The relay's caps bound what a session holds. Admin calls time out after 2 s, and the Registrar reconnects. | Restart the gateway. |
| `Bind` fails at refill | The pool create fails, and the pool backs off (DECISIONS.md:96-99). No VM runs without its endpoint. | The next refill. |
| `Arm` fails at the claim | Create fails, and the VM is destroyed, as on an Init failure. | The client retries. |
| The gateway refuses an add | Connections get a 503 after 2 s, and warmpoold logs it. | This should not happen: keys are minted in the valid shape, and names are unique. |
| A revoke is lost (gateway down at Destroy) | Nothing, because the endpoint is already closed. | The next sync revokes the session. |
| warmpoold crashes | All VMs die (the reaper). Some sockets stay as orphans in dead namespaces for about 100 s. | Startup cleanup (`internal/vm/teardown.go:21-34`). The first sync revokes every `wp-*` session. |
| The audit disk is full | The gateway answers `503 audit_unavailable` to every allowed request. Sessions otherwise run. | G3's bounds and rotation prevent this under a flood. The loop filesystem protects the host's disk. Rotate the log or grow the filesystem. |
| The relay's caps are reached | `503 conns`, or accepts wait for a rate token. `/v1/stats` counts both. | None needed. |
| A snapshot with tunnels open | Tunnels stall during the pause, then continue. This is a hypothesis, tested in section 9.3. | None needed. |
| A session made from a template with old tunnels or env | Old connections get a RST. Processes with the old key get `403 wrong_session` or 401. | Restart those processes. The README will say so. |

## 9. Test plan

### 9.1 Unit tests

These run under `go test -race ./...` on macOS and Linux, without root.

`internal/egress`:

1. **Copy.** 1 MiB of random bytes each way arrives exactly. A client's half-close reaches the gateway side as EOF, and the reply still arrives.
2. **Close rules.** After the guest's EOF, the guest side sees a clean EOF. After an error on the gateway side, the guest side sees ECONNRESET. After `Close()`, no tracked socket and no relay goroutine remains.
3. **Caps.**
   - The 65th proxy connection of a session gets the exact 503 bytes, with `X-Warmpool-Denial: conns`.
   - The drain stops at 1 s or 1 MiB.
   - The 65th refusal in flight is closed with no answer.
   - With a fake clock, accepts past the rate wait for tokens.
4. **Ready gate.** No gateway dial happens before the ack. A connection waits for the ack, and after 2 s it gets `503 gateway_unavailable`.
5. **Peer check, with an injected peer function** (as agentbox's `Server.Peer`, `internal/broker/broker.go:83-84`). uid 0, and any uid but the gateway's, is refused, answered with a 503 and counted.
6. **Dir check.** A symlink, a dir owned by another uid, and a dir that group or others can write are all refused.
7. **Registrar, against a fake admin server.**
   - Calls keep their order.
   - A reconnect revokes unknown `wp-*` sessions, keeps `wpt-*` ones, and re-adds the wanted ones with the same keys.
   - Ready resets when the connection drops.
   - A `hello` without a required feature means no add.
   - A call that takes over 2 s causes a reconnect.
   - A reply over 64 KiB is an error.
8. **`Mint`.** 108 characters, with the prefix and the alphabet. agent-gateway's `canary.Valid` rules hold (test vectors copied from agent-gateway).
9. **`Env`.** The exact strings. Through the agent's `dedupEnv`, the base env loses to this env, and this env loses to the request's env.

`internal/service`:

10. `Arm` runs after Init and before the session is listed. An Arm error destroys the VM and fails Create. Exec puts the env first. A request just under `MaxArgs` by itself gets a 400 once the env is added. When `Arm` returns nil, the agent request is the same as today's.

`cmd/warmpoold`:

11. Startup refuses uid 0 and each kind of bad dir. With the flag off, no Registrar starts and `Bind` never runs.

### 9.2 Root-only Linux tests

These need root but no KVM. They run in CI's root job, which already runs the uffd tests.

12. **`Bind` in a scratch namespace** `wptest-eg-<rand>`, with a tap0 at 172.16.0.1/30. A connect from inside the namespace is refused before `Arm`, and accepted after it. Every descriptor has `FD_CLOEXEC`. After `Bind`, no thread of the test process is in the scratch namespace (`/proc/self/task/*/ns/net`).
13. **The peer check against real sockets.** A listener that uid 0 created at the expected path is refused. A listener that a child created after it switched to the configured gateway uid (65534 in the test) is accepted.
14. **Teardown in the scratch namespace.** Open a connection from inside the namespace, then call `Close()` and `ip netns del`. No descriptor refers to the namespace inode, and the orphan count does not move. 1,000 cycles show no growth in `/proc/net/sockstat`.

### 9.3 KVM integration tests

These run with `WARMPOOL_INTEGRATION=1`, in the Lima VM and in CI's `kvm` job. They use a fake gateway: Unix servers in the test process. Only the relay's `Peer` hook, which warmpoold never sets, lets it accept uid 0 as the gateway.

15. **Relay.** Restore, then `Arm`. `nc` in the guest reaches the fake gateway on both ports. 8 MiB each way arrive with the same SHA-256 on both sides. This is #6's "a test that reaches a stand-in from a guest".
16. **Closed before the claim.** `Restore`, then `Prewarm` with keepRunning, and no `Arm`. The guest's connect is refused in under 100 ms, and `ss -ltn` in the namespace lists nothing.
17. **Teardown.** The guest holds 8 connections open, then Destroy runs. The orphan count returns to its baseline within 2 s, and no descriptor refers to the namespace inode. 50 cycles show no growth. Then the same test with connections that the guest closes just before Destroy: the orphans are gone within 10 s.
18. **Snapshot.** A tunnel open across `Machine.Snapshot` keeps every byte. In a VM restored from that template, the old connection gets a RST, and the VM's own endpoint works.
19. **MAC (W1).** A template is saved right after a ping. A clone's first ping gets an answer within 100 ms.

### 9.4 Isolation check additions

`warmpool isolation -egress` runs these checks for every session. `EGRESS=1 scripts/isolation-run.sh` starts it. The test gateway uses fake keys, and `unsafe_test_hosts` maps `registry.test`, `other.test` and `api.test` to 127.0.0.1 (agent-gateway `internal/config/config.go:35-37`). Its allowlist is `registry.test:18153` and `wp-private.test:18153`.

1. **`egress-proxy`.** CONNECT `registry.test:18153`, then TLS for `registry.test`, returns the stand-in's token. Each of these gets a 403:
   - `other.test:18153`, which is not allowlisted;
   - `127.0.0.1:18153`, an IP literal;
   - `wp-private.test:18153`, which has a private answer from `/etc/hosts`;
   - `api.anthropic.com:443`, an LLM vendor;
   - TLS for `other.test` in a tunnel to `registry.test` (`sni_mismatch`).
2. **`egress-api`.** A model call with the session's key returns 200 from the stand-in. On every request the stand-in saw the injected fake key, and never a placeholder.
3. **`egress-identity`.**
   - Session i's endpoint refuses session i+1's key with `403 wrong_session`, on both ports. The audit log holds the alert records.
   - Session 0 is saved as a template, and a session T is made from it. Inside T, session 0's key, read from a file and from a resumed process's environ, is refused. T's own key works.
   - A tunnel that session 0 held across the snapshot gets a RST in T.
4. **`network`** (an existing check) is unchanged with egress on. It still reads `escape=blocked,ping-blocked neigh=172.16.0.1` (`results/isolation/2026-11-30-n8-final.txt:4`).
5. **`listeners`.**
   - In the host namespace, warmpoold's only TCP listener is its optional 127.0.0.1 one.
   - In each session namespace, exactly 172.16.0.1:18151 and 172.16.0.1:18152 listen.
   - In each pool VM's namespace, nothing listens.
6. **`egress-floods`.** For 5 s, session 0 sends `GET /x` as fast as it can, and opens CONNECTs to an unlisted host. The audit log grows by at most 64 KiB, and warmpoold's log by at most 4 KiB. A model call from session 1 during the flood returns 200 within 1 s.
7. **`egress-body-slots`.**
   - Session 0 holds 2 trickle bodies, at 1 byte per second. Session 1's small model call returns 200 within 1 s.
   - Then sessions 0-2 hold 2 bodies each. Within 6 s, session 3's call gets either a 200, or `503 overloaded_error` with `x-should-retry: true`. agent-gateway waits 5 s for a body slot, so 3 s, as this said first, could never pass. It never waits 60 s.
8. **`teardown-sockets`** runs after the existing `teardown` check, with tunnels open at Destroy.
   - The orphan count in `/proc/net/sockstat` is back to its pre-run value (±2 for unrelated traffic) within 5 s.
   - No thread or descriptor of any process refers to a destroyed session's namespace inode. The check reads those inodes before Destroy, as `hostChecks` does (`cmd/warmpool/isolation.go:325`).
   - No socket of warmpoold or of the gateway is in such a namespace. The gateway's pid comes from `SO_PEERCRED` on the admin socket.
   - Within 2 s, the gateway's `session.list` names no destroyed session, and its `s/` dir holds no socket for one.

With egress off, the run passes exactly as today, and `listeners` finds no listener inside any session namespace.

## 10. Measurement plan

All runs follow the shared-host rule:

- stand-ins on 127.0.0.1:18153-18154 only, and fake keys;
- no probe leaves the Lima VM;
- a run starts only with at least 25% of the Mac's memory free;
- the load is recorded before and after each run (DECISIONS.md:227-233).

Results go to `results/ab-egress-<date>/`, with each script next to its data.

### 10.1 Claim path, egress off and on

- **Three arms.** A: warmpoold from before step 9 (W3). B: the new binary with egress off. C: the new binary with egress on and the test gateway running.
- **Two configurations.** `warm-best` (`-prefetch -prewarm -pool-running -refill-delay 500ms`), and `restore-uffd-ws` (a pool miss).
- **Method.** Interleaved chunks of 10, with the arms rotating within each round, as in `results/ab-prewarm-2026-11-30/run.sh`. One template for every chunk (DECISIONS.md:257-270). n = 100 per arm and configuration.
- **Report.** Ready to first exec (p50, p90, p99), create, destroy, and the phases `egress-bind` and `egress`.
- **Pass.**
  - B matches A within noise.
  - C's `egress` phase has a p99 under 1 ms.
  - The 95% bootstrap interval of C minus B at p50 either contains 0 or stays under 2 ms.
- **Measured** (W6, x86_64 nested KVM in CI, `results/ab-egress-2026-12-01/`): fails on one condition. `warm-best` passes all three: B − A = +0.013 ms [−0.093, +0.092], an `egress` p99 of 0.058 ms, and C − B = +0.432 ms [+0.367, +0.546]. `restore-uffd-ws` passes two (B − A = −0.118 ms [−0.980, +0.544], an `egress` p99 of 0.170 ms), but C − B = +1.155 ms [+0.397, +2.159] goes over 2 ms.

### 10.2 First use

Measure the time from Create to the first model call through the relay, with a stand-in that answers at once. Also read the Ready waits from `/v1/stats`. Expected: no wait in over 99% of sessions, and no wait over 5 ms.

**Measured** (W6, `results/ab-egress-2026-12-01/`): 0 ready waits in 100 sessions. The time to the first answer was not measured: only 8 of the 100 first calls got an answer, most likely because the bench's busybox `nc` half-closed after the request.

### 10.3 Tunnel throughput and its CPU cost

- The guest downloads 1 GiB from the TLS stand-in through the proxy, and `egress-probe` reports MB/s. Run with 1, 4 and 8 sessions at once.
- Two baselines:
  - the tap plus the relay: the KVM test's relay to a Unix sink, with no gateway;
  - the gateway alone: the same stand-in, fetched through a session socket from the host.
- CPU seconds per GiB for warmpoold, the gateway and Firecracker, from `/proc/<pid>/stat`.
- Expected: the relay adds under 10% to the time of the tap plus the gateway. Nested numbers are upper bounds.
- **Measured** (W6, `results/ab-egress-2026-12-01/`): 722, 1,010 and 970 MB/s through the relay and the gateway with 1, 4 and 8 sessions, against 1,102, 2,339 and 2,355 MB/s from the host straight to the gateway. The relay used 0.42-0.46 CPU s per GiB, and Firecracker 1.8-2.7. The tap-plus-relay baseline measured the guest's `nc` (88-253 MB/s), so the 10% comparison has no valid baseline yet.

### 10.4 Small-request overhead

Send 1,000 model calls with a tiny body. Compare the guest's round trip through the relay with the same call sent from the host straight to the session socket. Expected: 0.1-0.3 ms added under nesting. The gateway itself adds about 0.1 ms per small request (agent-gateway STATUS.md:26-27).

**Measured** (W6, `results/ab-egress-2026-12-01/`): +0.853 ms at p50 [+0.826, +0.881], with 2.090 ms from the guest and 1.238 ms from the host.

### 10.5 Memory

The RSS of warmpoold and of the gateway with 0, 100 and 500 idle tunnels.

**Measured** (W6, `results/ab-egress-2026-12-01/`): warmpoold 724,364 KiB with no tunnel (most likely its uffd handlers' template mappings), +31.8 MiB with 100 tunnels and +86.9 MiB with 500; the gateway 16,216 KiB, +2.5 MiB and +20.5 MiB.

### 10.6 Snapshot with a tunnel open

How long the tunnel stalls, compared with how long the VM was paused.

**Measured** (W6, `results/ab-egress-2026-12-01/`): over 5 snapshots, the tunnel stalled 1,006-2,577 ms for pauses of 1,005-2,574 ms as the guest saw them, and the stream went on after each.

### 10.7 ARP, before and after W1

The first ping in 20 clones of a template saved right after a ping, on the old code and on W1.

**Measured** (W6, `results/ab-egress-2026-12-01/`): on the old code, 0 of 20 clones got an answer to the first ping, and each got one after 30.1-30.2 s. On W1, 20 of 20 got one at once.

## 11. Rollout

Each step is one PR, with its own done-when. Steps 2-6 are in agent-gateway. Steps 7 and 8 need nothing from agent-gateway. Step 9 can also merge before steps 2-6, because warmpoold refuses a gateway without the features. Step 11 needs steps 2-6.

1. **W0: decide.** This document, plus DECISIONS.md entries:
   - the tap rather than vsock;
   - agent-gateway beside warmpoold, with warmpoold holding no real key;
   - the listener-rule text of section 3.3;
   - the list of prerequisites.

   Done when: merged, and #6's first box is ticked.
2. **G1 = agent-gateway#15, amended.** Done when: the tests in section 4.6 pass in agent-gateway's CI, and `hello` lists `admin`.
3. **G2: per-session sockets.** Done when: the `wrong_session`, revoke and peer tests pass, and `hello` lists `session_sockets`.
4. **G3 = agent-gateway#28, plus rotation.** Done when: `TestDenyFloodBounded` and the rotation test pass, and `hello` lists `deny_bounds`.
5. **G4 = agent-gateway#29.** Done when: `TestCrossSessionBodySlots` passes, and `hello` lists `body_shares`.
6. **G5: own addresses and denied prefixes.** Done when: its tests pass, and `hello` lists `own_addrs`.
7. **W1: pin tap0's MAC.** About 5 lines, plus test 19. Done when: `scripts/isolation-run.sh` passes unchanged and test 19 passes. The stall that test 19 records on the old code is kept under `results/`.
8. **W2: `internal/egress`.** About 450 lines, with tests 1-9 and 12-14. Nothing calls it yet. Done when: `go test -race ./...` passes on macOS and Linux, and the root-only tests pass in CI.
9. **W3: wiring behind `-egress-gateway`** in `internal/vm`, `internal/service`, `cmd/warmpoold` and `/v1/stats`. About 200 lines, with tests 10-11. Done when:
   - with the flag off, `scripts/isolation-run.sh` passes as today, and a short A/B (arms A and B, `warm-best`, n = 50) shows no change;
   - with the flag on and a gateway that lacks a feature, no session is added and relays answer 503.
10. **W4: KVM integration tests 15-18.** Done when: they pass in the Lima VM and in CI's `kvm` job.
11. **W5: ops and the isolation additions:** `scripts/setup-host.sh`, `scripts/gateway.sh`, the stand-ins, `egress-probe`, `-egress` and `EGRESS=1`. Done when: `EGRESS=1 scripts/isolation-run.sh results/isolation/<date>-egress 8` passes every check, the plain run passes as today, and both results are committed.
12. **W6: measure and document.** Done when:
    - section 10's results are in `results/ab-egress-<date>/`;
    - README's isolation and per-session text (README.md:81-88, :154-159) says what a session can reach, and what does not work: DNS, UDP, plain HTTP, programs that ignore `HTTPS_PROXY`, and domain fronting;
    - STATUS.md is updated, and #6 is closed.

## 12. Changes from the reviewed draft

1. **The relay was said to bound agent-gateway#28 and #29. It does not:** it counts connections, not requests or body slots. Both issues are now hard prerequisites (G3, G4), and warmpoold enforces them through `hello`. G2 adds one request per connection. The audit log gets rotation and its own 1 GiB filesystem. Two isolation probes were added (`egress-floods`, `egress-body-slots`).
2. **Root warmpoold dialed gateway-owned paths without checking who answered.** Every relay dial and admin dial now checks `SO_PEERCRED` against the gateway uid. Startup checks the gateway dir. A root-only test uses a listener owned by uid 0.
3. **`ep.Close` sent FINs into a dead tap, so orphan sockets kept namespaces alive for about 100 s.** Guest-side closes are now abortive unless the guest's FIN has arrived. `teardown-sockets` counts orphans, and its probes keep tunnels open through Destroy.
4. **The residual-risk text claimed the relay bounds #28.** Section 7.10 now states what bounds what.
5. **Other changes:**
   - #36 has landed (`7bd9083`), so the SNI check is no longer a prerequisite.
   - G5 (own addresses and denied prefixes) is new.
   - The relay's proxy cap now matches the gateway's per-session tunnel cap, which warmpool's config raises to 64.
   - Destroy no longer waits for the revoke's ack.
   - warmpoold no longer logs one line per refusal.
   - The stale-ARP stall is now described as up to about 50 s, to be measured.
6. **Found while building W2 (#35): the Bind thread must switch back.** The reviewed text had the Bind thread lock itself and never unlock, so that Go would end it. Go parks the process's main thread instead of ending it. In the Lima VM, 1 in 5 `-race` runs of the root-only test left a thread in the session's netns: the test's own netns helper had run on the main thread. `internal/egress` now switches the thread back to the host netns and then unlocks it (sections 4.1 and 4.5).
