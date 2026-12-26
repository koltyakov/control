package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/browser"
	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/desktop"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/runbooks"
	"github.com/koltyakov/control/internal/upload"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type uploadProgressKey struct{}

// Events and skill cache hints start with per-request protocol negotiation.
const modernMCPProtocol = "2026-07-28"

func modernMCPRequest(meta map[string]any) bool {
	version, _ := meta[mcp.MetaKeyProtocolVersion].(string)
	return version >= modernMCPProtocol
}

// MCPServer builds a server for any transport. Use ServeMCP for a session that
// also delivers events as they happen.
func (c Client) MCPServer() *mcp.Server { return c.mcpServer(nil) }

func (c Client) mcpServer(push *eventPush) *mcp.Server {
	caps := &mcp.ServerCapabilities{
		Logging:   &mcp.LoggingCapabilities{}, //nolint:staticcheck // Preserve the SDK's default for clients using legacy initialization.
		Resources: &mcp.ResourceCapabilities{},
	}
	caps.AddExtension(mcpSkillsExtension, nil)
	caps.AddExtension(mcpEventsExtension, nil)
	server := mcp.NewServer(&mcp.Implementation{Name: "control", Version: buildinfo.Version}, &mcp.ServerOptions{Instructions: serverInstructions, Capabilities: caps})
	if err := addControlSkill(server); err != nil {
		// All inputs are compile-time assets, independent of the host or client.
		panic(fmt.Sprintf("invalid embedded Control skill: %v", err))
	}
	if err := c.addMCPEvents(server, push); err != nil {
		panic(fmt.Sprintf("register MCP events: %v", err)) // Only a method name the SDK defines itself.
	}
	add := func(name, description, method string, properties map[string]any, required []string, transform func(map[string]json.RawMessage) (string, any, error)) {
		input := map[string]any{"type": "object", "properties": properties}
		if len(required) > 0 {
			input["required"] = required
		}
		server.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: input}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args := map[string]json.RawMessage{}
			if err := json.Unmarshal(toolArguments(request), &args); err != nil {
				return inputError(err), nil
			}
			if err := knownFields(args, properties); err != nil {
				return inputError(err), nil
			}
			// The caller already holds the submitted specification. Repeating
			// it, including inline scripts, on every acceptance and wait only
			// consumes agent context; control_task_get can request it.
			omitSpec := taskResultTools[name]
			if raw, ok := args["includeSpec"]; ok && name == "control_task_get" {
				var include bool
				if err := json.Unmarshal(raw, &include); err != nil {
					return inputError(err), nil
				}
				omitSpec = !include
				delete(args, "includeSpec")
			}
			for _, key := range required {
				if _, ok := args[key]; !ok {
					return inputError(fmt.Errorf("missing required field %s", key)), nil
				}
			}
			target, params, err := transform(args)
			if err != nil {
				return inputError(err), nil
			}
			actualMethod := method
			if method == "" {
				if err = json.Unmarshal(args["method"], &actualMethod); err != nil {
					return inputError(err), nil
				}
			}
			var result json.RawMessage
			if actualMethod == "tasks.start" && method != "" {
				// Assign the ID before sending, as the CLI does, so a lost
				// reply can be reconciled instead of resubmitted.
				spec, err := decodeTaskSpec(params)
				if err != nil {
					return inputError(err), nil
				}
				// The caller does not hold a plan whose select/each targets
				// the client resolved, so return its specification.
				omitSpec = omitSpec && !hasWorkflowPlacement(spec)
				if _, err = c.StartTask(ctx, target, spec, &result); err != nil {
					return toolError(err), nil
				}
			} else if wait, notify := progressWaitSeconds(name, args), newProgressNotifier(ctx, request); wait > 0 && notify != nil {
				// Only a client progress token changes how a wait is polled.
				result, err = c.waitTaskWithProgress(ctx, target, args, wait, notify)
				notify.stop()
				if err != nil {
					return toolError(err), nil
				}
			} else if err = c.Call(ctx, target, actualMethod, params, &result); err != nil {
				return toolError(err), nil
			}
			if omitSpec {
				result = WithoutTaskSpec(result)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: toolText(result)}}}, nil
		})
	}
	text := map[string]any{"type": "string"}
	object := map[string]any{"type": "object"}
	normal := func(args map[string]json.RawMessage) (string, any, error) {
		var target string
		if b, ok := args["node"]; ok {
			if err := json.Unmarshal(b, &target); err != nil {
				return "", nil, err
			}
		}
		delete(args, "node")
		return target, args, nil
	}
	nested := func(field string) func(map[string]json.RawMessage) (string, any, error) {
		return func(args map[string]json.RawMessage) (string, any, error) {
			target, _, err := normal(args)
			params := args[field]
			if len(params) == 0 {
				params = model.JSON(map[string]any{})
			}
			return target, params, err
		}
	}
	add("control_activities", "Read a pool-wide activity snapshot, including all registered machines, availability, tasks from all owners, concurrency pool limits/usage/queues, transfers, tunnels, direct/TURN/gateway-relay connection counts, and cached system metrics. Unavailable nodes are reported individually; missing older pool readings mean unknown. Requires activities.list permission on the observed nodes.", "activities.pool", map[string]any{"nodes": map[string]any{"type": "array", "items": text}, "recent": map[string]any{"type": "integer", "minimum": 0, "maximum": 64}}, nil, normal)
	add("control_system", "Read OS, architecture, CPU, RAM, disk, and optional GPU/NPU inventory from a node's cached system sample. system.os and system.arch describe the node runtime; prefer native target builds and verify the native host if emulation is suspected. GPU kind identifies discrete, integrated, virtual, or npu hardware; absent kind is unknown. Utilization and dedicated-memory used/total depend on driver support; absent readings are unknown, not zero. Set refresh to request a new sample.", "system.info", map[string]any{"node": text, "refresh": map[string]any{"type": "boolean"}}, []string{"node"}, normal)
	add("control_describe", "Inspect capability schemas, target system.os and system.arch, concurrency pool limits, inUse and queued counts, and runbooks from project/global and authorized worker stores. Prefer native target builds, not the orchestrator's platform; verify the native host if emulation is suspected. Busy does not mean unavailable for independent work. Read matching shared or machine-specific runbooks before ad-hoc probing or asking which application or secret names to use. Source errors do not mean no runbooks exist. For GUI work, check configured desktop.run backends; full CLI mode loads upstream version, desktop/platform skills and status through control_desktop. Presence is not desktop permission.", "node.describe", map[string]any{"node": text, "view": map[string]any{"type": "string", "enum": []string{"full"}, "description": "full adds live connections, sessions and transport counters, which control_diagnostics also reports."}}, []string{"node"}, normal)
	add("control_select", "Select an online enabled machine by capability, labels and fresh resources. Excludes known leases and update reservations. Resource constraints require fresh health; selection does not reserve capacity. GPU constraints (gpuKind, gpuVendor, minGpuMemoryBytes for dedicated capacity, minGpuFreeMemoryBytes for currently unused dedicated memory) must all be met by one device; unclassified kinds, unreported vendors and missing memory readings are unknown and never match. GPU-constrained results include gpuConstraints: true.", "nodes.select", map[string]any{"labels": object, "capability": text, "minMemoryBytes": map[string]any{"type": "integer", "minimum": 0}, "minDiskBytes": map[string]any{"type": "integer", "minimum": 0}, "maxCpuPercent": map[string]any{"type": "number", "minimum": 0, "maximum": 100}, "requireFresh": map[string]any{"type": "boolean"}, "gpuKind": map[string]any{"type": "string", "enum": []string{model.GPUDiscrete, model.GPUIntegrated, model.GPUVirtual, model.GPUNPU}}, "gpuVendor": map[string]any{"type": "string", "maxLength": 32, "description": "Reported vendor such as NVIDIA, AMD, Intel, Apple or Qualcomm; case-insensitive"}, "minGpuMemoryBytes": map[string]any{"type": "integer", "minimum": 0}, "minGpuFreeMemoryBytes": map[string]any{"type": "integer", "minimum": 0}}, nil, normal)
	add("control_diagnostics", "Read bounded task cleanup, artifact budget, MCP startup and transport diagnostics. Uses cached system samples and excludes task arguments, credentials and addresses. directAttempts explains relay fallback per peer (stage, failure, signals); stunSockets.gathering shows which local paths reach STUN. Read before packet capture.", "diagnostics.get", map[string]any{"node": text, "peer": map[string]any{"type": "string", "description": "Peer name or ID: adds candidates, pairs, sockets and checks."}}, []string{"node"}, normal)
	add("control_call", "Call a node method or capability with structured params. Discover capabilities first. exec.run envSecrets maps application environment variables to worker-local secret names; stdinSecret supplies exact stdin bytes instead of literal stdin. Secret-bearing output/errors and completion-delayed logs are masked, files are not. Without references, exec.run output is not secret-masked. Use names, never literal credential values or shell secret retrieval. Also supports artifacts.pull/grant, tasks.list, and mcp.request; list artifacts with control_artifacts. For GUI work prefer control_desktop, with native secret references for credential input.", "", map[string]any{"node": text, "method": text, "params": object}, []string{"method"}, nested("params"))
	add("control_task_start", "Submit a tracked task and return after durable acceptance without waiting for completion. Independent tasks can run on the same worker in parallel; busy is not an exclusion. task has capability, args, optional id, timeoutSeconds, inputs [{artifact,path}], and outputs [relative paths]. Reuse the task ID to reconcile an uncertain submission. The result omits the submitted spec.", "tasks.start", map[string]any{"node": text, "task": object}, []string{"node", "task"}, nested("task"))
	add("control_delegate", "Execute one orchestrator-authorized JSON instruction on target through worker node. Prepares a destination-owned, instruction-bound grant. Worker credentials alone cannot execute peer commands. Use tasks.start with an explicit ID for durable child work; synchronous instructions are single-use.", "peers.call", map[string]any{"node": text, "target": text, "method": text, "params": object}, []string{"node", "target", "method", "params"}, normal)
	add("control_access_list", "List this orchestrator owner's instruction-bound grants at node, including idle expiry. Does not list other owners' grants.", "access.list", map[string]any{"node": text}, []string{"node"}, normal)
	add("control_access_revoke", "Revoke this owner's grant at node and cancel associated tasks and streams. Cannot undo completed effects. Idempotent when the grant is absent.", "access.revoke", map[string]any{"node": text, "id": text}, []string{"node", "id"}, normal)
	add("control_task_get", "Read task status, result, and artifact references. Set waitSeconds (up to 60) to wait for completion instead of polling; a non-terminal result means the wait elapsed. Older nodes answer immediately. outputProgress shows live silence. The submitted spec is omitted unless includeSpec is true.", "tasks.get", map[string]any{"node": text, "id": text, "waitSeconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 60}, "includeSpec": map[string]any{"type": "boolean"}}, []string{"node", "id"}, normal)
	add("control_tasks", "List task summaries; continue with nextCursor.", "tasks.page", map[string]any{"node": text, "cursor": text, "states": map[string]any{"type": "array", "items": text}, "updatedSince": text, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 200}}, []string{"node"}, normal)
	add("control_task_cancel", "Cancel a queued or running task. The result omits the submitted spec.", "tasks.cancel", map[string]any{"node": text, "id": text}, []string{"node", "id"}, normal)
	add("control_task_logs", "Read up to 64 KiB of task logs from a byte offset. Returns the next offset. Logs keep the first 10 MiB, or less with logError; if output went on, a read reaching that end also reports omitted, tailOffset and size. tail: true reads the retained final 1 MiB by absolute offset, starting at tailOffset when offset is earlier; use offset size-65536 for the last chunk. Without a tail, or on older workers, tail reads return ordinary head text without tail: true.", "tasks.logs", map[string]any{"node": text, "id": text, "offset": map[string]any{"type": "integer"}, "tail": map[string]any{"type": "boolean"}}, []string{"node", "id"}, normal)
	add("control_mcp_discover", "List configured MCP servers, or discover a server's tools and input schemas. Requires execution authority; selecting a server may start its configured process or remote session.", "mcp.discover", map[string]any{"node": text, "server": text}, []string{"node"}, normal)
	add("control_mcp_call", "Invoke an installed MCP tool on the selected node. Tool-reported isError is a failure with unknown effects, not permission to retry. Use a tracked mcp.call task to retain the full result, including partial output on failure.", "mcp.call", map[string]any{"node": text, "server": text, "tool": text, "arguments": object}, []string{"node", "server", "tool"}, normal)
	add("control_desktop", "Operate the worker's full agent-desktop CLI or protected native adapter. Discover desktop.run and configured backends first. Full request: {command:cli,args:[list-apps]}, with optional non-secret stdin; all installed upstream commands are forwarded with no command whitelist. Load desktop/platform skills through this route. Native setValue accepts secret references. Both modes serialize desktop access and mask text; no raw task logs. Binary artifacts are not masked; physical input and clipboard access need approval. Use tracked tasks for artifacts, retained partial failures and reconciliation; never replay uncertain effects.", "desktop.run", map[string]any{"node": text, "request": desktop.Schema()}, []string{"node", "request"}, func(args map[string]json.RawMessage) (string, any, error) {
		target, params, err := nested("request")(args)
		if err != nil {
			return "", nil, err
		}
		if _, err := desktop.Decode(args["request"]); err != nil {
			return "", nil, err
		}
		return target, params, nil
	})
	add("control_artifact_export", "Publish a file or directory, path relative to the node's workDir, as an immutable downloadable artifact. A directory becomes one deterministic NAME.tar archive (node.describe.artifactExport: tar-v1); nothing extracts it automatically.", "artifacts.export", map[string]any{"node": text, "path": text}, []string{"node", "path"}, normal)
	add("control_artifact_deliver", "Tell the source node to deliver an artifact directly to another node, without passing bytes through the orchestrator.", "artifacts.deliver", map[string]any{"node": text, "id": text, "target": text}, []string{"node", "id", "target"}, normal)
	add("control_browser", "Run the worker's opt-in agent-browser CLI. request has args, optional session and non-secret stdin. Load --version and skills get core first. Default state is private to this profile/owner. CLI inputs are task-visible; no secret-reference substitution. Text results are masked, live frames/files/upstream activity are not. Pause automation for manual login/2FA through a forwarded dashboard. Never replay uncertain effects.", "browser.run", map[string]any{"node": text, "request": browser.Schema()}, []string{"node", "request"}, func(args map[string]json.RawMessage) (string, any, error) {
		target, params, err := nested("request")(args)
		if err != nil {
			return "", nil, err
		}
		if _, err := browser.Decode(args["request"]); err != nil {
			return "", nil, err
		}
		return target, params, nil
	})
	local := func(name, description string, properties map[string]any, required []string, call func(context.Context, json.RawMessage) (any, error)) {
		input := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
		if len(required) > 0 {
			input["required"] = required
		}
		server.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: input}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			raw := toolArguments(request)
			fields := map[string]json.RawMessage{}
			if err := json.Unmarshal(raw, &fields); err != nil {
				return inputError(err), nil
			}
			if err := knownFields(fields, properties); err != nil {
				return inputError(err), nil
			}
			ctx = context.WithValue(ctx, uploadProgressKey{}, request)
			result, err := call(ctx, raw)
			if err != nil {
				return toolError(err), nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: toolText(model.JSON(result))}}}, nil
		})
	}
	local("control_nodes", "List fleet JSON. Omitted options preserve full records, including labels and capability schemas. Set compact: true for identity, OS/arch, version, online/lastSeen, disabled/controlPending, runAs, instructionOnly and Hybrid pairing metadata without schemas or resource details. Optional node filters by exact case-sensitive name or stable ID and returns a JSON array; an unknown machine is an error, not a fallback. Projection is client-side and does not refresh resources or connect to workers. Hybrid contexts share gateway-owned hybridId and identify user/system with hybridRole. Default to User; explicitly choose the paired System context only for authorized operations requiring elevation, never as a blind retry of failed or uncertain User work.", map[string]any{"node": map[string]any{"type": "string", "minLength": 1}, "compact": map[string]any{"type": "boolean"}}, nil, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var input struct {
			Node    *string `json:"node"`
			Compact bool    `json:"compact"`
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&input); err != nil {
			return nil, err
		}
		q := MachineQuery{Compact: input.Compact}
		if input.Node != nil {
			if *input.Node == "" {
				return nil, fmt.Errorf("node requires a nonempty machine name or stable ID")
			}
			q.Node = *input.Node
		}
		return c.Machines(ctx, q)
	})
	local("control_artifacts", "List a node's visible artifacts newest first as compact summaries with total count and bytes. Continue with nextCursor; limit 1..200, default 50. An artifact ID is its SHA-256 digest. Use control_call artifacts.list with id for a full reference.", map[string]any{"node": text, "cursor": text, "limit": map[string]any{"type": "integer", "minimum": 1, "maximum": model.MaxArtifactPage}}, []string{"node"}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var q ArtifactQuery
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&q); err != nil {
			return nil, err
		}
		return c.Artifacts(ctx, q)
	})
	local("control_browser_view", "Forward an already started agent-browser dashboard on the worker to a local loopback URL. This is interactive access to every session in that dashboard namespace, not read-only viewing. Does not start a browser/dashboard or verify readiness. The forward survives this tool call until control_forward_stop or MCP exit; stopping it does not close the worker browser/dashboard. The URL is on this MCP server host. Live frames and user input are not redacted or recorded by Control. Read https://github.com/koltyakov/control/blob/main/docs/browser.md#mcp-workflow before dashboard setup, human takeover or cleanup.", map[string]any{"node": text, "port": map[string]any{"type": "integer", "minimum": 1, "maximum": 65535}, "listen": text}, []string{"node"}, func(ctx context.Context, raw json.RawMessage) (any, error) {
		var spec BrowserViewSpec
		if err := json.Unmarshal(raw, &spec); err != nil {
			return nil, err
		}
		_, info, err := c.StartBrowserView(ctx, spec)
		return info, err
	})
	for _, resume := range []bool{false, true} {
		name, description := "control_upload", "Stream one regular file from the MCP server host into a worker workspace. Requires node, explicit id, localPath, and remote path. Uses bounded binary streaming, SHA-256 verification, and atomic no-overwrite publication. Does not require a desktop or local enrolled node. Never upload using repeated files.write calls. After failure query control_upload_status, then explicitly resume; never retry an uncertain upload with a new ID."
		required := []string{"node", "id", "localPath", "path"}
		if resume {
			name = "control_upload_resume"
			description = "Explicitly resume a retained upload after inspecting its status. localPath is on the MCP server host and must match the original content. Reuses the pinned worker identity and verifies its durable prefix. Does not silently start a replacement or overwrite files."
			required = []string{"node", "id", "localPath"}
		}
		description += " Requires an unleased destination, including for the lease owner. Upload before acquiring an execution lease; status and abort remain available during it."
		properties := map[string]any{"node": text, "id": text, "localPath": text, "timeoutSeconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 86400}}
		if !resume {
			properties["path"] = text
		}
		local(name, description, properties, required, func(ctx context.Context, args json.RawMessage) (any, error) {
			var q UploadSpec
			if err := json.Unmarshal(args, &q); err != nil {
				return nil, err
			}
			q.Resume = resume
			if request, ok := ctx.Value(uploadProgressKey{}).(*mcp.CallToolRequest); ok && request.Params.GetProgressToken() != nil {
				q.Progress = func(p upload.Result) {
					progressCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					_ = request.Session.NotifyProgress(progressCtx, &mcp.ProgressNotificationParams{ProgressToken: request.Params.GetProgressToken(), Progress: float64(p.Offset), Total: float64(p.Size), Message: "Upload " + p.State})
				}
			}
			return c.Upload(ctx, q)
		})
	}
	for _, abort := range []bool{false, true} {
		name, description := "control_upload_status", "Read this owner's upload checkpoint or published receipt. A missing/expired record does not prove publication never occurred. Does not transfer bytes or replay publication."
		if abort {
			name = "control_upload_abort"
			description = "Abandon inactive upload staging. Never deletes or rolls back a published destination. An active upload must first be cancelled and inspected."
		}
		local(name, description, map[string]any{"node": text, "id": text}, []string{"node", "id"}, func(ctx context.Context, args json.RawMessage) (any, error) {
			var q struct {
				Node string `json:"node"`
				ID   string `json:"id"`
			}
			if err := json.Unmarshal(args, &q); err != nil {
				return nil, err
			}
			result, err := c.UploadState(ctx, q.Node, q.ID, abort)
			if summary, ok := result.(DirUploadResult); ok && err != nil && summary.NodeID != "" {
				err = &DirUploadError{Result: summary, Err: err}
			}
			return result, err
		})
	}
	local("control_runbooks", "Discover shared or machine-specific operational instructions. requires is agent-friendly guidance: plain text, a list, or optional structured details, preserved even when full content is omitted. Use the user's task and worker evidence to choose a suitable machine; do not invent fixed OS, GPU, or capability constraints. Optional node filters machine bindings and adds worker stores; local: true avoids worker contact. source and file read a complete exact-origin document, with node required for worker origins. Reports source errors and conflicts. Discovery does not execute instructions or retrieve secret values.", map[string]any{"node": text, "file": text, "source": text, "local": map[string]any{"type": "boolean"}}, nil, func(ctx context.Context, args json.RawMessage) (any, error) {
		var q runbooks.Query
		if err := json.Unmarshal(args, &q); err != nil {
			return nil, err
		}
		return c.Runbooks(ctx, q)
	})
	local("control_wake", "Send Wake-on-LAN to an offline fleet machine using verified LAN evidence. Prefers this host when a registered NIC matches, or its OS neighbor table matches the target's registered IP/MAC on the same local interface. A matching awake witness with a verified relationship to the target also qualifies this host. Otherwise selects an online verified worker. A standalone orchestrator needs no node enrollment. Optional from chooses a worker or local. No LAN labels or manual MACs are needed. Requires an account key and retained target wakeInterfaces. Success means packet sent, not awake. Never retries or switches sender after a wake-send failure.", map[string]any{"node": text, "from": text}, []string{"node"}, func(ctx context.Context, args json.RawMessage) (any, error) {
		var spec WakeSpec
		if err := json.Unmarshal(args, &spec); err != nil {
			return nil, err
		}
		return c.Wake(ctx, spec)
	})
	local("control_workflow_reconcile", "Inspect a retained workflow plan and query its stable child IDs after interruption or uncertainty. Queries up to eight children concurrently, with six seconds per child and thirty seconds overall. Returns plan-ordered summaries and bounded errors. Each step repeats its plan when; notStarted marks a step the finished coordinator never recorded and whose destination has no such task. complete requires every child to match its planned instruction and succeed. workflow_child_unverified means the instruction or output could not be matched. workflow_upstream_unverified means upstream evidence is missing; observedState is diagnostic only and cannot confirm success. Does not replay work or recreate grants.", map[string]any{"node": text, "id": text}, []string{"node", "id"}, func(ctx context.Context, args json.RawMessage) (any, error) {
		var q struct {
			Node string `json:"node"`
			ID   string `json:"id"`
		}
		if err := json.Unmarshal(args, &q); err != nil {
			return nil, err
		}
		request, _ := ctx.Value(uploadProgressKey{}).(*mcp.CallToolRequest)
		notify := newProgressNotifier(ctx, request)
		defer notify.stop()
		return c.reconcileWorkflow(ctx, q.Node, q.ID, reconcileProgress(notify))
	})
	c.addEventTools(local, text, object)
	local("control_guide", "Load workflow guidance, once per topic before that work. tasks: files, commands, concurrency, workflows, installs, uploads. network: grants, forwards, tunnels. secrets: command credentials.", map[string]any{"topic": map[string]any{"type": "string", "enum": guideTopics}}, []string{"topic"}, func(_ context.Context, args json.RawMessage) (any, error) {
		return loadGuide(args)
	})
	local("control_session", "Inspect this orchestrator process's role, stable task owner, live transport identity, connections, and port forwards. Does not enroll a fleet machine.", map[string]any{}, nil, func(ctx context.Context, _ json.RawMessage) (any, error) {
		return c.Session(ctx)
	})
	local("control_speedtest", "Run an on-demand Control connection test. Measures warmed round-trip latency, jitter, and sequential throughput in both directions over the actual WebRTC or relay bulk stream, with direct/TURN/gateway-relay route diagnostics when available. node is the destination; optional from selects a source worker instead of this orchestrator. Worker-to-worker bytes do not pass through the orchestrator. Requires account-client routing and connection.open permission at the destination, plus connection.test at the source. Uses 16 MiB per direction and 10 samples by default, capped at 256 MiB, 100 samples, and two minutes. Synthetic traffic uses bounded memory, verifies checksums, and leaves no files. Never retries a failed test automatically.", map[string]any{"node": text, "from": text, "bytes": map[string]any{"type": "integer", "minimum": 1, "maximum": 256 << 20}, "samples": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}}, []string{"node"}, func(ctx context.Context, args json.RawMessage) (any, error) {
		var spec ConnectionTestSpec
		if err := json.Unmarshal(args, &spec); err != nil {
			return nil, err
		}
		return c.TestConnection(ctx, spec)
	})
	local("control_clipboard_paste", "Paste this machine's clipboard onto a remote node. Text goes to its desktop clipboard; copied regular files stream into an existing dir relative to the worker's workDir, default '.'. Set reverse to paste the remote clipboard onto this machine, with dir then a local directory. Transfer happens only on this explicit call. Does not delete source files, overwrite files, or sync automatically. Requires clipboard.paste permission, or clipboard.open for reverse. The serving node must be unleased, including for the lease owner and reverse reads. Both desktops need clipboard access for text. Returns metadata only, never clipboard text. Do not read or transfer a user's clipboard without their request, and do not retry an uncertain paste.", map[string]any{"node": text, "dir": text, "reverse": map[string]any{"type": "boolean"}, "timeoutSeconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 86400}}, []string{"node"}, func(ctx context.Context, args json.RawMessage) (any, error) {
		var spec ClipboardSpec
		if err := json.Unmarshal(args, &spec); err != nil {
			return nil, err
		}
		return c.PasteClipboard(ctx, spec)
	})
	local("control_forward_start", "Start a process-owned forward. Default is loopback. reverse binds on node; socks or httpsProxy uses worker DNS and takes no address, reverse, or instruction-only target. httpsProxy returns proxyUrl and proxySpki for HTTP/2 CONNECT. allowNonLoopback exposes an open SOCKS proxy; set only on explicit request. Requires tcp.open or, for reverse, tcp.listen. No replay.", map[string]any{"node": text, "address": text, "listen": text, "reverse": map[string]any{"type": "boolean"}, "socks": map[string]any{"type": "boolean"}, "httpsProxy": map[string]any{"type": "boolean"}, "allowNonLoopback": map[string]any{"type": "boolean"}, "maxConnections": map[string]any{"type": "integer", "minimum": 0, "maximum": MaxProxyConnections}}, []string{"node"}, func(ctx context.Context, args json.RawMessage) (any, error) {
		var spec ForwardSpec
		if err := json.Unmarshal(args, &spec); err != nil {
			return nil, err
		}
		f, err := c.StartForward(ctx, spec)
		if err != nil {
			return nil, err
		}
		return f.Info(), nil
	})
	local("control_forward_list", "List active forwards, connection counts, limits, capacity rejections, and last errors for this process.", map[string]any{}, nil, func(context.Context, json.RawMessage) (any, error) {
		return c.Forwards(), nil
	})
	local("control_forward_stop", "Close this process's port forward by ID, including its listener and active sockets. Acknowledges and forgets a recently completed ID among the latest 32 completions; unknown or forgotten IDs fail. Does not stop the remote service or durable tasks.", map[string]any{"id": text}, []string{"id"}, func(_ context.Context, args json.RawMessage) (any, error) {
		var q struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(args, &q); err != nil {
			return nil, err
		}
		if err := c.StopForward(q.ID); err != nil {
			return nil, err
		}
		return map[string]bool{"stopped": true}, nil
	})
	local("control_tunnel_start", "Retain a forward or reverse TCP tunnel in this host's user tunnel service. Returns after durable acceptance, initially starting. Survives CLI/MCP exits and restores listeners after disconnects or restarts; never replays interrupted sockets. Requires an account login, fixed listen HOST:PORT, and an explicit id for reconciliation. ttlSeconds is optional; omitted or zero keeps it until disposed. Run control_tunnel_list to check active/retrying state. Never expose a non-loopback listener without the user's request.", map[string]any{"id": text, "node": text, "address": text, "listen": text, "reverse": map[string]any{"type": "boolean"}, "ttlSeconds": map[string]any{"type": "integer", "minimum": 0, "maximum": 31536000}}, []string{"id", "node", "address", "listen"}, func(ctx context.Context, args json.RawMessage) (any, error) {
		var spec PersistentTunnelSpec
		if err := json.Unmarshal(args, &spec); err != nil {
			return nil, err
		}
		return c.StartPersistentTunnel(ctx, spec)
	})
	local("control_tunnel_list", "List this host login's retained tunnels, including forward/reverse listeners, active/retrying state, absolute expiry, socket counts, and errors. Does not list another login's tunnels.", map[string]any{}, nil, func(ctx context.Context, _ json.RawMessage) (any, error) {
		return c.PersistentTunnels(ctx)
	})
	local("control_tunnel_dispose", "Durably remove a retained tunnel by ID, then close its listener and sockets. Prevents restoration after restart. Idempotent if absent. Does not stop destination services.", map[string]any{"id": text}, []string{"id"}, func(ctx context.Context, args json.RawMessage) (any, error) {
		var q struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(args, &q); err != nil {
			return nil, err
		}
		if err := c.DisposePersistentTunnel(ctx, q.ID); err != nil {
			return nil, err
		}
		return map[string]bool{"disposed": true}, nil
	})
	return server
}

