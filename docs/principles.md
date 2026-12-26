# Engineering principles

[Contributor guide](../AGENTS.md) · [Architecture](architecture.md) · [Design decisions](decisions.md) · [Protocol reference](protocol.md)

These principles guide changes to Control. The [decision record](decisions.md) documents how the current implementation applies them.

## Every machine is a peer

A node can receive work, serve artifacts, and consume another node's capabilities under orchestrator-issued delegation. Orchestrator and worker are roles within an operation, not fixed machine types. An account-authenticated client initiates execution authority and can delegate coordination to a node. Follow the [terminology](terminology.md): client, node, and gateway name components; agent refers to AI software. Avoid introducing assumptions that all requests originate from one laptop or that only workers can produce files.

An orchestrator's CLI or MCP process is an authenticated client, not an enrolled execution machine. Keep client transport identities and task ownership separate from the fleet machine catalog, resource observation, lifecycle controls, and managed binary rollout. Remote client execution must not require enrolling the requesting machine as a worker.

Windows, Linux, and macOS are equal targets. Power BI, FFmpeg, databases, and AI CLIs are examples of capabilities, not categories built into the connection protocol.

## Execution and connectivity stay separate

Providers operate on the destination machine and use its installed software, filesystem, credentials, and network. They should not know whether the caller reached them through WebRTC or a relay.

The gateway handles enrollment, discovery, signaling, relaying, and administrative software distribution. Scheduling, AI reasoning, and application execution belong outside it. New integrations should fit the provider contract without changing the gateway.

The gateway carries no readable event content. It may tell a fleet that a node has new [events](events.md), and remember for the life of a connection where a node's console shares stand. It may relay a page that the node sealed for one request of the owner's browser. It never decrypts, stores or selects events. A lost notice can delay a reader and must not cost an event that the source still retains, or a connection.

## Direct and relayed operations have the same meaning

Use outbound connections so private-network nodes remain reachable without inbound SSH. Prefer direct peer sessions when they can be established and retain a relay path for restricted networks.

Transport choice must not change identity verification, authorization, task ownership, or the interpretation of an operation. A connection failure can interrupt a stream; it must not silently start the same command again.

Apply the fleet lock at worker admission, including on previously established transports. Keep the initiating key and owner attached to delegated instructions. One allowance must cover all participating machines; never combine permissions from unrelated allowances into a new route. A worker that cannot enforce a lock never blocks enabling it; the gateway refuses its new sessions while still delivering its managed updates.

## Accepted work has an identity and a lifecycle

Persist a task before acknowledging acceptance. Keep its ID, owner, specification, state, logs, and result available for reconciliation after a caller disconnects.

Idempotent submission prevents duplicate task creation. It does not guarantee exactly-once effects in arbitrary programs or external APIs. Interrupted work needs an explicit recovery decision. Submit again automatically only while the destination certainly did not accept the request, with the same ID and specification and for a bounded time. Never infer that from an error's cause alone, and never repeat an uncertain outcome. A task started for an event follows the same rules: its ID derives from the occurrence, and it is never retried. Durable tasks and synchronous calls have different cancellation lifetimes; preserve that distinction.

For workflows with placement selectors, a retry must match the request the orchestrator made before placement. Keep the original machine choices on a matching retry. Reading an existing task must not grant a worker fresh authority to run its recorded steps.

## Move data between its producers and consumers

Use structured control messages for arguments, status, and artifact references. Stream large files directly between participating peers, with relay fallback when needed.

Keep artifacts immutable and content-addressed. Resume partial transfers by offset and verify the complete content before publishing a received artifact. The orchestrator should not need to download and re-upload another node's output.

## Authority is explicit at the destination

For a [Vault frontend](vault.md), approve one live connection before starting an operation, without publishing a reusable account credential. Keep tunnel management inside this check and established listener traffic outside it. Preserve the lifetime of work the caller already started.

Each user owns a separate fleet. Derive ownership from authenticated credentials, scope all gateway discovery and routing to that fleet, and verify membership at peer acceptance and dispatch. Client-supplied labels, names, access rules, artifact grants, and cached connections must never override the user boundary. Identity ownership is immutable, including after a registration is forgotten.

Authenticate peers and enforce access on the node that owns the requested capability or artifact. Preserve owner-scoped task access and recipient-bound artifact grants.

Fleet membership and a worker's local API credential permit discovery, not independent peer execution. Bind delegation to the orchestrator owner, destination, authenticated worker, and requested instruction. Do not install ambient worker permissions. Check expiry and revocation on existing sessions as well as new connections; cancellation must cover admitted tasks and streams. See [delegation](delegation.md).

