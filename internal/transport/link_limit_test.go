package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/pion/webrtc/v4"
)

// linkFleet starts one hub with a small link limit and several echoing workers.
func linkFleet(t *testing.T, ctx context.Context, relay bool, limit, count int) (*Peer, []*Peer) {
	t.Helper()
	const token = "link-limit-fixture-token-1234567890"
	g, err := gateway.New(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)
	start := func(name string) *Peer {
		id, err := identity.Generate()
		if err != nil {
			t.Fatal(err)
		}
		p := New(Config{Gateway: server.URL, Token: token, Identity: id, RelayOnly: relay, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}}, func(_ string, conn net.Conn) { _, _ = io.Copy(conn, conn) })
		p.api, p.trickleAPI = loopbackWebRTCAPI(p.cfg.DirectTimeout, false), loopbackWebRTCAPI(p.cfg.DirectTimeout, true)
		p.relayDelay = time.Minute // Tests of direct sessions must not start on the relay.
		p.networkSnapshot = func() (string, error) { return "unchanged", nil }
		if name == "hub" {
			p.linkLimit = limit
		}
		if err := p.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	workers := make([]*Peer, count)
	for i := range workers {
		workers[i] = start(fmt.Sprintf("worker-%d", i))
	}
	return start("hub"), workers
}

func pingStream(conn net.Conn) error {
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte("ping")); err != nil {
		return err
	}
	var reply [4]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil || string(reply[:]) != "ping" {
		return fmt.Errorf("echo %q: %w", reply, err)
	}
	return nil
}

func useLane(ctx context.Context, from, to *Peer, lane Lane) error {
	conn, err := from.OpenLane(ctx, to.IdentityID(), lane)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return pingStream(conn)
}

func (p *Peer) linkCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.links)
}

func TestIdleSessionsMakeRoomForMoreMachines(t *testing.T) {
	t.Parallel()
	for _, relay := range []bool{true, false} {
		t.Run(fmt.Sprintf("relay=%v", relay), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			hub, workers := linkFleet(t, ctx, relay, 8, 10)
			// The first session stays in use and must outlive all the others.
			busy, err := hub.OpenLane(ctx, workers[0].IdentityID(), InteractiveLane)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = busy.Close() }()
			for round := range 2 {
				for i, worker := range workers[1:] {
					for _, lane := range []Lane{ControlLane, InteractiveLane} {
						if err := useLane(ctx, hub, worker, lane); err != nil {
							t.Fatalf("round %d, machine %d, lane %s: %v", round, i+1, lane, err)
						}
						if links := hub.linkCount(); links > hub.linkLimit {
							t.Fatalf("%d links exceed the limit", links)
						}
					}
				}
			}
			if err := pingStream(busy); err != nil {
				t.Fatal("retirement interrupted a busy session", err)
			}
			// The last machine needed two links and the one before keeps its own.
			if hub.usableSession(workers[8].IdentityID(), InteractiveLane) == nil {
				t.Fatal("a recently used session was retired before older ones")
			}
			// Both ends close a retired relay, which also frees its place in the
			// gateway's own limit.
			waitFor(t, ctx, func() bool {
				remote := 0
				for _, worker := range workers {
					remote += worker.linkCount()
				}
				return remote == hub.linkCount()
			})
			if stats := hub.Stats(); !relay && stats.RelaySessions != 0 {
				t.Fatalf("direct sessions fell back to the relay: %+v", stats)
			}
		})
	}
}

func TestConcurrentOpensSurviveRetirement(t *testing.T) {
	t.Parallel()
	for _, relay := range []bool{true, false} {
		t.Run(fmt.Sprintf("relay=%v", relay), func(t *testing.T) {
			t.Parallel()
			testConcurrentRetirement(t, relay)
		})
	}
}

func testConcurrentRetirement(t *testing.T, relay bool) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	// Each caller needs at most two links at a time, so all of them fit.
	hub, workers := linkFleet(t, ctx, relay, 10, 9)
	var wg sync.WaitGroup
	failures := make(chan error, 4)
	for caller := range 4 {
		wg.Go(func() {
			for i := range 60 {
				lane := []Lane{ControlLane, InteractiveLane, BulkLane}[i%3]
				if err := useLane(ctx, hub, workers[(caller*5+i*(caller+1))%len(workers)], lane); err != nil {
					failures <- fmt.Errorf("caller %d, open %d: %w", caller, i, err)
					return
				}
			}
		})
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	stats := hub.Stats()
	if opened := stats.RelaySessions + stats.DirectSessions; opened <= 10 {
		t.Fatalf("only %d sessions were opened, so none was retired", opened)
	}
	if !relay && stats.RelaySessions != 0 {
		t.Fatalf("direct sessions fell back to the relay: %+v", stats)
	}
}

