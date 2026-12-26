package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"google.golang.org/protobuf/proto"
)

func TestGatewayRelayLifetimeAndRestartFence(t *testing.T) {
	a, b := &connection{}, &connection{}
	g := &Gateway{}
	packet := &protocol.Packet{Kind: "open", To: "b", Session: "session"}
	if !g.admitRelay("a", a, b, packet) || g.reserveRestart(1) {
		t.Fatal("pending setup did not block restart")
	}
	if !g.admitRelay("b", b, a, &protocol.Packet{Kind: "answer", To: "a", Session: packet.Session}) {
		t.Fatal("answer rejected")
	}
	if !g.admitRelay("a", a, b, &protocol.Packet{Kind: "close", To: "b", Session: packet.Session}) || g.reserveRestart(1) {
		t.Fatal("one-sided close lost receiver lifetime")
	}
	if !g.admitRelay("b", b, a, &protocol.Packet{Kind: "close", To: "a", Session: packet.Session}) {
		t.Fatal("receiver close rejected")
	}
	if !g.reserveRestart(1) {
		t.Fatal("closed carrier blocked restart")
	}
	if g.admitRelay("a", a, b, packet) {
		t.Fatal("new relay passed final restart fence")
	}
	if len(g.maintenance.relays) != 0 || len(g.maintenance.counts) != 0 {
		t.Fatal("relay accounting leaked")
	}
}

func TestGatewayDrainTimeoutNeverDisconnectsCarriers(t *testing.T) {
	aware := &connection{relayDrain: true, out: make(chan *protocol.Packet, 8)}
	legacy := &connection{out: make(chan *protocol.Packet, 8)}
	g := &Gateway{peers: map[string]*connection{"aware": aware, "legacy": legacy}}
	packet := &protocol.Packet{Kind: "open", To: "legacy", Session: "active"}
	if !g.admitRelay("aware", aware, legacy, packet) {
		t.Fatal("open failed")
	}
	now := time.Now()
	if !g.drainGateway(now) || len(aware.out) != 1 || len(legacy.out) != 0 {
		t.Fatal("drain negotiation failed")
	}
	if !g.drainGateway(now.Add(time.Second)) || len(aware.out) != 1 {
		t.Fatal("drain hints flooded queues")
	}
	if g.admitRelay("aware", aware, legacy, &protocol.Packet{Kind: "open", To: "legacy", Session: "new"}) {
		t.Fatal("new carrier admitted during drain")
	}
	if !g.admitRelay("aware", aware, legacy, &protocol.Packet{Kind: "data", To: "legacy", Session: "active", Data: []byte("accepted work")}) {
		t.Fatal("drain interrupted existing data")
	}
	if g.drainGateway(now.Add(gatewayDrainWindow)) || g.reserveRestart(1) {
		t.Fatal("timeout forced a restart")
	}
	if len(g.maintenance.relays) != 1 || len(aware.out) != 2 {
		t.Fatal("timeout discarded carrier or omitted resume")
	}
	if !g.admitRelay("aware", aware, legacy, &protocol.Packet{Kind: "open", To: "legacy", Session: "new"}) {
		t.Fatal("timeout did not restore admission")
	}
	g.forgetRelays(aware)
	if len(g.maintenance.relays) != 0 || len(g.maintenance.counts) != 0 {
		t.Fatal("disconnect leaked carriers")
	}
}

func TestFailedSetupAndConnectionGenerationCleanup(t *testing.T) {
	a, b := &connection{}, &connection{}
	g := &Gateway{routes: map[string]*connection{"a": a, "b": b}}
	p := &protocol.Packet{Kind: "open", To: "b", Session: "failed"}
	if !g.admitRelay("a", a, b, p) {
		t.Fatal("open failed")
	}
	p.Kind = "close"
	if !g.admitRelay("a", a, b, p) || len(g.maintenance.relays) != 0 {
		t.Fatal("unanswered setup leaked")
	}
	old := b
	b = &connection{}
	g.routes["b"] = b
	p.Kind = "open"
	if g.admitRelay("a", a, old, p) {
		t.Fatal("stale route created immortal carrier")
	}
	if !g.admitRelay("a", a, b, p) {
		t.Fatal("new connection rejected")
	}
	g.forgetRelays(old)
	if len(g.maintenance.relays) != 1 {
		t.Fatal("old disconnect erased a new carrier")
	}
}

func TestLeftoverRelayDataNeverBlocksRestart(t *testing.T) {
	a, b := &connection{}, &connection{}
	g := &Gateway{routes: map[string]*connection{"a": a, "b": b}}
	send := func(from, to, kind string) bool {
		return g.admitRelay(from, g.routes[from], g.routes[to], &protocol.Packet{Kind: kind, To: to, Session: "session"})
	}
	if !send("a", "b", "open") || !send("b", "a", "answer") || !send("a", "b", "close") || !send("b", "a", "data") || !send("b", "a", "close") {
		t.Fatal("ordinary session refused")
	}
	// Data that was already under way when its sender closed.
	if send("b", "a", "data") || len(g.maintenance.relays) != 0 || len(g.maintenance.counts) != 0 {
		t.Fatal("data after both closes revived the carrier")
	}
	if !send("a", "b", "open") || !send("b", "a", "answer") {
		t.Fatal("next session refused")
	}
	g.forgetRelays(b)
	g.routes["b"] = &connection{}
	if send("a", "b", "data") || !send("a", "b", "close") || len(g.maintenance.relays) != 0 {
		t.Fatal("data for the previous connection created a carrier")
	}
	if !g.reserveRestart(1) {
		t.Fatal("leftover data blocked the restart")
	}
}

