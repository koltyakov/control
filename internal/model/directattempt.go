package model

import "time"

// Direct-attempt diagnostics describe recent WebRTC setup attempts without
// addresses, SDP, ICE credentials, STUN attribute values, or payload bytes.
// Candidates are reported by type, family, address class, port and local
// interface kind; STUN transactions by a truncated SHA-256 fingerprint.

// DirectAttemptReport lists recent direct-setup attempts per remote peer.
type DirectAttemptReport struct {
	Peers []DirectAttemptPeer `json:"peers"`
	// OmittedPeers counts peers beyond the default response bound.
	OmittedPeers int `json:"omittedPeers,omitempty"`
}

// DirectAttemptPeer summarizes attempts with one remote identity. The
// default view carries only Last; a peer-filtered view carries Recent.
type DirectAttemptPeer struct {
	Peer     string `json:"peer"`
	Name     string `json:"name,omitempty"`
	Attempts int64  `json:"attempts"`
	// Failures counts failed attempts by the furthest stage they reached.
	Failures map[string]int64 `json:"failures,omitempty"`
	// Skipped counts relay sessions reused during the direct retry backoff.
	Skipped       int64           `json:"skipped,omitempty"`
	LastSuccessAt *time.Time      `json:"lastSuccessAt,omitempty"`
	RetryAfter    *time.Time      `json:"retryAfter,omitempty"`
	Last          *DirectAttempt  `json:"last,omitempty"`
	Recent        []DirectAttempt `json:"recent,omitempty"`
}

// DirectAttempt is one WebRTC carrier setup. Detail fields after Pairs are
// populated only in a peer-filtered diagnostics view.
type DirectAttempt struct {
	StartedAt     time.Time `json:"startedAt"`
	Role          string    `json:"role"`
	Trigger       string    `json:"trigger"`
	Lane          string    `json:"lane"`
	Trickle       bool      `json:"trickle,omitempty"`
	Outcome       string    `json:"outcome"`
	Stage         string    `json:"stage"`
	Failure       string    `json:"failure,omitempty"`
	ElapsedMillis float64   `json:"elapsedMillis"`
	// Signals are deterministic observations, such as unanswered checks or
	// candidates only on tunnel interfaces. They are evidence, not a diagnosis.
	Signals []string `json:"signals,omitempty"`
	// Hints name possible causes consistent with the signals on this
	// platform. Control cannot confirm them; verify before acting.
	Hints            []string             `json:"hints,omitempty"`
	Route            *PeerRoute           `json:"route,omitempty"`
	StatsUnavailable string               `json:"statsUnavailable,omitempty"`
	Pairs            *CandidatePairTotals `json:"pairs,omitempty"`

	Stages     []DirectAttemptStage  `json:"stages,omitempty"`
	States     *DirectAttemptStates  `json:"states,omitempty"`
	Candidates *AttemptCandidates    `json:"candidates,omitempty"`
	PairList   []CandidatePairDetail `json:"pairList,omitempty"`
	Sockets    []SocketDetail        `json:"sockets,omitempty"`
	Checks     []STUNCheck           `json:"checks,omitempty"`
}

type DirectAttemptStage struct {
	Name     string  `json:"name"`
	AtMillis float64 `json:"atMillis"`
}

// DirectAttemptStates are the Pion connection states when the attempt ended.
type DirectAttemptStates struct {
	Gathering string `json:"gathering,omitempty"`
	ICE       string `json:"ice,omitempty"`
	DTLS      string `json:"dtls,omitempty"`
	Peer      string `json:"peer,omitempty"`
}

type AttemptCandidates struct {
	Local  []CandidateDetail `json:"local,omitempty"`
	Remote []CandidateDetail `json:"remote,omitempty"`
	// MappedAddresses counts distinct local server-reflexive addresses per
	// attempt. More than one per family suggests split routing or several
	// NAT exits; the addresses themselves are never reported.
	MappedAddresses int `json:"mappedAddresses,omitempty"`
}

// CandidateDetail describes a candidate without its address.
type CandidateDetail struct {
	Type         string `json:"type"`
	Protocol     string `json:"protocol,omitempty"`
	Family       string `json:"family,omitempty"`
	AddressClass string `json:"addressClass,omitempty"`
	Port         int    `json:"port,omitempty"`
	// Interface fields are reported for local candidates only. The name is
	// omitted unless it is a short identifier such as en0, utun4 or wg0.
	Interface      string `json:"interface,omitempty"`
	InterfaceIndex int    `json:"interfaceIndex,omitempty"`
	InterfaceKind  string `json:"interfaceKind,omitempty"`
}

