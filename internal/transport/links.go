package transport

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/pion/webrtc/v4"
)

// newLink registers a link. At the link limit it waits for a retired session to
// close, unless wait is false.
func (p *Peer) newLink(ctx context.Context, id, remote, mode string, wait bool, attempt *directAttempt, shared ...*rtcCarrier) (*link, error) {
	l := &link{id: id, remote: remote, mode: mode, answer: make(chan webrtc.SessionDescription, 1), ready: make(chan struct{})}
	if mode == "relay" {
		l.flow = newRelayFlow(p, l)
	}
	l.conn = newConn(p.ctx, func(ctx context.Context, b []byte) error {
		if l.flow != nil {
			if err := l.flow.acquire(ctx, len(b)); err != nil {
				return err
			}
		}
		return p.send(ctx, &protocol.Packet{Kind: "data", To: remote, Session: id, Data: b})
	}, func() {
		if l.flow != nil {
			l.flow.close()
		}
		l.dcMu.Lock()
		dc := l.dc
		l.dcMu.Unlock()
		if dc != nil {
			p.closeAsync(func() { _ = dc.Close() })
		}
		p.mu.Lock()
		delete(p.links, id)
		p.linkIndex.Delete(id)
		closePC := p.releaseCarrierLocked(l, id)
		notify := l.generation == p.networkGeneration
		p.mu.Unlock()
		if closePC {
			p.closeAsync(func() {
				// Keep an attempt's evidence before teardown. A capture already
				// running in finishAttempt completes first.
				if a := l.attempt; a != nil && !a.recorded.Load() {
					p.captureAttempt(a, l.pc)
				}
				_ = l.pc.Close()
			})
		}
		if notify {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = p.send(ctx, &protocol.Packet{Kind: "close", To: remote, Session: id, Data: l.conn.sharedCause()})
		}
	})
	if mode == "webrtc" {
		if len(shared) != 0 {
			l.carrier, l.pc = shared[0], shared[0].pc
			if attempt != nil {
				attempt.channel = true
			}
		} else {
			p.mu.Lock()
			servers := p.iceServers
			trickle := p.cfg.Node.TrickleICE && p.trickle[remote]
			p.mu.Unlock()
			api := p.api
			if trickle {
				api = p.trickleAPI
			}
			pc, err := api.NewPeerConnection(webrtc.Configuration{ICEServers: servers})
			if err != nil {
				l.conn.cancel()
				return nil, err
			}
			l.pc = pc
			l.carrier = &rtcCarrier{pc: pc, remote: remote, links: map[string]*link{}, changed: make(chan struct{})}
			if trickle {
				l.ice = newLinkICE()
			}
			l.attempt = attempt
			if attempt != nil {
				attempt.trickle = trickle
				pc.OnICEConnectionStateChange(attempt.iceState)
			}
			pc.OnDataChannel(func(dc *webrtc.DataChannel) { p.receiveChannel(l, dc) })
			pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
				l.attempt.peerState(state)
				p.carrierStateChanged(l.carrier, state)
			})
		}
	}
	p.mu.Lock()
	err := ctx.Err()
	if err == nil {
		err = p.makeRoomLocked(ctx, wait)
	}
	// A signaled incoming link already reserved its place. A shared channel
	// arrives without signaling and must claim its own place at registration.
	setup := p.incomingSetups[id]
	if err == nil && (p.links[id] != nil || setup != nil && (setup.remote != remote || len(shared) != 0)) {
		err = errDuplicateLink
	}
	if err == nil && setup == nil && p.remoteLinksLocked(remote) >= maxRemoteLinks {
		err = errLinkLimit
	}
	if err == nil && l.carrier != nil && (l.carrier.closed || l.carrier.disconnected) {
		err = errCarrierGone
	}
	if err != nil {
		p.mu.Unlock()
		l.conn.cancel()
		if l.pc != nil && len(shared) == 0 {
			_ = l.pc.Close()
		}
		return nil, err
	}
	p.links[id] = l
	p.linkIndex.Store(id, l)
	l.generation = p.networkGeneration
	if l.ice != nil && setup != nil {
		l.ice.remote = setup.candidates
		l.ice.remoteCount = setup.candidateCount
	}
	l.conn.packetSize = p.packetSizeLocked(remote)
	if l.carrier != nil {
		l.carrier.links[id] = l
		l.carrier.shared = p.cfg.Node.PeerChannels && p.channels[remote]
		if old := p.carriers[remote]; l.carrier.shared && (old == nil || old.closed || old.disconnected) {
			p.carriers[remote] = l.carrier
		}
	}
	p.mu.Unlock()
	if l.ice != nil {
		p.startICE(l)
	}
	return l, nil
}

