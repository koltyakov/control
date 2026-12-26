package transport

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
)

// Direct-attempt records keep bounded, in-memory evidence of recent WebRTC
// setups for diagnostics.get. They never contain addresses, SDP, ICE
// credentials or error text, and they are not persisted.

const (
	maxAttemptPeers       = 128
	attemptsPerPeer       = 8
	attemptSocketRecords  = 2
	maxAttemptSockets     = 6
	maxAttemptPairs       = 16
	maxAttemptCandidates  = 16
	maxAttemptChecks      = 32
	attemptStatsWait      = 250 * time.Millisecond
	attemptSnapshots      = 4
	defaultAttemptPeers   = 64
	attemptLogPeerWindow  = 10 * time.Minute
	attemptLogGlobalLimit = 6
	attemptLogGlobalSpan  = time.Minute
)

// Stages in the order a setup reaches them. An answerer applies the remote
// offer at "offer" and sends its answer at "signaled"; it has no "answered".
var attemptStages = []string{"started", "offer", "gathered", "signaled", "answered", "checking", "ice-connected", "connected", "channel-open", "tls", "established"}

func stageIndex(name string) int {
	for i, stage := range attemptStages {
		if stage == name {
			return i
		}
	}
	return 0
}

const (
	roleOfferer  = "offerer"
	roleAnswerer = "answerer"

	triggerInitial  = "initial"
	triggerRefresh  = "refresh"
	triggerIncoming = "incoming"
)

// Failure classes. An explicit class set where the failure happened wins
// over one derived from the error.
const (
	failureDirectTimeout = "direct-timeout"
	failureSetupDeadline = "setup-deadline"
	failureRemoteClosed  = "remote-closed"
	failureICEFailed     = "ice-failed"
	failureSDP           = "sdp"
	failureSignaling     = "signaling"
	failureGathering     = "gathering-aborted"
	failureTLS           = "tls"
	failureCanceled      = "canceled"
	failureNetwork       = "network-changed"
	failureLimit         = "limit"
	failureLocal         = "local"
)

type directAttempt struct {
	log      *attemptLog
	peer     string
	name     string
	role     string
	trigger  string
	lane     Lane
	trickle  bool
	channel  bool
	stun     bool
	started  time.Time
	finished atomic.Bool
	// recorded is set once the record no longer needs the connection.
	recorded atomic.Bool

	mu        sync.Mutex
	stages    []model.DirectAttemptStage
	furthest  int
	failure   string
	iceFailed bool

	// The connection is captured once, by finishAttempt or by the link's
	// teardown just before the peer connection closes, whichever runs first.
	captureOnce sync.Once
	captured    *attemptSnapshot
	unavailable string
}

// captureAttempt snapshots the connection once per attempt.
func (p *Peer) captureAttempt(a *directAttempt, pc *webrtc.PeerConnection) {
	if a == nil || pc == nil || a.channel || p.attempts == nil {
		return
	}
	a.captureOnce.Do(func() {
		snapshot, unavailable := p.snapshotConnection(pc)
		a.mu.Lock()
		a.captured, a.unavailable = &snapshot, unavailable
		a.mu.Unlock()
	})
}

func (a *directAttempt) mark(stage string) {
	if a == nil || a.finished.Load() {
		return
	}
	index := stageIndex(stage)
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, existing := range a.stages {
		if existing.Name == stage {
			return
		}
	}
	if len(a.stages) < len(attemptStages) {
		a.stages = append(a.stages, model.DirectAttemptStage{Name: stage, AtMillis: millisSince(a.started)})
	}
	a.furthest = max(a.furthest, index)
}

// fail records the class at the point of failure; the first one wins.
func (a *directAttempt) fail(class string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.failure == "" {
		a.failure = class
	}
	a.mu.Unlock()
}

func (a *directAttempt) iceState(state webrtc.ICEConnectionState) {
	switch state {
	case webrtc.ICEConnectionStateChecking:
		a.mark("checking")
	case webrtc.ICEConnectionStateConnected, webrtc.ICEConnectionStateCompleted:
		a.mark("ice-connected")
	case webrtc.ICEConnectionStateFailed:
		if a != nil {
			a.mu.Lock()
			a.iceFailed = true
			a.mu.Unlock()
		}
	}
}

