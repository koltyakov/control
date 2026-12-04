package gateway

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
	"google.golang.org/protobuf/proto"
)

func TestEventHintNegotiationIsSigned(t *testing.T) {
	challenge := []byte("challenge")
	h := Hello{Node: model.Node{Name: "worker"}}
	legacy := string(h.Message(challenge))
	if legacy != string(challenge)+string(model.JSON(h.Node)) || strings.Contains(string(model.JSON(h)), "eventHints") {
		t.Fatal("a peer that does not ask for hints changed its handshake")
	}
	h.EventHints = true
	if string(h.Message(challenge)) == legacy {
		t.Fatal("event hint negotiation is not covered by the proof")
	}
}

// eventHintRoute adds a routed connection without a writer, so queued packets
// and reservations stay put until the test consumes them.
func eventHintRoute(t *testing.T, g *Gateway, id, user string, optIn bool) *connection {
	t.Helper()
	c := budgetedConnection(g.admission, user)
	c.userID, c.eventHints = user, optIn
	g.routeMu.Lock()
	g.routes[id] = c
	g.routeMu.Unlock()
	t.Cleanup(func() {
		g.routeMu.Lock()
		delete(g.routes, id)
		g.routeMu.Unlock()
		c.closeQueues()
	})
	return c
}

func TestEventHintFanOutIsFleetScopedAndOptIn(t *testing.T) {
	g, _ := installationFixture(t)
	source := eventHintRoute(t, g, "source", "alice", true)
	node := eventHintRoute(t, g, "node", "alice", true)
	client := eventHintRoute(t, g, "client", "alice", true)
	client.client = true
	silent := map[string]*connection{
		"sender":              source,
		"older node":          eventHintRoute(t, g, "older", "alice", false),
		"other fleet":         eventHintRoute(t, g, "foreign", "bob", true),
		"other fleet, no ask": eventHintRoute(t, g, "foreign-older", "bob", false),
	}
	data := model.JSON(model.EventHint{Epoch: "epoch", Seq: 7, Types: []string{"vpn.up"}})
	// The packet's own addressing and unknown fields must not reach receivers.
	in := &protocol.Packet{Kind: model.EventHintKind, From: "forged", Data: data}
	in.ProtoReflect().SetUnknown([]byte{0xfa, 0x3f, 0x01, 0x78})
	if !g.receiveEventHint("source", source, in) {
		t.Fatal("valid hint rejected")
	}
	for name, c := range silent {
		if len(c.out) != 0 || c.queues.local.used.Load() != 0 {
			t.Errorf("%s received a hint", name)
		}
	}
	var total int64
	for name, c := range map[string]*connection{"node": node, "client": client} {
		if len(c.out) != 1 {
			t.Fatalf("%s has %d packets, want 1", name, len(c.out))
		}
		p := <-c.out
		if p.Kind != model.EventHintKind || p.From != "source" || p.To != "" || p.Session != "" || string(p.Data) != string(data) || len(p.ProtoReflect().GetUnknown()) != 0 {
			t.Errorf("%s received %+v", name, p)
		}
		size := packetRetainedBytes(p)
		if got := c.queues.local.used.Load(); got != size || c.queued.Load() != 0 {
			t.Errorf("%s reserved %d bytes and %d relay bytes, want %d and 0", name, got, c.queued.Load(), size)
		}
		total += size
		defer func() {
			c.releasePacket(p)
			if c.queues.local.used.Load() != 0 {
				t.Errorf("%s leaked or underflowed its packet budget", name)
			}
		}()
	}
	if got := g.admission.packets.used.Load(); got != total {
		t.Errorf("global reservation = %d, want %d", got, total)
	}
	if m := g.metricsSnapshot(); m.EventHints != 1 || m.EventHintsRateDropped != 0 || m.EventHintsDropped != 0 {
		t.Errorf("metrics = %+v", m)
	}
}

func TestEventHintFullOrClosedDestinationDropsOnlyThatDelivery(t *testing.T) {
	for _, reason := range []string{"full", "local", "closed"} {
		t.Run(reason, func(t *testing.T) {
			g, _ := installationFixture(t)
			source := eventHintRoute(t, g, "source", "alice", true)
			blocked := eventHintRoute(t, g, "blocked", "alice", true)
			healthy := eventHintRoute(t, g, "healthy", "alice", true)
			blocked.ws = renamePacketSocket(t)
			switch reason {
			case "full":
				for range cap(blocked.out) {
					if !blocked.enqueue(&protocol.Packet{Kind: "answer"}) {
						t.Fatal("fill signaling queue")
					}
				}
			case "local":
				blocked.queues.local.limit = 1
			case "closed":
				blocked.closeQueues()
			}
			before := blocked.queues.local.used.Load()
			if !g.receiveEventHint("source", source, &protocol.Packet{Kind: model.EventHintKind, Data: []byte(`{"epoch":"e","seq":1}`)}) {
				t.Fatal("a blocked destination failed the sender")
			}
			if len(healthy.out) != 1 {
				t.Error("a blocked destination cost another peer its hint")
			}
			if got := blocked.queues.local.used.Load(); got != before {
				t.Errorf("rejected hint changed the destination budget from %d to %d", before, got)
			}
			if got, want := g.admission.packets.used.Load(), before+healthy.queues.local.used.Load(); got != want {
				t.Errorf("global reservation = %d, want %d", got, want)
			}
			if got := blocked.queues.account.used.Load(); got != before+healthy.queues.local.used.Load() {
				t.Errorf("account reservation = %d", got)
			}
			if err := blocked.ws.Write(t.Context(), websocket.MessageBinary, []byte("still open")); err != nil {
				t.Error("a dropped hint disconnected its destination:", err)
			}
			if m := g.metricsSnapshot(); m.EventHints != 1 || m.EventHintsDropped != 1 {
				t.Errorf("metrics = %+v", m)
			}
			blocked.closeQueues()
			healthy.closeQueues()
			if g.admission.packets.used.Load() != 0 || blocked.queues.account.used.Load() != 0 {
				t.Error("dropped hint leaked or underflowed a packet budget")
			}
		})
	}
}

