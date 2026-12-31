# On-demand connection tests

[README](../README.md) · [Protocol](protocol.md) · [Architecture](architecture.md) · [Testing](testing.md)

Test this orchestrator's connection to a worker:

```sh
control speedtest SER5
```

Test directly between two workers:

```sh
control speedtest SER5 --from est-vps
control speedtest SER5 --from est-vps --size 64 --samples 20 --json
```

`--from` selects the initiating worker. Without it, the initiating endpoint is the CLI/MCP process on this orchestrator, with no local node required. Upload means source to target; download means target to source. Worker-to-worker test payloads never pass through the orchestrator. Both paths use Control's normal pinned TLS and bulk-lane WebRTC connection, with gateway relay fallback. The result identifies the transport of the measured stream, rather than inferring it from other connections.

Results also identify the selected route as `direct`, `turn`, `gateway-relay`, or `unknown`. WebRTC can carry traffic through TURN, so `transport: "webrtc"` alone does not prove a direct path. JSON `route` includes local/remote candidate types and protocol when available, never addresses or credentials. CLI output prints the route separately; older nodes may omit it.

## Measurements

- Setup time includes opening the bulk stream and the destination's acknowledgement. It can reuse an existing session; this is not necessarily a cold ICE/TLS handshake.
- RTT is a warmed eight-byte echo on that stream. Results include minimum, mean, maximum, and sample count. Jitter is the mean absolute difference between successive RTT samples, or zero for one sample.
- Throughput is sequential, first upload then download. Each direction streams synthetic bytes and verifies SHA-256. Mbps uses decimal megabits per second. Upload timing includes the receiver's verification acknowledgement; download timing includes receiving and verifying its checksum.

The default is 16 MiB per direction and ten RTT samples. `--size` accepts 1..256 MiB per direction; `--samples` accepts 1..100. `--timeout` sets an overall deadline from one second to two minutes, default two minutes. JSON includes endpoint names and IDs, using the fleet's routing name for a worker source even when its installation profile has an older configured name, transport, start time, setup milliseconds, latency milliseconds, and transferred bytes, seconds, and Mbps for each direction.

This measures Control's application throughput, including encryption, flow control, hashing, host load, and any relay bottleneck. It is not an internet speed test, raw link capacity, packet-loss measurement, or simultaneous full-duplex benchmark. A small payload may not saturate a high-bandwidth, high-latency path. Increase `--size` when needed. A Linux receiver whose UDP buffers stay at the kernel default can lose bursts and hold a long path far below its TCP throughput; see [stream limits](streaming.md). Tests consume bandwidth and can compete with real work; they never run during dashboard polling or resource sampling.

## Authority and lifetime

Use an account login and default client routing. Explicit `--api` or `CONTROL_API` is rejected, rather than reporting a local node's path as this orchestrator's connection. Both selected workers must be online, enabled, and policy-acknowledged. Restricted destinations need `connection.open`; worker-to-worker sources also need `connection.test`. Both workers must support this test protocol, and the destination must support instruction-bound delegation.

The client authorizes one exact `connection.open` instruction at the destination for the selected source worker. It carries that grant only through `connection.test` and revokes it after the call, using a bounded best-effort cleanup. There is no ambient worker permission or nested delegated test coordination. A failed cleanup can leave a grant until normal expiry or restart, but a used grant cannot run a second test.

Each node permits at most two concurrent diagnostic streams or initiating tests. Tests hold normal work admission and block managed updates while active. Receiving traffic appears as a `connection.open` transfer in authorized activity snapshots; source coordination appears as a `connection.test` operation. Cancellation, disconnect, revocation, timeout, or node shutdown terminates the stream. Tests are synchronous, not durable tasks, and are never retried automatically. Synthetic payloads use bounded buffers and leave no files or artifacts.

## MCP and JSON operations

