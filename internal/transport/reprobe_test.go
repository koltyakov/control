package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/pion/webrtc/v4"
)

func TestRelayReprobePreservesStreamsAndSharesFailureBackoff(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const token = "relay-reprobe-test-token-1234567890"
	g, err := gateway.New(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	server := httptest.NewServer(g.Handler())
	defer server.Close()
	makePeer := func(name string) *Peer {
		id, err := identity.Generate()
		if err != nil {
			t.Fatal(err)
		}
		p := New(Config{Gateway: server.URL, Token: token, Identity: id, DirectTimeout: time.Second, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}}, func(_ string, conn net.Conn) { _, _ = io.Copy(conn, conn) })
		p.api, p.trickleAPI = loopbackWebRTCAPI(p.cfg.DirectTimeout, false), loopbackWebRTCAPI(p.cfg.DirectTimeout, true)
		p.networkSnapshot = func() (string, error) { return "unchanged", nil }
		if name == "caller" {
			// No TCP ICE mux exists, so this carrier cannot find a usable route.
			var settings webrtc.SettingEngine
			settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeTCP4})
			p.trickleAPI = dataChannelAPI(settings)
		}
		if err := p.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	a, b := makePeer("caller"), makePeer("receiver")
	echo := func(conn net.Conn) {
		t.Helper()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := conn.Write([]byte("once")); err != nil {
			t.Fatal(err)
		}
		var bytes [4]byte
		if _, err := io.ReadFull(conn, bytes[:]); err != nil || string(bytes[:]) != "once" {
			t.Fatal(bytes, err)
		}
	}
	old, err := a.Open(ctx, b.IdentityID())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	oldSession := old.(*sessionStream).session
	for _, lane := range []Lane{BulkLane, InteractiveLane} {
		conn, err := a.OpenLane(ctx, b.IdentityID(), lane)
		if err != nil {
			t.Fatal(err)
		}
		echo(conn)
		_ = conn.Close()
	}
	if stats := a.Stats(); stats.RelayFallbacks != 1 || stats.RelaySessions != 3 {
		t.Fatalf("each lane repeated the same failed ICE attempt: %+v", stats)
	}
	forceProbe := func() {
		a.mu.Lock()
		a.directRetry[b.IdentityID()] = time.Now().Add(-time.Second)
		a.mu.Unlock()
		conn, err := a.Open(ctx, b.IdentityID())
		if err != nil {
			t.Fatal(err)
		}
		echo(conn)
		_ = conn.Close()
		waitFor(t, ctx, func() bool {
			a.mu.Lock()
			defer a.mu.Unlock()
			return len(a.pending) == 0
		})
	}
	forceProbe()
	if stats := a.Stats(); stats.RelayFallbacks != 2 || stats.RelaySessions != 3 {
		t.Fatalf("failed probe recreated the relay: %+v", stats)
	}
	echo(old)
	// All setup workers have finished. Restore UDP ICE for the next probe. The
	// short timeout only speeds up the failures above; a loaded runner can need
	// longer than that to finish a real ICE, DTLS and SCTP handshake.
	a.cfg.DirectTimeout = 10 * time.Second
	a.trickleAPI = loopbackWebRTCAPI(a.cfg.DirectTimeout, true)
	recoveryStarted := time.Now()
	forceProbe()
	conn, err := a.Open(ctx, b.IdentityID())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if stream := conn.(*sessionStream); stream.mode != "webrtc" || stream.session.route().Kind != "direct" {
		t.Fatal("new stream did not use the recovered direct route:", describeRecovery(a, stream.session, recoveryStarted, 2*time.Second))
	}
	echo(conn)
	echo(old)
	if oldSession.mux.IsClosed() {
		t.Fatal("upgrade interrupted an existing relay stream")
	}
	_ = old.Close()
	waitFor(t, ctx, oldSession.mux.IsClosed)
}

// describeRecovery reports the session a stream used and the direct attempts
// behind it. Peers record attempts in the background, after setup has already
// fallen back to the relay, so it waits up to the given time for an attempt
// started at or after since.
func describeRecovery(p *Peer, s *peerSession, since time.Time, wait time.Duration) string {
	deadline := time.Now().Add(wait)
	for {
		report := p.DirectAttempts(s.remote)
		recorded := slices.ContainsFunc(report.Peers, func(peer model.DirectAttemptPeer) bool {
			return slices.ContainsFunc(peer.Recent, func(attempt model.DirectAttempt) bool { return !attempt.StartedAt.Before(since) })
		})
		if recorded || !time.Now().Before(deadline) {
			return fmt.Sprintf("mode=%s route=%s recoveryRecorded=%t attempts=%s", s.mode, s.route().Kind, recorded, model.JSON(report))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDescribeRecoveryWaitsForBackgroundRecord(t *testing.T) {
	t.Parallel()
	p := New(Config{DirectTimeout: time.Second}, nil)
	pc, err := p.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	since := time.Now()
	begin := func(started time.Time) *directAttempt {
		p.attempts.now = func() time.Time { return started }
		defer func() { p.attempts.now = time.Now }()
		return p.attempts.begin("peer-id", "peer", roleOfferer, triggerRefresh, ControlLane, false)
	}
	p.finishAttempt(begin(since.Add(-time.Minute)), nil, nil, context.DeadlineExceeded)
	recovery := begin(since)
	// A WebRTC session without a selected pair has a route other than direct.
	s := &peerSession{remote: "peer-id", mode: "webrtc"}
	describe := func(wait time.Duration) (string, model.DirectAttemptPeer) {
		t.Helper()
		text := describeRecovery(p, s, since, wait)
		summary, attempts, ok := strings.Cut(text, " attempts=")
		var report model.DirectAttemptReport
		if err := json.Unmarshal([]byte(attempts), &report); !ok || err != nil || len(report.Peers) != 1 {
			t.Fatalf("unreadable diagnostics: %v: %s", err, text)
		}
		return summary, report.Peers[0]
	}

	// An earlier failure must not pass for a recovery that was never recorded.
	summary, peer := describe(50 * time.Millisecond)
	if summary != "mode=webrtc route=unknown recoveryRecorded=false" || len(peer.Recent) != 1 {
		t.Fatalf("unrecorded recovery: %s %+v", summary, peer)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(100 * time.Millisecond)
		p.finishAttempt(recovery, &link{pc: pc}, nil, context.DeadlineExceeded)
	}()
	defer func() { <-done }()
	summary, peer = describe(10 * time.Second)
	if summary != "mode=webrtc route=unknown recoveryRecorded=true" || len(peer.Recent) != 2 {
		t.Fatalf("late recovery: %s %+v", summary, peer)
	}
	if got := peer.Recent[0]; got.Failure != failureDirectTimeout || got.States == nil || got.States.ICE == "" {
		t.Fatalf("nested attempt details: %+v", got)
	}
}

func TestCancelledDialIsNotReusedByLaterCallers(t *testing.T) {
	p := New(Config{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	d := &sessionDial{cancel: cancel, waiters: 2}
	p.pending[sessionKey{"alias", ControlLane}] = d
	p.pending[sessionKey{"id", ControlLane}] = d
	p.releaseDialWaiterLocked(d)
	if ctx.Err() != nil || len(p.pending) != 2 {
		t.Fatal("one waiter cancelled shared setup")
	}
	p.releaseDialWaiterLocked(d)
	if ctx.Err() == nil || len(p.pending) != 0 {
		t.Fatal("last waiter left a cancelled setup reusable")
	}
}
