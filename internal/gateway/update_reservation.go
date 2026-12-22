package gateway

import (
	"log/slog"
	"slices"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/update"
)

const (
	// reservationTimeout bounds how long a node that never acknowledges
	// update.prepare occupies a commit slot. It covers several sends, the
	// node's five-second wait for monitor probes, and its status interval.
	reservationTimeout = 30 * time.Second
	// reservationRetry is the shortest pause before asking such a node again.
	reservationRetry = 2 * time.Minute
)

// reservationRequest tracks an unanswered update.prepare. It is a scheduling
// hint, not commit intent, so losing it in a gateway restart is harmless.
type reservationRequest struct {
	deployment string
	since      time.Time // Start of the current attempt; zero between attempts.
	failedAt   time.Time // End of the last unanswered attempt.
}

// Called under rolloutMu. Records end with the deployment, the connection, or
// a fresh report that the node is doing something other than ignoring requests.
func (g *Gateway) retainReservations(d *update.Deployment, peers []rolloutPeer) {
	if len(g.reservations) == 0 {
		return
	}
	waiting := make(map[string]bool, len(peers))
	for _, peer := range peers {
		s := peer.status
		waiting[peer.node.ID] = !peer.fresh || s.ID == d.ID && stagedStatus(s) && !s.Busy && !s.Paused
	}
	for id, request := range g.reservations {
		if request.deployment != d.ID || !waiting[id] {
			delete(g.reservations, id)
		}
	}
}

// Called under rolloutMu. reservationOrder offers slots to nodes that have not
// ignored a request first, then to those that failed longest ago, so any number
// of unresponsive nodes cannot keep a responsive one waiting.
func (g *Gateway) reservationOrder(peers []rolloutPeer) []rolloutPeer {
	if len(g.reservations) == 0 {
		return peers
	}
	peers = slices.Clone(peers)
	slices.SortStableFunc(peers, func(a, b rolloutPeer) int {
		return g.reservations[a.node.ID].failedAt.Compare(g.reservations[b.node.ID].failedAt)
	})
	return peers
}

// Called under rolloutMu. reservationHeld reports whether the node left its
// last request unanswered for too long and must leave the slot to others.
func (g *Gateway) reservationHeld(n model.Node, now time.Time) bool {
	request, ok := g.reservations[n.ID]
	if !ok {
		return false
	}
	if request.since.IsZero() {
		return now.Sub(request.failedAt) < reservationRetry
	}
	if now.Sub(request.since) < reservationTimeout {
		return false
	}
	request.since, request.failedAt = time.Time{}, now
	g.reservations[n.ID] = request
	slog.Warn("node did not acknowledge its update reservation; releasing its slot", "name", n.Name, "id", n.ID, "retryAfter", reservationRetry)
	return true
}

// Called under rolloutMu.
func (g *Gateway) requestReservation(deployment, id string, now time.Time) {
	request := g.reservations[id]
	if !request.since.IsZero() {
		return
	}
	if g.reservations == nil {
		g.reservations = make(map[string]reservationRequest)
	}
	request.deployment, request.since = deployment, now
	g.reservations[id] = request
}

// Called under rolloutMu. A node that was not asked in this pass, for example
// because its report was stale or others held the slots, is not ignoring us.
func (g *Gateway) suspendReservations(asked map[string]bool) {
	for id, request := range g.reservations {
		if asked[id] || request.since.IsZero() {
			continue
		}
		if request.failedAt.IsZero() {
			delete(g.reservations, id)
			continue
		}
		request.since = time.Time{}
		g.reservations[id] = request
	}
}