func (p *Peer) bindDataChannel(l *link, dc *webrtc.DataChannel) {
	if !dc.Ordered() || dc.MaxRetransmits() != nil || dc.MaxPacketLifeTime() != nil {
		_ = dc.Close()
		return
	}
	bound := false
	l.dcOnce.Do(func() { bound = true; p.bindReliableChannel(l, dc) })
	if !bound {
		_ = dc.Close()
	}
}

// overflow records a receive queue that filled faster than TLS consumed it.
// The link closes; logging is limited so a burst cannot flood the log.
func (p *Peer) overflow(l *link) {
	if l.conn.ctx.Err() != nil {
		return
	}
	p.stats.linkOverflows.Add(1)
	now := time.Now().UnixNano()
	last := p.stats.lastOverflowLog.Load()
	if now-last > int64(10*time.Second) && p.stats.lastOverflowLog.CompareAndSwap(last, now) {
		p.log.Warn("peer link receive queue overflowed; closing link", "peer", l.remote, "mode", l.mode)
	}
}

func (p *Peer) bindReliableChannel(l *link, dc *webrtc.DataChannel) {
	l.dcMu.Lock()
	l.dc = dc
	l.dcMu.Unlock()
	if l.conn.ctx.Err() != nil {
		_ = dc.Close()
		return
	}
	low := make(chan struct{}, 1)
	dc.SetBufferedAmountLowThreshold(channelBufferedLow)
	dc.OnBufferedAmountLow(func() {
		select {
		case low <- struct{}{}:
		default:
		}
	})
	l.conn.send = func(ctx context.Context, b []byte) error {
		for dc.BufferedAmount() > channelBufferedMax {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-low:
			}
		}
		return dc.Send(b)
	}
	dc.OnClose(func() { go l.conn.fail(closeRemote) })
	dc.OnOpen(func() {
		raw, err := dc.DetachWithDeadline()
		if err != nil {
			_ = l.conn.Close()
			return
		}
		p.mu.Lock()
		if p.closed || l.conn.ctx.Err() != nil {
			p.mu.Unlock()
			_ = raw.Close()
			return
		}
		p.wg.Add(1)
		p.mu.Unlock()
		go func() {
			defer p.wg.Done()
			defer func() { _ = l.conn.Close() }()
			stop := context.AfterFunc(l.conn.ctx, func() { _ = raw.Close() })
			defer stop()
			defer func() { _ = raw.Close() }()
			// Pion's callback loop allocates a fresh message for every read.
			// Detached reads reuse this bounded buffer; push copies into the
			// existing size-class pools until TLS consumes each packet.
			buffer := make([]byte, largePacketSize+1)
			l.readyOnce.Do(func() { close(l.ready) })
			for {
				count, text, readErr := raw.ReadDataChannel(buffer)
				if readErr != nil || text || count == 0 || count > largePacketSize {
					return
				}
				if !l.conn.pushWait(buffer[:count]) {
					return
				}
			}
		}()
	})
}

// errRemoteClosedSetup reports that the offerer or the gateway closed an
// incoming setup, typically when the offerer's direct deadline expired.
var errRemoteClosedSetup = errors.New("remote closed incoming setup")