func (a *directAttempt) peerState(state webrtc.PeerConnectionState) {
	if state == webrtc.PeerConnectionStateConnected {
		a.mark("connected")
	}
}

func millisSince(t time.Time) float64 {
	return float64(time.Since(t).Microseconds()) / 1000
}

type attemptRecord struct {
	model.DirectAttempt
	sockets []*socketTrace
	// onLinkSent counts pairs to on-link remote candidates that sent
	// anything; onLinkRefused those whose every send failed locally.
	onLinkSent, onLinkRefused int
}

type peerAttempts struct {
	id, name    string
	attempts    int64
	skipped     int64
	failures    map[string]int64
	lastSuccess time.Time
	lastAttempt time.Time
	inflight    int
	recent      []*attemptRecord // Oldest first.
}

type attemptLog struct {
	stats func(*webrtc.PeerConnection) webrtc.StatsReport
	wait  time.Duration
	now   func() time.Time

	attempts, failures, skipped, statsUnavailable atomic.Int64
	snapshots                                     chan struct{}

	mu    sync.Mutex
	peers map[string]*peerAttempts

	logMu       sync.Mutex
	lastPeerLog map[string]time.Time
	suppressed  map[string]int
	windowStart time.Time
	windowCount int
}

func newAttemptLog() *attemptLog {
	return &attemptLog{
		stats: func(pc *webrtc.PeerConnection) webrtc.StatsReport { return pc.GetStats() },
		wait:  attemptStatsWait, now: time.Now, snapshots: make(chan struct{}, attemptSnapshots),
		peers: map[string]*peerAttempts{}, lastPeerLog: map[string]time.Time{}, suppressed: map[string]int{},
	}
}

func (l *attemptLog) peerLocked(id string) *peerAttempts {
	entry := l.peers[id]
	if entry != nil {
		return entry
	}
	if len(l.peers) >= maxAttemptPeers {
		var oldest *peerAttempts
		for _, candidate := range l.peers {
			if candidate.inflight == 0 && (oldest == nil || candidate.lastAttempt.Before(oldest.lastAttempt)) {
				oldest = candidate
			}
		}
		if oldest == nil {
			return nil
		}
		delete(l.peers, oldest.id)
	}
	entry = &peerAttempts{id: id, failures: map[string]int64{}}
	l.peers[id] = entry
	return entry
}

func (l *attemptLog) begin(peer, name, role, trigger string, lane Lane, stun bool) *directAttempt {
	if l == nil || peer == "" {
		return nil
	}
	a := &directAttempt{log: l, peer: peer, name: name, role: role, trigger: trigger, lane: lane, stun: stun, started: l.now()}
	a.stages = []model.DirectAttemptStage{{Name: "started"}}
	l.mu.Lock()
	if entry := l.peerLocked(peer); entry != nil {
		entry.inflight++
		entry.lastAttempt = a.started
		if name != "" {
			entry.name = name
		}
	}
	l.mu.Unlock()
	return a
}

func (l *attemptLog) skip(peer, name string) {
	if l == nil || peer == "" {
		return
	}
	l.skipped.Add(1)
	l.mu.Lock()
	defer l.mu.Unlock()
	if entry := l.peers[peer]; entry != nil {
		entry.skipped++
	} else if entry := l.peerLocked(peer); entry != nil {
		entry.skipped++
		entry.name = name
	}
}

func (l *attemptLog) add(a *directAttempt, record *attemptRecord) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.peers[a.peer]
	if entry == nil {
		entry = l.peerLocked(a.peer)
		if entry == nil {
			return
		}
		entry.inflight++
	}
	entry.inflight--
	if record == nil {
		return
	}
	if a.name != "" {
		entry.name = a.name
	}
	entry.attempts++
	switch record.Outcome {
	case "established":
		entry.lastSuccess = record.StartedAt
	case "failed":
		entry.failures[record.Stage]++
	}
	entry.recent = append(entry.recent, record)
	if len(entry.recent) > attemptsPerPeer {
		entry.recent = append(entry.recent[:0], entry.recent[len(entry.recent)-attemptsPerPeer:]...)
	}
	for i := 0; i < len(entry.recent)-attemptSocketRecords; i++ {
		entry.recent[i].sockets = nil
	}
}