// taskResultTools return a task record whose spec repeats the caller's input.
var taskResultTools = map[string]bool{"control_task_start": true, "control_task_get": true, "control_task_cancel": true}

// WithoutTaskSpec drops a task record's submitted specification, which the
// caller already holds, so CLI and MCP results do not repeat inline scripts.
func WithoutTaskSpec(data json.RawMessage) json.RawMessage {
	return withTaskTags(withoutField(data, "spec"), data)
}

// withoutField removes one top-level member while preserving the order and
// bytes of the others. Non-object results are returned unchanged.
func withoutField(data json.RawMessage, field string) json.RawMessage {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return data
	}
	out := []byte{'{'}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		var value json.RawMessage
		if err != nil || !ok || decoder.Decode(&value) != nil {
			return data
		}
		if key == field {
			continue
		}
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(out, model.JSON(key)...)
		out = append(out, ':')
		out = append(out, value...)
	}
	return append(out, '}')
}

// toolError reports a failure whose effects may be uncertain. Errors that
// already carry a delivery outcome keep it.
func toolError(err error) *mcp.CallToolResult {
	e := *model.OperationError(err, "unknown")
	var submit *TaskSubmitError
	if errors.As(err, &submit) {
		e.Message = submit.Error() // Keep the ID to reconcile.
	}
	var rule *EventSubscriptionError
	if errors.As(err, &rule) {
		// Keep which shares exist beside the error; the caller cannot look
		// them up after a lost reply.
		e.Message = rule.Error()
		payload := struct {
			*model.RPCError
			Result EventSubscriptionReport `json:"result"`
		}{&e, rule.Report}
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: toolText(model.JSON(payload))}}}
	}
	var directory *DirUploadError
	if errors.As(err, &directory) {
		// Keep the partial directory summary beside the error.
		payload := struct {
			*model.RPCError
			Result DirUploadResult `json:"result"`
		}{&e, directory.Result}
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: toolText(model.JSON(payload))}}}
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: toolText(model.JSON(&e))}}}
}