type CandidatePairTotals struct {
	Total             int    `json:"total"`
	Succeeded         int    `json:"succeeded"`
	Failed            int    `json:"failed,omitempty"`
	RequestsSent      uint64 `json:"requestsSent"`
	ResponsesReceived uint64 `json:"responsesReceived"`
	RequestsReceived  uint64 `json:"requestsReceived"`
	ResponsesSent     uint64 `json:"responsesSent"`
}

type CandidatePairDetail struct {
	Local                  CandidateDetail `json:"local"`
	Remote                 CandidateDetail `json:"remote"`
	State                  string          `json:"state"`
	Nominated              bool            `json:"nominated,omitempty"`
	RequestsSent           uint64          `json:"requestsSent"`
	ResponsesReceived      uint64          `json:"responsesReceived"`
	RequestsReceived       uint64          `json:"requestsReceived"`
	ResponsesSent          uint64          `json:"responsesSent"`
	FirstRequestReceivedAt *time.Time      `json:"firstRequestReceivedAt,omitempty"`
	RTTMillis              float64         `json:"rttMillis,omitempty"`
	// WriteErrors counts failed sends from this pair's local socket to its
	// remote candidate. Pion reports these sends as successful.
	WriteErrors    int64  `json:"writeErrors,omitempty"`
	LastWriteError string `json:"lastWriteError,omitempty"`
	// RemoteOnLink reports that the remote candidate was inside a local
	// interface's subnet.
	RemoteOnLink bool `json:"remoteOnLink,omitempty"`
}

// SocketDetail is one WebRTC UDP socket observed by Control's network layer.
type SocketDetail struct {
	Family         string            `json:"family"`
	Port           int               `json:"port"`
	AddressClass   string            `json:"addressClass,omitempty"`
	Interface      string            `json:"interface,omitempty"`
	InterfaceIndex int               `json:"interfaceIndex,omitempty"`
	InterfaceKind  string            `json:"interfaceKind,omitempty"`
	OpenedAt       time.Time         `json:"openedAt"`
	ClosedAt       *time.Time        `json:"closedAt,omitempty"`
	Counters       SocketCounters    `json:"counters"`
	Transactions   []STUNTransaction `json:"transactions,omitempty"`
	// WriteFailures groups failed sends by destination, most frequent first.
	WriteFailures []SocketWriteFailure `json:"writeFailures,omitempty"`
	// WriteFailuresOmitted counts failures to destinations beyond the bound.
	WriteFailuresOmitted int64 `json:"writeFailuresOmitted,omitempty"`
}

// SocketWriteFailure describes one failing destination without its address.
// OnLink reports whether the destination was inside a local interface's
// subnet when the send failed; it is evidence, not a confirmed cause.
type SocketWriteFailure struct {
	Family          string    `json:"family"`
	AddressClass    string    `json:"addressClass,omitempty"`
	Port            int       `json:"port,omitempty"`
	OnLink          bool      `json:"onLink"`
	OnLinkInterface string    `json:"onLinkInterface,omitempty"`
	Kind            string    `json:"kind"`
	Error           string    `json:"error"`
	Count           int64     `json:"count"`
	FirstAt         time.Time `json:"firstAt"`
	LastAt          time.Time `json:"lastAt"`
}

// WriteFailurePath aggregates failed sends node-wide by local socket path,
// destination class and error class.
type WriteFailurePath struct {
	LocalFamily             string    `json:"localFamily"`
	LocalAddressClass       string    `json:"localAddressClass,omitempty"`
	LocalInterface          string    `json:"localInterface,omitempty"`
	LocalInterfaceKind      string    `json:"localInterfaceKind,omitempty"`
	DestinationFamily       string    `json:"destinationFamily"`
	DestinationAddressClass string    `json:"destinationAddressClass,omitempty"`
	OnLink                  bool      `json:"onLink"`
	Kind                    string    `json:"kind"`
	Error                   string    `json:"error"`
	Count                   int64     `json:"count"`
	LastAt                  time.Time `json:"lastAt"`
}

