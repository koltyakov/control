package transport

import (
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"
)

const (
	// lookupTTL bounds how long a gateway identity lookup is reused. Offline
	// notifications and directory changes evict entries sooner.
	lookupTTL        = 15 * time.Second
	maxLookupEntries = 4096
	// Directory membership without a live link is forgotten after this idle
	// period once the map grows; active sessions always keep their member.
	memberIdleTTL    = 10 * time.Minute
	maxIdleMembers   = 1024
	maxSCTPReceive   = 4 << 20
	maxSTUNGather    = 2 * time.Second
	minSTUNGather    = 250 * time.Millisecond
	reconnectInitial = time.Second
	reconnectMax     = 30 * time.Second
	// A restarting gateway usually returns within seconds. Retry at the initial
	// cadence this many times before backing off, so callers are not left
	// waiting on a long delay after it is back.
	reconnectFastAttempts = 10
)

// SCTP congestion floors for the sending side. Pion otherwise collapses the
// window to one MTU after each retransmission timeout, which held a lossy
// 170 ms path to about 1 Mbps and let bulk writes stall long enough to hit the
// multiplexer write timeout. A 64 KiB floor is a few TCP initial windows: it
// bounds recovery time without removing loss backoff.
const (
	sctpMinCwnd    = 64 << 10
	sctpFastRtxWnd = 64 << 10
	sctpCwndCAStep = 4 * 1228 // Four default SCTP MTUs per avoidance step.
)

// Data-channel bytes a sender may queue before waiting. Pion counts bytes
// until they are acknowledged, so this caps in-flight data per channel. A
// 1 MiB cap held a 141 ms path near 40 Mbps even without loss; matching the
// receiver's SCTP window removes that ceiling. Below the low mark a waiting
// sender continues. A low mark of 1 MiB let the path run dry on every cycle,
// which halved the throughput of a simulated 140 ms path.
const (
	channelBufferedMax = maxSCTPReceive
	channelBufferedLow = channelBufferedMax / 4 * 3
)

type lookupEntry struct {
	node    model.Node
	expires time.Time
}

type transportStats struct {
	gatewayReconnects     atomic.Int64
	gatewayConnectFailure atomic.Int64
	directSessions        atomic.Int64
	relaySessions         atomic.Int64
	relayFallbacks        atomic.Int64
	linkOverflows         atomic.Int64
	lookupHits            atomic.Int64
	lookupMisses          atomic.Int64
	gatewayIdleCloses     atomic.Int64
	lastOverflowLog       atomic.Int64
	closesMu              sync.Mutex
	closes                map[string]int64 // Sessions closed under active streams, by cause.
	lastCloseLog          time.Time
	udpBuffers            udpBufferStats
}

// Stats reports cumulative transport counters for local diagnostics.
func (p *Peer) Stats() model.TransportStats {
	stats := model.TransportStats{
		GatewayReconnects:      p.stats.gatewayReconnects.Load(),
		GatewayConnectFailures: p.stats.gatewayConnectFailure.Load(),
		DirectSessions:         p.stats.directSessions.Load(),
		RelaySessions:          p.stats.relaySessions.Load(),
		RelayFallbacks:         p.stats.relayFallbacks.Load(),
		LinkOverflows:          p.stats.linkOverflows.Load(),
		LookupHits:             p.stats.lookupHits.Load(),
		LookupMisses:           p.stats.lookupMisses.Load(),
		GatewayIdleCloses:      p.stats.gatewayIdleCloses.Load(),
		UDPReceiveBufferBytes:  p.stats.udpBuffers.value(),
	}
	p.stats.closesMu.Lock()
	stats.SessionCloses = maps.Clone(p.stats.closes)
	p.stats.closesMu.Unlock()
	if p.attempts != nil {
		stats.DirectAttempts = p.attempts.attempts.Load()
		stats.DirectFailures = p.attempts.failures.Load()
		stats.DirectSkipped = p.attempts.skipped.Load()
		stats.AttemptStatsUnavailable = p.attempts.statsUnavailable.Load()
	}
	if sockets := p.sockets(); sockets != nil {
		stats.STUNSocketsOpen = int64(sockets.openCount())
		stats.STUNSocketsUntracked = sockets.untracked.Load()
		stats.SocketWriteErrors = sockets.writeErrors.Load()
	}
	return stats
}

func (p *Peer) sockets() *socketRegistry {
	if p.telemetry == nil {
		return nil
	}
	return p.telemetry.sockets
}

// DirectAttempts reports recent direct setups. An empty filter returns the
// latest attempt per peer; a peer ID, unique ID prefix or name returns the
// retained attempts with candidate, pair, socket and check detail.
func (p *Peer) DirectAttempts(filter string) model.DirectAttemptReport {
	p.mu.Lock()
	retry := make(map[string]time.Time, len(p.directRetry))
	for id, until := range p.directRetry {
		retry[id] = until
	}
	p.mu.Unlock()
	if p.attempts == nil {
		return model.DirectAttemptReport{Peers: []model.DirectAttemptPeer{}}
	}
	return p.attempts.report(filter, retry)
}

// STUNSockets reports WebRTC socket telemetry and STUN server reachability
// by local path.
func (p *Peer) STUNSockets() model.STUNSocketSummary { return p.sockets().summary() }

