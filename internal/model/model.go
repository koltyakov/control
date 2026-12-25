package model

import (
	"encoding/json"
	"github.com/koltyakov/control/internal/buildinfo"
	"time"
)

const Version = "1"

type Capability struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type Node struct {
	UserID         string            `json:"userId,omitempty"`
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	PublicKey      []byte            `json:"publicKey"`
	OS             string            `json:"os"`
	Labels         map[string]string `json:"labels,omitempty"`
	Capabilities   []Capability      `json:"capabilities"`
	Online         bool              `json:"online"`
	LastSeen       time.Time         `json:"lastSeen"`
	System         *SystemInfo       `json:"system,omitempty"`
	Software       buildinfo.Info    `json:"software"`
	Disabled       bool              `json:"disabled,omitempty"`
	ControlPending bool              `json:"controlPending,omitempty"`
	Managed        bool              `json:"managed,omitempty"`
	ClientSessions bool              `json:"clientSessions,omitempty"`
	ClientOwners   bool              `json:"clientOwners,omitempty"`
	ClientOwner    string            `json:"clientOwner,omitempty"`
	PeerChannels   bool              `json:"peerChannels,omitempty"`
	TrickleICE     bool              `json:"trickleICE,omitempty"`
	WakeInterfaces []WakeInterface   `json:"wakeInterfaces,omitempty"`
	LANDiscovery   bool              `json:"lanDiscovery,omitempty"`
	LANPeers       []LANPeer         `json:"lanPeers,omitempty"`
	// RunAs is "system" for a boot-time service account and "user" for a login
	// session. Older nodes omit it.
	RunAs           string `json:"runAs,omitempty"`
	InstructionOnly bool   `json:"instructionOnly,omitempty"`
	// MachineStatePush asks the gateway to hint at policy changes on this connection.
	MachineStatePush bool `json:"machineStatePush,omitempty"`
	// Hybrid pairing is assigned by the gateway from redeemed invitations.
	HybridID   string `json:"hybridId,omitempty"`
	HybridRole string `json:"hybridRole,omitempty"`
	// GatewayWake means the node accepts wake requests relayed by the gateway
	// for its fleet owner, because its allow rules let account clients call
	// network.wake. Older nodes omit it and are never selected.
	GatewayWake bool `json:"gatewayWake,omitempty"`
	// GatewayStartup accepts fixed startup-context management requests.
	GatewayStartup bool `json:"gatewayStartup,omitempty"`
	// GatewayProxyManagement supports worker-local explicit proxy settings.
	GatewayProxyManagement bool `json:"gatewayProxyManagement,omitempty"`
	// ProxyManagementPending is a gateway-owned durable uncertainty fence.
	ProxyManagementPending bool `json:"proxyManagementPending,omitempty"`
	// SecretManagementKey is a process-local P-256 public key for encrypted writes.
	SecretManagementKey []byte `json:"secretManagementKey,omitempty"`
	// SecretPolicy accepts policy-bearing envelopes and listings. Older
	// workers omit it, and clients never send them a policy they would ignore.
	SecretPolicy bool `json:"secretPolicy,omitempty"`
	// ConsoleEvents means this worker answers sealed event reads that its
	// gateway relays for the fleet owner's browser. Older workers omit it.
	ConsoleEvents bool `json:"consoleEvents,omitempty"`
	// LargePackets advertises that this receiver accepts 64 KiB carrier packets.
	LargePackets bool `json:"largePackets,omitempty"`
	// ExecutionAuthority is assigned by the gateway, never by enrollment metadata.
	ExecutionAuthority    bool `json:"executionAuthority,omitempty"`
	InstructionDelegation bool `json:"instructionDelegation,omitempty"`
	// FleetVaultCheck means this worker asks its gateway for a fleet vault
	// decision before admitting new peer work. Workers advertise it only to a
	// gateway that advertises the check; older workers omit it.
	FleetVaultCheck bool `json:"fleetVaultCheck,omitempty"`
	// UpdateUntil is gateway-owned display grace, not connection presence.
	UpdateUntil time.Time `json:"updateUntil,omitzero"`
	// GatewayReconnectUntil covers just the connection closed by a gateway
	// switch. Unlike a node's own restart, it ends at registration.
	GatewayReconnectUntil time.Time `json:"gatewayReconnectUntil,omitzero"`
	// ProxyEndpoints are explicitly configured CONNECT proxies on this worker.
	// Readiness is reported separately in health; advertisement is not proof.
	ProxyEndpoints []ProxyEndpoint `json:"proxyEndpoints,omitempty"`
	// GatewayProxy reports this node's configured route, not connection health.
	// It is retained by the gateway for owner status, not peer discovery.
	GatewayProxy *GatewayProxy `json:"gatewayProxy,omitempty"`
	// OwnerLabels, RemovedLabels and NodeLabels are gateway-owned directory
	// fields, present only when the fleet owner has a label overlay. Labels is
	// then the effective set; NodeLabels is the node's signed registration.
	OwnerLabels   map[string]string `json:"ownerLabels,omitempty"`
	RemovedLabels []string          `json:"removedLabels,omitempty"`
	NodeLabels    map[string]string `json:"nodeLabels,omitempty"`
}

