# Fleet streaming and peer sessions

[Architecture](architecture.md) · [Protocol](protocol.md) · [Testing](testing.md) · [Decisions](decisions.md#d031-isolated-traffic-lanes-shared-webrtc-carriers-and-duplex-streams)

## Scenarios and the gaps they exposed

| Fleet workflow | Previous limitation | Implemented behavior |
| --- | --- | --- |
| Download a worker's large output while cancelling another task | Bulk data and control used one outbound multiplexer | Separate control, bulk, and interactive lanes; blocked bulk streams do not consume control stream slots |
| Contact several workers while one is unreachable | A global dial lock serialized every destination | Coalesced setup per peer and lane, with independently cancellable waiters |
| Run a database forward and collect artifacts over WebRTC | Independent lanes initially required repeated ICE handshakes | Compatible peers share one ICE/DTLS/SCTP carrier with independent ordered data channels and TLS/yamux sessions |
| Send a request to a service that waits for EOF before responding | Forwarding closed the response direction too | Negotiated EOF records preserve the opposite direction across peer streams and the local WebSocket API |
| Open an orchestrator-local dev server in a remote browser | Only local-to-remote forwarding existed | Process-owned reverse TCP listeners with HTTP, WebSocket, and duplex forwarding |
| Follow several long-running jobs | Each follower queried logs four times a second | One offset-based stream per follower, awakened by log appends and completion |
| Open a terminal without SSH | Command tasks had fixed input and no pseudoterminal | Opted-in workers attach an installed shell to an interactive peer stream with input, output, resize, and exit records |
| Fetch files continuously from many workers | Receive packets allocated a new byte slice for every message | Sized buffer pools with copying, bounded queues, and explicit release on consumption and shutdown |
| Work with more machines than a process has links | Idle sessions were never closed, so a process that had used two lanes to 128 machines could not reach another one | Sessions that were idle the longest close when links run short |
| Diagnose connection pressure | Connection inspection reported only a transport per peer | Session inspection includes lanes and active incoming/outgoing stream counts, and `node.describe` reports cumulative transport counters |
| Stream a large artifact over the relay | 60% of carrier messages were headers or record tails under 128 bytes | Each multiplexer frame is sealed into full packets; compatible peers negotiate 64 KiB packets |
| Wait for a long task to finish | Waiters polled `tasks.get` 4–10 times a second, each poll also asking the gateway to authenticate the caller | Blocking `tasks.get` returns on completion; workers reuse identity lookups until the gateway reports the caller offline |
| Reach a peer when a STUN server is unreachable | Candidate gathering could consume the whole direct-connection budget, forcing the relay | Compatible peers trickle candidates while connectivity checks run; legacy full-SDP gathering remains capped |
| Send to a peer with a slower downlink over the relay | A full gateway queue closed the receiver's whole gateway connection | The receiver limits what its senders may have outstanding, so the queue does not fill. With an older peer or gateway, only the relay session that overflowed closes |
| Transfer over a link slower than 3.5 Mbps | Yamux closed the session when a queued frame waited more than ten seconds | Bulk and interactive sessions allow 90 seconds, enough to drain a full queue at 0.4 Mbps |
| Relay transfer over a link slower than about 3 Mbps | The gateway heartbeat waited behind more than ten seconds of data and closed the connection | The receiver allows only as much in flight as arrived within the last three seconds. Tested at 1 Mbps. A slow sender is protected by its receiver, so both need this version |
| Relay transfer over a link that suddenly became several times slower | The heartbeat waited behind data sent at the old speed, and the gateway closed the connection | The gateway keeps a connection while packets arrive from it. Tested from 50 to 0.5 Mbps with one transfer and to 0.7 Mbps with four senders to one receiver. On slower links, 90-second keepalive and write limits in the nodes end the session |
| New requests beside transfers on a slow relay link | Links that waited behind others looked idle and got a new starting window, so four transfers kept 2 MiB in flight. Requests waited more than 10 seconds, and their session gave up | Starting windows stay within the shared budget. Four transfers keep about 0.5 MiB in flight, and at 1 Mbps requests take up to 5 seconds. Both ends need this version. Right after a sudden slowdown a request still waits for data that was already sent, up to 40 seconds from 50 to 1 Mbps |
| Lose the connection in the middle of a stream | The reader saw a normal end of stream | The reader gets an error that names the cause |
| Open a second lane, such as a new forward, on a busy carrier | The receiver bound an added data channel asynchronously, so Pion could drop the dialer's TLS ClientHello; setup stalled for the five-second direct timeout, then used the relay | Added channels are bound before Pion starts delivering their messages; only the handshake runs asynchronously |

The orchestrator remains a client. These features do not enroll it, grant execution authority, or add it to machine dashboards and updates. Work, authorization, artifacts, and task ownership remain on the destination nodes.

## Connection layout

Each outgoing peer has lazily created lanes:

- `control` carries ordinary RPCs, task submission, status, and cancellation. While a first direct attempt is still running, it also carries task waits and followed logs.
- `bulk` carries streamed artifacts. Its caller-side receive window is 4 MiB instead of the default 256 KiB, allowing more bytes in flight on higher-latency links.
- `interactive` carries TCP tunnels, remote shells, followed task logs, and blocking task waits. Its caller-side receive window is 1 MiB.

The accepting side's window governs what the caller sends, such as uploads and clipboard pastes. It is 1 MiB on every session. Per-stream throughput is at most one window per round trip: at 100 ms, about 40 MB/s for downloads and 10 MB/s for uploads. A larger window for uploads [made them slower on fast networks](decisions.md#d268-uploads-keep-the-1-mib-window). WebRTC carriers use a 4 MiB SCTP receive buffer, shared by every lane on the carrier. Each data channel lets up to 4 MiB of unacknowledged data wait before its sender blocks, matching that buffer, and the sender continues once 3 MiB are left. Every WebRTC UDP socket requests 4 MiB operating-system send and receive buffers, because default buffers drop bursts on busy or one-vCPU receivers and each drop shrinks the SCTP window. Linux caps unprivileged requests at `net.core.rmem_max`/`wmem_max`, 208 KiB by default; System nodes running as root use the privileged option instead. For Linux User nodes, set both limits to at least 4 MiB, for example `sysctl -w net.core.rmem_max=8388608 net.core.wmem_max=8388608` persisted under `/etc/sysctl.d`. Node diagnostics report the smallest granted size as `transport.udpReceiveBufferBytes`. See [D161](decisions.md#d161-webrtc-socket-buffers-and-data-channel-send-window) and [D264](decisions.md#d264-uploads-get-the-same-window-as-downloads).

When the gateway and both peers negotiate `trickleICE`, SDP is sent immediately and candidates follow while connectivity checks run. Trickle gathering uses the direct timeout, bounded to 2..10 seconds. Older peers wait for complete SDP, with gathering capped at two seconds or two fifths of the direct timeout, whichever is shorter. Omitted `iceServers` inherits gateway STUN defaults; an explicit empty list selects host-only connectivity. There is no built-in public STUN provider. See [ICE configuration](protocol.md#node-configuration).

yamux writes each frame's header and body separately, and TLS seals each write in its own records. A wrapper between them holds the packet adapter's output until the whole frame is sealed, then sends it in full packets. Duplex records and control frames are written in one call. A 32 KiB frame therefore uses three 16 KiB packets, or one 64 KiB packet between peers that advertise `largePackets`; window updates and pings remain small separate messages. Reverse-listener multiplexers nested inside a stream join each header to its body for the same reason.

Each lane owns a TLS/yamux session. Upgraded peers negotiate `peerChannels` through signed gateway metadata and carry these sessions on separate reliable ordered WebRTC data channels within one carrier. Additional channels use `control-v1/<random-session-id>` labels and authenticate again with the same pinned peer identity. A new data channel does not grant a new identity or skip authorization. Extra, unreliable, or malformed channels are rejected or closed before serving application work.

With older peers, lanes use separate WebRTC connections. Relay lanes use separate TLS/yamux sessions over the existing gateway WebSocket. They still share that socket and its network capacity. Traffic lanes are isolation, not bandwidth reservations or strict scheduling priority. A failed WebRTC carrier ends all its channels; an individual channel or multiplexer can close without killing its siblings.

Existing sessions are reused until they have to make room for others near the [link limit](#limits-and-cleanup). The next request to that machine sets up a new session. Name and ID lookups coalesce onto the same established lane. Stable peer-ID resolution uses the account-scoped identity endpoint instead of downloading the whole fleet directory. Successful lookups of online peers are reused for up to 15 seconds and evicted by the gateway's offline notification for that identity, a directory change, or reconnection. One directory read also answers later name lookups. Membership entries for idle identities are forgotten when the gateway reports them offline or after ten idle minutes once more than 1,024 accumulate; peers with links or sessions keep theirs. A gateway outage does not close live direct sessions, and work and streams that were already admitted continue. New requests on such a session are refused with outcome `not_accepted`, because the worker [asks the gateway before it admits each one](console.md). Discovering a new target or establishing a new lane still requires gateway membership lookup. A connection failure never replays a submitted command, an artifact stream, or a TCP socket.

A detected local network switch retires all old-network sessions, cancels setup, clears lookup caches, and wakes gateway reconnection. A two-second monitor checks gateway-route source addresses and re-reads interface addresses when a source changes, or at least every 30 seconds. Peer connections rebuild on demand, without replaying previous traffic. Disconnected WebRTC carriers are not reused or counted and receive three seconds to recover before their streams close. Negotiated application-level gateway heartbeats detect stale registrations behind WebSocket proxies; a reconnecting identity triggers an immediate challenge of its previous registration. See [protocol details and detection limits](protocol.md#node-operations).

## Limits and cleanup

- At most 256 links, incoming and outgoing together, and 32 simultaneous TLS/ICE setup operations per process. When fewer than 32 links would stay free, the process closes the outgoing sessions that were idle the longest, so it can reach more machines than it has links. Sessions with an open stream and sessions that other peers opened are never closed for this. If that leaves no room, a new setup fails with `peer link limit reached and no peer session is idle`. See [connection lifecycle](architecture.md#connection-lifecycle).
- Pending outbound lookup/setup plans reserve separate capacity for 32 control, 16 bulk, and 16 interactive destinations. Alias lookups coalesce without consuming another TLS/ICE slot. Dependent bulk/interactive setup does not hold a TLS/ICE slot while waiting for a control carrier.
- At most 128 incoming or outgoing streams per multiplexer, with a 128-stream accept backlog, except for interactive sessions that negotiate `control-interactive-streams-v1` in pinned TLS. Those sessions have 448 slots per direction and a 448-stream backlog. Legacy peers keep the original limit without a gateway upgrade.
- Up to 512 active incoming handlers per process for negotiated interactive sessions, separate from the 512 for all other sessions. Negotiated interactive overflow can queue up to 32 streams per process for up to 500 ms before returning an admission error. Other sessions keep their close-on-overflow behavior. Refused streams do not invoke a capability.
- Outgoing stream reservations are separate: 256 control, 64 bulk, and 512 interactive streams. Waiting for capacity observes caller cancellation. `tcp.open` waits at most 500 ms for outgoing stream slots, separate from peer setup and the destination dial.
- Each packet queue retains at most 1,024 messages and 8 MiB. Messages are at most 64 KiB; senders use 16 KiB toward peers that do not advertise `largePackets`. When the queue of a direct link is full, its reader waits. The unread data then fills the SCTP receive buffer, which slows the sender down. A relay link cannot wait, because it shares its WebSocket with others. Overflow closes that link rather than silently dropping reliable bytes, and is counted and logged at most every ten seconds. Relay credit keeps compatible senders below the limit.
- Receive buffers use 1 KiB, 4 KiB, 16 KiB, and 64 KiB pools. WebRTC channels are detached and read by peer-owned loops into a reusable 64 KiB-plus-one buffer, rejecting oversized or text messages. Accepted bytes are copied into pooled packets, returned after consumption, and drained on close. Relay packets retain ownership of decoded protobuf payloads. Closed links and invalid packets do not count as queue overflows.
- TCP duplex records carry at most 32 KiB. A zero-length record is write-side EOF, not connection shutdown.
- After both directions of a duplex stream ended, each side sends one more zero-length record once it has delivered everything, and closes when the other side has sent its own or closed. A receiver that reads slowly therefore gets the whole response. Older peers ignore the record and close when they are done.
- A forwarded TCP socket that did not get all of its data is reset, so the application sees an error instead of a normal end.
- A closed stream whose data is still waiting is reset after 90 seconds, not after yamux's usual five, since a full window can take that long on a slow path.
- Log records carry at most 64 KiB of bytes with the next offset and terminal status. Followed task logs remain limited to the 10 MiB head; read the retained 1 MiB tail of longer output with a `tasks.logs` snapshot and `tail: true`. Slow readers apply backpressure without accumulating per-subscriber log queues.
- Gateway reconnection waits a jittered 0.5–1.5 seconds, so nodes do not reconnect in lockstep after a gateway restart. After ten consecutive failures the delay doubles up to 30 seconds. The first failure and every tenth are logged as warnings.
- Each gateway destination connection has separate 1,024-packet signaling/control and relay queues, with at most 8 MiB of queued relay payload. Relay sessions drain round-robin, each limited to 768 queued packets and 6 MiB. This accommodates a 4 MiB bulk window plus framing and leaves room for another session. Data and close stay FIFO within a session; offline packets form ordering barriers across sessions. The writer prioritizes up to eight queued signaling/control packets before returning to selection across both queues. Data cannot use the last 64 packets or 512 KiB of a destination queue, and a session's `close` may use one slot beyond its own data bound, so a recorded close still reaches a destination whose queue is full of bulk data. A data packet that does not fit closes only its relay session: the sender receives `close` with `relay queue full`, and later packets for that session are dropped until the sender's own `close`. A receiver that stops reading entirely is still disconnected by its writer's ten-second timeout. Superuser `GET /v1/admin/metrics` counts these events.
- Through a gateway that advertises `relayWindow`, a receiver tells each relay sender how many bytes and packets it may send in total. All relay sessions of one receiver share 6 MiB and 768 packets, below what the gateway queues for it. A single bulk session may use up to 4.5 MiB, so one transfer is as fast as before. Concurrent sessions divide the budget, each keeping at least 128 KiB (256 KiB on a fast path) and 32 packets, or less with more than 24 of them, and a session that stops receiving returns its share after about two seconds, or once data it may have sent earlier must have arrived.
- Bulk, interactive and all relayed sessions allow 90 seconds for a queued frame to be written and for a stream to open. On a direct path the control lane keeps 10 and 15 seconds, so an unusable path is detected quickly.
- A session that ends while streams are active is counted by cause under `transport.sessionCloses` in `diagnostics.get`, and `control doctor` shows the counts. See [connection tests](connections.md#explain-a-lost-session).
- Each peer's shared gateway writer has a 64-packet relay queue, a separate 32-packet signaling/control queue, and a ten-second write timeout. It uses the same eight-packet priority pass before selecting across queues; data, close, and offline retain FIFO order. Once a WebSocket write starts, its context belongs to the peer, not the application stream. Stream cancellation stops waiting but cannot tear down the shared socket. Queued packets retain their original socket and are never replayed after reconnect. This priority is for gateway packets, not encrypted application RPCs sharing relay data streams.

Setup cancellation does not cancel another waiter or close an established sibling lane. When the last setup waiter leaves, setup is cancelled. Peer shutdown closes channels, multiplexers, and streams and waits for owned setup and handler goroutines. Forwarding waits for both copy directions, uses reusable copy buffers, and aborts both sides on errors or cancellation. A graceful EOF preserves the response direction only when the destination supports it. Older raw peers and WebSocket clients retain full-close semantics.

Gateway relay sessions use FIFO rings with at most 768 slots and no concatenated session-key allocation. Popped slots are cleared immediately. Each destination keeps at most one drained ring of eight slots or fewer for reuse; larger rings are released rather than pooled. WebSocket readers detach scratch storage above 128 KiB when returning it, and the gateway writer releases oversized marshal storage after the write completes or fails. Ordinary buffer reuse and all packet/byte limits remain unchanged. See [D144](decisions.md#d144-conditional-directory-reads-and-bounded-relay-reuse).

Compatible peers trickle ICE through a negotiated gateway packet kind. SDP is sent immediately, candidate queues are bounded, and early candidates wait for remote SDP rather than being dropped. A failed WebRTC attempt shares 30 seconds of backoff across lanes. Subsequent relay operations can trigger a background direct probe without blocking those operations or replacing their existing streams. Successful replacements drain the old relay. See [ICE configuration and signaling](protocol.md#node-configuration).

## Upload local files

Use `control upload start NODE LOCAL REMOTE --id ID` or MCP `control_upload` for local-to-worker files. `files.upload.open` uses one bulk stream per attempt with 256 KiB binary records, bounded backpressure, synced checkpoints, verified explicit resume, and atomic no-overwrite publication. The worker's receive window is 1 MiB; carrier and relay budgets are the same as for downloads. Do not spawn one CLI process per `files.write` block. See [upload recovery, ownership, and limits](uploads.md).

## Follow logs and forward services

```sh
control exec worker --detach --id render-001 --timeout 4h -- COMMAND ARG...
control task logs worker render-001 --follow --offset 0
control task cancel worker render-001
control tunnel worker db.internal:5432 --listen 127.0.0.1:15432
control tunnel worker --socks --listen 127.0.0.1:1080
control session
```

Accepted work survives log-follower or forward shutdown. Streaming logs preserve bytes and offset boundaries, including non-UTF-8 output. Disconnects report an error with the last consumed offset. `control task logs --follow` and `control exec --follow` reconnect from it for up to 60 seconds; other clients reconnect explicitly. MCP's `control_task_logs` remains a bounded snapshot tool, while `control_forward_start`, `control_forward_list`, and `control_forward_stop` manage process-owned listeners. A `--socks` forward opens one ordinary `tcp.open` stream per SOCKS5 `CONNECT`, with the same duplex negotiation and limits; see [SOCKS proxies](tunnels.md#socks-proxies).

## Verification and measurements

Tests cover both WebRTC and relay, concurrent lane creation, one shared WebRTC carrier, control traffic during bulk backpressure, sibling multiplexer closure, independent slow-peer setup, cancellation while waiting for stream capacity, malformed duplex records, legacy fallback, EOF-driven TCP responses, and log streaming with binary data, offsets, cancellation, and owner isolation. They also count carrier packets for bulk and small writes, negotiate 64 KiB packets on both transports with a 16 KiB fallback for older gateways, evict cached lookups on offline notifications, and close only an overflowing relay session. The full Compose suite also runs these core tests and the cross-container workflows.

`TestBulkFramesUseFullPackets` measures an 8 MiB stream through pinned TLS and yamux over counting packet adapters. Before frame coalescing it produced 1,299 carrier messages, 782 of them under 128 bytes. It now produces 513 full 16 KiB packets plus one short tail per 32 KiB frame, about 770 in total, or about 260 at 64 KiB. A one-byte duplex record or a small control frame now takes one packet instead of four.

Run adapter microbenchmarks with:

```sh
go test ./internal/transport -run '^$' -bench 'Benchmark(PacketConn|Duplex)' -benchmem -count=3
```

On a local macOS arm64 Apple M4 Pro, the 16 KiB packet adapter benchmark allocated 16,480 bytes per operation before receive-buffer pooling and 96 bytes afterward. The three local runs changed from 1.82–2.40 microseconds to 0.51–0.52 microseconds per operation. The 1 KiB case changed from 1,120 to 96 allocated bytes. These are in-process adapter measurements, not network throughput guarantees. Real throughput also depends on RTT, ICE route, SCTP congestion control, gateway capacity, disk speed, and encryption.

## Interactive shells

`control shell` uses a single peer stream and terminates the worker's pseudoterminal on disconnect. It does not send commands through a forward or start an SSH listener. See [interactive shells](protocol.md#interactive-shells) for setup, protocol, and limits.

## Remaining work

These gaps are not implemented:

| Capability | Useful scenario | Constraint before implementing |
| --- | --- | --- |
| UDP forwarding | Tunnel a UDP protocol | Bounded datagrams, size limits, and explicit loss/lifetime semantics |
| GPU reservations | Hold accelerator capacity between selection and execution | GPU selection is advisory; destination-owned reservations and admission for GPU memory or devices are still needed |
| Weighted relay bandwidth guarantees | Reserve a share of a saturated link | Round-robin session service does not provide per-user bandwidth guarantees or preempt writes |

Bounded parallel workflows, fresh CPU/memory/disk placement, artifact byte budgets, abandoned-file cleanup, relay session scheduling, and explicit workflow reconciliation are implemented. See [D075 through D078](decisions.md#d075-bounded-task-data-and-durable-cleanup). Opt-in `artifactRetentionHours` expires unreferenced artifacts ([D160](decisions.md#d160-compact-agent-facing-discovery-task-and-artifact-results)). Driver-reported GPU/NPU sampling ([D092](decisions.md#d092-optional-driver-reported-gpu-resources), [D093](decisions.md#d093-classified-accelerators-and-loaded-dedicated-memory)) feeds advisory GPU selection constraints ([D176](decisions.md#d176-advisory-gpu-selection-constraints)).

TCP reconnection cannot transparently recover a database transaction or an arbitrary process session. Any resumable application protocol needs its own explicit recovery contract.