func (p *Peer) accept(ctx context.Context, msg *protocol.Packet) {
	// Check the scoped directory before processing an SDP offer or accepting
	// relay bytes. TLS then proves possession of this enrolled identity.
	node, err := p.Resolve(ctx, msg.From)
	if err != nil {
		return
	}
	if ctx.Err() != nil {
		return
	}
	mode := "relay"
	if len(msg.Data) > 0 {
		mode = "webrtc"
	}
	if mode == "webrtc" && p.cfg.RelayOnly {
		_ = p.send(p.ctx, &protocol.Packet{Kind: "close", To: msg.From, Session: msg.Session})
		return
	}
	var att *directAttempt
	if mode == "webrtc" {
		p.mu.Lock()
		stunConfigured := len(p.iceServers) != 0
		p.mu.Unlock()
		att = p.attempts.begin(msg.From, node.Name, roleAnswerer, triggerIncoming, IncomingLane, stunConfigured)
	}
	l, err := p.newLink(ctx, msg.Session, msg.From, mode, true, att)
	if err != nil {
		att.fail(failureLimit)
		p.finishAttempt(att, nil, nil, err)
		return
	}
	handedOver := false
	var failed error
	defer func() {
		if handedOver {
			return
		}
		if failed == nil {
			failed = ctx.Err()
		}
		if failed == nil {
			failed = errors.New("incoming setup stopped")
		}
		if att == nil || !p.worker(func() { p.finishAttempt(att, l, nil, failed); _ = l.conn.Close() }) {
			p.finishAttempt(att, nil, nil, failed)
			_ = l.conn.Close()
		}
	}()
	fail := func(class string, err error) {
		att.fail(class)
		failed = err
	}
	if mode == "webrtc" {
		var offer webrtc.SessionDescription
		if err = json.Unmarshal(msg.Data, &offer); err != nil {
			fail(failureSDP, err)
			return
		}
		if err = l.pc.SetRemoteDescription(offer); err != nil {
			fail(failureSDP, err)
			return
		}
		att.mark("offer")
		if l.ice != nil {
			close(l.ice.remoteReady)
		}
		answer, e := l.pc.CreateAnswer(nil)
		if e != nil {
			fail(failureSDP, e)
			return
		}
		gather := webrtc.GatheringCompletePromise(l.pc)
		if err = l.pc.SetLocalDescription(answer); err != nil {
			fail(failureSDP, err)
			return
		}
		if l.ice == nil {
			select {
			case <-gather:
				att.mark("gathered")
			case <-ctx.Done():
				return
			case <-l.conn.ctx.Done():
				fail(failureRemoteClosed, errRemoteClosedSetup)
				return
			}
		}
		if err = p.send(ctx, &protocol.Packet{Kind: "answer", To: msg.From, Session: msg.Session, Data: model.JSON(l.pc.LocalDescription())}); err != nil {
			fail(failureSignaling, err)
			return
		}
		att.mark("signaled")
		if l.ice != nil {
			close(l.ice.localReady)
		}
		select {
		case <-l.ready:
			att.mark("channel-open")
		case <-ctx.Done():
			return
		case <-l.conn.ctx.Done():
			fail(failureRemoteClosed, errRemoteClosedSetup)
			return
		}
	} else {
		if err = p.send(ctx, &protocol.Packet{Kind: "answer", To: msg.From, Session: msg.Session}); err != nil {
			return
		}
		l.flow.receive(IncomingLane)
	}
	s, err := p.secureSession(ctx, l, msg.Session, msg.From, mode, IncomingLane)
	if err != nil {
		if ctx.Err() == nil {
			fail(failureTLS, err)
		}
		return
	}
	att.mark("tls")
	if err = p.registerSession(s); err != nil {
		_ = s.mux.Close()
		failed = err
		return
	}
	handedOver = p.worker(func() { p.serve(s); _ = l.conn.Close() })
	if !handedOver {
		_ = s.mux.Close()
		return
	}
	if att != nil {
		att.mark("established")
		route := s.route()
		if !p.worker(func() { p.finishAttempt(att, l, route, nil) }) {
			p.finishAttempt(att, nil, route, nil)
		}
	}
}