type Artifact struct {
	Node    string    `json:"node"`
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	SHA256  string    `json:"sha256"`
	Created time.Time `json:"created"`
	Grant   string    `json:"grant,omitempty"`
}

type Input struct {
	Artifact Artifact `json:"artifact"`
	Path     string   `json:"path"`
}

type TaskSpec struct {
	ID             string          `json:"id,omitempty"`
	Capability     string          `json:"capability"`
	Args           json.RawMessage `json:"args"`
	Inputs         []Input         `json:"inputs,omitempty"`
	Outputs        []string        `json:"outputs,omitempty"`
	TimeoutSeconds int             `json:"timeoutSeconds,omitempty"`
	LeaseID        string          `json:"leaseId,omitempty"`
	// Tags are owner metadata for listing and cancel-by-tag; see task_tags.go.
	Tags []string `json:"tags,omitempty"`
}

type Lease struct {
	ID      string    `json:"id"`
	Owner   string    `json:"owner"`
	Expires time.Time `json:"expires"`
}

type PeerSession struct {
	ID       string     `json:"id"`
	Peer     string     `json:"peer"`
	PeerName string     `json:"peerName,omitempty"`
	Lane     string     `json:"lane"`
	Mode     string     `json:"mode"`
	Outgoing int        `json:"outgoingStreams"`
	Incoming int        `json:"incomingStreams"`
	Route    *PeerRoute `json:"route,omitempty"`
	// LastDirect summarizes the latest direct attempt for relay sessions.
	LastDirect *DirectAttemptBrief `json:"lastDirect,omitempty"`
}

// PeerRoute describes the selected path without exposing addresses or ICE credentials.
type PeerRoute struct {
	Kind            string `json:"kind"`
	LocalCandidate  string `json:"localCandidate,omitempty"`
	RemoteCandidate string `json:"remoteCandidate,omitempty"`
	Protocol        string `json:"protocol,omitempty"`
}

// TransportStats are cumulative peer-transport counters for local diagnostics.
type TransportStats struct {
	GatewayReconnects      int64 `json:"gatewayReconnects"`
	GatewayConnectFailures int64 `json:"gatewayConnectFailures"`
	DirectSessions         int64 `json:"directSessions"`
	RelaySessions          int64 `json:"relaySessions"`
	RelayFallbacks         int64 `json:"relayFallbacks"`
	LinkOverflows          int64 `json:"linkOverflows"`
	// SessionCloses counts peer sessions that closed while streams were
	// active, by cause. Older nodes omit it.
	SessionCloses map[string]int64 `json:"sessionCloses,omitempty"`
	LookupHits    int64            `json:"lookupHits"`
	LookupMisses  int64            `json:"lookupMisses"`
	// GatewayIdleCloses counts gateway sockets closed after heartbeat silence.
	GatewayIdleCloses int64 `json:"gatewayIdleCloses,omitempty"`
	// UDPReceiveBufferBytes is the smallest effective WebRTC UDP receive
	// buffer the operating system granted; zero means none was opened yet.
	UDPReceiveBufferBytes int64 `json:"udpReceiveBufferBytes,omitempty"`
	// Direct-attempt counters. Older nodes omit them; absence means unknown.
	DirectAttempts          int64 `json:"directAttempts,omitempty"`
	DirectFailures          int64 `json:"directFailures,omitempty"`
	DirectSkipped           int64 `json:"directSkipped,omitempty"`
	AttemptStatsUnavailable int64 `json:"attemptStatsUnavailable,omitempty"`
	// WebRTC UDP socket telemetry from Control's network layer.
	STUNSocketsOpen      int64 `json:"stunSocketsOpen,omitempty"`
	STUNSocketsUntracked int64 `json:"stunSocketsUntracked,omitempty"`
	SocketWriteErrors    int64 `json:"socketWriteErrors,omitempty"`
}