// newWebRTCAPI keeps candidate gathering well inside the direct-connection
// budget, so one unreachable STUN server cannot force every session onto the
// relay. A larger SCTP window raises the per-carrier throughput ceiling on
// high-latency paths, where it limits all lanes sharing the carrier.
func newWebRTCAPI(direct time.Duration, trickle bool, telemetry *netTelemetry, options ...Options) *webrtc.API {
	settings := webRTCSettings(direct, trickle, telemetry)
	for _, option := range options {
		if option.ConfigureWebRTC != nil {
			option.ConfigureWebRTC(&settings)
		}
	}
	return dataChannelAPI(settings)
}

// dataChannelAPI builds an API for data-channel-only peer connections. Pion's
// default API registers media codecs and RTP/RTCP interceptors, whose NACK and
// report loops tick on every connection although Control never sends media.
// Those timers were most idle wakeups on a connected worker.
func dataChannelAPI(settings webrtc.SettingEngine) *webrtc.API {
	return webrtc.NewAPI(webrtc.WithSettingEngine(settings), webrtc.WithMediaEngine(&webrtc.MediaEngine{}), webrtc.WithInterceptorRegistry(&interceptor.Registry{}))
}

func webRTCSettings(direct time.Duration, trickle bool, telemetry *netTelemetry) webrtc.SettingEngine {
	var settings webrtc.SettingEngine
	settings.DetachDataChannels()
	// Without this, pion uses operating-system UDP buffer defaults. Options may
	// still replace the network, for example with a virtual test network.
	if network, err := newBufferedNet(telemetry); err == nil {
		settings.SetNet(network)
	}
	gather := max(minSTUNGather, min(maxSTUNGather, direct*2/5))
	if trickle {
		// Gathering no longer delays SDP. Keep slow candidates available while
		// connectivity checks run, and briefly after a fast host connection opens.
		gather = max(maxSTUNGather, min(10*time.Second, direct))
	}
	settings.SetSTUNGatherTimeout(gather)
	settings.SetSCTPMaxReceiveBufferSize(maxSCTPReceive)
	settings.SetSCTPMinCwnd(sctpMinCwnd)
	settings.SetSCTPFastRtxWnd(sctpFastRtxWnd)
	settings.SetSCTPCwndCAStep(sctpCwndCAStep)
	// Control peers never gather .local mDNS candidates, so pion's default
	// query-only mode only opened a multicast UDP 5353 listener on all
	// interfaces for every connection attempt. On Windows that also prompts
	// for firewall access for any executable without a rule.
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	return settings
}

// Called with p.mu held.
func (p *Peer) cachedLookupLocked(name string, now time.Time) (model.Node, bool) {
	entry, ok := p.lookups[name]
	if !ok {
		return model.Node{}, false
	}
	if !now.Before(entry.expires) {
		delete(p.lookups, name)
		return model.Node{}, false
	}
	return entry.node, true
}

// Called with p.mu held. Only online records are cached so a reconnecting
// peer is never reported offline from a stale entry.
func (p *Peer) storeLookupLocked(node model.Node, now time.Time, keys ...string) {
	if !node.Online {
		return
	}
	if len(p.lookups) >= maxLookupEntries {
		for key, entry := range p.lookups {
			if !now.Before(entry.expires) {
				delete(p.lookups, key)
			}
		}
		if len(p.lookups) >= maxLookupEntries {
			p.lookups = map[string]lookupEntry{}
		}
	}
	entry := lookupEntry{node: node, expires: now.Add(lookupTTL)}
	for _, key := range keys {
		if key != "" {
			p.lookups[key] = entry
		}
	}
}

// Called with p.mu held.
func (p *Peer) evictLookupLocked(id string) {
	for key, entry := range p.lookups {
		if entry.node.ID == id {
			delete(p.lookups, key)
		}
	}
}

// Called with p.mu held. A member with a link, session, or pending setup is
// still in use and must remain authorized for incoming streams.
func (p *Peer) memberInUseLocked(id string) bool {
	for _, l := range p.links {
		if l.remote == id {
			return true
		}
	}
	for _, s := range p.allSessions {
		if s.remote == id {
			return true
		}
	}
	for _, setup := range p.incomingSetups {
		if setup.remote == id {
			return true
		}
	}
	return false
}

// Called with p.mu held.
func (p *Peer) forgetMemberLocked(id string) {
	delete(p.members, id)
	delete(p.memberSeen, id)
	delete(p.owners, id)
	delete(p.channels, id)
	delete(p.largePackets, id)
	delete(p.trickle, id)
	delete(p.directRetry, id)
}

// Called with p.mu held. Client transport identities are per process, so
// long-lived nodes would otherwise retain every caller they ever resolved.
func (p *Peer) pruneMembersLocked(now time.Time) {
	if len(p.members) <= maxIdleMembers {
		return
	}
	for id := range p.members {
		if now.Sub(p.memberSeen[id]) > memberIdleTTL && !p.memberInUseLocked(id) {
			p.forgetMemberLocked(id)
		}
	}
}

// Called with p.mu held.
func (p *Peer) packetSizeLocked(remote string) int {
	if p.largePackets[remote] {
		return largePacketSize
	}
	return legacyPacketSize
}
