# Wake-on-LAN

[README](../README.md) · [Protocol](protocol.md#wake-on-lan) · [Installation](installation.md) · [Testing](testing.md)

Control automatically learns which fleet machines can broadcast to one another on a LAN. It retains those relationships and interface addresses so an awake machine can later wake an offline peer. No LAN labels, MAC entry, or router configuration is needed in Control.

## Automatic interface reporting and LAN discovery

Nodes report up to 32 eligible private IPv4 addresses with prefix lengths and six-byte unicast MAC addresses in signed registration metadata. Collection excludes loopback, point-to-point, non-broadcast and non-Ethernet adapters. It runs on every registration, independently of labels. The network monitor handles address/route changes, and discovery checks interface metadata every ten seconds and publishes changes by re-registering only the gateway connection. Adapter changes such as new container or VM bridges keep healthy direct sessions; relayed sessions close with the gateway socket and are not replayed. Failed samples do not erase the last successful registration.

Matching private IP ranges only identify candidates. They do not establish a relationship. For each candidate, the receiving node opens a temporary UDP listener on an ephemeral port and sends a random challenge through authenticated, fleet-scoped gateway signaling. The other node sends its signed proof only as a UDP directed broadcast from the matching local interface. The receiver verifies the challenge, signature, source address, interfaces, and freshness before reporting the proof over its authenticated gateway connection.

The gateway verifies the other node's signature, both registered interfaces, current fleet membership, and connection presence before recording the relationship. The directory publishes it at once, and SQLite persists it with the batched last-seen flush within 30 seconds; a crash loses at most that interval of evidence, which later discovery cycles report again. Registration cannot supply trusted relationships. `lanPeers` on a target records each verified sender ID, target `local` interface, sender `remote` interface, and `verifiedAt`. These are directional observations. Each node learns the reverse direction independently. The gateway never emits discovery or wake broadcasts itself.

Relationships survive disconnects, gateway restarts, and ordinary node reconnects. Each relationship is tied to exact interface metadata, refreshed after fifteen minutes while both machines are online, and expires after seven days without verification. A changed target interface removes its old relationships at registration; a changed sender interface fails the wake-time match. Evidence describes the last observed LAN, not a guarantee that an offline machine has not moved. Reusing the same addresses and MACs on another network can leave stale evidence until discovery refreshes or expires it.

Discovery is connectivity observation, not execution. It runs without an orchestrator or an execution grant and works even with `relayOnly: true`, because the small challenge uses the gateway while its proof travels on the LAN. It does not run commands, open a fixed listening port, change firewall rules, or bypass execution authorization. A firewall blocking the temporary UDP listener or broadcast will prevent a relationship from being established. Existing Windows Control executable UDP rules cover discovery.

Discovery polls every ten seconds. Compatible gateways return a [compact LAN view](protocol.md#gateway-observation) with online discovery interfaces and the polling worker's own proofs, or a bodyless 304 when those inputs have not changed. Other workers' proof refreshes do not invalidate that view. Older gateways still serve discovery through the fleet directory. The watcher considers at most 128 candidate interface pairs per inventory and runs one initiating probe at a time. Probes last at most three seconds and failed pairs wait two minutes before another attempt. Receivers allow four concurrent responses and at most one request per peer every five seconds, with bounded rate-tracking maps. Proof datagrams are at most 2 KiB. Each target retains at most 128 relationships. No machine scans arbitrary IP ranges or sends discovery traffic outside its registered candidate subnets.

## Send a wake request

```sh
control wake workstation
control wake workstation --from always-on
control wake workstation --from local
control wake workstation --wait-online 3m
control wake workstation --json
```

The default first checks whether this host has a registered NIC with a verified relationship to the target. A standalone orchestrator also qualifies without node enrollment when its OS neighbor table contains the target's exact registered IPv4 address and MAC on the matching local interface. Alternatively, an exact neighbor match for an awake worker can establish local membership when that worker has a current verified relationship to the target. The witness interface must be the same one recorded in that relationship. Derived local evidence is process-local and never creates a fleet machine or gateway relationship.

For a cold neighbor cache, Control can send up to three short, non-magic UDP datagrams to port 9 of awake verified witnesses, then read the table again. It never sends these discovery datagrams to the sleeping target. Local detection is bounded to two seconds and uses macOS `arp`, Windows `arp.exe`, or Linux `ip -j neigh`. Linux needs the `iproute2` tools for this path; if the tool is unavailable or no exact match exists, automatic selection can still choose a verified worker. Neighbor output is bounded to 1 MiB and incomplete/failed entries are ignored. Neighbor records are last-known link-layer observations, not cryptographic proofs, and may be stale or affected by ARP spoofing. Matching private ranges alone never qualifies a sender.

If this host does not qualify, Control selects the first compatible online worker in the fleet's alphabetical directory order. `--from` accepts a name or stable ID; the reserved value `local` requires this host, so use a stable ID for a worker named `local`. No local node or service is required. Source selection and neighbor checks finish before any magic packet is sent. Control never switches sender or retries after an uncertain wake-send result.

MCP `control_wake` accepts `node` and optional `from` and `waitOnlineSeconds`. Direct worker calls use:

```sh
control call always-on network.wake '{"target":"workstation"}'
```

Account-client routing is required for the shared CLI/MCP operation. A worker sender requires `network.wake` permission under normal execution authorization, admission, lease, and maintenance rules. Enrolled peers and common-key clients need exact instruction-bound delegation to invoke it remotely. The trusted local node API retains its existing local capability authority. The sender resolves its offline target in its own fleet directory, never from caller-supplied MAC or broadcast addresses. Automatic selection excludes disabled and policy-pending senders. Waking a disabled target does not enable it.

The sender rechecks its live interfaces against the verified relationship and the target's retained metadata. Both endpoints must still match an exact private IPv4 prefix. It sends one 102-byte magic packet to UDP port 9 on the directed broadcast address per distinct target MAC/subnet, binding the socket to the matching local address. Prefix lengths must be /8 through /30 and the entire subnet must be private. Internet broadcast, IPv6 wake, SecureOn passwords, and repeated packet bursts are unsupported.

Results contain `target`, `source`, and `packets`. Success means UDP accepted the packet for transmission, not that the NIC received it or the machine woke up. Check `control machines` afterward, or [wait](#wait-until-the-machine-is-online). A failure may follow partial transmission, so do not replay automatically. Normal execution never wakes a machine implicitly.

## Wait until the machine is online

`--wait-online DURATION`, or `waitOnlineSeconds` in MCP, waits after sending until the machine is online. The limit is 1 second to 10 minutes, enough for a cold boot. Without it the command returns once the packets are sent, as before.

```sh
control wake workstation --wait-online 3m && control exec workstation -- hostname
```

The wait only reads the fleet directory, every two seconds, because the gateway announces machines that leave but not ones that return. It follows the ID that the name had before sending, so a rename during the wait does not matter and another machine that takes the name is not mistaken for the target. It never sends packets again, changes the sender or starts work.

The result keeps these facts apart:

| Field | Meaning |
| --- | --- |
| `target`, `source`, `packets` | What was sent, as without a wait |
| `online` | The machine was seen online |
| `alreadyOnline` | It was online before anything was sent. The command returns at once and `packets` is 0 |
| `waitedSeconds` | Time from sending until it was seen online, or until the wait ended |
| `ready` | It is online and its policy admits new work |
| `disabled`, `controlPending` | Why it is not ready. A machine that was once disabled confirms its policy just after connecting; the wait allows about ten more seconds for that |
| `lastError` | The last directory read failed, so the current state is unknown |

A machine that does not appear in time is not an uncertain effect. The packets were sent. MCP returns the result with `online: false`, and the CLI prints the same facts and exits nonzero. The machine may still be booting, so look at `control machines` before you wake it again: another wake sends new packets. A machine that is online but not ready does not fail the command. Cancelling ends the wait and changes nothing on the target. Choose a wait shorter than the tool timeout of your MCP host.

## Wake from the console

An offline machine's detail drawer in the [browser console](console.md) shows **Wake** when an online machine in the same fleet can send for it. The gateway picks the first eligible sender alphabetically: online, enabled, not policy-pending, with a current verified LAN relationship to the target, and advertising `gatewayWake` in signed registration. A node advertises `gatewayWake` only when its allow rules let account clients call `network.wake`, which includes the default with no `allow` block. The drawer names the sender before you click.

The gateway relays one `wake.request` to that sender over its existing authenticated connection and waits up to ten seconds for its single `wake.result`. The gateway never sends magic packets. The sender applies the same allow rules, work admission (so disabled or paused machines refuse), offline-target directory lookup, and live interface checks as `network.wake`, then sends the packets. There is no automatic retry or fallback sender. If the sender does not confirm in time, it may still have sent the packet, so check the machine before trying again. One request per target can be in flight, with at most 64 in flight per gateway. Each attempt and its outcome is recorded in the activity log as `machine.wake`. The same operation is available to account and superuser keys as `POST /v1/fleet/nodes/{id}/wake`.

## Upgrade and hardware requirements

Upgrade the gateway and nodes. Authenticated gateway metadata advertises `lanDiscovery`, which compatible nodes include in signed registration before automatically reporting interfaces or using the new signaling messages. During nodes-first managed rollouts, new nodes omit automatic interface metadata until the gateway advertises support. This preserves compatibility with the first Wake-on-LAN gateway, which rejects unlabeled interface records. Explicit legacy `labels.lan` profiles can still report to that gateway, but cannot establish automatic relationships. Older gateways receive no unsupported messages. No database schema migration is needed.

Both machines must be online together at least once to learn their relationship, normally within tens of seconds for a small fleet. This cannot reconstruct a sleeping machine's MAC address or LAN membership if it never reported them. Bring an already-offline older node online manually once. The previous `labels.lan` requirement and `--lan` argument have been removed; labels are no longer LAN evidence.

Enable Wake-on-LAN in the target's firmware and NIC/OS settings yourself. Control does not change power, firewall, router, or adapter settings. Wired Ethernet is the usual supported path. Wi-Fi wake, sleeping versus powered-off states, Windows Fast Startup, macOS hardware support, and service startup after wake depend on the machine. User-login nodes may remain offline until someone logs in even after the machine powers on.

Tests verify packet bytes, proof signatures, candidate selection, persistence, authorization, and no-replay behavior using synthetic interfaces and loopback sockets. Compose also verifies actual broadcast discovery between three isolated containers over both WebRTC and relay-only Control connections, without touching the host LAN. Actual hardware wake-up still requires native smoke tests on Windows, Linux, and macOS.
