package gateway

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/koltyakov/control/internal/protocol"
)

const (
	// relayQueuePackets bounds queued packets per destination connection.
	relayQueuePackets = 1024
	// relayQueueBytes bounds retained packets per production destination,
	// including signaling and writes in progress.
	relayQueueBytes = 8 << 20
)

// counters are cumulative gateway diagnostics, exposed only to the superuser.
type counters struct {
	connects        atomic.Int64
	disconnects     atomic.Int64
	authFailures    atomic.Int64
	relayPackets    atomic.Int64
	relayBytes      atomic.Int64
	relayOverflows  atomic.Int64
	relayDropped    atomic.Int64
	lastOverflowLog atomic.Int64
	// Event hints accepted from nodes, refused by a node's rate, and lost to
	// one destination's queue.
	eventHints            atomic.Int64
	eventHintsRateDropped atomic.Int64
	eventHintsDropped     atomic.Int64
	// Browser event reads sent to nodes, and positions refused by a node's rate.
	consoleEventReads       atomic.Int64
	consolePositionsDropped atomic.Int64
	// Mutations the database refused, and when one was last logged.
	databaseCommitFailures atomic.Int64
	lastCommitFailureLog   atomic.Int64
}

// GatewayMetrics is the superuser diagnostic snapshot.
type GatewayMetrics struct {
	Limits                   Limits  `json:"limits"`
	AdmittedConnections      int     `json:"admittedConnections"`
	ActiveHandshakes         int     `json:"activeHandshakes"`
	QueuedPacketBytes        int64   `json:"queuedPacketBytes"`
	PeakQueuedPacketBytes    int64   `json:"peakQueuedPacketBytes"`
	AdmissionRejects         int64   `json:"admissionRejects"`
	NewIdentityRejects       int64   `json:"newIdentityRejects"`
	PacketQueueRejects       int64   `json:"packetQueueRejects"`
	HandshakeCount           int64   `json:"handshakeCount"`
	HandshakeDurationSeconds float64 `json:"handshakeDurationSeconds"`
	PacketWriteFailures      int64   `json:"packetWriteFailures"`
	ConnectedMachines        int     `json:"connectedMachines"`
	ConnectedClients         int     `json:"connectedClients"`
	QueuedRelayBytes         int64   `json:"queuedRelayBytes"`
	Connects                 int64   `json:"connects"`
	Disconnects              int64   `json:"disconnects"`
	AuthFailures             int64   `json:"authFailures"`
	RelayPackets             int64   `json:"relayPackets"`
	RelayBytes               int64   `json:"relayBytes"`
	// RelayOverflows counts relay sessions closed because their destination's
	// queue was full. The destination's gateway connection stays open.
	RelayOverflows int64 `json:"relayOverflows"`
	// RelayDropped counts signaling packets dropped for a full destination queue.
	RelayDropped int64 `json:"relayDropped"`
	// EventHints counts hints accepted from nodes for fan-out.
	EventHints int64 `json:"eventHints"`
	// EventHintsRateDropped counts hints over their source connection's rate.
	EventHintsRateDropped int64 `json:"eventHintsRateDropped"`
	// EventHintsDropped counts deliveries lost to a full or closed destination
	// queue. The destination's gateway connection stays open.
	EventHintsDropped int64 `json:"eventHintsDropped"`
	// ConsoleEventReads counts event reads relayed for browsers.
	ConsoleEventReads int64 `json:"consoleEventReads"`
	// ConsolePositionsDropped counts console event positions over their source
	// connection's rate limit.
	ConsolePositionsDropped int64 `json:"consolePositionsDropped"`
	// DatabaseCommitFailures counts mutations that could not be made durable
	// and were therefore not acknowledged.
	DatabaseCommitFailures int64 `json:"databaseCommitFailures"`
}