// inputError reports a request rejected before anything was sent.
func inputError(err error) *mcp.CallToolResult {
	return toolError(model.OperationError(err, "not_sent"))
}

// knownFields rejects arguments a tool's schema does not declare, so a
// misspelled option fails instead of silently taking its default.
func knownFields(args map[string]json.RawMessage, properties map[string]any) error {
	var unknown []string
	for key := range args {
		if _, ok := properties[key]; !ok {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	allowed := make([]string, 0, len(properties))
	for key := range properties {
		allowed = append(allowed, key)
	}
	sort.Strings(allowed)
	return fmt.Errorf("unknown argument %s; allowed: %s", strings.Join(unknown, ", "), strings.Join(allowed, ", "))
}

// decodeTaskSpec rejects unknown task fields, such as a misspelled timeout,
// before submission.
func decodeTaskSpec(params any) (model.TaskSpec, error) {
	raw, ok := params.(json.RawMessage)
	if !ok {
		raw = model.JSON(params)
	}
	var spec model.TaskSpec
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&spec); err != nil {
		return model.TaskSpec{}, fmt.Errorf("invalid task: %w", err)
	}
	return spec, nil
}

// toolArguments treats omitted or null tool arguments as an empty object, so
// tools without required fields accept calls that send no arguments at all.
func toolArguments(request *mcp.CallToolRequest) json.RawMessage {
	raw := bytes.TrimSpace(request.Params.Arguments)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return json.RawMessage("{}")
	}
	return request.Params.Arguments
}