func TestEventHintFollowsFleetLockQuarantine(t *testing.T) {
	g, _ := installationFixture(t)
	source := eventHintRoute(t, g, "source", "alice", true)
	current := eventHintRoute(t, g, "current", "alice", true)
	old := eventHintRoute(t, g, "old", "alice", true)
	old.lockUnenforced = true
	hint := &protocol.Packet{Kind: model.EventHintKind, Data: []byte(`{"epoch":"e","seq":1}`)}
	g.lockedFleets.Store(&lockedFleets{users: map[string]bool{"alice": true}})
	if !g.receiveEventHint("source", source, hint) || len(current.out) != 1 || len(old.out) != 0 {
		t.Fatal("a quarantined worker received a hint, or an enforcing one did not")
	}
	if !g.receiveEventHint("old", old, hint) || len(current.out) != 1 || len(source.out) != 0 {
		t.Fatal("a quarantined worker's hint was delivered, or it was disconnected")
	}
	g.lockedFleets.Store(&lockedFleets{users: map[string]bool{"bob": true}})
	if !g.receiveEventHint("source", source, hint) || len(old.out) != 1 {
		t.Fatal("another fleet's lock withheld a hint")
	}
}

func TestEventHintBucket(t *testing.T) {
	var b eventHintBucket
	now := time.Now()
	for i := range eventHintBurst {
		if !b.allow(now) {
			t.Fatal("burst ended after", i)
		}
	}
	if b.allow(now) {
		t.Fatal("allowed more than the burst")
	}
	// Refused attempts neither delay nor round away the token they wait for.
	for i := range 5 {
		now = now.Add(100 * time.Millisecond)
		if got := b.allow(now); got != (i == 4) {
			t.Fatalf("allowed = %v %d ms after the burst", got, (i+1)*100)
		}
	}
	if b.allow(now.Add(eventHintInterval - 1)) {
		t.Fatal("token granted before its interval passed")
	}
	if now = now.Add(eventHintInterval); !b.allow(now) {
		t.Fatal("token refused when its interval had passed")
	}
	now = now.Add(time.Second)
	for range 2 {
		if !b.allow(now) {
			t.Fatal("refill is below two per second")
		}
	}
	if b.allow(now) {
		t.Fatal("refill is above two per second")
	}
	now = now.Add(time.Hour)
	for range eventHintBurst {
		if !b.allow(now) {
			t.Fatal("idle time did not restore the burst")
		}
	}
	if b.allow(now) {
		t.Fatal("idle time accumulated more than the burst")
	}
}

// eventHintNode registers a machine that asks for hints and keeps its socket.
func eventHintNode(t *testing.T, base, token, name string) (*identity.Identity, *websocket.Conn) {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(base, "http")+"/v1/connect", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	_, challenge, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := Hello{Version: model.Version, NodeBytes: model.JSON(model.Node{ID: id.ID, PublicKey: id.Public, Name: name}), EventHints: true}
	hello.Signature = ed25519.Sign(id.Private, hello.Message(challenge))
	if err := ws.Write(ctx, websocket.MessageBinary, model.JSON(hello)); err != nil {
		t.Fatal(err)
	}
	if _, ready, err := ws.Read(ctx); err != nil || string(ready) != "ready" {
		t.Fatal("registration failed", string(ready), err)
	}
	return id, ws
}

func sendEventPacket(t *testing.T, ws *websocket.Conn, p *protocol.Packet) {
	t.Helper()
	data, err := proto.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(t.Context(), websocket.MessageBinary, data); err != nil {
		t.Fatal(err)
	}
}

// nextEventPacket skips gateway management packets.
func nextEventPacket(t *testing.T, ws *websocket.Conn) *protocol.Packet {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var p protocol.Packet
		if err := proto.Unmarshal(data, &p); err != nil {
			t.Fatal(err)
		}
		if p.From != update.GatewaySender {
			return &p
		}
	}
}

