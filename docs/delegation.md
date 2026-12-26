# Orchestrator authority and worker delegation

[README](../README.md) · [Architecture](architecture.md) · [Protocol](protocol.md) · [Installation](installation.md)

Fleet membership permits discovery, not execution. An account-authenticated CLI or MCP client initiates work. An enrolled node, its local API token, an installation key, or an unbound common key cannot independently execute commands on another worker. Static `allow` rules do not override this boundary.

The gateway assigns `executionAuthority` to live client sessions authenticated with an account key, an execution-only orchestrator key, or the superuser for its legacy fleet. Machines cannot claim it through enrollment metadata or labels. The destination checks this authority before dispatch, on both WebRTC and relay, including existing sessions and streaming methods. Its `allow` rules still restrict account clients. `@orchestrator` in `allow` selects account-authenticated clients; full stable owner IDs allow narrower restrictions.

Worker discovery covers `nodes.list`, `nodes.select`, `node.describe`, and `capabilities.list`. Apart from discovery, a worker can read only [events that an owner shared with it](#standing-authority-for-events). `mcp.discover` requires execution authority or an exact instruction grant, including when listing server names. Selecting an MCP server can start its configured subprocess or connect to its URL as the node's OS user.

`runbooks.list` and `runbooks.read` also require execution authority or an exact instruction grant plus method permission. A raw `node.describe` advertises their protocol without contents. Client descriptions enrich it using a separate authorized read; discovery-only callers do not gain access to worker application-data instructions. Runbook text is untrusted data, not a grant or approval for its actions. See [runbooks](runbooks.md).

## Run work through another worker

From a logged-in orchestrator:

```sh
control call first peers.call '{"target":"second","method":"exec.run","params":{"command":"hostname"}}'
```

CLI and MCP first ask `second` for an instruction-bound grant naming `first` as its subject. They then instruct `first`, carrying the grant in that invocation's peer envelope. `first` connects directly to `second`, which checks the authenticated worker identity, grant lifetime, method, and arguments. An unrelated `control exec second` from `first` has no grant and fails.

The same checks apply when the destination is `first` itself: local workflow steps and self-directed `peers.call` require destination-owned grants under the requesting orchestrator owner. Permission to coordinate work does not confer permission to execute every local capability. The trusted local API retains local execution permission.

For durable work, submit `peers.call` as a task, or use a `workflow.run` task. A forwarded `tasks.start` returns its child task handle rather than waiting. Workflow preparation assigns stable child IDs and grants each step's task lifecycle. Child tasks belong to the original orchestrator owner, not the forwarding worker. Repeating a parent submission with the same explicit ID retains its child IDs and idempotent acceptance.

A step marked `"when": "always"` is pre-planned [cleanup](protocol.md#cleanup-steps). Its task ID, target, specification and grant are prepared with the rest of the plan; it does not repeat another step. It starts once its dependencies settle, even after a failure, but not after the workflow is cancelled or times out, and not behind a child whose state is unknown. The client refuses such plans, before issuing any grant, for coordinators that do not advertise support.

A step target may be a [`select` or `each` selector](protocol.md#target-selection-and-fan-out). The account client resolves it into concrete machines and child task IDs before preparing any grant, so grants still bind one destination, one task ID and one specification. Placement stays the orchestrator's decision: a coordinator rejects an unresolved selector rather than choosing machines with its own identity. Fan-out never selects a Hybrid System companion; name it explicitly. A resolution failure creates no grant or task. A resubmitted task ID is never re-authorized from the coordinator's retained plan, because that plan is the coordinator's report rather than the caller's request: when its recorded [request digest](protocol.md#target-selection-and-fan-out) matches, the client returns the existing task without sending anything or preparing a grant; otherwise, including for records without a digest, it refuses with nothing sent.

Workflow monitoring retries transient failures of read-only child-status requests under the existing workflow deadline, including gateway drains, reconnects and a temporarily offline target. Retries are logged, and an offline target may keep monitoring pending until the workflow deadline. A permanent observation failure stops scheduling of success steps and of cleanup steps depending on that child, retains the accepted child's last observed record and ID, and reports its target as unresolved without cancelling it. Cancellation, timeout and grant revocation still attempt child cancellation. Reconcile unresolved work before deciding on any new submission; observation retries never repeat starts or grants.

A step whose start certainly did not reach acceptance because of an outage is [submitted again for up to a minute](protocol.md#step-submission-during-an-outage), as are the grants for its artifact inputs. Each attempt uses the step's prepared grant, which binds the same task ID and specification, and the destination checks it again. A revoked, expired or lost grant is therefore refused, and that refusal is final. A refusal for lack of a fleet lock decision comes before the destination adopts the grant for a task or creates access to an artifact, so a repeated request leaves nothing behind. A start or grant with an uncertain outcome is never repeated.

The client releases temporary grants after synchronous-only work returns, including failure or cancellation. It retains all outgoing grants for an accepted or uncertain durable parent, even single-use grants needed by a queued `peers.call`. A synchronous workflow or forwarded `tasks.start` also retains task grants backing durable children and their output access.

New peer replies include a response-only, submission-bound acceptance receipt. An acknowledged existing task or rejection before adoption permits cleanup of only that attempt's fresh grants. The original task's authority is unchanged. Concurrent attempts never share grants. Lost, legacy or invalid receipts retain potentially adopted authority for normal expiry and explicit reconciliation; neither an error nor an idle grant proves abandonment. Cleanup is bounded and best effort, reports failures without changing a successful operation's result, and never replays work.

Workflow grants permit only the planned task specification. Dynamic inputs must carry a source-signed artifact grant naming the planned upstream task, output index, and recipient. Output grants can name only artifacts produced by that step and recipients selected in the workflow. Artifact bytes still flow between their producers and consumers.

Grants travel in invocation contexts, including the contexts of durable tasks. They are not stored as worker-wide permissions or inserted into provider environments. An arbitrary script or AI CLI invoking `control` on a worker does not inherit permission to invent peer commands. Use `peers.call` or a planned workflow for that work. Nested delegated workflows and delegated grant-management operations are rejected. `peers.call` accepts JSON instructions, not raw streaming methods.

## Reconcile an interrupted workflow

Run `control task reconcile COORDINATOR PARENT_ID`, or MCP `control_workflow_reconcile`, from the account client that owns the workflow. It reads the retained parent plan, which for `select` and `each` steps is the resolved plan with expanded step names, and queries each persisted child ID directly under that owner's authority. The report separates successful, failed, interrupted and unresolved children through their summaries or query errors. It does not replay steps, recreate grants or mark the parent successful. A missing record or unreachable worker remains unresolved. Each step repeats its plan `when`; `notStarted` marks a step that the terminal parent never recorded and whose destination has no such task. Fetch a child's retained result with `tasks.get`; large results use `resultArtifact`.

Child reads run with at most eight concurrent queries, six seconds per child and thirty seconds overall. Reports retain plan order and healthy observations when another child times out. Query errors include bounded messages, codes and delivery outcomes. Cancellation stops and joins pending readers. See [recovery limits](protocol.md#bounded-task-results-and-recovery).

If a producer is unavailable or its task was pruned, a consumer whose own instruction matches can still show `observedState` alongside `workflow_upstream_unverified`. This tells you what the consumer reported. It cannot confirm the input's origin or count toward `complete`.

## Inspect and revoke access

```sh
control call second access.list
control call second access.revoke '{"id":"GRANT_ID"}'
```

Only the original account client owner can list or revoke its grants. Concurrent CLI/MCP processes sharing the saved owner identity can manage them. Another client owner cannot revoke them merely because it has the same fleet account key. `access.revoke` is idempotent for an absent grant.

Revocation rejects further calls, cancels queued and running tasks admitted under the grant, and closes associated transfers, TCP sockets, reverse listeners, and log streams. Artifact grants derived from a delegated task share that task grant's cancellation lifetime. The cancellation is cooperative and uses the existing provider process-tree cleanup. It cannot undo completed commands, written files, or external effects.

There is no fleet-wide grant transaction or single workflow-wide revoke operation. Inspect and revoke the grants at the relevant destinations. Cancelling a workflow also attempts to cancel its current child task without replaying any work, and prevents its cleanup steps from starting. Revoking one child's grant ends that child; a cleanup step whose own grant is still live may then start, so revoke cleanup grants too or cancel the workflow when no cleanup should run.

## One-hour idle expiry

Every destination owns its grant records. A grant expires after one hour without an authorized invocation or stream traffic. Discovery and transport keepalives do not renew it. An accepted task keeps its grant active while queued or running; task completion starts a fresh idle period. Idle streams do not keep a grant alive just by remaining open. Expiry is checked on admission and once per second for existing streams.

Synchronous instructions are single-use, so a worker cannot replay a command during that hour. Task grants permit idempotent submission and owner-scoped status, logs, and cancellation for one explicit task ID. Artifact downloads permit offset-based resumption. Artifact tokens and their backing access IDs share the separately requested absolute TTL in addition to the idle access check. Direct use of an access ID, omission of the token, and ongoing traffic cannot extend that deadline; it cancels admitted transfers. `access.list` reports the earlier idle or absolute expiry.

At most 4,096 grants are retained per destination. `maxDelegationsPerOwner` defaults to 1,024 and accepts 1..4096; zero selects the default. Instruction, task and artifact-access grants share both limits. Admission reclaims expired records, but never evicts live authority to make room. Owners can still list and revoke their grants at capacity. These are count limits, not memory quotas or a guarantee of capacity for every owner. Records are in memory and disappear on node restart. Unfinished tasks retain the existing interrupted-on-restart behavior; restart never restores a grant or replays a command. Accepted tasks can outlive the submitting client disconnecting.

## Standing authority for events

Instruction grants cover work that an orchestrator starts. Reacting to an [event](events.md) happens later, possibly while no orchestrator is online. The gateway does have to be reachable, apart from [an hour of grace and rules made through the local API](events.md#when-the-gateway-is-unreachable). These records on the destination permit that and nothing more:

| Record | Permits |
| --- | --- |
| Share on the source | Named workers, or the whole fleet, to call `events.read` for certain event types. This also works when `allow` is an empty map |
| Share with the web console | The fleet owner's signed-in browser to read certain event types through the gateway. `allow` has to permit account clients `events.read` as well |
| Subscription on the consumer | That node itself to start one exact action, on itself, for matching events |
| Monitor on a node | That node itself to run one exact probe periodically and record an event when its state changes |

They give a worker no way to execute anything on another worker. A task started by a subscription has the rule's owner and no grant, so `peers.call` and other work on remote nodes stay refused to it.

| | Instruction grant | Standing record |
| --- | --- | --- |
| Created by | The client, for one instruction it is about to send | An owner, explicitly |
| Lifetime | One hour idle, lost on restart | Until removed or an optional `expires`, through restarts and updates |
| Stored | In memory | In `<dataDir>/events/` |
| Ended by | `access.revoke` from its owner | `events.unshare`, `events.unsubscribe` or `monitors.remove` from any permitted account client |
| Listed by | `access.list`, for its owner | `events.shares`, `events.subscriptions` and `monitors.list`, for any permitted account client |

Creating one needs execution authority or an exact grant, or the node's local API, plus `allow` permission for the method. Subscriptions and monitors also need permission for the capability they run. A grant that is revoked after the record was stored does not take the record back. A revocation waits for a record that is being stored under that grant. Once it has returned, no further one takes effect. Pausing or removing a record under a grant that has ended is refused as well.

Each record remembers the access key and owner of the account client that last wrote its definition. While a [fleet lock](console.md#lock-worker-access) is enforced, an allowance of that key has to cover the machines involved at every read by another worker, action and probe. The owner's browser session itself answers for reads of the [web console](events.md#show-events-in-the-web-console). The destination asks the gateway for every shared read. For a subscription or monitor it uses an allowance for 10 seconds before it asks again. If the gateway does not answer, shared reads are refused, while a subscription or monitor can go on for up to an hour after it was last allowed. A withdrawn allowance therefore reaches these rules within 10 seconds, or within that hour on a node that has lost its gateway. A worker that reads shared events presents no key of its own. Records made through a node's local API have no key. Under a lock, such a share grants nothing, while a subscription or monitor still acts on its own node. See [the fleet lock](events.md#the-fleet-lock).

Revoking or removing an access key does not remove the records created with it. While a lock is enforced, a revoked key fails those checks as soon as the gateway answers one. Without a lock nothing stops them, and tasks and probes continue under their stable owner. After a key was exposed, [list the records on every machine](events.md#standing-records-outlive-their-creator) and remove the ones you do not recognize:

```sh
control event shares NODE
control event subscriptions NODE
control monitor list NODE
control event unshare NODE ID
control event unsubscribe NODE ID
control monitor remove NODE ID
```

Removing a subscription also cancels its queued and running tasks, as revoking a grant does. See [D210](decisions.md#d210-events-as-data-pulled-by-their-consumers).

## Upload authority

`files.upload.open`, `files.upload.status`, and `files.upload.abort` require current execution authority and their destination method permissions. Upload IDs and durable partials grant no access. Ownership uses the stable client owner, allowing a fresh CLI process with the same client state to resume, but excluding other owners sharing the fleet account. Each System upload attempt obtains an exact single-use stream grant binding its ID, destination, size, digest, and resume intent; closing the stream revokes that temporary grant. Restart retains checkpoints, not grants. Revocation/expiry cancels admitted streams without publishing incomplete content. `peers.call` remains JSON-only and rejects the raw upload method. See [streaming uploads](uploads.md).

## Upgrade and credential boundaries

On an orchestrator, [Control Vault](vault.md) can require operator approval before a local CLI or MCP connection uses the account client. This is separate from the destination's instruction grants.

The [fleet access lock](console.md#lock-worker-access) further limits the initiating key or client owner to a set of workers. A destination still verifies its own instruction grant. Combining separate allowances must never add a peer that the initiating allowance did not cover.

Upgrade the gateway and every execution node. `GET /v1/auth` advertises `delegation`; compatible nodes advertise `instructionDelegation`. Default CLI/MCP account routing refuses older gateways and targets before execution. Older receivers retain their old trust rules until upgraded, so a mixed fleet does not provide this protection everywhere.

Install the corrected node version everywhere to enforce local coordination grants, artifact access deadlines, and execution-authorized MCP discovery. Existing capability flags do not distinguish these corrections from earlier delegation implementations.

Default remote CLI/MCP routing now uses the account client's stable owner even when a local node is running. It no longer inherits that node's authority. Keep using named targets. `--api` and `CONTROL_API` explicitly select the local API, which can execute work on its own node and discover peers but cannot independently execute peer work. Previous tasks owned by a node remain owned by it; inspect them through that worker's local API. They are not reassigned to the new client owner.

Existing restrictive host profiles need an explicit rule for the requesting client owner, or `"@orchestrator": ["*"]`, to accept account-client execution on that host. Newly generated host profiles include the account-client rule. Do not put account or superuser keys in worker configuration, environments, or files accessible to worker commands. Installation keys remain machine-bound.

This protects the Control execution API. It does not sandbox providers, block SSH or other external tools, protect an orchestrator's stolen account credentials, or make a fully compromised OS trustworthy. Someone who controls a worker's private key can attempt the exact instructions still authorized for that worker, but cannot turn those grants into unrelated commands at an uncompromised destination.

## Hybrid System instructions

A [Hybrid System companion](installation.md#hybrid-user-and-system-contexts) requires exact grants even from account clients. An explicit request to `NAME-system` makes the shared CLI/MCP client obtain a destination-owned grant for that operation before sending it. The subject is that client's own authenticated transport identity, not an ambient User-worker permission. Ordinary destinations still reject client delegation subjects. Existing worker grants, expiry, revocation, task ownership and idempotency rules remain unchanged. Discovery and account-owned grant management do not need an additional grant.

A [task check](protocol.md#task-checks) there uses its own exact single-use `tasks.check` grant, which cannot start the task and never uses the submission's grant. The companion cannot coordinate nested workflows or delegated `peers.call` operations. Use the User context as coordinator and explicitly name the System context in the authorized plan. Closing a synchronous call revokes its temporary grant. Accepted task grants remain active for durable work and reconciliation; a lost response never triggers a replay. User errors and logout never authorize System fallback. The System local API remains privileged, so its root/SYSTEM-owned credential must stay inaccessible to the User profile.

Encrypted secret administration uses separate fixed fleet-owner routes, not execution delegation. It requires destination `secrets.manage` permission and an explicit target, including for System. This grants no general RPC, peer execution or value-read authority to browsers or workers. See [remote secret administration](secrets.md#manage-a-worker-from-the-orchestrator). A secret's [use policy](secrets.md#restrict-where-a-secret-can-be-used) is enforced by the destination for every caller, including delegated workers, and an instruction grant cannot widen it.

Gateway proxy administration likewise uses fixed owner-only management routes and requires `proxy.manage` account permission. It discovers native worker interfaces and changes only the worker's managed CONNECT listener. It grants no shell, secret, or general execution access. An explicitly selected instruction-only System companion can permit this fixed management operation independently of execution delegation. Clients never switch context or elevate automatically. Nodes already routed through another gateway proxy do not advertise hosting support. See [proxy settings](gateway-proxy.md#managed-listener).

An [interactive shell](protocol.md#interactive-shells) requires worker opt-in and `shell.open` permission. Only the account client opening the session can hold its exact grant on an instruction-only destination. Grants cannot transfer an interactive shell to a worker. Revocation, expiry, or disconnect closes the terminal rather than leaving a persistent process to reattach to.