// attemptSnapshot is read from the peer connection off the caller's
// goroutine, because GetStats and LocalDescription wait for the ICE agent.
type attemptSnapshot struct {
	report webrtc.StatsReport
	sdp    string
	states model.DirectAttemptStates
}

func (p *Peer) snapshotConnection(pc *webrtc.PeerConnection) (attemptSnapshot, string) {
	l := p.attempts
	select {
	case l.snapshots <- struct{}{}:
	default:
		return attemptSnapshot{}, "busy"
	}
	done := make(chan attemptSnapshot, 1)
	p.closeAsync(func() {
		defer func() { <-l.snapshots }()
		var snapshot attemptSnapshot
		snapshot.report = l.stats(pc)
		if description := pc.LocalDescription(); description != nil {
			snapshot.sdp = description.SDP
		}
		snapshot.states = model.DirectAttemptStates{Gathering: pc.ICEGatheringState().String(), ICE: pc.ICEConnectionState().String(), Peer: pc.ConnectionState().String()}
		if sctp := pc.SCTP(); sctp != nil && sctp.Transport() != nil {
			snapshot.states.DTLS = sctp.Transport().State().String()
		}
		done <- snapshot
	})
	timer := time.NewTimer(l.wait)
	defer timer.Stop()
	select {
	case snapshot := <-done:
		return snapshot, ""
	case <-timer.C:
		return attemptSnapshot{}, "timeout"
	}
}

// finishAttempt records the outcome once. Call it before closing a failed
// link, so the ICE agent and its sockets still exist for the snapshot.
func (p *Peer) finishAttempt(a *directAttempt, l *link, route *model.PeerRoute, err error) {
	if a == nil || p.attempts == nil || !a.finished.CompareAndSwap(false, true) {
		return
	}
	defer a.recorded.Store(true)
	if a.channel && err == nil {
		// Opening a lane on an existing carrier runs no ICE checks.
		p.attempts.add(a, nil)
		return
	}
	a.mu.Lock()
	record := &attemptRecord{DirectAttempt: model.DirectAttempt{
		StartedAt: a.started.UTC(), Role: a.role, Trigger: a.trigger, Lane: string(a.lane), Trickle: a.trickle,
		Stage: attemptStages[a.furthest], ElapsedMillis: millisSince(a.started), Stages: append([]model.DirectAttemptStage(nil), a.stages...),
	}}
	failure, iceFailed := a.failure, a.iceFailed
	a.mu.Unlock()
	switch {
	case err == nil:
		record.Outcome, record.Stage, record.Route = "established", "established", route
	case errors.Is(err, context.Canceled) && failure == "":
		record.Outcome, record.Failure = "canceled", failureCanceled
	default:
		record.Outcome, record.Failure = "failed", attemptFailure(err, failure, iceFailed, a.role)
	}
	if l != nil {
		p.captureAttempt(a, l.pc)
	}
	a.mu.Lock()
	captured, unavailable := a.captured, a.unavailable
	a.mu.Unlock()
	if captured != nil {
		if unavailable != "" {
			record.StatsUnavailable = unavailable
			p.attempts.statsUnavailable.Add(1)
		}
		p.describeConnection(record, *captured, a)
	}
	record.Signals = attemptSignals(record, a.stun)
	record.Hints = attemptHints(record.Signals, runtime.GOOS)
	p.attempts.attempts.Add(1)
	if record.Outcome == "failed" {
		p.attempts.failures.Add(1)
	}
	p.attempts.add(a, record)
	if record.Outcome == "failed" {
		p.attempts.logFailure(a, record, p.log)
	}
}

