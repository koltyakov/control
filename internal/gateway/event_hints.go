package gateway

import (
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
)

const (
	// One node connection may send eventHintBurst hints at once, and regains
	// one every eventHintInterval.
	eventHintBurst    = 20
	eventHintInterval = 500 * time.Millisecond
)

// eventHintBucket is one connection's hint allowance. Only that connection's
// read loop touches it. The zero value starts full. It counts in time, so a
// token is available exactly when its interval has passed.
type eventHintBucket struct {
	spent    time.Duration // Time until the whole burst is available again.
	refilled time.Time
}

func (b *eventHintBucket) allow(now time.Time) bool {
	if elapsed := now.Sub(b.refilled); elapsed > 0 {
		b.spent = max(0, b.spent-elapsed)
		b.refilled = now
	}
	if b.spent > (eventHintBurst-1)*eventHintInterval {
		return false
	}
	b.spent += eventHintInterval
	return true
}

// receiveEventHint fans a node's payload-free hint out to the peers of its
// fleet that asked for hints. The fleet and the sender come from the
// authenticated connection, never from the packet. Hints are best effort:
// an over-rate source or a destination that cannot queue one loses that hint
// and keeps its connection. It reports false for a protocol violation.
func (g *Gateway) receiveEventHint(id string, c *connection, p *protocol.Packet) bool {
	if c.client || p.Session != "" || len(p.Data) > model.MaxEventHintBytes {
		return false
	}
	if !c.eventHintBucket.allow(time.Now()) {
		g.counters.eventHintsRateDropped.Add(1)
		return true
	}
	g.counters.eventHints.Add(1)
	// enqueue never blocks, so routing waits at most for this fan-out.
	g.routeMu.RLock()
	defer g.routeMu.RUnlock()
	for _, dest := range g.routes {
		if dest == c || dest.userID != c.userID || !dest.eventHints || g.lockQuarantined(c, dest) {
			continue
		}
		// Each destination owns its packet's reservation until its write ends.
		if !dest.enqueue(&protocol.Packet{Kind: model.EventHintKind, From: id, Data: p.Data}) {
			g.counters.eventHintsDropped.Add(1)
		}
	}
	return true
}