An event is data. Nothing in it may choose or change what a receiver runs, and receiving one authorizes nothing. Standing authority is explicit and narrow. An owner creates it on the machine where it applies, for one kind of read or one exact local action. It is durable, so it must be listable and removable by every permitted account client, and every use must be covered by a current check. For a read by the owner's browser, that check is the browser session. Only a rule that acts on its own node may use a decision again for a few seconds, or go on without an answer from the gateway for a short fixed time after the gateway itself last allowed it, and never after a refusal. A standing rule must not start work on another machine. See [standing authority](delegation.md#standing-authority-for-events).

Preserve the same instruction checks when coordinated work targets its own node. Enforce an artifact token's absolute expiry on its backing access record and active transfers. Methods that can start configured processes or open application sessions require execution authority, even when named discovery.

Only the gateway's superuser credential can upload executable updates. Provisioning accounts and starting a check for a verified release also accept a browser session of an account that was made an administrator. That role never extends to the account's bearer keys, and no bearer key may obtain it, directly or by resetting a password. A user can issue common keys only within their own fleet. A node must acknowledge an idle maintenance reservation before updating. Never interrupt accepted work to apply an update, and never equate a disconnected participant with a successful restart.

Reserve node updates independently. Require explicit compatibility from verified executable bytes before updating a node ahead of its gateway. Gate gateway restarts on live relay lifetimes and atomic transport/request admission, never on empty byte queues alone. Include standalone clients and silent tunnels. Maintenance timeouts postpone replacement rather than cancel accepted traffic, and unresolved commit intent remains durable until reconciled.

Coordinate managed proxy maintenance with destination-owned idle reservations on its children. A child's permanent gateway connection is connectivity, not application work, but it may close only after admitted gateway traffic drains. Keep the proxy's actual socket fence, bound every child hold and park, and require acknowledged resumption before child software updates. Never infer child idleness from disconnection or extend reservations to unrelated nodes.

Document the authority under which providers run. A filesystem root limits filesystem API paths; it does not sandbox an executable. An AI CLI is a provider running as the node's OS user, with the authority available to that process.

Keep secret administration separate from execution. Encrypt remote values at the originating human-facing client and resolve them only on the destination worker. Never put them in tasks, generic tool inputs, audit records, gateway persistence or value-read responses. Fixed owner-management routes retain destination allow checks, fleet isolation, bounds, expiry, replay protection and maintenance admission.

## Resource ownership includes cleanup

Bound queues, message sizes, retained output, and execution concurrency. Use cancellation and backpressure rather than accumulating work indefinitely in memory.

Gateway resource bounds must apply across destinations and authenticated accounts, not only to individual queues. Reserve capacity before publication, release it on failure and shutdown, account for signaling as well as bulk bytes, and retain control headroom. Resource admission does not confer authority or permit weakening durability, identity checks, or application retry rules.

The component that creates a connection, goroutine, subprocess, or temporary file must define how it terminates. Node shutdown should wait for owned work to stop before releasing its state directory. Lease expiry must not allow a new owner to overlap a still-running leased task.

Work that a node starts by itself, such as a monitor probe, yields to a lease and a maintenance reservation. They cancel it and wait no longer than a short fixed bound for its end, and being cancelled must not look like a result. It does not yield to tasks: it shares their execution capacity, so keep its number and duration bounded.

One-shot command completion must clean up ordinary descendants before releasing execution admission. Establish process ownership before starting the requested program, preserve its exit status separately from helper cleanup, and never kill a reused process identity. Explicit application-daemon and persistent MCP lifecycles remain separate. Cleanup does not turn unrestricted execution into a sandbox.

Keep managed services single-process in steady state. Update helpers must be temporary, require committed graceful shutdown before replacement, and never treat process launch alone as successful installation. Preserve OS service-manager ownership and container PID 1 during replacement.

## Keep changes testable across operating systems

Use structured arguments instead of shell command strings. Isolate OS-specific behavior and keep the core build independent of CGO.

Test behavior across real local peer connections, including failure and recovery paths. Use installed application workflows as smoke tests without making the core test suite depend on those applications.

## Document the implementation precisely

Keep schemas, examples, defaults, limits, and documentation consistent. Record architectural tradeoffs when they change. Describe incomplete features as incomplete, and preserve enough context for a later contributor to understand why a simpler implementation was chosen.
