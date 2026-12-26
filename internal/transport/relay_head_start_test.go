package transport

import (
	"context"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/pion/webrtc/v4"
)

// headStartPair connects an echoing receiver and a caller whose direct setup is
// customized. The relay starts almost at once.
func headStartPair(t *testing.T, direct time.Duration, configure func(*webrtc.SettingEngine)) (caller, receiver *Peer) {
	t.Helper()
	const token = "relay-head-start-token-1234567890"
	g, err := gateway.New(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)
	start := func(name string, configure func(*webrtc.SettingEngine)) *Peer {
		id, err := identity.Generate()
		if err != nil {
			t.Fatal(err)
		}
		p := New(Config{Gateway: server.URL, Token: token, Identity: id, DirectTimeout: direct, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}},
			func(_ string, conn net.Conn) { _, _ = io.Copy(conn, conn) }, Options{RelayDelay: time.Millisecond, ConfigureWebRTC: configure})
		p.networkSnapshot = func() (string, error) { return "unchanged", nil }
		if err := p.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	return start("caller", configure), start("receiver", loopbackOnly(nil))
}

func loopbackOnly(filter func()) func(*webrtc.SettingEngine) {
	return func(settings *webrtc.SettingEngine) {
		settings.SetIncludeLoopbackCandidate(true)
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
		settings.SetIPFilter(func(ip net.IP) bool {
			if filter != nil {
				filter()
			}
			return ip.IsLoopback()
		})
	}
}

func openEcho(t *testing.T, p *Peer, lane Lane) *sessionStream {
	t.Helper()
	conn, err := p.OpenLane(t.Context(), "receiver", lane)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	echoThrough(t, conn)
	return conn.(*sessionStream)
}

func echoThrough(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	var b [4]byte
	if _, err := conn.Write([]byte("once")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, b[:]); err != nil || string(b[:]) != "once" {
		t.Fatal(b, err)
	}
}

func TestBlockedDirectPathDoesNotDelayControlRequests(t *testing.T) {
	t.Parallel()
	const direct = 4 * time.Second
	caller, _ := headStartPair(t, direct, func(settings *webrtc.SettingEngine) {
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeTCP4}) // No usable route.
	})
	started := time.Now()
	control := openEcho(t, caller, ControlLane)
	if elapsed := time.Since(started); control.mode != "relay" || elapsed > direct/2 {
		t.Fatalf("first response took %v over %s", elapsed, control.mode)
	}
	// A transfer stays on its path, so it gives the direct attempt its time.
	bulk := openEcho(t, caller, BulkLane)
	if elapsed := time.Since(started); bulk.mode != "relay" || elapsed < direct*3/4 {
		t.Fatalf("transfer started after %v over %s", elapsed, bulk.mode)
	}
	echoThrough(t, control)
	if stats := caller.Stats(); stats.RelayFallbacks != 1 || stats.RelaySessions != 2 || stats.DirectSessions != 0 || len(caller.dialSetups) != 0 {
		t.Fatalf("one failed attempt expected: %+v, %d setups", stats, len(caller.dialSetups))
	}
}

// The direct session is ready while the relay setup still waits, as it can for
// up to relaySetupTimeout behind the data of a slow path.
func TestSlowRelaySetupDoesNotDelayADirectSession(t *testing.T) {
	t.Parallel()
	// Windows refuses packets from other interfaces to the receiver's loopback.
	caller, receiver := headStartPair(t, 10*time.Second, loopbackOnly(nil))
	// Only a relay link takes this lock while it is set up.
	receiver.relayShares.mu.Lock()
	defer receiver.relayShares.mu.Unlock()
	started := time.Now()
	if control := openEcho(t, caller, ControlLane); control.mode != "webrtc" {
		t.Fatalf("the first response came over %s", control.mode)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the first response took %v", elapsed)
	}
}

