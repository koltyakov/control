package transport

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/consoleevents"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
	"github.com/pion/webrtc/v4"
)

// gatewayOnlyKind reports packet kinds that only the gateway originates.
// receive drops them from any other sender before a handler runs, so a new
// management kind cannot forget the sender check.
func gatewayOnlyKind(kind string) bool {
	switch kind {
	case consoleevents.RequestKind, "proxy.request", "secrets.request", "gateway.drain", "gateway.resume", "gateway.ping",
		"directory.changed", "machine.state", "wake.request", "startup.request":
		return true
	}
	return strings.HasPrefix(kind, "update.")
}

// runBounded starts a gateway management handler in one of a fixed number of
// slots, dropping the request when they are full so the gateway reader never
// blocks and request bursts cannot spawn unbounded goroutines.
func (p *Peer) runBounded(slots chan struct{}, fn func()) {
	select {
	case slots <- struct{}{}:
		if !p.worker(func() { defer func() { <-slots }(); fn() }) {
			<-slots
		}
	default:
	}
}

// receiveSecretRequest allows one store operation and one reply write at a time.
// The gateway can send the next request as soon as it sees a reply, even if the
// local writer hasn't returned yet. Release request admission before sending.
func (p *Peer) receiveSecretRequest(data []byte) {
	if !p.secretRequestMu.TryLock() {
		return
	}
	ws := p.gatewayWS.Load()
	if !p.worker(func() {
		ctx, cancel := context.WithTimeout(p.ctx, 8*time.Second)
		defer cancel()
		reply := p.secrets(ctx, data)
		p.secretReplyMu.Lock()
		defer p.secretReplyMu.Unlock()
		p.secretRequestMu.Unlock()
		if reply != nil {
			_ = p.sendOn(ctx, ws, &protocol.Packet{Kind: "secrets.result", Data: reply})
		}
	}) {
		p.secretRequestMu.Unlock()
	}
}

func (p *Peer) receive(msg *protocol.Packet) {
	if gatewayOnlyKind(msg.Kind) && msg.From != update.GatewaySender {
		return
	}
	switch {
	case msg.Kind == "proxy.request":
		if p.proxyManagement != nil && len(msg.Data) <= 8192 {
			p.runBounded(p.proxySlots, func() { p.proxyManagement(msg.Data) })
		}
		return
	case msg.Kind == "secrets.request":
		if p.secrets != nil && len(msg.Data) <= 12<<10 {
			p.receiveSecretRequest(msg.Data)
		}
		return
	case msg.Kind == consoleevents.RequestKind:
		if p.consoleEvents != nil && len(msg.Data) <= consoleevents.MaxRequestBytes {
			p.runBounded(p.consoleSlots, func() { p.consoleEvents(msg.Data) })
		}
		return
	case msg.Kind == "gateway.drain" || msg.Kind == "gateway.resume":
		p.receiveGatewayDrain(msg)
		return
	case msg.Kind == "lan.probe":
		p.receiveLANProbe(msg)
		return
	case msg.Kind == "gateway.ping":
		if validChannelID(msg.Session) {
			// Do not block the gateway reader while the shared writer drains.
			p.worker(func() {
				_ = p.send(p.ctx, &protocol.Packet{Kind: "gateway.pong", Session: msg.Session})
			})
		}
		return
	case msg.Kind == "directory.changed":
		p.mu.Lock()
		p.resolved = map[string]string{}
		p.lookups = map[string]lookupEntry{}
		p.directoryGeneration++
		p.mu.Unlock()
		return
	case msg.Kind == "machine.state":
		p.signalMachineState()
		return
	case msg.Kind == "wake.request":
		if p.wake != nil {
			data := msg.Data
			// Sending can wait on the network; keep the gateway reader free.
			p.runBounded(p.controlSlots, func() { p.wake(data) })
		}
		return
	case msg.Kind == "startup.request":
		if p.startup != nil && len(msg.Data) <= 1024 {
			p.runBounded(p.controlSlots, func() { p.startup(msg.Data) })
		}
		return
	case msg.Kind == model.EventHintKind:
		p.receiveEventHint(msg)
		return
	case strings.HasPrefix(msg.Kind, "update."):
		if p.control != nil {
			p.control(msg.Kind, msg.Data)
		}
		return
	}
	if msg.Kind == "offline" {
		p.mu.Lock()
		// The identity left the gateway: stop reusing its authority lookup, and
		// forget its membership unless a direct link is still carrying traffic.
		p.evictLookupLocked(msg.From)
		// Lookups started before this notification must not restore stale entries.
		p.directoryGeneration++
		if !p.memberInUseLocked(msg.From) {
			p.forgetMemberLocked(msg.From)
		}
		var connections []*packetConn
		for _, l := range p.links {
			if l.remote == msg.From && l.mode == "relay" {
				connections = append(connections, l.conn)
			}
		}
		p.mu.Unlock()
		for _, c := range connections {
			go c.fail(closePeerOffline)
		}
		return
	}
	if msg.Kind == "open" {
		ctx, cleanup, err := p.reserveIncoming(msg)
		if err != nil {
			if err != errDuplicateLink {
				p.rejectSetup(msg)
			}
			return
		}
		if !p.worker(func() { defer cleanup(); p.accept(ctx, msg) }) {
			cleanup()
		}
		return
	}
	if msg.Kind == "ice" {
		p.receiveICE(msg)
		return
	}
	if msg.Kind == "data" {
		if v, ok := p.linkIndex.Load(msg.Session); ok {
			if l := v.(*link); l.remote == msg.From {
				p.receiveData(l, msg)
				return
			}
		}
	}
	p.mu.Lock()
	l := p.links[msg.Session]
	setup := p.incomingSetups[msg.Session]
	p.mu.Unlock()
	if l == nil || l.remote != msg.From {
		if msg.Kind == "close" && setup != nil && setup.remote == msg.From {
			setup.cancel()
		}
		return
	}
	switch msg.Kind {
	case "data":
		p.receiveData(l, msg)
	case "answer":
		if l.mode == "relay" {
			l.readyOnce.Do(func() { close(l.ready) })
			return
		}
		var answer webrtc.SessionDescription
		if json.Unmarshal(msg.Data, &answer) == nil {
			select {
			case l.answer <- answer:
			default:
			}
		}
	case relayWindowKind:
		if l.flow != nil {
			l.flow.allow(msg.Data)
		}
	case "close":
		go l.conn.fail(remoteCloseCause(msg.Data))
	}
}