func attemptFailure(err error, explicit string, iceFailed bool, role string) string {
	switch {
	case explicit != "":
		return explicit
	case iceFailed:
		return failureICEFailed
	case errors.Is(err, context.DeadlineExceeded):
		if role == roleOfferer {
			return failureDirectTimeout
		}
		return failureSetupDeadline
	case errors.Is(err, context.Canceled):
		return failureCanceled
	case errors.Is(err, errLinkLimit):
		return failureLimit
	}
	return failureLocal
}

// describeConnection reduces a snapshot to address-free candidate, pair and
// socket evidence. Addresses are used only to classify and match sockets.
func (p *Peer) describeConnection(record *attemptRecord, snapshot attemptSnapshot, a *directAttempt) {
	if snapshot.states != (model.DirectAttemptStates{}) {
		states := snapshot.states
		record.States = &states
	}
	if snapshot.report == nil {
		return
	}
	registry := p.sockets()
	interfaces := newInterfaceIndex()
	if registry != nil {
		interfaces = registry.interfaces
	}
	// Candidate bases come from the local SDP: a host candidate is its own
	// socket and a server-reflexive candidate carries its base as raddr.
	bases := map[string]netip.AddrPort{}
	for _, line := range strings.Split(snapshot.sdp, "\n") {
		line = strings.TrimSpace(line)
		raw, ok := strings.CutPrefix(line, "a=")
		if !ok || !strings.HasPrefix(raw, "candidate:") {
			continue
		}
		candidate, err := ice.UnmarshalCandidate(raw)
		if err != nil {
			continue
		}
		key := candidate.Type().String() + "|" + candidate.Address() + "|" + strconv.Itoa(candidate.Port())
		switch candidate.Type() {
		case ice.CandidateTypeHost:
			if addr, err := netip.ParseAddr(candidate.Address()); err == nil {
				bases[key] = netip.AddrPortFrom(addr.Unmap(), uint16(candidate.Port())) //nolint:gosec // Ports fit in 16 bits.
			}
		case ice.CandidateTypeServerReflexive, ice.CandidateTypePeerReflexive:
			if related := candidate.RelatedAddress(); related != nil {
				if addr, err := netip.ParseAddr(related.Address); err == nil {
					bases[key] = netip.AddrPortFrom(addr.Unmap(), uint16(related.Port)) //nolint:gosec // Ports fit in 16 bits.
				}
			}
		}
	}
	local, remote := map[string]model.CandidateDetail{}, map[string]model.CandidateDetail{}
	var pairs []webrtc.ICECandidatePairStats
	mapped := map[string]map[netip.Addr]bool{}
	var sockets []*socketTrace
	seenSocket := map[*socketTrace]bool{}
	// Addresses and sockets join pairs to their send failures; neither is
	// reported.
	localSockets := map[string]*socketTrace{}
	remoteAddrs := map[string]netip.AddrPort{}
	for _, value := range snapshot.report {
		switch stat := value.(type) {
		case webrtc.ICECandidatePairStats:
			pairs = append(pairs, stat)
		case webrtc.ICECandidateStats:
			addr, _ := netip.ParseAddr(stat.IP)
			addr = addr.Unmap()
			detail := model.CandidateDetail{Type: stat.CandidateType.String(), Protocol: stat.Protocol, Family: addressFamily(addr), AddressClass: addressClass(addr), Port: int(stat.Port)}
			if stat.Type == webrtc.StatsTypeRemoteCandidate {
				remote[stat.ID] = detail
				if addr.IsValid() {
					remoteAddrs[stat.ID] = netip.AddrPortFrom(addr, uint16(stat.Port)) //nolint:gosec // Ports fit in 16 bits.
				}
				continue
			}
			if stat.Type != webrtc.StatsTypeLocalCandidate {
				continue
			}
			base, ok := bases[stat.CandidateType.String()+"|"+stat.IP+"|"+strconv.Itoa(int(stat.Port))]
			if !ok && stat.CandidateType == webrtc.ICECandidateTypeHost && addr.IsValid() {
				base, ok = netip.AddrPortFrom(addr, uint16(stat.Port)), true //nolint:gosec // Ports fit in 16 bits.
			}
			if stat.CandidateType == webrtc.ICECandidateTypeSrflx && addr.IsValid() {
				if mapped[detail.Family] == nil {
					mapped[detail.Family] = map[netip.Addr]bool{}
				}
				mapped[detail.Family][addr] = true
			}
			if ok {
				if ifc, found := interfaces.lookup(base.Addr()); found {
					detail.Interface, detail.InterfaceIndex, detail.InterfaceKind = ifc.name, ifc.index, ifc.kind
				}
				if s := registry.find(base, a.started); s != nil {
					localSockets[stat.ID] = s
					if !seenSocket[s] {
						seenSocket[s] = true
						sockets = append(sockets, s)
					}
				}
			}
			local[stat.ID] = detail
		}
	}
	candidates := &model.AttemptCandidates{Local: sortedCandidates(local), Remote: sortedCandidates(remote)}
	for _, addrs := range mapped {
		candidates.MappedAddresses += len(addrs)
		if len(addrs) > 1 {
			record.Signals = append(record.Signals, "mapped-address-varies")
		}
	}
	record.Candidates = candidates
	totals := &model.CandidatePairTotals{Total: len(pairs)}
	sort.Slice(pairs, func(i, j int) bool {
		ti := pairs[i].RequestsSent + pairs[i].RequestsReceived + pairs[i].ResponsesReceived + pairs[i].ResponsesSent
		tj := pairs[j].RequestsSent + pairs[j].RequestsReceived + pairs[j].ResponsesReceived + pairs[j].ResponsesSent
		if ti != tj {
			return ti > tj
		}
		return pairs[i].ID < pairs[j].ID
	})
	for _, pair := range pairs {
		switch pair.State {
		case webrtc.StatsICECandidatePairStateSucceeded:
			totals.Succeeded++
		case webrtc.StatsICECandidatePairStateFailed:
			totals.Failed++
		}
		totals.RequestsSent += pair.RequestsSent
		totals.ResponsesReceived += pair.ResponsesReceived
		totals.RequestsReceived += pair.RequestsReceived
		totals.ResponsesSent += pair.ResponsesSent
		// Every pair counts toward the on-link evidence, listed or not.
		dest, socket := remoteAddrs[pair.RemoteCandidateID], localSockets[pair.LocalCandidateID]
		var writeErrors, requestErrors int64
		var lastWriteError string
		if socket != nil && dest.IsValid() {
			writeErrors, requestErrors, lastWriteError = socket.failureCountsTo(dest)
		}
		onLink := false
		if dest.IsValid() {
			onLink, _ = interfaces.onLink(dest.Addr())
		}
		if onLink && pair.RequestsSent > 0 {
			record.onLinkSent++
			if onLinkPairRefused(pair.RequestsSent, requestErrors, pair.ResponsesReceived) {
				record.onLinkRefused++
			}
		}
		if len(record.PairList) >= maxAttemptPairs {
			continue
		}
		detail := model.CandidatePairDetail{
			Local: local[pair.LocalCandidateID], Remote: remote[pair.RemoteCandidateID], State: string(pair.State), Nominated: pair.Nominated,
			RequestsSent: pair.RequestsSent, ResponsesReceived: pair.ResponsesReceived, RequestsReceived: pair.RequestsReceived, ResponsesSent: pair.ResponsesSent,
			RTTMillis: pair.CurrentRoundTripTime * 1000,
		}
		if pair.FirstRequestReceivedTimestamp > 0 {
			at := pair.FirstRequestReceivedTimestamp.Time().UTC()
			detail.FirstRequestReceivedAt = &at
		}
		detail.WriteErrors, detail.LastWriteError, detail.RemoteOnLink = writeErrors, lastWriteError, onLink
		record.PairList = append(record.PairList, detail)
	}
	record.Pairs = totals
	record.sockets = busiestSockets(sockets, maxAttemptSockets)
	record.Checks = stunChecks(sockets, maxAttemptChecks)
}