// muxConfig sets each side's receive window. Windows bound buffering per
// stream; on high-latency paths they also cap per-stream throughput.
func muxConfig(lane Lane) *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.StreamOpenTimeout = 15 * time.Second
	// A closed stream is reset after this time, which discards what the other
	// side has not read yet. A reply can wait behind a full window on a slow
	// path, or for a direct path to recover from a dropout.
	cfg.StreamCloseTimeout = slowPathTimeout
	cfg.AcceptBacklog = legacyMuxStreams
	switch lane {
	case BulkLane:
		// Artifact and clipboard downloads.
		cfg.MaxStreamWindowSize = 4 << 20
	case InteractiveLane, IncomingLane:
		// Forwarded TCP in both directions, and uploads to the accepting side. A
		// larger window for uploads halved their speed on fast networks.
		cfg.MaxStreamWindowSize = 1 << 20
	}
	if lane != ControlLane {
		// Pings, stream opens and window updates wait behind the data already
		// queued for the path, up to about 4 MiB. Within the 10 second default
		// that needs 3.5 Mbps, and a slower path lost its session although data
		// was moving. Dead paths are detected sooner by ICE and the gateway.
		cfg.ConnectionWriteTimeout = slowPathTimeout
		cfg.StreamOpenTimeout = slowPathTimeout
	}
	return cfg
}

// slowPathTimeout lets a full window drain at 0.45 Mbps. A sender whose window
// shrank after a sudden slowdown waits for all of it, on every session.
const slowPathTimeout = 90 * time.Second

const (
	directSetupTimeout = 15 * time.Second
	// relaySetupTimeout is longer because two exchanges, the answer and TLS,
	// each wait behind the data already on its way to a slow peer.
	relaySetupTimeout = 30 * time.Second
	// dialTimeout bounds a setup that tries the direct path before the relay.
	dialTimeout = relaySetupTimeout + 5*time.Second
)