// A caller can hold a session that is retired before its stream starts.
func TestOpenReplacesASessionRetiredBeforeItsStream(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	hub, workers := linkFleet(t, ctx, true, 4, 1)
	target := workers[0].IdentityID()
	if err := useLane(ctx, hub, workers[0], ControlLane); err != nil {
		t.Fatal(err)
	}
	hub.mu.Lock()
	s := hub.sessions[sessionKey{target, ControlLane}]
	hub.mu.Unlock()
	// Hold every slot, so that the caller waits between getting the session and
	// opening its stream.
	for range cap(s.outgoing) {
		s.outgoing <- struct{}{}
	}
	uses, opened := s.used.Load(), make(chan error, 1)
	go func() { opened <- useLane(ctx, hub, workers[0], ControlLane) }()
	waitFor(t, ctx, func() bool { return s.used.Load() > uses })
	hub.mu.Lock()
	s.draining = true
	hub.mu.Unlock()
	for range cap(s.outgoing) {
		<-s.outgoing
	}
	if err := <-opened; err != nil {
		t.Fatal("caller saw the retirement", err)
	}
}

func TestLinkLimitWhenEverySessionIsBusy(t *testing.T) {
	t.Parallel()
	for _, relay := range []bool{true, false} {
		t.Run(fmt.Sprintf("relay=%v", relay), func(t *testing.T) {
			t.Parallel()
			testBusyLinkLimit(t, relay)
		})
	}
}

func testBusyLinkLimit(t *testing.T, relay bool) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	hub, workers := linkFleet(t, ctx, relay, 3, 4)
	var streams []net.Conn
	for _, worker := range workers[:3] {
		conn, err := hub.Open(ctx, worker.IdentityID())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		streams = append(streams, conn)
	}
	_, err := hub.Open(ctx, workers[3].IdentityID())
	if !errors.Is(err, errLinkLimit) || !errors.Is(err, ErrTransientSetup) || strings.Contains(err.Error(), "duplicate") {
		t.Fatal("wrong error at the limit", err)
	}
	for _, conn := range streams {
		if err := pingStream(conn); err != nil {
			t.Fatal("limit interrupted a busy session", err)
		}
	}
	_ = streams[1].Close()
	if err := useLane(ctx, hub, workers[3], ControlLane); err != nil {
		t.Fatal("idle session did not make room", err)
	}
	hub.mu.Lock()
	first, second := hub.sessions[sessionKey{workers[0].IdentityID(), ControlLane}], hub.sessions[sessionKey{workers[1].IdentityID(), ControlLane}]
	hub.mu.Unlock()
	if first == nil || first.draining || second != nil {
		t.Fatal("retired another session than the idle one")
	}
	// The refused setup says nothing about the direct path.
	if stats := hub.Stats(); !relay && stats.RelaySessions != 0 {
		t.Fatalf("the limit moved the machine to the relay: %+v", stats)
	}
}

func TestIncomingLinksReplaceIdleOutgoingOnes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	hub, workers := linkFleet(t, ctx, true, 2, 4)
	for _, worker := range workers[:2] {
		if err := useLane(ctx, hub, worker, ControlLane); err != nil {
			t.Fatal(err)
		}
	}
	for _, worker := range workers[2:] {
		if err := useLane(ctx, worker, hub, ControlLane); err != nil {
			t.Fatal("idle outgoing session kept an incoming link out", err)
		}
	}
	// The incoming sessions look idle here, but a stream may be on its way.
	if err := useLane(ctx, hub, workers[0], ControlLane); !errors.Is(err, errLinkLimit) {
		t.Fatal("outgoing setup displaced an incoming session", err)
	}
	for _, worker := range workers[2:] {
		if err := useLane(ctx, worker, hub, ControlLane); err != nil {
			t.Fatal(err)
		}
		if opened := worker.Stats().RelaySessions; opened != 1 {
			t.Fatalf("incoming session was replaced; %d opened", opened)
		}
	}
}