// busiestSockets keeps the sockets that carried the most peer STUN traffic.
// Hosts with many idle link-local or tunnel candidates would otherwise fill
// the bound before the sockets that carried the checks.
func busiestSockets(sockets []*socketTrace, limit int) []*socketTrace {
	activity := func(s *socketTrace) int64 {
		return s.peerReqIn.Load() + s.peerReqOut.Load() + s.successIn.Load() + s.successOut.Load() + s.errorIn.Load() + s.errorOut.Load() + s.writeErrors.Load() + s.dtlsIn.Load() + s.dtlsOut.Load()
	}
	scores := make(map[*socketTrace]int64, len(sockets))
	for _, s := range sockets {
		scores[s] = activity(s)
	}
	sort.SliceStable(sockets, func(i, j int) bool { return scores[sockets[i]] > scores[sockets[j]] })
	if len(sockets) > limit {
		sockets = sockets[:limit]
	}
	return sockets
}

func sortedCandidates(candidates map[string]model.CandidateDetail) []model.CandidateDetail {
	list := make([]model.CandidateDetail, 0, len(candidates))
	for _, c := range candidates {
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		if a.Family != b.Family {
			return a.Family < b.Family
		}
		if a.Interface != b.Interface {
			return a.Interface < b.Interface
		}
		return a.Port < b.Port
	})
	if len(list) > maxAttemptCandidates {
		list = list[:maxAttemptCandidates]
	}
	return list
}

