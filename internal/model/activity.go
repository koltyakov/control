package model

import (
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
)

// Activity contains operational metadata, never command arguments, prompts,
// environment variables, credentials, results, or log contents.
type Activity struct {
	ID            string    `json:"id"`
	Kind          string    `json:"kind"`
	Operation     string    `json:"operation"`
	Owner         string    `json:"owner"`
	Peer          string    `json:"peer,omitempty"`
	TaskID        string    `json:"taskId,omitempty"`
	State         string    `json:"state"`
	Phase         string    `json:"phase,omitempty"`
	Started       time.Time `json:"started"`
	Updated       time.Time `json:"updated"`
	Finished      time.Time `json:"finished,omitempty"`
	BytesDone     int64     `json:"bytesDone,omitempty"`
	TotalBytes    int64     `json:"totalBytes,omitempty"`
	BytesSent     int64     `json:"bytesSent,omitempty"`
	BytesReceived int64     `json:"bytesReceived,omitempty"`
}

type ActivityQuery struct {
	Recent int `json:"recent,omitempty"`
}

type PoolActivityQuery struct {
	Nodes  []string `json:"nodes,omitempty"`
	Recent int      `json:"recent,omitempty"`
}

type NodeActivitySnapshot struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	OS             string            `json:"os"`
	Labels         map[string]string `json:"labels,omitempty"`
	OwnerLabels    map[string]string `json:"ownerLabels,omitempty"` // Owner overlay, as in Node.
	RemovedLabels  []string          `json:"removedLabels,omitempty"`
	NodeLabels     map[string]string `json:"nodeLabels,omitempty"`
	Online         bool              `json:"online"`
	LastSeen       time.Time         `json:"lastSeen"`
	Software       buildinfo.Info    `json:"software"`
	Disabled       bool              `json:"disabled,omitempty"`
	ControlPending bool              `json:"controlPending,omitempty"`
	RunAs          string            `json:"runAs,omitempty"`
	HybridID       string            `json:"hybridId,omitempty"`
	HybridRole     string            `json:"hybridRole,omitempty"`
	// HybridExtended marks a pair created by extending an installed System
	// worker. Its contexts keep independent routing names.
	HybridExtended bool `json:"hybridExtended,omitempty"`
	// WakeVia names the online sender the console would use to wake this
	// offline machine; empty when none has a verified LAN relationship.
	WakeVia string `json:"wakeVia,omitempty"`
	// ConsoleEvents is the owner-visible position of the newest event that the
	// machine shares with the web console; absent when it shares none or is
	// offline. It holds no event content.
	ConsoleEvents *ConsoleEventPosition `json:"consoleEvents,omitempty"`
	// Status is ready for peer activity, summary for fresh owner health,
	// online for directory-only presence, update during managed updates,
	// offline, or unavailable.
	Status           string                 `json:"status"`
	UpdateState      string                 `json:"updateState,omitempty"`
	Error            string                 `json:"error,omitempty"`
	ObservedAt       time.Time              `json:"observedAt,omitempty"`
	Active           []Activity             `json:"active"`
	Recent           []Activity             `json:"recent"`
	ActiveCount      int                    `json:"activeCount"`
	Concurrency      *NodeConcurrency       `json:"concurrency,omitempty"`
	Omitted          int                    `json:"omitted,omitempty"`
	DirectSessions   int                    `json:"directSessions"`
	RelaySessions    int                    `json:"relaySessions"`
	ConnectionRoutes *ConnectionRouteCounts `json:"connectionRoutes,omitempty"`
	// ProxyEndpoints are owner-visible advertised gateway proxies and readiness.
	ProxyEndpoints  []ProxyEndpointStatus `json:"proxyEndpoints,omitempty"`
	GatewayProxy    *GatewayProxy         `json:"gatewayProxy,omitempty"`
	Tunnels         *TunnelCounts         `json:"tunnels,omitempty"`
	RetainedTunnels *TunnelCounts         `json:"retainedTunnels,omitempty"`
	LeaseOwner      string                `json:"leaseOwner,omitempty"`
	LeaseExpires    time.Time             `json:"leaseExpires,omitempty"`
	Leased          bool                  `json:"leased,omitempty"`
	System          *SystemInfo           `json:"system,omitempty"`
	// Work and LastActive come from owner health reports, not peer activity.
	Work       *WorkCounts `json:"work,omitempty"`
	LastActive time.Time   `json:"lastActive,omitzero"`
}

// ConnectionRouteCounts counts usable peers once across their traffic lanes.
// DirectSessions retains its legacy WebRTC meaning, including TURN and unknown ICE paths.
type ConnectionRouteCounts struct {
	Direct  int `json:"direct"`
	TURN    int `json:"turn"`
	Relay   int `json:"relay"`
	Unknown int `json:"unknown"`
}

// TunnelCounts separates forward connections from reverse listeners for live
// activity, or forward/reverse definitions when used for RetainedTunnels.
type TunnelCounts struct {
	Forward int `json:"forward"`
	Reverse int `json:"reverse"`
}

// ActiveTunnelCounts excludes recent completions and non-tunnel operations.
func ActiveTunnelCounts(active []Activity) *TunnelCounts {
	counts := &TunnelCounts{}
	for _, a := range active {
		if a.Kind != "tunnel" {
			continue
		}
		switch a.Operation {
		case "tcp.open", "tcp.accept":
			counts.Forward++
		case "tcp.listen":
			counts.Reverse++
		}
	}
	return counts
}

type PoolActivitySnapshot struct {
	ObservedAt time.Time              `json:"observedAt"`
	Nodes      []NodeActivitySnapshot `json:"nodes"`
	Gateway    *GatewaySnapshot       `json:"gateway,omitempty"`
	Notice     string                 `json:"notice,omitempty"`
}

// GatewaySnapshot describes the gateway service, independently of fleet nodes.
type GatewaySnapshot struct {
	UpdateAttention bool           `json:"updateAttention,omitempty"` // Gateway operator only.
	URL             string         `json:"url"`
	Software        buildinfo.Info `json:"software"`
	StartedAt       time.Time      `json:"startedAt"`
	System          *SystemInfo    `json:"system,omitempty"`
	AccessLock      *AccessLock    `json:"accessLock,omitempty"` // Signed-in console sessions only.
}

// Access lock states of one fleet, combining its own lock with the operator's
// gateway-wide one. A paused lock is configured but does not enforce yet.
const (
	AccessLockOff      = "off"
	AccessLockPaused   = "paused"
	AccessLockEnforced = "enforced"
)

// AccessLock summarizes whether new work on a fleet needs an allowance now.
type AccessLock struct {
	State     string    `json:"state"`
	ResumesAt time.Time `json:"resumesAt,omitzero"` // First resumption of a paused lock.
}