// SocketCounters count packets by kind. Peer STUN messages carry a USERNAME
// attribute; server messages are gathering bindings to STUN servers.
type SocketCounters struct {
	PeerRequestsIn    int64      `json:"peerRequestsIn,omitempty"`
	PeerRequestsOut   int64      `json:"peerRequestsOut,omitempty"`
	SuccessIn         int64      `json:"successIn,omitempty"`
	SuccessOut        int64      `json:"successOut,omitempty"`
	ErrorIn           int64      `json:"errorIn,omitempty"`
	ErrorOut          int64      `json:"errorOut,omitempty"`
	ServerRequestsOut int64      `json:"serverRequestsOut,omitempty"`
	ServerResponsesIn int64      `json:"serverResponsesIn,omitempty"`
	TURNIn            int64      `json:"turnIn,omitempty"`
	TURNOut           int64      `json:"turnOut,omitempty"`
	DTLSIn            int64      `json:"dtlsIn,omitempty"`
	DTLSOut           int64      `json:"dtlsOut,omitempty"`
	OtherIn           int64      `json:"otherIn,omitempty"`
	OtherOut          int64      `json:"otherOut,omitempty"`
	ReadErrors        int64      `json:"readErrors,omitempty"`
	WriteErrors       int64      `json:"writeErrors,omitempty"`
	LastWriteError    string     `json:"lastWriteError,omitempty"`
	FirstDTLSInAt     *time.Time `json:"firstDtlsInAt,omitempty"`
	FirstDTLSOutAt    *time.Time `json:"firstDtlsOutAt,omitempty"`
}

// STUNTransaction is one STUN message header. Fingerprint is the first four
// bytes of SHA-256 over the transaction ID, in hex, so it can be matched with
// a header-only packet capture without exposing the ID itself.
type STUNTransaction struct {
	At          time.Time `json:"at"`
	Fingerprint string    `json:"fingerprint"`
	Direction   string    `json:"direction"`
	Kind        string    `json:"kind"`
	Class       string    `json:"class"`
	ErrorCode   int       `json:"errorCode,omitempty"`
	Nominating  bool      `json:"nominating,omitempty"`
	WriteError  string    `json:"writeError,omitempty"`
}

// STUNCheck is a peer connectivity check matched with its response.
type STUNCheck struct {
	Fingerprint string    `json:"fingerprint"`
	Direction   string    `json:"direction"`
	At          time.Time `json:"at"`
	LocalPort   int       `json:"localPort"`
	Verdict     string    `json:"verdict"`
}

// STUNSocketSummary reports node-wide socket telemetry and STUN server
// reachability by local path, which identifies tunnels dropping UDP.
type STUNSocketSummary struct {
	Open              int                 `json:"open"`
	Untracked         int64               `json:"untracked,omitempty"`
	ClosedRetained    int                 `json:"closedRetained"`
	WriteErrors       int64               `json:"writeErrors,omitempty"`
	WriteErrorClasses map[string]int64    `json:"writeErrorClasses,omitempty"`
	Gathering         []STUNGatheringPath `json:"gathering,omitempty"`
	// WriteFailurePaths are the most frequent failing send paths.
	WriteFailurePaths []WriteFailurePath `json:"writeFailurePaths,omitempty"`
	// WriteFailurePathsOmitted counts failures on paths beyond the bound.
	WriteFailurePathsOmitted int64 `json:"writeFailurePathsOmitted,omitempty"`
	// CandidateFilter reports what the latest interface snapshot removed
	// before gathering.
	CandidateFilter *CandidateFilterSummary `json:"candidateFilter,omitempty"`
}

// CandidateFilterSummary counts interfaces and addresses withheld from ICE
// gathering, and IPv6 STUN/TURN lookups skipped without global IPv6.
type CandidateFilterSummary struct {
	ExcludedInterfaces    int   `json:"excludedInterfaces"`
	ExcludedLinkLocalIPv6 int   `json:"excludedLinkLocalIPv6"`
	GlobalIPv6            bool  `json:"globalIPv6"`
	IPv6GatheringSkipped  int64 `json:"ipv6GatheringSkipped"`
}

// STUNGatheringPath counts sockets that sent STUN server bindings from one
// kind of local path, and whether any server answered them.
type STUNGatheringPath struct {
	Family        string `json:"family"`
	AddressClass  string `json:"addressClass,omitempty"`
	Interface     string `json:"interface,omitempty"`
	InterfaceKind string `json:"interfaceKind,omitempty"`
	Answered      int64  `json:"answered"`
	Unanswered    int64  `json:"unanswered"`
	// WriteFailed counts sockets whose every STUN server binding failed to
	// send, which leaves no server-reflexive candidate from that path.
	WriteFailed      int64      `json:"writeFailed,omitempty"`
	LastAnsweredAt   *time.Time `json:"lastAnsweredAt,omitempty"`
	LastUnansweredAt *time.Time `json:"lastUnansweredAt,omitempty"`
}

// DirectAttemptBrief is the compact last-attempt view attached to sessions.
type DirectAttemptBrief struct {
	StartedAt  time.Time  `json:"startedAt"`
	Outcome    string     `json:"outcome"`
	Stage      string     `json:"stage"`
	Failure    string     `json:"failure,omitempty"`
	Signals    []string   `json:"signals,omitempty"`
	Hints      []string   `json:"hints,omitempty"`
	RetryAfter *time.Time `json:"retryAfter,omitempty"`
}