func TestEventHintsOverGatewayConnections(t *testing.T) {
	g, server := installationFixture(t)
	_, alice := createTestUser(t, server, "alice")
	_, bob := createTestUser(t, server, "bob")
	var auth struct {
		EventHints bool `json:"eventHints"`
	}
	if err := alice.JSON(t.Context(), http.MethodGet, "/v1/auth", nil, &auth); err != nil || !auth.EventHints {
		t.Fatal("gateway does not advertise event hints", err)
	}
	sourceID, source := eventHintNode(t, server.URL, alice.Key, "source")
	receiverID, receiver := eventHintNode(t, server.URL, alice.Key, "receiver")
	foreignID, foreign := eventHintNode(t, server.URL, bob.Key, "foreign")
	foreignPeerID, foreignPeer := eventHintNode(t, server.URL, bob.Key, "foreign-peer")
	clientID, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	client := rawOwnedClientSession(t, server.URL, alice.Key, clientID, model.Node{Name: "cli-" + clientID.ID[:16]}, true, nil, func(h *Hello) { h.EventHints = true })
	if client == nil {
		t.Fatal("client asking for hints was rejected")
	}
	data := model.JSON(model.EventHint{Epoch: "epoch", Seq: 3})
	// Naming another fleet's node as the sender neither impersonates it nor
	// reaches its fleet.
	sendEventPacket(t, source, &protocol.Packet{Kind: model.EventHintKind, From: foreignID.ID, Data: data})
	for name, ws := range map[string]*websocket.Conn{"node": receiver, "client": client} {
		if p := nextEventPacket(t, ws); p.Kind != model.EventHintKind || p.From != sourceID.ID || string(p.Data) != string(data) {
			t.Fatalf("%s received %+v", name, p)
		}
	}
	// The fan-out finishes under the route lock. A later packet is the first
	// one that a peer outside the fan-out sees.
	g.routeMu.Lock()
	g.routeMu.Unlock() //nolint:staticcheck // Barrier only.
	sendEventPacket(t, foreignPeer, &protocol.Packet{Kind: "open", To: foreignID.ID, Session: "marker"})
	if p := nextEventPacket(t, foreign); p.Kind != "open" || p.From != foreignPeerID.ID {
		t.Fatalf("hint crossed the fleet boundary: %+v", p)
	}
	sendEventPacket(t, receiver, &protocol.Packet{Kind: "open", To: sourceID.ID, Session: "marker"})
	if p := nextEventPacket(t, source); p.Kind != "open" || p.From != receiverID.ID {
		t.Fatalf("sender received its own hint: %+v", p)
	}
	// Over-rate hints are dropped and counted; the source stays connected.
	const sent = 3 * eventHintBurst
	for range sent {
		sendEventPacket(t, source, &protocol.Packet{Kind: model.EventHintKind, Data: data})
	}
	sendEventPacket(t, source, &protocol.Packet{Kind: "open", To: receiverID.ID, Session: "after-burst"})
	delivered := int64(0)
	for {
		p := nextEventPacket(t, receiver)
		if p.Kind == "open" && p.Session == "after-burst" {
			break
		}
		if p.Kind != model.EventHintKind {
			t.Fatalf("unexpected packet %+v", p)
		}
		delivered++
	}
	m := g.metricsSnapshot()
	if m.EventHints+m.EventHintsRateDropped != sent+1 || m.EventHintsRateDropped == 0 || delivered != m.EventHints-1 || m.EventHintsDropped != 0 {
		t.Fatalf("delivered %d, metrics %+v", delivered, m)
	}
}

func TestEventHintProtocolViolationsCloseTheSender(t *testing.T) {
	g, server := installationFixture(t)
	_, alice := createTestUser(t, server, "alice")
	valid := model.JSON(model.EventHint{Epoch: "epoch", Seq: 1})
	for name, p := range map[string]*protocol.Packet{
		"client":    {Kind: model.EventHintKind, Data: valid},
		"oversized": {Kind: model.EventHintKind, Data: make([]byte, model.MaxEventHintBytes+1)},
		"session":   {Kind: model.EventHintKind, Session: "session", Data: valid},
		"addressed": {Kind: model.EventHintKind, To: "peer", Data: valid},
		"unknown":   {Kind: "events.unknown", Data: valid},
	} {
		t.Run(name, func(t *testing.T) {
			var ws *websocket.Conn
			if name == "client" {
				id, err := identity.Generate()
				if err != nil {
					t.Fatal(err)
				}
				if ws = rawOwnedClientSession(t, server.URL, alice.Key, id, model.Node{Name: "cli-" + id.ID[:16]}, true, nil, func(h *Hello) { h.EventHints = true }); ws == nil {
					t.Fatal("client rejected")
				}
			} else {
				_, ws = eventHintNode(t, server.URL, alice.Key, name)
			}
			sendEventPacket(t, ws, p)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var err error
			for err == nil {
				_, _, err = ws.Read(ctx)
			}
			if ctx.Err() != nil {
				t.Fatal("gateway kept the connection open")
			}
		})
	}
	if m := g.metricsSnapshot(); m.EventHints != 0 {
		t.Fatal("a rejected packet counted as an accepted hint", m.EventHints)
	}
}
