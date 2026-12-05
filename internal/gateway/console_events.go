package gateway

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"time"

	"github.com/koltyakov/control/internal/consoleevents"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
)

const (
	// Bounds on browser event reads in flight. Nothing queues beyond them.
	consoleReadsPerFleet = 16
	consoleReadsTotal    = 64
	consoleReadWait      = 10 * time.Second
)

type pendingConsoleRead struct {
	node, user string
	peer       *connection
	reply      chan consoleevents.Reply
}

// consoleEventRoutes serves browser sessions only. No bearer key reads events
// here: an orchestrator asks the worker itself.
func (g *Gateway) consoleEventRoutes(mux *http.ServeMux) {
	mux.Handle("GET /console/api/fleet/nodes/{id}/events", g.consoleHeaders(g.consoleGuard(http.HandlerFunc(g.fleetAdmin(g.readConsoleEvents)))))
}

// readConsoleEvents relays one read. It is a GET because the gateway's own
// restart waits for other methods, and watching events must not hold that up.
// The query holds a one-time public key and positions, never event content.
func (g *Gateway) readConsoleEvents(w http.ResponseWriter, r *http.Request) {
	if _, browser := r.Context().Value(consoleContextKey{}).(consoleContext); !browser {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	query := r.URL.Query()
	key, keyErr := base64.RawURLEncoding.DecodeString(query.Get("key"))
	limit, limitErr := strconv.Atoi(query.Get("limit"))
	q := consoleevents.Request{ID: query.Get("id"), ExpiresAt: time.Now().Add(30 * time.Second).Unix(), Key: key, Query: consoleevents.Query{Before: query.Get("before"), Limit: limit}}
	if keyErr != nil || limitErr != nil || !q.Valid(time.Now()) {
		http.Error(w, "invalid event read", http.StatusBadRequest)
		return
	}
	p := g.requestPrincipal(r)
	g.mu.Lock()
	n, ok := g.nodes[r.PathValue("id")]
	if !ok || n.UserID != p.UserID {
		g.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	peer := g.peers[n.ID]
	if !n.Online || peer == nil || n.Disabled || g.machinePending(n.ID) || !n.ConsoleEvents {
		g.mu.Unlock()
		http.Error(w, "machine must be online, enabled, and allow events.read; update its node if it does not support console events", http.StatusConflict)
		return
	}
	node, fleet := 0, 0
	for _, pending := range g.consoleReads {
		if pending.node == n.ID {
			node++
		}
		if pending.user == p.UserID {
			fleet++
		}
	}
	_, exists := g.consoleReads[q.ID]
	if exists || node >= consoleevents.MaxNodeReads || fleet >= consoleReadsPerFleet || len(g.consoleReads) >= consoleReadsTotal {
		g.mu.Unlock()
		http.Error(w, "too many event reads in progress", http.StatusTooManyRequests)
		return
	}
	if g.consoleReads == nil {
		g.consoleReads = map[string]pendingConsoleRead{}
	}
	reply := make(chan consoleevents.Reply, 1)
	g.consoleReads[q.ID] = pendingConsoleRead{node: n.ID, user: p.UserID, peer: peer, reply: reply}
	sent := peer.enqueue(&protocol.Packet{Kind: consoleevents.RequestKind, From: update.GatewaySender, Data: model.JSON(q)})
	g.mu.Unlock()
	defer func() { g.mu.Lock(); delete(g.consoleReads, q.ID); g.mu.Unlock() }()
	if !sent {
		http.Error(w, "machine connection is busy", http.StatusServiceUnavailable)
		return
	}
	g.counters.consoleEventReads.Add(1)
	timer := time.NewTimer(consoleReadWait)
	defer timer.Stop()
	select {
	case result := <-reply:
		switch result.Error {
		case "":
			consoleJSON(w, result.Sealed)
		case consoleevents.RefusedDenied:
			http.Error(w, "the machine's allow rules do not permit events.read", http.StatusForbidden)
		case consoleevents.RefusedNotShared:
			http.Error(w, "the machine shares no events with the console", http.StatusConflict)
		case consoleevents.RefusedBusy:
			http.Error(w, "the machine cannot answer now", http.StatusServiceUnavailable)
		default:
			http.Error(w, "the machine refused the event read; check both clocks", http.StatusBadGateway)
		}
	case <-timer.C:
		http.Error(w, "the machine did not answer", http.StatusGatewayTimeout)
	case <-r.Context().Done():
	}
}

// receiveConsoleEvents hands a sealed page to the browser request that asked
// for it. It reports false for a protocol violation.
func (g *Gateway) receiveConsoleEvents(n model.Node, peer *connection, data []byte) bool {
	var reply consoleevents.Reply
	if !n.ConsoleEvents || !consoleevents.Decode(data, consoleevents.MaxResultBytes, &reply) || !reply.Valid() {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	pending, ok := g.consoleReads[reply.ID]
	if !ok {
		return true // The browser stopped waiting.
	}
	if pending.node != n.ID || pending.peer != peer || g.peers[n.ID] != peer {
		return false
	}
	select {
	case pending.reply <- reply:
	default:
	}
	return true
}

// receiveConsolePosition keeps where a node's console shares stand, in memory
// and for this connection only. Beyond the rate a position is dropped, which
// the node's periodic repetition makes up for. It reports false for a protocol
// violation.
func (g *Gateway) receiveConsolePosition(n model.Node, c *connection, data []byte) bool {
	var position model.ConsoleEventPosition
	if !n.ConsoleEvents || !consoleevents.Decode(data, consoleevents.MaxPositionBytes, &position) || !position.Valid() {
		return false
	}
	if !c.consoleBucket.allow(time.Now()) {
		g.counters.consolePositionsDropped.Add(1)
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.peers[n.ID] != c || c.consolePosition == position {
		return true
	}
	c.consolePosition = position
	g.publishTelemetry(n.ID)
	return true
}