// attemptSignals derives deterministic observations. They are evidence for
// diagnosis, such as checks leaving a tunnel interface without answers.
func attemptSignals(record *attemptRecord, stunConfigured bool) []string {
	signals := append([]string(nil), record.Signals...)
	add := func(signal string) {
		for _, existing := range signals {
			if existing == signal {
				return
			}
		}
		signals = append(signals, signal)
	}
	if record.StatsUnavailable != "" {
		add("stats-unavailable")
	}
	failed := record.Outcome == "failed"
	if c := record.Candidates; c != nil {
		localTypes, remoteTypes := map[string]int{}, map[string]int{}
		hosts, tunnelHosts := 0, 0
		for _, candidate := range c.Local {
			localTypes[candidate.Type]++
			// Link-local-only tunnels, such as macOS's default utun
			// interfaces, cannot carry peer traffic and are not evidence.
			if candidate.Type == "host" && candidate.InterfaceKind != interfaceLoopback && candidate.AddressClass != "loopback" && candidate.AddressClass != "link-local" {
				hosts++
				if candidate.InterfaceKind == interfaceTunnel {
					tunnelHosts++
				}
			}
		}
		for _, candidate := range c.Remote {
			remoteTypes[candidate.Type]++
		}
		switch {
		case len(c.Local) == 0:
			add("no-local-candidates")
		case len(c.Remote) == 0:
			add("no-remote-candidates")
		case record.Pairs != nil && record.Pairs.Total == 0:
			add("no-candidate-pairs")
		}
		if stunConfigured && len(c.Local) != 0 && localTypes["srflx"] == 0 && localTypes["relay"] == 0 {
			// No STUN server answered from any local path; tunnels that drop
			// UDP, or UDP egress filtering, leave only host candidates.
			add("local-reflexive-missing")
		}
		if stunConfigured && len(c.Remote) != 0 && remoteTypes["srflx"] == 0 && remoteTypes["prflx"] == 0 && remoteTypes["relay"] == 0 {
			add("remote-reflexive-missing")
		}
		if tunnelHosts > 0 {
			add("tunnel-interface-candidates")
			if tunnelHosts == hosts {
				add("tunnel-only-candidates")
			}
		}
	}
	if t := record.Pairs; t != nil && failed && t.RequestsSent > 0 && t.ResponsesReceived == 0 {
		add("outbound-checks-unanswered")
	}
	var peerRequestsIn, dtlsIn, dtlsOut, writeErrors int64
	for _, s := range record.sockets {
		peerRequestsIn += s.peerReqIn.Load()
		dtlsIn += s.dtlsIn.Load()
		dtlsOut += s.dtlsOut.Load()
		writeErrors += s.writeErrors.Load()
	}
	unanswered := 0
	for _, check := range record.Checks {
		switch check.Verdict {
		case "unanswered":
			unanswered++
		case "reply-write-failed", "write-failed":
			add("check-write-failed")
		case "role-conflict":
			add("role-conflict")
		}
	}
	// Pion counts only checks that passed validation, so any counted check
	// proves arrival even when its socket is outside the reported bound.
	if failed && len(record.sockets) != 0 && peerRequestsIn == 0 && (record.Pairs == nil || record.Pairs.RequestsReceived == 0) {
		add("inbound-checks-absent")
	}
	if unanswered > 0 {
		add("inbound-checks-unanswered")
		if record.Pairs != nil && record.Pairs.RequestsReceived == 0 {
			add("inbound-rejected-before-selection")
		}
	}
	if writeErrors > 0 {
		add("socket-write-errors")
	}
	// Observed: the operating system refused every send to on-link peer
	// addresses. Why is not observed; see attemptHints.
	if failed && record.onLinkSent > 0 && record.onLinkRefused == record.onLinkSent {
		add("on-link-sends-refused")
	}
	if failed && len(record.sockets) != 0 && record.Pairs != nil && record.Pairs.Succeeded > 0 {
		switch {
		case dtlsOut == 0 && dtlsIn == 0:
			add("dtls-not-started")
		case dtlsIn == 0:
			add("dtls-unanswered")
		}
	}
	return signals
}

