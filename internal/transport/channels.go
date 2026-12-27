package transport

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/pion/webrtc/v4"
)

// A carrier owns one ICE/DTLS/SCTP connection. Traffic lanes are independent
// ordered data channels, each with its own pinned TLS and stream multiplexer.
// Carrier state and link references are protected by the peer mutex.
type rtcCarrier struct {
	pc             *webrtc.PeerConnection
	remote         string
	links          map[string]*link
	shared, closed bool
	disconnected   bool
	changed        chan struct{}
}

func (p *Peer) releaseCarrierLocked(l *link, id string) bool {
	c := l.carrier
	if c == nil {
		return false
	}
	delete(c.links, id)
	if len(c.links) != 0 {
		return false
	}
	c.closed = true
	if p.carriers[c.remote] == c {
		delete(p.carriers, c.remote)
	}
	return true
}

func (p *Peer) closeCarrier(c *rtcCarrier, cause string) {
	p.closeCarrierIfDisconnected(c, nil, cause)
}

func (p *Peer) closeCarrierIfDisconnected(c *rtcCarrier, changed <-chan struct{}, cause string) {
	p.mu.Lock()
	if c.closed || (changed != nil && (!c.disconnected || changed != c.changed)) {
		p.mu.Unlock()
		return
	}
	c.closed = true
	links := make([]*link, 0, len(c.links))
	for _, l := range c.links {
		links = append(links, l)
	}
	if p.carriers[c.remote] == c {
		delete(p.carriers, c.remote)
	}
	p.mu.Unlock()
	for _, l := range links {
		go l.conn.fail(cause)
	}
}

func (p *Peer) carrierStateChanged(c *rtcCarrier, state webrtc.PeerConnectionState) {
	p.mu.Lock()
	if c.closed {
		p.mu.Unlock()
		return
	}
	c.disconnected = state == webrtc.PeerConnectionStateDisconnected
	close(c.changed)
	c.changed = make(chan struct{})
	changed := c.changed
	p.mu.Unlock()
	switch state {
	case webrtc.PeerConnectionStateFailed:
		p.closeCarrier(c, closeICELost)
	case webrtc.PeerConnectionStateClosed:
		p.closeCarrier(c, closeRemote)
	case webrtc.PeerConnectionStateDisconnected:
		// Allow a brief ICE recovery, but do not retain a dead carrier for the
		// much longer default ICE/yamux failure timeouts. Never replay its streams.
		p.worker(func() {
			timer := time.NewTimer(carrierDisconnectGrace)
			defer timer.Stop()
			select {
			case <-p.ctx.Done():
			case <-changed:
			case <-timer.C:
				p.closeCarrierIfDisconnected(c, changed, closeICELost)
			}
		})
	}
}

func (p *Peer) receiveChannel(base *link, dc *webrtc.DataChannel) {
	if dc.Label() == "control-v1" {
		p.bindDataChannel(base, dc)
		return
	}
	id, ok := strings.CutPrefix(dc.Label(), "control-v1/")
	p.mu.Lock()
	shared := base.carrier.shared && !base.carrier.closed && !base.carrier.disconnected
	full := p.remoteLinksLocked(base.carrier.remote) >= maxRemoteLinks
	p.mu.Unlock()
	if !ok || !shared || full || !validChannelID(id) {
		_ = dc.Close()
		return
	}
	select {
	case p.setups <- struct{}{}:
	default:
		_ = dc.Close()
		return
	}
	// Bind before this callback returns. Pion starts delivering the channel's
	// messages afterwards and drops any that arrive without a handler, which
	// lost the dialer's TLS ClientHello and stalled setup until the direct
	// timeout forced the relay. Only the handshake runs asynchronously.
	// It must not wait for room here either.
	l, err := p.newLink(p.ctx, id, base.carrier.remote, "webrtc", false, nil, base.carrier)
	if err != nil {
		<-p.setups
		_ = dc.Close()
		return
	}
	p.bindDataChannel(l, dc)
	if !p.worker(func() {
		defer func() { <-p.setups }()
		p.acceptChannel(l)
	}) {
		<-p.setups
		_ = l.conn.Close()
	}
}

func validChannelID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, ch := range id {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func (p *Peer) acceptChannel(l *link) {
	handedOver := false
	defer func() {
		if !handedOver {
			_ = l.conn.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(p.ctx, 15*time.Second)
	defer cancel()
	s, err := p.secureSession(ctx, l, l.id, l.remote, "webrtc", IncomingLane)
	if err != nil {
		return
	}
	if p.registerSession(s) != nil {
		_ = s.mux.Close()
		return
	}
	// Release the setup reservation before serving this long-lived channel.
	// The callback's reservation is released by its caller, so serve separately.
	handedOver = p.worker(func() { p.serve(s); _ = l.conn.Close() })
	if !handedOver {
		_ = s.mux.Close()
	}
}

func (p *Peer) dialChannel(ctx context.Context, carrier *rtcCarrier, lane Lane) (_ *peerSession, err error) {
	id := identity.NewID()
	l, err := p.newLink(ctx, id, carrier.remote, "webrtc", true, nil, carrier)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = l.conn.Close()
		}
	}()
	dc, err := carrier.pc.CreateDataChannel("control-v1/"+id, nil)
	if err != nil {
		return nil, err
	}
	p.bindDataChannel(l, dc)
	select {
	case <-l.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.conn.ctx.Done():
		return nil, errors.New("peer closed data channel")
	}
	return p.secureSession(ctx, l, id, carrier.remote, "webrtc", lane)
}