// reserveIncoming counts an offer before releasing the same lock that admits
// shared channels in newLink. Never wait for a slot on the gateway reader.
func (p *Peer) reserveIncoming(msg *protocol.Packet) (context.Context, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.links[msg.Session] != nil || p.incomingSetups[msg.Session] != nil {
		return nil, nil, errDuplicateLink
	}
	if p.closed || p.remoteLinksLocked(msg.From) >= maxRemoteLinks || len(p.links) >= p.linkLimit && !p.retireIdleLocked() {
		return nil, nil, errLinkLimit
	}
	select {
	case p.setups <- struct{}{}:
	default:
		return nil, nil, errLinkLimit
	}
	timeout := 20 * time.Second
	if len(msg.Data) == 0 { // A relay carries no offer.
		timeout = relaySetupTimeout
	}
	ctx, cancel := context.WithTimeout(p.ctx, timeout)
	p.incomingSetups[msg.Session] = &incomingSetup{remote: msg.From, cancel: cancel, candidates: make(chan webrtc.ICECandidateInit, maxTrickleCandidates)}
	return ctx, func() {
		cancel()
		p.mu.Lock()
		delete(p.incomingSetups, msg.Session)
		<-p.setups
		p.mu.Unlock()
	}, nil
}

// remoteLinksLocked counts each session once, including while its setup
// finishes after registration. Caller holds p.mu.
func (p *Peer) remoteLinksLocked(remote string) int {
	n := 0
	for _, l := range p.links {
		if l.remote == remote {
			n++
		}
	}
	for id, setup := range p.incomingSetups {
		if setup.remote == remote && p.links[id] == nil {
			n++
		}
	}
	return n
}

// rejectSetup answers a refused open with close so the dialer fails fast
// instead of waiting out its setup timeout. Replies are best effort and
// bounded; excess refusals are dropped as before.
func (p *Peer) rejectSetup(msg *protocol.Packet) {
	select {
	case p.rejects <- struct{}{}:
	default:
		return
	}
	reply := &protocol.Packet{Kind: "close", To: msg.From, Session: msg.Session}
	if !p.worker(func() {
		defer func() { <-p.rejects }()
		ctx, cancel := context.WithTimeout(p.ctx, 2*time.Second)
		defer cancel()
		_ = p.send(ctx, reply)
	}) {
		<-p.rejects
	}
}

func (p *Peer) receiveData(l *link, msg *protocol.Packet) {
	if l.mode == "relay" && !l.conn.pushOwned(msg.Data) {
		if len(msg.Data) > 0 && len(msg.Data) <= largePacketSize {
			p.overflow(l)
			go l.conn.fail(closeReceiveQueueFull)
			return
		}
		go func() { _ = l.conn.Close() }()
	}
}