// dial opens a session. A WebRTC attempt, when given, is finished here on
// failure, before the link closes, so its snapshot sees the ICE agent.
func (p *Peer) dial(ctx context.Context, remote, mode string, lane Lane, attempt ...*directAttempt) (_ *peerSession, err error) {
	var att *directAttempt
	if len(attempt) != 0 && mode == "webrtc" {
		att = attempt[0]
	}
	if err := ctx.Err(); err != nil {
		p.finishAttempt(att, nil, nil, err)
		return nil, err
	}
	if mode == "relay" {
		p.mu.Lock()
		draining := p.relayDrainingLocked(remote)
		p.mu.Unlock()
		if draining {
			return nil, transientSetup("gateway relay is draining for maintenance")
		}
	}
	if mode == "webrtc" {
		p.mu.Lock()
		carrier := p.carriers[remote]
		if carrier != nil && (carrier.closed || carrier.disconnected) {
			carrier = nil
		}
		p.mu.Unlock()
		if carrier != nil {
			if att != nil {
				att.channel = true
			}
			s, err := p.dialChannel(ctx, carrier, lane)
			if err != nil {
				p.finishAttempt(att, nil, nil, err)
			}
			return s, err
		}
	}
	timeout := directSetupTimeout
	if mode == "relay" {
		timeout = relaySetupTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	id := identity.NewID()
	l, err := p.newLink(ctx, id, remote, mode, true, att)
	if err != nil {
		att.fail(failureLimit)
		p.finishAttempt(att, nil, nil, err)
		return nil, err
	}
	defer func() {
		if err == nil {
			return
		}
		if att == nil || !p.worker(func() { p.finishAttempt(att, l, nil, err); _ = l.conn.Close() }) {
			// The snapshot runs before the link closes, without delaying the
			// caller's relay fallback.
			p.finishAttempt(att, nil, nil, err)
			_ = l.conn.Close()
		}
	}()
	var offer []byte
	if mode == "webrtc" {
		dc, e := l.pc.CreateDataChannel("control-v1", nil)
		if e != nil {
			att.fail(failureLocal)
			return nil, e
		}
		p.bindDataChannel(l, dc)
		sdp, e := l.pc.CreateOffer(nil)
		if e != nil {
			att.fail(failureSDP)
			return nil, e
		}
		gather := webrtc.GatheringCompletePromise(l.pc)
		if e = l.pc.SetLocalDescription(sdp); e != nil {
			att.fail(failureSDP)
			return nil, e
		}
		att.mark("offer")
		if l.ice == nil {
			select {
			case <-gather:
				att.mark("gathered")
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-l.conn.ctx.Done():
				att.fail(failureGathering)
				return nil, errors.New("peer closed during candidate gathering")
			}
		}
		offer = model.JSON(l.pc.LocalDescription())
	}
	if err = p.send(ctx, &protocol.Packet{Kind: "open", To: remote, Session: id, Data: offer}); err != nil {
		att.fail(failureSignaling)
		return nil, err
	}
	att.mark("signaled")
	if l.ice != nil {
		close(l.ice.localReady)
	}
	if mode == "webrtc" {
		select {
		case answer := <-l.answer:
			if err = l.pc.SetRemoteDescription(answer); err != nil {
				att.fail(failureSDP)
				return nil, err
			}
			att.mark("answered")
			if l.ice != nil {
				close(l.ice.remoteReady)
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-l.conn.ctx.Done():
			att.fail(failureRemoteClosed)
			return nil, errors.New("peer rejected direct session")
		}
	}
	select {
	case <-l.ready:
		att.mark("channel-open")
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.conn.ctx.Done():
		// The remote side or the gateway closed this setup (peer offline,
		// relay limit or maintenance). The request was never sent.
		att.fail(failureRemoteClosed)
		return nil, transientSetup("peer closed session")
	}
	if l.flow != nil {
		// The answer proves that the other side has the link to limit.
		l.flow.receive(lane)
	}
	s, err := p.secureSession(ctx, l, id, remote, mode, lane)
	if err != nil {
		if ctx.Err() == nil {
			att.fail(failureTLS)
		}
		return nil, err
	}
	att.mark("tls")
	return s, nil
}

func (p *Peer) sessionTLSConfig(remote string, lane Lane) *tls.Config {
	config := p.cfg.Identity.TLS(remote)
	if lane == InteractiveLane || lane == IncomingLane {
		config.NextProtos = []string{interactiveStreamsALPN}
	}
	return config
}

// secureSession runs the pinned TLS 1.3 handshake on a link and multiplexes
// it. Every WebRTC, relay and shared-channel path uses it, so identity
// pinning and session construction cannot drift between transports.
// IncomingLane makes this side the TLS and yamux server; any other lane
// dials. The caller owns l.conn on error.
func (p *Peer) secureSession(ctx context.Context, l *link, id, remote, mode string, lane Lane) (*peerSession, error) {
	config := p.sessionTLSConfig(remote, lane)
	var secure *tls.Conn
	if lane == IncomingLane {
		secure = tls.Server(l.conn, config)
	} else {
		secure = tls.Client(l.conn, config)
	}
	if err := secure.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	frames := newFrameConn(secure, l.conn)
	extended := secure.ConnectionState().NegotiatedProtocol == interactiveStreamsALPN
	muxLimit := legacyMuxStreams
	if extended {
		muxLimit = interactiveMuxStreams
	}
	muxCfg := muxConfig(lane)
	muxCfg.AcceptBacklog = muxLimit
	muxCfg.LogOutput = muxLog{l.conn}
	if mode == "relay" {
		// Requests share the path to and from the gateway with transfers and wait
		// behind their data on any lane. The gateway notices a dead peer sooner.
		muxCfg.ConnectionWriteTimeout, muxCfg.StreamOpenTimeout = slowPathTimeout, slowPathTimeout
	}
	var mux *yamux.Session
	var err error
	if lane == IncomingLane {
		mux, err = yamux.Server(frames, muxCfg)
	} else {
		mux, err = yamux.Client(frames, muxCfg)
	}
	if err != nil {
		return nil, err
	}
	return &peerSession{mux: mux, link: l, id: id, remote: remote, lane: lane, mode: mode, extendedInteractive: extended,
		outgoing: make(chan struct{}, muxLimit), incoming: make(chan struct{}, muxLimit)}, nil
}