func TestRetiringALaneKeepsItsCarrier(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	hub, workers := linkFleet(t, ctx, false, 3, 3)
	shared := workers[0].IdentityID()
	if err := useLane(ctx, hub, workers[0], ControlLane); err != nil {
		t.Fatal(err)
	}
	tunnel, err := hub.OpenLane(ctx, shared, InteractiveLane)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tunnel.Close() }()
	hub.mu.Lock()
	carrier, control := hub.carriers[shared], hub.sessions[sessionKey{shared, ControlLane}]
	hub.mu.Unlock()
	for _, worker := range workers[1:] {
		if err := useLane(ctx, hub, worker, ControlLane); err != nil {
			t.Fatal(err)
		}
	}
	if !control.mux.IsClosed() {
		t.Fatal("idle control lane was not retired")
	}
	if err := pingStream(tunnel); err != nil {
		t.Fatal("retiring one lane broke another", err)
	}
	if err := useLane(ctx, hub, workers[0], ControlLane); err != nil {
		t.Fatal(err)
	}
	hub.mu.Lock()
	same := hub.carriers[shared] == carrier && !carrier.closed
	hub.mu.Unlock()
	if stats := hub.Stats(); !same || stats.RelaySessions != 0 {
		t.Fatalf("the lane did not return to its carrier: %+v", stats)
	}
}

// The other side closes a connection with its last lane, so a lane opened while
// that one is being retired needs a connection of its own.
func TestRetiredCarrierTakesNoNewLane(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	hub, workers := linkFleet(t, ctx, false, 8, 1)
	target := workers[0].IdentityID()
	if err := useLane(ctx, hub, workers[0], ControlLane); err != nil {
		t.Fatal(err)
	}
	retired := hub.usableSession(target, ControlLane)
	// A stream that is still closing delays the end of the session.
	closing, err := retired.mux.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	hub.mu.Lock()
	hub.linkLimit = 1
	hub.retireIdleLocked()
	hub.linkLimit = 8
	hub.mu.Unlock()
	tunnel, err := hub.OpenLane(ctx, target, InteractiveLane)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tunnel.Close() }()
	if retired.mux.IsClosed() || tunnel.(*sessionStream).session.link.carrier == retired.link.carrier {
		t.Fatal("new lane joined a connection that is closing")
	}
	_ = closing.Close()
	waitFor(t, ctx, retired.mux.IsClosed)
	if err := pingStream(tunnel); err != nil {
		t.Fatal("the end of the retired connection broke the new lane", err)
	}
	if stats := hub.Stats(); stats.RelaySessions != 0 {
		t.Fatalf("the new lane fell back to the relay: %+v", stats)
	}
}

// Without another idle session, a new lane must not close the control lane that
// holds the carrier it is about to join.
func TestSetupKeepsTheCarrierItJoins(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	hub, workers := linkFleet(t, ctx, false, 2, 2)
	target := workers[0].IdentityID()
	if err := useLane(ctx, hub, workers[0], ControlLane); err != nil {
		t.Fatal(err)
	}
	busy, err := hub.Open(ctx, workers[1].IdentityID())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	control := hub.usableSession(target, ControlLane)
	if err := useLane(ctx, hub, workers[0], InteractiveLane); !errors.Is(err, errLinkLimit) {
		t.Fatal("wrong error at the limit", err)
	}
	if hub.usableSession(target, ControlLane) != control {
		t.Fatal("setup retired the session it depends on")
	}
	if attempt, _ := hub.attempts.brief(target); attempt == nil || attempt.Failure != failureLimit {
		t.Fatalf("attempt does not name the limit: %+v", attempt)
	}
	_ = busy.Close()
	if err := useLane(ctx, hub, workers[0], InteractiveLane); err != nil {
		t.Fatal(err)
	}
	interactive := hub.usableSession(target, InteractiveLane)
	if interactive == nil || interactive.link.carrier != control.link.carrier {
		t.Fatal("the lane did not join the existing carrier")
	}
}

func TestDuplicateLinkIsNotALimitError(t *testing.T) {
	t.Parallel()
	p := New(Config{}, nil)
	p.ctx, p.cancel = context.WithCancel(t.Context())
	defer func() { _ = p.Close() }()
	if _, err := p.newLink(p.ctx, "session", "peer", "relay", true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.newLink(p.ctx, "session", "peer", "relay", true, nil); !errors.Is(err, errDuplicateLink) || errors.Is(err, errLinkLimit) {
		t.Fatal(err)
	}
}

// sessionOf returns the current session of a lane.
func (p *Peer) sessionOf(remote string, lane Lane) *peerSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessions[sessionKey{remote, lane}]
}