// Waiting for a task is part of the first command, so it must not sit out the
// direct attempt either. Only a few reads may occupy the control lane.
func TestBlockedDirectPathDoesNotDelayTaskReads(t *testing.T) {
	t.Parallel()
	const direct = 4 * time.Second
	caller, _ := headStartPair(t, direct, func(settings *webrtc.SettingEngine) {
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeTCP4}) // No usable route.
	})
	read := func(ctx context.Context, method string, params map[string]any) (*sessionStream, error) {
		// The echoed request has no error and no result, which is a valid reply.
		conn, _, err := caller.OpenRPC(ctx, "receiver", method, params)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn.(*sessionStream), nil
	}
	started := time.Now()
	wait := map[string]any{"id": "task", "waitSeconds": 30}
	for method, params := range map[string]map[string]any{"tasks.get": wait, "tasks.logs": {"id": "task", "follow": true}} {
		conn, err := read(t.Context(), method, params)
		if err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(started); conn.session.lane != ControlLane || elapsed > direct/2 {
			t.Fatalf("%s answered after %v on the %s lane", method, elapsed, conn.session.lane)
		}
	}
	for len(caller.usableSession("receiver", ControlLane).outgoing) < maxControlReads {
		if _, err := read(t.Context(), "tasks.get", wait); err != nil {
			t.Fatal(err)
		}
	}
	// Further reads keep waiting for the interactive lane, as tunnels do.
	for method, params := range map[string]map[string]any{"tasks.get": wait, "tcp.open": {"address": "127.0.0.1:1"}} {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		if conn, err := read(ctx, method, params); err == nil {
			t.Errorf("%s did not wait but used the %s lane", method, conn.session.lane)
		}
		cancel()
	}
	conn, err := read(t.Context(), "tasks.get", wait)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); conn.session.lane != InteractiveLane || elapsed < direct*3/4 {
		t.Fatalf("read used the %s lane after %v", conn.session.lane, elapsed)
	}
}

func TestLateDirectSessionTakesOverNewStreams(t *testing.T) {
	t.Parallel()
	caller, receiver := headStartPair(t, 15*time.Second, loopbackOnly(func() { time.Sleep(400 * time.Millisecond) }))
	control := openEcho(t, caller, ControlLane)
	if control.mode != "relay" {
		t.Fatalf("the relay did not start first but %s", control.mode)
	}
	if bulk := openEcho(t, caller, BulkLane); bulk.mode != "webrtc" {
		t.Fatalf("transfer did not wait for the direct session but used %s", bulk.mode)
	}
	if later := openEcho(t, caller, ControlLane); later.mode != "webrtc" {
		t.Fatalf("new stream stayed on %s", later.mode)
	}
	echoThrough(t, control)
	if mode := caller.Connections()[receiver.IdentityID()]; mode != "webrtc" {
		t.Fatalf("connection reported as %s", mode)
	}
	_ = control.Close()
	waitFor(t, t.Context(), control.session.mux.IsClosed)
	if stats := caller.Stats(); stats.RelayFallbacks != 0 || stats.RelaySessions != 1 || len(caller.dialSetups) != 0 {
		t.Fatalf("unexpected sessions: %+v, %d setups", stats, len(caller.dialSetups))
	}
}

func TestCancelledCallerStopsBothPaths(t *testing.T) {
	t.Parallel()
	caller, _ := headStartPair(t, 15*time.Second, loopbackOnly(func() { time.Sleep(200 * time.Millisecond) }))
	caller.relayDelay = time.Minute
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := caller.Open(ctx, "receiver"); err == nil {
		t.Fatal("setup finished before its caller gave up")
	}
	waitFor(t, t.Context(), func() bool {
		caller.mu.Lock()
		defer caller.mu.Unlock()
		return len(caller.pending) == 0 && len(caller.links) == 0 && len(caller.dialSetups) == 0
	})
	openEcho(t, caller, ControlLane)
}
