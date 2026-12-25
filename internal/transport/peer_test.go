package transport

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

func TestGatewayRestartAndDirectSessionContinuity(t *testing.T) {
	t.Parallel()
	for _, relay := range []bool{true, false} {
		t.Run(fmt.Sprintf("relay=%v", relay), func(t *testing.T) {
			const token = "reconnect-test-token-123456"
			dir := t.TempDir()
			g, err := gateway.New(dir, token)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(g.Handler())
			t.Cleanup(server.Close)
			t.Cleanup(func() { _ = g.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			makePeer := func(name string) *Peer {
				id, err := identity.Load(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				p := New(Config{Gateway: server.URL, Token: token, Identity: id, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}, RelayOnly: relay}, func(remote string, conn net.Conn) { _, _ = io.Copy(conn, conn) })
				// Exercise gateway recovery independently of host VPN adapters and
				// network changes. A relay fallback cannot prove direct continuity.
				p.api, p.trickleAPI = loopbackWebRTCAPI(p.cfg.DirectTimeout, false), loopbackWebRTCAPI(p.cfg.DirectTimeout, true)
				p.relayDelay = time.Minute // Tests of direct sessions must not start on the relay.
				p.networkSnapshot = func() (string, error) { return "unchanged", nil }
				if err = p.Start(ctx); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = p.Close() })
				return p
			}
			a, b := makePeer("alpha"), makePeer("beta")
			echo := func(phase string) {
				t.Helper()
				stream, err := a.Open(ctx, "beta")
				if err != nil {
					t.Fatal(phase, err)
				}
				defer func() { _ = stream.Close() }()
				want := "webrtc"
				if relay {
					want = "relay"
				}
				if mode := stream.(*sessionStream).mode; mode != want {
					t.Fatalf("%s: expected %s, got %s", phase, want, mode)
				}
				_ = stream.SetDeadline(time.Now().Add(3 * time.Second))
				if _, err = stream.Write([]byte("ping")); err != nil {
					t.Fatal(err)
				}
				var b [4]byte
				if _, err = io.ReadFull(stream, b[:]); err != nil || string(b[:]) != "ping" {
					t.Fatalf("echo: %q %v", b, err)
				}
			}
			echo("before restart")
			for _, peer := range []*Peer{a, b} {
				select {
				case <-peer.GatewayConnected():
				default:
					t.Fatal("initial gateway registration did not signal readiness")
				}
			}
			if err = g.Close(); err != nil {
				t.Fatal(err)
			}
			server.Close()
			if !relay {
				echo("gateway offline")
			} // Cached direct sessions do not consult the gateway.
			restarted, err := gateway.New(dir, token)
			if err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("tcp", strings.TrimPrefix(server.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			second := httptest.NewUnstartedServer(restarted.Handler())
			_ = second.Listener.Close()
			second.Listener = listener
			second.Start()
			t.Cleanup(second.Close)
			t.Cleanup(func() { _ = restarted.Close() })
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				nodes, err := a.Nodes(ctx)
				// Online directory entries precede each peer consuming its ready
				// acknowledgement. Wait for local reconnect completion as well.
				if err == nil && len(nodes) == 2 && nodes[0].Online && nodes[1].Online && a.Stats().GatewayReconnects > 0 && b.Stats().GatewayReconnects > 0 {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("peers did not rejoin", ctx.Err())
				case <-ticker.C:
				}
			}
			echo("after restart")
			for _, peer := range []*Peer{a, b} {
				select {
				case <-peer.GatewayConnected():
				default:
					t.Fatal("gateway reconnection did not signal readiness")
				}
			}
		})
	}
}

func TestRegistrationRepublishKeepsDirectStreams(t *testing.T) {
	t.Parallel()
	const token = "republish-test-token-123456"
	g, err := gateway.New(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)
	t.Cleanup(func() { _ = g.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	makePeer := func(name string) *Peer {
		id, err := identity.Load(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		p := New(Config{Gateway: server.URL, Token: token, Identity: id, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}}, func(remote string, conn net.Conn) { _, _ = io.Copy(conn, conn) })
		p.api, p.trickleAPI = loopbackWebRTCAPI(p.cfg.DirectTimeout, false), loopbackWebRTCAPI(p.cfg.DirectTimeout, true)
		p.relayDelay = time.Minute // Tests of direct sessions must not start on the relay.
		p.networkSnapshot = func() (string, error) { return "unchanged", nil }
		if err = p.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	a, _ := makePeer("alpha"), makePeer("beta")
	stream, err := a.Open(ctx, "beta")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if mode := stream.(*sessionStream).mode; mode != "webrtc" {
		t.Fatalf("expected webrtc, got %s", mode)
	}
	echo := func(phase string) {
		t.Helper()
		_ = stream.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := stream.Write([]byte("ping")); err != nil {
			t.Fatal(phase, err)
		}
		var b [4]byte
		if _, err := io.ReadFull(stream, b[:]); err != nil || string(b[:]) != "ping" {
			t.Fatalf("%s: echo %q %v", phase, b, err)
		}
	}
	echo("before republish")
	<-a.GatewayConnected()
	a.mu.Lock()
	generation := a.networkGeneration
	a.mu.Unlock()
	a.republishRegistration()
	select {
	case <-a.GatewayConnected():
	case <-ctx.Done():
		t.Fatal("gateway did not re-register", ctx.Err())
	}
	if a.Stats().GatewayReconnects == 0 {
		t.Fatal("expected a gateway reconnect")
	}
	a.mu.Lock()
	sessions, current := len(a.allSessions), a.networkGeneration
	a.mu.Unlock()
	if sessions == 0 || current != generation {
		t.Fatalf("republish retired direct sessions: sessions=%d generation %d->%d", sessions, generation, current)
	}
	echo("after republish")
}

func TestRefusedSetupFailsDialerFast(t *testing.T) {
	t.Parallel()
	for _, relay := range []bool{false, true} {
		t.Run(fmt.Sprintf("relay=%v", relay), func(t *testing.T) {
			const token = "refused-setup-token-123456"
			g, err := gateway.New(t.TempDir(), token)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(g.Handler())
			t.Cleanup(server.Close)
			t.Cleanup(func() { _ = g.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			makePeer := func(name string) *Peer {
				id, err := identity.Load(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				p := New(Config{Gateway: server.URL, Token: token, Identity: id, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}, RelayOnly: relay}, func(remote string, conn net.Conn) { _, _ = io.Copy(conn, conn) })
				p.api, p.trickleAPI = loopbackWebRTCAPI(p.cfg.DirectTimeout, false), loopbackWebRTCAPI(p.cfg.DirectTimeout, true)
				p.relayDelay = time.Minute // Tests of direct sessions must not start on the relay.
				p.networkSnapshot = func() (string, error) { return "unchanged", nil }
				if err = p.Start(ctx); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = p.Close() })
				return p
			}
			a, b := makePeer("alpha"), makePeer("beta")
			// Occupy every incoming setup slot on beta.
			for range cap(b.setups) {
				b.setups <- struct{}{}
			}
			start := time.Now()
			stream, err := a.Open(ctx, "beta")
			if err == nil {
				_ = stream.Close()
				t.Fatal("setup succeeded without a free slot")
			}
			if waited := time.Since(start); waited > 5*time.Second {
				t.Fatalf("refused setup waited %s: %v", waited, err)
			}
			for range cap(b.setups) {
				<-b.setups
			}
			stream, err = a.Open(ctx, "beta")
			if err != nil {
				t.Fatal("setup failed after slots were released", err)
			}
			_ = stream.Close()
			// Outgoing setups have their own bound: a saturated fan-out on beta
			// must not refuse a new incoming lane.
			for range cap(b.dialSetups) {
				b.dialSetups <- struct{}{}
			}
			stream, err = a.OpenLane(ctx, "beta", InteractiveLane)
			if err != nil {
				t.Fatal("outgoing setups refused an incoming setup", err)
			}
			_ = stream.Close()
			for range cap(b.dialSetups) {
				<-b.dialSetups
			}
		})
	}
}
