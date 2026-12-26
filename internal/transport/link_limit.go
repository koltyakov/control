package transport

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"
)

const (
	// maxPeerLinks bounds all incoming and outgoing links.
	maxPeerLinks = 256
	// maxRemoteLinks keeps one remote from taking every incoming link.
	maxRemoteLinks = 64
	// linkRoomPoll is how often a setup at the limit checks for a closed link.
	linkRoomPoll = 20 * time.Millisecond
)

var (
	errDuplicateLink = errors.New("duplicate peer session")
	errCarrierGone   = errors.New("peer connection closed during session setup")
	errLinkLimit     = transientSetup("peer link limit reached and no peer session is idle")
	// errSessionRetired means that no stream was opened. OpenLane then uses
	// another session.
	errSessionRetired = transientSetup("peer session retired")
)

// makeRoomLocked keeps the number of links below the limit by retiring idle
// sessions. With wait, it waits for them to close while no link is free. Called
// with p.mu held, which it releases while waiting.
func (p *Peer) makeRoomLocked(ctx context.Context, wait bool) error {
	for {
		closing := p.retireIdleLocked()
		if len(p.links) < p.linkLimit {
			return nil
		}
		if !wait || !closing {
			return errLinkLimit
		}
		p.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(linkRoomPoll):
		}
		p.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// retireIdleLocked closes the least recently used idle sessions if one more link
// would leave less than an eighth of the limit free. That eighth is for links
// from other peers and for the gateway, which counts a relay until both sides
// closed it. It reports whether a link is about to close. Called with p.mu held.
func (p *Peer) retireIdleLocked() (closing bool) {
	excess := len(p.links) + 1 - (p.linkLimit - p.linkLimit/8)
	if excess <= 0 {
		return false
	}
	// A setup may be adding a lane to a carrier that only an idle session keeps
	// open, or replacing that session.
	settingUp := map[string]bool{}
	for key := range p.pending {
		settingUp[key.remote] = true
	}
	var idle []*peerSession
	for _, s := range p.allSessions {
		// Only the outgoing owner can tell that a session is idle. On the other
		// side a stream may already be on its way. A caller takes its slot before
		// it checks draining under p.mu, so none can start a stream after this.
		if s.lane == IncomingLane || p.links[s.id] == nil || len(s.outgoing) != 0 || len(s.incoming) != 0 {
			continue
		}
		if s.draining || s.mux.IsClosed() {
			closing = true
			excess--
		} else if !settingUp[s.remote] {
			idle = append(idle, s)
		}
	}
	slices.SortFunc(idle, func(a, b *peerSession) int { return cmp.Compare(a.used.Load(), b.used.Load()) })
	for _, s := range idle[:min(len(idle), max(excess, 0))] {
		s.draining = true
		closing = true
		p.log.Debug("retiring idle peer session", "peer", s.remote, "lane", s.lane, "mode", s.mode, "links", len(p.links))
		p.retireCarrierLocked(s.link.carrier)
		p.workerLocked(func() { p.drainSession(s) })
	}
	return closing
}

// retireCarrierLocked stops new lanes from joining a carrier once all of its
// lanes are being retired. The other side closes the connection when it sees
// the last one end, which would take a new lane with it.
func (p *Peer) retireCarrierLocked(c *rtcCarrier) {
	if c == nil {
		return
	}
	for id := range c.links {
		if s := p.allSessions[id]; s == nil || !s.draining {
			return
		}
	}
	c.closed = true
	if p.carriers[c.remote] == c {
		delete(p.carriers, c.remote)
	}
}

// touch marks the session as the most recently used one.
func (p *Peer) touch(s *peerSession) { s.used.Store(p.uses.Add(1)) }