// Many small messages can arrive while the receiver is behind, for example when
// one lost packet held them back. That must not close a direct link, which would
// end every other stream on it.
func TestSmallMessageBurstKeepsDirectLink(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	hub, workers := linkFleet(t, ctx, false, 16, 1)
	remote := workers[0].IdentityID()
	bystander, err := hub.OpenLane(ctx, remote, InteractiveLane)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bystander.Close() }()
	busy, err := hub.OpenLane(ctx, remote, InteractiveLane)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	if err := errors.Join(pingStream(bystander), pingStream(busy)); err != nil {
		t.Fatal(err)
	}
	id := hub.sessionOf(remote, InteractiveLane).id
	workers[0].mu.Lock()
	receiver := workers[0].links[id].conn
	workers[0].mu.Unlock()
	// Holding the read lock stalls the receiver above its packet queue. A read in
	// progress has the lock until a message arrives.
	locked := make(chan struct{})
	go func() { receiver.readMu.Lock(); close(locked) }()
	messages := 0
	for remaining := 3 * maxQueuedPackets; remaining != 0; messages++ {
		if _, err := busy.Write([]byte{'x'}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-locked:
			remaining--
		default:
		}
	}
	waitFor(t, ctx, func() bool { return len(receiver.in) == cap(receiver.in) })
	time.Sleep(50 * time.Millisecond)
	receiver.readMu.Unlock()
	if _, err := io.ReadFull(busy, make([]byte, messages)); err != nil {
		t.Fatal("small messages were lost:", err)
	}
	if err := pingStream(bystander); err != nil {
		t.Fatal("a burst on one stream ended another:", err)
	}
	if stats := workers[0].Stats(); stats.LinkOverflows != 0 {
		t.Fatalf("%d links overflowed", stats.LinkOverflows)
	}
}

// A lane can get a new session while its carrier is only disconnected. When the
// old carrier recovers, its session must not stay open with nothing using it.
func TestDisplacedSessionIsDrained(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	hub, workers := linkFleet(t, ctx, false, 16, 1)
	remote := workers[0].IdentityID()
	busy, err := hub.OpenLane(ctx, remote, ControlLane)
	if err != nil {
		t.Fatal(err)
	}
	old := hub.sessionOf(remote, ControlLane)
	hub.carrierStateChanged(old.link.carrier, webrtc.PeerConnectionStateDisconnected)
	hub.mu.Lock()
	delete(hub.directRetry, remote)
	hub.mu.Unlock()
	if err := useLane(ctx, hub, workers[0], ControlLane); err != nil {
		t.Fatal(err)
	}
	hub.carrierStateChanged(old.link.carrier, webrtc.PeerConnectionStateConnected)
	if hub.sessionOf(remote, ControlLane) == old {
		t.Fatal("the lane kept its disconnected session")
	}
	if err := pingStream(busy); err != nil {
		t.Fatal("displacement interrupted a busy session:", err)
	}
	_ = busy.Close()
	waitFor(t, ctx, func() bool { return old.mux.IsClosed() })
}