type TaskLogChunk struct {
	Data     []byte `json:"data,omitempty"`
	Offset   int64  `json:"offset"`
	Terminal bool   `json:"terminal"`
	Error    string `json:"error,omitempty"`
}

type Task struct {
	ID             string          `json:"id"`
	Owner          string          `json:"owner"`
	Spec           TaskSpec        `json:"spec"`
	State          string          `json:"state"`
	Phase          string          `json:"phase,omitempty"`
	Created        time.Time       `json:"created"`
	Updated        time.Time       `json:"updated"`
	Result         json.RawMessage `json:"result,omitempty"`
	ResultArtifact *Artifact       `json:"resultArtifact,omitempty"`
	Artifacts      []Artifact      `json:"artifacts,omitempty"`
	Error          string          `json:"error,omitempty"`
	// CompletionPersistenceFailed means the worker could not confirm the
	// terminal record write. The provider may already have succeeded.
	CompletionPersistenceFailed bool `json:"completionPersistenceFailed,omitempty"`
	// Usage is the terminal command invocation's resource accounting, if any.
	Usage *CommandUsage `json:"usage,omitempty"`
	// OutputProgress is observed when an executing task is read and is never
	// persisted. Older workers omit it; absence means unknown, not silent.
	OutputProgress *OutputProgress `json:"outputProgress,omitempty"`
	// LogError says why the worker could not keep this task's log. The program
	// was not affected; output beyond the log file survives at most as a tail.
	LogError string `json:"logError,omitempty"`
	// Pruned marks a terminal task whose record, logs, result, and workspace
	// were removed by retention. Its ID still cannot be resubmitted.
	Pruned bool `json:"pruned,omitempty"`
}

// OutputProgress distinguishes a working task from a silent one. The worker
// measures the silence, so the reader's clock does not matter.
type OutputProgress struct {
	Bytes int64 `json:"bytes"`
	// SilentSeconds counts from the last write, or from the start of execution
	// when nothing has been written.
	SilentSeconds int64 `json:"silentSeconds"`
}

func (t Task) Terminal() bool {
	return t.State == "succeeded" || t.State == "failed" || t.State == "cancelled" || t.State == "interrupted"
}

type Request struct {
	Version string          `json:"version"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
	// Deadline is enforced by the receiving node, including through a relay.
	Deadline    time.Time    `json:"deadline,omitempty"`
	Delegation  string       `json:"delegation,omitempty"`
	Delegations []Delegation `json:"delegations,omitempty"`
	// SubmissionID is a fresh RPC nonce, never a durable task ID.
	SubmissionID string `json:"submissionId,omitempty"`
}

// TaskSubmissionReceipt describes only this RPC's acceptance decision. It is
// never persisted in a Task or restored by tasks.get.
type TaskSubmissionReceipt struct {
	ID     string `json:"id"`
	TaskID string `json:"taskId"`
	Status string `json:"status"` // accepted, existing, or rejected before adoption
}

type Response struct {
	Result     json.RawMessage        `json:"result,omitempty"`
	Error      string                 `json:"error,omitempty"`
	Code       string                 `json:"code,omitempty"`
	Outcome    string                 `json:"outcome,omitempty"`
	Submission *TaskSubmissionReceipt `json:"submission,omitempty"`
}

func JSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