// onLinkPairRefused reports a pair whose connectivity checks were refused
// locally: no reply arrived and every check but at most one failed. Pion
// counts a check as sent before writing it. Replies are not counted: on macOS
// replies to checks that arrived get through, and so does one check per pair
// at times, while the rest are refused. A destination beyond the per-socket
// failure bound has no recorded failures and never counts.
func onLinkPairRefused(requestsSent uint64, requestErrors int64, responsesReceived uint64) bool {
	if requestErrors <= 0 || responsesReceived != 0 {
		return false
	}
	return uint64(requestErrors)+1 >= requestsSent
}

// attemptHints names possible causes consistent with the signals on this
// platform, kept apart from signals because Control cannot confirm them.
// macOS 15 and later refuse sends to local-network addresses from processes
// without Local Network permission, and the system log may not record it.
func attemptHints(signals []string, goos string) []string {
	if goos == "darwin" && slices.Contains(signals, "on-link-sends-refused") {
		return []string{"macos-local-network-permission-unconfirmed"}
	}
	return nil
}

func (l *attemptLog) logFailure(a *directAttempt, record *attemptRecord, logger *slog.Logger) {
	now := l.now()
	l.logMu.Lock()
	if last, ok := l.lastPeerLog[a.peer]; ok && now.Sub(last) < attemptLogPeerWindow {
		l.suppressed[a.peer]++
		l.logMu.Unlock()
		return
	}
	if now.Sub(l.windowStart) >= attemptLogGlobalSpan {
		l.windowStart, l.windowCount = now, 0
	}
	if l.windowCount >= attemptLogGlobalLimit {
		l.suppressed[a.peer]++
		l.logMu.Unlock()
		return
	}
	l.windowCount++
	if len(l.lastPeerLog) >= maxAttemptPeers {
		for peer, last := range l.lastPeerLog {
			if now.Sub(last) >= attemptLogPeerWindow {
				delete(l.lastPeerLog, peer)
				delete(l.suppressed, peer)
			}
		}
	}
	l.lastPeerLog[a.peer] = now
	suppressed := l.suppressed[a.peer]
	delete(l.suppressed, a.peer)
	l.logMu.Unlock()
	name := a.name
	if name == "" {
		name = a.peer
	}
	message := "direct peer setup failed; using the gateway relay"
	if a.role == roleAnswerer {
		message = "incoming direct peer setup failed"
	}
	attrs := []any{"peer", name, "lane", record.Lane, "trigger", record.Trigger, "stage", record.Stage, "failure", record.Failure, "elapsedMs", int64(record.ElapsedMillis)}
	if record.Pairs != nil {
		attrs = append(attrs, "pairs", record.Pairs.Total, "requestsSent", record.Pairs.RequestsSent, "responsesReceived", record.Pairs.ResponsesReceived, "requestsReceived", record.Pairs.RequestsReceived, "responsesSent", record.Pairs.ResponsesSent)
	}
	if len(record.Signals) != 0 {
		attrs = append(attrs, "signals", strings.Join(record.Signals, ","))
	}
	if len(record.Hints) != 0 {
		attrs = append(attrs, "unconfirmedHints", strings.Join(record.Hints, ","))
	}
	if suppressed != 0 {
		attrs = append(attrs, "suppressed", suppressed)
	}
	logger.Info(message, attrs...)
}