`control_speedtest` accepts required `node`, optional `from`, `bytes`, and `samples`. `bytes` is 1..268435456 per direction, default 16777216. `samples` is 1..100, default ten. The overall deadline is at most two minutes and honors earlier request cancellation.

For worker-to-worker calls, the shared client also prepares delegation for:

```sh
control call est-vps connection.test '{"target":"SER5","bytes":16777216,"samples":10}'
```

`node.describe.connectionTest` advertises protocol `connection-test-v1`, methods `connection.test` and `connection.open`, and the byte, sample, and lifetime limits. `connection.test` takes `target`, `bytes`, and `samples`; it is a JSON node operation, not a provider or task capability. `connection.open` is peer-only streaming, not a JSON call or local HTTP proxy. Its request includes the protocol plus byte/sample options. After a framed protocol acknowledgement, peers exchange one warm-up echo and the requested samples, upload bytes plus a SHA-256 trailer, a framed verification receipt, a one-byte download marker, download bytes plus a SHA-256 trailer, and framed verification receipts in both directions. Bulk bytes never enter control frames. Unsupported peers fail without replaying a test or falling back to older authorization rules.

## Diagnose a connection

`control doctor` answers "why can't I reach this machine" or "why is this slow" in one read-only report:

```sh
control doctor               # this client, the gateway, and one line per fleet machine
control doctor SER5          # adds peer-session, concurrency and diagnostics checks for one machine
control doctor SER5 --json
```

Each check reports `ok`, `warning`, `failed` or `skipped` with a reason, plus a hint naming the command or document to use next. The report is ordered:

| Check | What it reads |
| --- | --- |
| `login` | Whether a gateway URL and credential are configured, where the credential came from (`--token`, an environment variable, the saved login, or this host's node profile) and its role. The key is never printed |
| `gateway` | `/v1/auth` reachability and authentication, the gateway version from `/v1/status`, its protocol epoch, and whether it supports instruction-bound delegation |
| `version` | This client against the gateway version and the fleet's selected release from `/v1/updates`. Development builds are not compared. When this host has a node profile, also whether this binary's node protocol range includes the gateway's epoch |
| `clock` | The offset between this host and the gateway's `/v1/status` `observedAt`, measured against the request midpoint and reported with its round-trip uncertainty |
| `local-node` | Whether this host's node API answers `node.describe`. No local node is normal: the client works standalone |
| `environment` | `HTTPS_PROXY`/`HTTP_PROXY` and `NO_PROXY` as they apply to the gateway URL, an explicit profile gateway proxy, and a plain-HTTP gateway URL on a non-loopback host. Proxy credentials are never printed |
| `fleet`, `machine:NAME` | Without NODE: one line per machine from owner-visible `/v1/status` only (online, disabled, policy pending, update state, version against the gateway). No peer session is opened |
| `machine` | With NODE: registration, online state and last-seen time, disabled, `controlPending`, managed update state, an active lease, and a wake sender for keys that can run work. Re-enable hints name `control machines enable` only for keys that manage the fleet |
| `machine-version` | Worker version against the gateway, the fleet release and this client; OS/architecture; gateway protocol support; instruction-bound delegation support |
| `peer-session` | Opens this client's peer session with `node.describe` and reports each lane's route (`direct`, `turn` or `gateway relay`) from `control session` data. Relay is a warning unless the profile is relay-only |
| `concurrency` | `limit`/`inUse`/`queued` for each pool from `node.describe`. Saturation is a warning, not a fault |
| `diagnostics` | `diagnostics.get`: pending task cleanup, artifact budget pressure, MCP sessions starting, and cumulative transport counters since node start |

Exit status is 1 when any check failed. Warnings and skipped checks do not fail. `--timeout` (default 30s, at most 10m) bounds the whole run and `--check-timeout` (default 10s) bounds each check. Independent gateway and local reads run concurrently; a check that does not answer in time is reported as timed out and never holds the command.

`--json` prints a stable object:

```json
{
  "node": "SER5",
  "checks": [{"check": "clock", "status": "warning", "detail": "...", "hint": "..."}],
  "summary": {"status": "warning", "ok": 9, "warning": 1, "failed": 0, "skipped": 1}
}
```

`node` is empty without NODE. Every check always has `check`, `status`, `detail` and `hint`; `hint` is empty when there is nothing to do. `summary.status` is `failed` if any check failed, otherwise `warning` if any warned, otherwise `ok`. Machine lines use the check name `machine:NAME`.

The clock check warns above 10 seconds and fails at 30 seconds of offset beyond the measurement uncertainty. Remote secret writes and gateway secret-management requests carry 30-second expiries and are refused when they claim more than a minute, so 30 seconds breaks them outright; a third of that leaves room for transit and the worker's own offset. Delegation and artifact grants also carry absolute expiries.

### Read-only and role-scoped

Doctor starts no task, requests no grant or lease, writes no worker file, sends no wake packet, runs no connection test, and retries nothing. Its gateway requests are `GET /v1/auth`, `/v1/status`, `/v1/updates` and, with NODE, `/v1/nodes`. With NODE it also opens the account client's peer session like any remote command, which loads this client's owner identity, and sends only `node.describe` and `diagnostics.get`. Use `control speedtest NODE` to measure throughput; it moves test data and authorizes one `connection.open` grant, so doctor never runs it.

Instruction-only destinations, such as Hybrid System companions, need an exact grant for `diagnostics.get`. Doctor never requests one: it reports that check as skipped and names `control diagnostics NAME`, which authorizes that single read explicitly. Discovery and the peer route are still checked.

A common key runs what that role can: the gateway, version, clock and fleet checks, and peer discovery. `diagnostics.get` needs execution authority, so its refusal is reported as `skipped: not permitted`, not as a failure. A redeemed installation key cannot open client sessions, so the peer-session check fails with that reason. Without a credential, only the local checks run and every gateway and machine check is skipped. Hints follow [role-scoped help](updates.md#common-keys-and-hidden-administration-help): fleet-management commands appear only for account keys and rollout administration only for the superuser.

Doctor composes existing reads, so its limits are theirs. `diagnostics.get` reports how many MCP sessions are starting, not why a server failed to start. Transport counters are cumulative since the worker started, not a recent window. Owner health such as leases is visible to account keys only. There is no MCP tool; agents run the CLI.

## Check the machine itself

Doctor checks Control, not the operating system. To look for blocked kernel tasks and a pending restart on a Linux worker, ask for it:

```sh
control diagnostics ubuntu --health
```

MCP `control_diagnostics` takes `health: true`. The result has a `machineHealth` object:

```json
{
  "checkedAt": "2026-12-31T17:40:00Z",
  "blockedTasks": {
    "state": "observed", "threads": 1148, "blocked": 16, "blockedThroughout": 16,
    "sampleMillis": 3000, "hungTaskDetections": 36060, "load1": 16.07
  },
  "pendingRestart": {
    "state": "marker-present", "markedAt": "2026-12-29T06:49:00Z",
    "packages": ["libc6", "linux-base", "linux-image-7.3.0-23-generic"]
  },
  "hints": ["kernel-tasks-stuck-unconfirmed", "load-from-blocked-tasks-unconfirmed", "restart-needed-unconfirmed"]
}
```

Everything outside of `hints` is a reading:

| Field | Meaning |
| --- | --- |
| `blocked` | Threads in uninterruptible sleep, kernel state `D`, at the first look. A few are normal, because every disk access can cause one |
| `blockedThroughout` | Those that did not run at all between two looks, `sampleMillis` apart. The kernel's context switch counters prove this. Without blocked threads there is no second look, and the answer is immediate |
| `hungTaskDetections` | The kernel's own count since boot. It counts a task again at each check and includes tasks that have recovered, so it is not a number of tasks. Kernels without this counter omit it |
| `partial` | Why threads can be missing: `restricted-process-view` in a container or with `hidepid`, `thread-limit` at 65536 threads, `time-limit` after 4 seconds |
| `pendingRestart.state` | `marker-present` if a Debian or Ubuntu package asked for a restart since boot, otherwise `no-marker`. Other distributions report `unsupported` |

`hints` are possible explanations that Control cannot confirm:

| Hint | Given when | Could also be |
| --- | --- | --- |
| `kernel-tasks-stuck-unconfirmed` | Threads were blocked throughout, and the kernel has detected hung tasks since boot | An old, unrelated detection and a slow disk now |
| `blocked-tasks-waiting-for-io-unconfirmed` | Threads were blocked throughout, without a known detection | The start of a hang, or a driver that waits in this state by design |
| `load-from-blocked-tasks-unconfirmed` | The blocked threads are at least half of the load average | A short overlap, since the average covers a minute |
| `restart-needed-unconfirmed` | The restart marker is present | A package that asks for a restart although only a service needs one |

`no-marker` does not prove that no restart is needed. Only packages with a hook create the marker, and some minimal systems have none of them. A state of `unknown` or `unsupported`, and a missing count, are not zero. macOS and Windows workers report `unsupported`. Older workers ignore the request and return no `machineHealth`.

The check runs only on request, reads `/proc`, `/run` and `/etc/debian_version`, and starts no program. It repairs nothing and never restarts anything. Results contain no process names, process IDs or paths. Package names are included. Requests that arrive during a check share its result. It needs the same permission as the rest of `diagnostics.get`.

## Explain a lost session

When a peer session ends under active streams, their readers get `peer session closed: CAUSE`. The node counts these by cause since it started. `control diagnostics NODE` returns the counts as `transport.sessionCloses`, and `control doctor NODE` includes them.

| Cause | Meaning |
| --- | --- |
| `relay-queue-full` | The gateway's queue for the receiver was full. Expect this only with a peer or gateway that does not support relay windows |
| `receive-queue-full` | One side received data faster than it could process it |
| `keepalive-timeout`, `stream-open-timeout` | The path stopped carrying data, or was too slow to do so in time |
| `ice-disconnected` | The direct WebRTC path was lost |
| `gateway-lost` | The gateway connection carrying a relay session was lost |
| `relay-refused` | The gateway was in maintenance or at its session limit |
| `network-changed` | This machine moved to another network |
| `peer-offline`, `remote-closed` | The other side disconnected from the gateway or closed the session. Common when a machine or a client exits |

Counts for the last two rows are usually harmless. Older peers send no cause, so their closes appear as `remote-closed`.

## Explain a relay fallback

Each node keeps in-memory evidence of its recent direct WebRTC setups, as offerer and answerer. Read it from the machine whose sessions use the relay, then from its peer:

```sh
control diagnostics mac2020                   # latest attempt per peer
control diagnostics mac2020 --peer mac2018    # retained attempts with candidates, pairs, sockets and checks
control diagnostics mac2018 --peer mac2020    # the other side of the same setups
```

MCP `control_diagnostics` accepts the same `peer`. The peer may be a name, an ID or an ID prefix of at least 8 characters. Sessions in `node.describe` `view: "full"` and `diagnostics.get` add `peerName` and, on relay sessions, a compact `lastDirect`.

An attempt reports its `role`, `trigger` (`initial`, `refresh` for the background re-probe of a relay session, or `incoming`), the furthest `stage` it reached, and a `failure` class:

| Stage | Reached when |
| --- | --- |
| `offer` | The offer was created (offerer) or the remote offer applied (answerer) |
| `gathered` | Complete-SDP gathering finished. Trickle setups skip it |
| `signaled` | The offer or answer was sent through the gateway |
| `answered` | The offerer applied the answer |
| `checking`, `ice-connected` | ICE connectivity checks started, and a pair succeeded |
| `connected` | DTLS completed |
| `channel-open`, `tls`, `established` | The data channel opened, pinned TLS completed, and the session was registered |

Failure classes are `direct-timeout` (the offerer's five-second direct setup deadline), `setup-deadline` (the answerer's 20-second bound), `remote-closed` (the other side or the gateway closed the setup, usually because the offerer gave up), `ice-failed`, `sdp`, `signaling`, `gathering-aborted`, `tls`, `canceled`, `network-changed`, `limit` and `local`.

`pairs` totals Pion's candidate-pair counters: checks sent, replies received, checks received and replies sent. Pion counts a received check only after it passes the username, integrity and role checks. `sockets` lists the matched local UDP sockets with open and close times, packet counters by kind (peer checks, STUN server bindings, TURN, DTLS and other), write errors, and the first DTLS packet in each direction. `checks` pairs each peer check with its reply on the same socket by transaction fingerprint, the first four bytes of SHA-256 over the STUN transaction ID in hex. Verdicts are `answered`, `unanswered`, `no-response`, `role-conflict`, `error-response`, `reply-write-failed` and `write-failed`.

`signals` are deterministic observations, not a diagnosis:

| Signal | Observation |
| --- | --- |
| `inbound-checks-absent` | The setup failed, no peer check reached any reported socket, and Pion counted none. Compare the peer's `outbound-checks-unanswered`: checks were sent but did not arrive, such as a firewall, tunnel or NAT dropping inbound UDP |
| `inbound-checks-unanswered` | Checks were read but not answered |
| `inbound-rejected-before-selection` | As above, and Pion counted no received check. It discarded them before pair selection, for a wrong username, broken integrity, a decode failure or a closed agent. The exact reason needs an ICE hook; see [D208](decisions.md#d208-payload-free-direct-setup-evidence-without-forking-pion) |
| `outbound-checks-unanswered` | This side sent checks and received no replies |
| `check-write-failed`, `socket-write-errors` | A check or reply was not sent. Pion hides these errors; the socket layer sees them |
| `on-link-sends-refused` | The setup failed and the operating system refused the sends to the peer's on-link candidates: every pair whose remote candidate is inside a local subnet and that sent checks received no reply, and all but at most one of its checks failed locally. Replies to arriving checks are not counted: on macOS they get through, and so does one check per pair at times. Pairs whose destination is beyond the per-socket failure bound never count as refused. The signal records the refusal, not why it happened |
| `role-conflict` | A 487 error response was exchanged |
| `dtls-not-started`, `dtls-unanswered` | A pair succeeded but DTLS never started, or got no answer |
| `local-reflexive-missing`, `remote-reflexive-missing` | STUN servers are configured, but this side or the peer gathered no server-reflexive or relay candidate |
| `mapped-address-varies` | Local server-reflexive candidates of one family have more than one public address: split routing or several NAT exits |
| `tunnel-interface-candidates`, `tunnel-only-candidates` | Some, or all, routable host candidates are on tunnel interfaces. Link-local-only tunnels, such as the `utun` interfaces macOS always creates, are ignored |
| `no-local-candidates`, `no-remote-candidates`, `no-candidate-pairs`, `stats-unavailable` | Missing candidate evidence, or no snapshot within 250 ms |

`hints` name possible causes that fit the signals on this platform. Control cannot confirm them. `macos-local-network-permission-unconfirmed` accompanies `on-link-sends-refused` on macOS: macOS 15 and later refuse local-network sends from processes without Local Network permission, often with `host-unreachable`, and the system log may not record it. Confirm it in System Settings → Privacy & Security → Local Network before acting on it. Failure log lines carry hints as `unconfirmedHints`. Pairs add `remoteOnLink`.

Interface kinds are `loopback`, `tunnel`, `virtual`, `standard` and `any`. `tunnel` covers point-to-point interfaces and common VPN and overlay names, including WireGuard, Wintun, TAP, OpenVPN, Tailscale and ZeroTier adapters, which Windows reports as ordinary adapters. Address classes such as `private`, `cgnat`, `ula`, `link-local` and `global` replace addresses.

Pion reports a failed send of an ICE check, reply or data packet as successful and keeps checking, so socket telemetry is the only record of these failures. A failed STUN server binding instead ends that gathering attempt, leaving no server-reflexive candidate from that socket. Each socket lists up to 8 failing destinations under `writeFailures`, most frequent first, and counts the rest in `writeFailuresOmitted`. A destination is reported only by family, address class and port. `onLink` says whether it was inside a local interface's subnet when the send failed, and `onLinkInterface` names that interface when exactly one matches. Unzoned IPv6 link-local destinations usually match every interface. Point-to-point tunnel addresses define no subnet. `kind` is `peer`, `server`, `turn`, `dtls` or `other`. Each entry in `pairList` adds `writeErrors` and `lastWriteError` for sends from its local socket to its remote candidate. `stunSockets.writeFailurePaths` aggregates failures node-wide by local socket path, destination class, `onLink`, kind and error, for at most 32 paths plus `writeFailurePathsOmitted`. The error class comes from the operating system. Neither field establishes the network cause: `host-unreachable` can come from a missing route, an unresolved on-link neighbour, a firewall or a scope mismatch, among others.

Gathering skips candidates that cannot reach a Control peer. IPv6 link-local addresses are withheld, because Pion pairs them with peers' global and ULA addresses, where every send fails, and Control signals no zones that would make link-local pairs usable. Apple AWDL and LLW peer-to-peer Wi-Fi interfaces are withheld entirely. IPv4 link-local addresses stay, for direct cables. Without a global IPv6 address on an up, non-loopback, non-AWDL interface, IPv6 STUN and TURN lookups are refused, so no IPv6 server binding is sent. Global IPv6 on a tunnel counts. This filtering lives in Control's network layer, not Pion's interface and IP filters. Pion's filters would switch server-reflexive gathering from one wildcard socket per family to address-bound sockets, which on some hosts cannot reach the router's public address. `stunSockets.candidateFilter` reports `excludedInterfaces`, `excludedLinkLocalIPv6` and `globalIPv6` from the latest interface snapshot, and the cumulative `ipv6GatheringSkipped`.

For a CLI call, `control --debug call …` logs the first failed WebRTC UDP send to stderr and at most one more per 10 minutes. A failed send on one path can occur even when the call succeeds. Diagnostics count failed sends at any log level.

`stunSockets.gathering` reports, node-wide, how many sockets sent STUN server bindings from each local path (family, address class, interface and kind), and whether a server answered. `writeFailed` counts sockets whose bindings never left the socket. Split-tunnel VPNs show up here: answered bindings on `en0` and unanswered ones on `utun4` mean the tunnel drops UDP to the STUN server, so candidates from that path cannot be server-reflexive. `stunSockets` also counts open, retained and untracked sockets and write-error classes.

Read both sides before capturing packets. For example, if the offerer's checks get no replies and the answerer shows `inbound-checks-absent`, the checks never reached the answerer's socket. If the answerer shows `inbound-rejected-before-selection`, they arrived and Pion discarded them. If it shows `check-write-failed`, the reply could not be sent. A header-only capture can confirm the wire path by matching the same fingerprints.

Records are bounded and in memory only. A node keeps 8 attempts for each of 128 peers, with socket detail on the latest 2, at most 6 sockets (those that carried the most peer traffic) and 32 checks each, and 16 transactions per socket recorded during its first 30 seconds. The default view lists up to 64 peers. Opening a lane on an existing carrier is not recorded, and relay sessions reused during the 30-second backoff count as `skipped`. A failed setup logs one Info line per peer per 10 minutes, at most 6 a minute in total, with a `suppressed` count. Records contain no addresses, SDP, ICE credentials, STUN attribute values, error text or payloads.