func TestReconnectDuringRelayTransferReleasesGateway(t *testing.T) {
	g, s := installationFixture(t)
	alice, a := createTestUser(t, s, "alice")
	var ids [2]*identity.Identity
	for i := range ids {
		var err error
		if ids[i], err = identity.Generate(); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	source, dest := rawPeer(t, s.URL, a.Key, "source", alice.ID, ids[0]), rawPeer(t, s.URL, a.Key, "dest", alice.ID, ids[1])
	if source == nil || dest == nil {
		t.Fatal("registration failed")
	}
	send := func(ws *websocket.Conn, kind, to string) {
		t.Helper()
		data, err := proto.Marshal(&protocol.Packet{Kind: kind, To: to, Session: "transfer"})
		if err != nil {
			t.Fatal(err)
		}
		if err = ws.Write(ctx, websocket.MessageBinary, data); err != nil {
			t.Fatal(err)
		}
	}
	// await skips presence and directory notices.
	await := func(ws *websocket.Conn, kind string) *protocol.Packet {
		t.Helper()
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				t.Fatal(kind, err)
			}
			var p protocol.Packet
			if err = proto.Unmarshal(data, &p); err != nil {
				t.Fatal(err)
			}
			if p.Kind == kind {
				return &p
			}
		}
	}
	send(source, "open", ids[1].ID)
	await(dest, "open")
	send(dest, "answer", ids[0].ID)
	await(source, "answer")
	send(source, "data", ids[1].ID)
	await(dest, "data")
	_ = dest.CloseNow()
	for dest = nil; dest == nil; { // The gateway may still hold the old socket.
		if ctx.Err() != nil {
			t.Fatal("destination could not reconnect")
		}
		dest = rawPeer(t, s.URL, a.Key, "dest", alice.ID, ids[1])
	}
	// The source has not read the offline notice yet and sends on.
	send(source, "data", ids[1].ID)
	if p := await(source, "close"); p.From != ids[1].ID || string(p.Data) != "peer offline" {
		t.Fatalf("unexpected close: %+v", p)
	}
	send(source, "close", ids[1].ID)
	// Reaching the destination proves that the gateway handled everything above.
	await(dest, "close")
	if n := g.gatewayBlockers()["relayCarriers"]; n != 0 {
		t.Fatal("carriers left with no session open:", n)
	}
}

func TestGatewayRestartProtectsHTTPAndRestoresAdmission(t *testing.T) {
	for _, path := range []string{"/v1/updates/blobs/digest", "/install/ticket/binary"} {
		t.Run(path, func(t *testing.T) {
			g := &Gateway{}
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			h := g.maintenanceHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-release }))
			go func() { defer close(done); h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil)) }()
			<-started
			blocked := !g.reserveRestart(1)
			close(release)
			<-done
			if !blocked || !g.reserveRestart(1) {
				t.Fatal("download lifetime not respected")
			}
			r := httptest.NewRecorder()
			h.ServeHTTP(r, httptest.NewRequest("GET", path, nil))
			if r.Code != http.StatusServiceUnavailable {
				t.Fatal("request passed restart fence")
			}
			g.releaseRestart()
			if g.restarting || g.maintenance.switching {
				t.Fatal("failed switch retained admission fence")
			}
		})
	}
}

func TestGatewayRestartSerializesWithRelayOpen(t *testing.T) {
	for range 100 {
		g := &Gateway{}
		a, b := &connection{}, &connection{}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var opened, reserved bool
		wg.Go(func() {
			<-start
			opened = g.admitRelay("a", a, b, &protocol.Packet{Kind: "open", To: "b", Session: "racing"})
		})
		wg.Go(func() { <-start; reserved = g.reserveRestart(1) })
		close(start)
		wg.Wait()
		if opened == reserved {
			t.Fatal("relay open and restart did not share an atomic fence", opened, reserved)
		}
	}
}

func TestGatewayRestartRejectsIncompatibleRunningNode(t *testing.T) {
	g := &Gateway{peers: map[string]*connection{"node": {}}, nodes: map[string]model.Node{"node": {Software: buildinfo.Info{NodeGatewayMax: 1}}}}
	if g.reserveRestart(2) {
		t.Fatal("gateway stranded an incompatible node")
	}
	if !g.reserveRestart(1) {
		t.Fatal("compatible busy membership blocked gateway")
	}
}

func TestGatewayRestartProtectsPacketWritesAndBoundsCarrierTracking(t *testing.T) {
	g := &Gateway{admission: newAdmission(DefaultLimits())}
	g.admission.packets.used.Store(128) // Retained until an in-progress write completes.
	if g.reserveRestart(1) {
		t.Fatal("in-progress packet write passed restart fence")
	}
	g.admission.packets.used.Store(-153) // Invalid accounting is not permission to restart.
	if g.reserveRestart(1) {
		t.Fatal("negative packet accounting passed restart fence")
	}
	g.admission.packets.used.Store(0)
	a, b := &connection{}, &connection{}
	for i := range 256 {
		if !g.admitRelay("a", a, b, &protocol.Packet{Kind: "open", To: "b", Session: strconv.Itoa(i)}) {
			t.Fatal("legal carrier limit rejected")
		}
	}
	if g.admitRelay("a", a, b, &protocol.Packet{Kind: "open", To: "b", Session: "overflow"}) {
		t.Fatal("unbounded carrier tracking")
	}
	g.forgetRelays(a)
	if !g.reserveRestart(1) {
		t.Fatal("released packet/carrier reservations still block restart")
	}
}