// compact strips detail fields for the default diagnostics view.
func (r *attemptRecord) compact() model.DirectAttempt {
	c := r.DirectAttempt
	c.Stages, c.States, c.Candidates, c.PairList, c.Sockets, c.Checks = nil, nil, nil, nil, nil, nil
	return c
}

func (r *attemptRecord) full() model.DirectAttempt {
	c := r.DirectAttempt
	c.Sockets = nil
	for _, s := range r.sockets {
		c.Sockets = append(c.Sockets, s.detail())
	}
	return c
}

func (l *attemptLog) report(filter string, retry map[string]time.Time) model.DirectAttemptReport {
	l.mu.Lock()
	defer l.mu.Unlock()
	entries := make([]*peerAttempts, 0, len(l.peers))
	for _, entry := range l.peers {
		if filter == "" || entry.id == filter || entry.name == filter || (len(filter) >= 8 && strings.HasPrefix(entry.id, filter)) {
			entries = append(entries, entry)
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].lastAttempt.Equal(entries[j].lastAttempt) {
			return entries[i].lastAttempt.After(entries[j].lastAttempt)
		}
		return entries[i].id < entries[j].id
	})
	report := model.DirectAttemptReport{Peers: []model.DirectAttemptPeer{}}
	if filter == "" && len(entries) > defaultAttemptPeers {
		report.OmittedPeers = len(entries) - defaultAttemptPeers
		entries = entries[:defaultAttemptPeers]
	}
	for _, entry := range entries {
		peer := model.DirectAttemptPeer{Peer: entry.id, Name: entry.name, Attempts: entry.attempts, Skipped: entry.skipped}
		if len(entry.failures) != 0 {
			peer.Failures = make(map[string]int64, len(entry.failures))
			for stage, count := range entry.failures {
				peer.Failures[stage] = count
			}
		}
		if !entry.lastSuccess.IsZero() {
			t := entry.lastSuccess
			peer.LastSuccessAt = &t
		}
		if until, ok := retry[entry.id]; ok && until.After(l.now()) {
			t := until.UTC()
			peer.RetryAfter = &t
		}
		if filter == "" {
			if n := len(entry.recent); n != 0 {
				last := entry.recent[n-1].compact()
				peer.Last = &last
			}
		} else {
			for i := len(entry.recent) - 1; i >= 0; i-- {
				peer.Recent = append(peer.Recent, entry.recent[i].full())
			}
		}
		report.Peers = append(report.Peers, peer)
	}
	return report
}

func (l *attemptLog) brief(peer string) (*model.DirectAttemptBrief, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.peers[peer]
	if entry == nil {
		return nil, ""
	}
	if len(entry.recent) == 0 {
		return nil, entry.name
	}
	last := entry.recent[len(entry.recent)-1]
	brief := &model.DirectAttemptBrief{StartedAt: last.StartedAt, Outcome: last.Outcome, Stage: last.Stage, Failure: last.Failure}
	if len(last.Signals) != 0 {
		brief.Signals = append([]string(nil), last.Signals[:min(len(last.Signals), 4)]...)
	}
	brief.Hints = append([]string(nil), last.Hints...)
	return brief, entry.name
}