func (g *Gateway) metricsHandler(w http.ResponseWriter, r *http.Request) {
	text, ok := metricsTextRequested(r)
	if !ok {
		http.Error(w, "format must be json or prometheus", http.StatusBadRequest)
		return
	}
	m := g.metricsSnapshot()
	if text {
		g.writeMetricsText(w, m)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(m)
}

// metricsSnapshot reads the counters, admission state, and route table once.
// It holds only the admission and route locks, never the gateway mutation lock.
func (g *Gateway) metricsSnapshot() GatewayMetrics {
	m := GatewayMetrics{
		Connects: g.counters.connects.Load(), Disconnects: g.counters.disconnects.Load(),
		AuthFailures: g.counters.authFailures.Load(), RelayPackets: g.counters.relayPackets.Load(),
		RelayBytes: g.counters.relayBytes.Load(), RelayOverflows: g.counters.relayOverflows.Load(),
		RelayDropped: g.counters.relayDropped.Load(),
		EventHints:   g.counters.eventHints.Load(), EventHintsRateDropped: g.counters.eventHintsRateDropped.Load(),
		EventHintsDropped: g.counters.eventHintsDropped.Load(),
		ConsoleEventReads: g.counters.consoleEventReads.Load(), ConsolePositionsDropped: g.counters.consolePositionsDropped.Load(),
		DatabaseCommitFailures: g.counters.databaseCommitFailures.Load(),
	}
	a := g.admission
	a.mu.Lock()
	m.Limits, m.AdmittedConnections, m.ActiveHandshakes = a.limits, a.connections, a.handshakes
	a.mu.Unlock()
	m.QueuedPacketBytes, m.PeakQueuedPacketBytes = a.packets.used.Load(), a.packets.peak.Load()
	m.AdmissionRejects, m.NewIdentityRejects, m.PacketQueueRejects = a.rejected.Load(), a.identityRejected.Load(), a.queueRejected.Load()
	m.HandshakeCount, m.HandshakeDurationSeconds = a.handshakeCount.Load(), float64(a.handshakeNanos.Load())/1e9
	m.PacketWriteFailures = a.writeFailures.Load()
	g.routeMu.RLock()
	for _, c := range g.routes {
		if c.client {
			m.ConnectedClients++
		} else {
			m.ConnectedMachines++
		}
		m.QueuedRelayBytes += c.queued.Load()
	}
	g.routeMu.RUnlock()
	return m
}

// route returns the connected destination within the sender's fleet. It uses
// a separate read lock so relay forwarding never waits on database commits.
func (g *Gateway) route(to, userID string) *connection {
	g.routeMu.RLock()
	defer g.routeMu.RUnlock()
	if dest := g.routes[to]; dest != nil && dest.userID == userID {
		return dest
	}
	return nil
}

// enqueue offers a packet to a connection's writer without blocking the
// sender's read loop. Relay payload is bounded in bytes as well as packets.
func (c *connection) enqueue(p *protocol.Packet) bool {
	if c.queues != nil {
		return c.enqueueBounded(p)
	}
	if c.relay != nil && (p.Kind == "data" || p.Kind == "close" || p.Kind == "offline") {
		// Reserve diagnostic bytes before the writer can consume the packet.
		if p.Kind == "data" {
			c.queued.Add(int64(len(p.Data)))
		}
		if c.relay.push(p) {
			return true
		}
		if p.Kind == "data" {
			c.queued.Add(-int64(len(p.Data)))
		}
		return false
	}
	size := int64(len(p.Data))
	if p.Kind == "data" {
		// Reserve before publication. Concurrent senders must not exceed the
		// byte bound, and the writer must never decrement unaccounted bytes.
		for {
			queued := c.queued.Load()
			if queued+size > relayQueueBytes {
				return false
			}
			if c.queued.CompareAndSwap(queued, queued+size) {
				break
			}
		}
	}
	queue := c.out
	if (p.Kind == "data" || p.Kind == "close" || p.Kind == "offline") && c.outData != nil {
		queue = c.outData
	}
	select {
	case queue <- p:
		return true
	default:
		if p.Kind == "data" {
			c.queued.Add(-size)
		}
		return false
	}
}

// relayOverflow closes one relay session whose destination cannot keep up.
// Dropping a data packet breaks that session's byte stream, so the sender is
// told to close it; the destination's gateway connection and its other
// sessions stay open. Logging is limited so a burst cannot flood the log.
func (g *Gateway) relayOverflow(source *connection, p *protocol.Packet) {
	g.counters.relayOverflows.Add(1)
	_ = source.enqueue(&protocol.Packet{Kind: "close", From: p.To, Session: p.Session, Data: []byte("relay queue full")})
	now := time.Now().UnixNano()
	last := g.counters.lastOverflowLog.Load()
	if now-last > int64(10*time.Second) && g.counters.lastOverflowLog.CompareAndSwap(last, now) {
		slog.Warn("relay destination queue full; closing relay session", "from", p.From, "to", p.To)
	}
}