// Keep the winner registered while all the other contenders attempt to use
// the same last slot. Signaled offers and shared channels race independently.
func TestConcurrentRemoteLinkAdmission(t *testing.T) {
	for _, mode := range []string{"channels", "offers", "both"} {
		t.Run(mode, func(t *testing.T) {
			p := New(Config{}, nil)
			p.ctx, p.cancel = context.WithCancel(t.Context())
			defer func() { _ = p.Close() }()
			const remote = "peer"
			p.cfg.Node.PeerChannels, p.channels[remote] = true, true
			base, err := p.newLink(p.ctx, "base", remote, "webrtc", true, nil)
			if err != nil {
				t.Fatal(err)
			}
			for i := 1; i < maxRemoteLinks-1; i++ {
				id := fmt.Sprintf("held-%d", i)
				p.links[id] = &link{id: id, remote: remote, conn: newConn(p.ctx, nil, nil)}
			}
			type result struct {
				id      string
				cleanup func()
				err     error
			}
			const contenders = 16
			start := make(chan struct{})
			results := make(chan result, contenders)
			for i := range contenders {
				go func() {
					<-start
					r := result{id: fmt.Sprintf("%032x", i)}
					if mode == "offers" || mode == "both" && i%2 == 0 {
						_, r.cleanup, r.err = p.reserveIncoming(&protocol.Packet{From: remote, Session: r.id, Data: []byte("offer")})
					} else {
						_, r.err = p.newLink(p.ctx, r.id, remote, "webrtc", false, nil, base.carrier)
					}
					results <- r
				}()
			}
			close(start)
			var winners []result
			for range contenders {
				r := <-results
				if r.err == nil {
					winners = append(winners, r)
					if r.cleanup != nil {
						defer r.cleanup()
					}
				} else if !errors.Is(r.err, errLinkLimit) {
					t.Errorf("unexpected refusal: %v", r.err)
				}
			}
			if len(winners) != 1 {
				t.Fatalf("%d contenders took the last slot", len(winners))
			}
			if winner := winners[0]; winner.cleanup != nil {
				if _, err = p.newLink(p.ctx, winner.id, remote, "webrtc", true, nil); err != nil {
					t.Fatalf("reserved offer could not register: %v", err)
				}
			}
			p.mu.Lock()
			count := p.remoteLinksLocked(remote)
			p.mu.Unlock()
			if count != maxRemoteLinks {
				t.Fatalf("counted %d links, want %d", count, maxRemoteLinks)
			}
		})
	}
}

// Channels on a shared carrier count toward the limit of links per remote.
func TestSharedChannelsCountTowardRemoteLimit(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	hub, workers := linkFleet(t, ctx, false, 16, 1)
	worker, remote := workers[0], workers[0].IdentityID()
	if err := useLane(ctx, hub, worker, ControlLane); err != nil {
		t.Fatal(err)
	}
	worker.mu.Lock()
	for i := len(worker.links); i < maxRemoteLinks; i++ {
		id := fmt.Sprintf("held-%d", i)
		worker.links[id] = &link{id: id, remote: hub.IdentityID(), mode: "relay", conn: newConn(worker.ctx, nil, nil)}
	}
	worker.mu.Unlock()
	carrier := hub.sessionOf(remote, ControlLane).link.carrier
	setupCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	if s, err := hub.dialChannel(setupCtx, carrier, BulkLane); err == nil {
		_ = s.mux.Close()
		t.Fatal("a shared channel exceeded the limit of links per remote")
	} else if setupCtx.Err() != nil {
		t.Fatal("the refused channel was left open until the timeout")
	}
	if links := worker.linkCount(); links != maxRemoteLinks {
		t.Fatalf("%d links, want %d", links, maxRemoteLinks)
	}
}

// Uploads sent 4 MiB ahead lost half of their speed on a local network, and
// varied between 47 and 162 Mbps on a 48 ms path. See D268.
func TestIncomingStreamsKeepOneMiBWindow(t *testing.T) {
	t.Parallel()
	const token = "upload-window-token-1234567890"
	g, err := gateway.New(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)
	release := make(chan struct{})
	start := func(name string, handler func(string, net.Conn)) *Peer {
		id, err := identity.Generate()
		if err != nil {
			t.Fatal(err)
		}
		p := New(Config{Gateway: server.URL, Token: token, Identity: id, DirectTimeout: 5 * time.Second, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}},
			handler, Options{RelayDelay: 5 * time.Second, ConfigureWebRTC: loopbackOnly(nil)})
		if err := p.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	start("receiver", func(_ string, conn net.Conn) { <-release; _ = conn.Close() })
	caller := start("caller", nil)
	t.Cleanup(func() { close(release) })
	const want = 1 << 20
	for _, lane := range []Lane{BulkLane, InteractiveLane} {
		conn, err := caller.OpenLane(t.Context(), "receiver", lane)
		if err != nil {
			t.Fatal(err)
		}
		if mode := conn.(*sessionStream).session.mode; mode != "webrtc" {
			t.Fatal("not a direct session:", mode)
		}
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		sent, err := conn.Write(make([]byte, 8<<20))
		if err == nil || sent != want {
			t.Errorf("%s: sent %d bytes to a receiver that does not read, want %d: %v", lane, sent, want, err)
		}
		_ = conn.Close()
	}
}
