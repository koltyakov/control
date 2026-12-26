package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
	"google.golang.org/protobuf/proto"
)

func TestHeartbeatNegotiationIsSignedAndLegacyProofIsUnchanged(t *testing.T) {
	challenge := []byte("challenge")
	h := Hello{Node: model.Node{Name: "worker"}}
	legacy := append(append([]byte(nil), challenge...), model.JSON(h.Node)...)
	if string(h.Message(challenge)) != string(legacy) {
		t.Fatal("legacy handshake proof changed")
	}
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	h.GatewayHeartbeat = true
	proof := ed25519.Sign(id.Private, h.Message(challenge))
	h.GatewayHeartbeat = false
	if ed25519.Verify(id.Public, h.Message(challenge), proof) {
		t.Fatal("heartbeat negotiation can be removed without invalidating the proof")
	}
}

func TestApplicationHeartbeatRetiresEndpointDespiteWebSocketPongs(t *testing.T) {
	g, server := installationFixture(t)
	user, admin := createTestUser(t, server, "heartbeat-user")
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/connect", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + admin.Key}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	_, challenge, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h := Hello{Version: model.Version, Node: model.Node{ID: id.ID, Name: "worker", PublicKey: id.Public, UserID: user.ID}, GatewayHeartbeat: true}
	h.Signature = ed25519.Sign(id.Private, h.Message(challenge))
	if err := ws.Write(ctx, websocket.MessageBinary, model.JSON(h)); err != nil {
		t.Fatal(err)
	}
	if _, ready, err := ws.Read(ctx); err != nil || string(ready) != "ready" {
		t.Fatal("registration failed", string(ready), err)
	}
	read := make(chan error, 1)
	challenged := make(chan struct{}, 1)
	relayed := make(chan struct{}, 1)
	go func() {
		for {
			_, data, err := ws.Read(ctx) // Automatically answers WebSocket ping frames.
			if err != nil {
				read <- err
				return
			}
			var packet protocol.Packet
			if err := proto.Unmarshal(data, &packet); err != nil {
				read <- err
				return
			}
			if packet.Kind == "data" && string(packet.Data) == "relay still flows" {
				relayed <- struct{}{}
				continue
			}
			if packet.Kind != "gateway.ping" || packet.From != update.GatewaySender {
				read <- errors.New("unexpected heartbeat packet")
				return
			}
			// Wrong application nonces must not refresh liveness, however many arrive.
			wrong, _ := proto.Marshal(&protocol.Packet{Kind: "gateway.pong", Session: strings.Repeat("0", 32)})
			go func() {
				for ws.Write(ctx, websocket.MessageBinary, wrong) == nil {
					time.Sleep(time.Second)
				}
			}()
			challenged <- struct{}{}
		}
	}()
	g.mu.Lock()
	c := g.peers[id.ID]
	g.mu.Unlock()
	ping, done := context.WithTimeout(ctx, time.Second)
	err = c.ws.Ping(ping)
	done()
	if err != nil {
		t.Fatal("transport-level ping should succeed", err)
	}
	select {
	case <-challenged:
	case err := <-read:
		t.Fatal("endpoint closed before application challenge", err)
	case <-ctx.Done():
		t.Fatal("gateway did not send application challenge")
	}
	if !c.enqueue(&protocol.Packet{Kind: "data", From: "peer", Session: strings.Repeat("1", 32), Data: []byte("relay still flows")}) {
		t.Fatal("relay packet was not queued")
	}
	select {
	case <-relayed:
	case <-time.After(time.Second):
		t.Fatal("waiting for an application pong blocked relay traffic")
	}
	select {
	case <-read:
	case <-ctx.Done():
		t.Fatal("unresponsive application retained its gateway connection")
	}
	waitSessionClosed(t, g, id.ID)
	if replacement := rawPeer(t, server.URL, admin.Key, "worker", user.ID, id); replacement == nil {
		t.Fatal("stale identity blocked reconnection after heartbeat expiry")
	}
}

// heartbeatWriter runs the gateway's writer for an endpoint that receives every
// challenge and answers none. It must be called in a synctest bubble. ended
// receives the time after which the writer gave the endpoint up.
func heartbeatWriter(t *testing.T) (c *connection, ended <-chan time.Duration) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	dial := pipeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ws, err := websocket.Accept(w, r, nil); err == nil {
			accepted <- ws
		}
	}))
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return dial(), nil }}
	endpoint, _, err := websocket.Dial(t.Context(), "ws://gateway", &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			if _, _, err := endpoint.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	c = &connection{ws: <-accepted, heartbeat: true, pong: make(chan string, 1), probe: make(chan struct{}, 1), out: make(chan *protocol.Packet)}
	c.markReceived() // The handshake.
	ctx, cancel := context.WithCancel(context.Background())
	result, started := make(chan time.Duration, 1), time.Now()
	go func() { c.writePackets(ctx); result <- time.Since(started) }()
	t.Cleanup(func() {
		cancel()
		_, _ = endpoint.CloseNow(), c.ws.CloseNow()
		transport.CloseIdleConnections()
	})
	return c, result
}

// packetsUntil receives a packet from the endpoint every second until the given time.
func packetsUntil(c *connection, end time.Duration) {
	for range int(end / time.Second) {
		time.Sleep(time.Second)
		c.markReceived()
	}
}

// Data on a path that slowed down can delay the echo for longer than the
// timeout, but only while packets still arrive.
func TestPacketsExtendAnOrdinaryHeartbeat(t *testing.T) {
	for _, active := range []time.Duration{0, 2 * time.Second, 14 * time.Second, 2 * time.Minute} {
		t.Run(active.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, ended := heartbeatWriter(t)
				packetsUntil(c, active)
				select {
				case at := <-ended:
					t.Fatalf("an active endpoint was dropped after %v", at)
				default:
				}
				// The first challenge is due after 5 seconds.
				want := max(gatewayHeartbeatInterval, active) + gatewayHeartbeatTimeout
				if at := <-ended; at < want || at > want+100*time.Millisecond {
					t.Fatalf("a silent endpoint was dropped after %v, want %v", at, want)
				}
			})
		})
	}
}

// A reconnecting identity waits for the old connection to clear. Packets that
// were still on their way from it must not delay that.
func TestPacketsDoNotExtendAReconnectCheck(t *testing.T) {
	for name, test := range map[string]struct{ probe, want time.Duration }{
		"no challenge outstanding":       {2 * time.Second, 5 * time.Second},
		"shortens an ordinary challenge": {7 * time.Second, 10 * time.Second},
		"ordinary challenge almost due":  {13500 * time.Millisecond, 15 * time.Second},
		"extended ordinary challenge":    {26500 * time.Millisecond, 29500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, ended := heartbeatWriter(t)
				time.AfterFunc(test.probe, c.requestProbe)
				go packetsUntil(c, time.Minute)
				if at := <-ended; at < test.want || at > test.want+100*time.Millisecond {
					t.Fatalf("the old connection was dropped after %v, want %v", at, test.want)
				}
				time.Sleep(time.Minute) // Lets packetsUntil finish.
			})
		})
	}
	// A connection that answers keeps its registration, and later checks are ordinary.
	synctest.Test(t, func(t *testing.T) {
		c, ended := heartbeatWriter(t)
		time.AfterFunc(2*time.Second, c.requestProbe)
		time.AfterFunc(3*time.Second, func() { c.pong <- *c.challenge.Load() })
		packetsUntil(c, time.Minute)
		select {
		case at := <-ended:
			t.Fatalf("an answering connection was dropped after %v", at)
		default:
		}
	})
}

func TestWriterReleasesOversizedMarshalStorageAfterWrite(t *testing.T) {
	received := make(chan []byte, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()
		ws.SetReadLimit(1 << 20)
		for {
			_, data, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			received <- data
		}
	}))
	defer server.Close()
	ws, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	c := &connection{ws: ws}
	write := func(size int) {
		t.Helper()
		packet := &protocol.Packet{Kind: "data", From: "a", Session: "s", Data: bytes.Repeat([]byte{byte(size)}, size)}
		if err := c.writePacket(t.Context(), packet); err != nil {
			t.Fatal(err)
		}
		var got protocol.Packet
		if err := proto.Unmarshal(<-received, &got); err != nil || !bytes.Equal(got.Data, packet.Data) {
			t.Fatal("written packet corrupted", err)
		}
	}
	write(64 << 10)
	ordinary := c.writeBuffer
	if cap(ordinary) == 0 || cap(ordinary) > maxRetainedWriteBytes {
		t.Fatal("ordinary marshal storage not retained", cap(ordinary))
	}
	write(16)
	if cap(c.writeBuffer) == 0 || &c.writeBuffer[:1][0] != &ordinary[:1][0] {
		t.Fatal("ordinary marshal storage not reused")
	}
	write(512 << 10)
	if cap(c.writeBuffer) > maxRetainedWriteBytes {
		t.Fatal("oversized marshal storage retained after write completed", cap(c.writeBuffer))
	}
	write(16)
	// A failed write must release oversized storage too. Closing the socket
	// makes the outcome deterministic rather than racing cancellation.
	if err := ws.CloseNow(); err != nil {
		t.Fatal(err)
	}
	if err := c.writePacket(t.Context(), &protocol.Packet{Kind: "data", Data: make([]byte, 512<<10)}); err == nil {
		t.Fatal("closed socket accepted a write")
	}
	if c.writeBuffer != nil {
		t.Fatal("failed write retained oversized marshal storage")
	}
}

func TestHeartbeatEchoConfirmsTelemetryOnItsConnection(t *testing.T) {
	g, server := installationFixture(t)
	user, admin := createTestUser(t, server, "telemetry-user")
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/connect", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + admin.Key}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	_, challenge, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h := Hello{Version: model.Version, Node: model.Node{ID: id.ID, Name: "worker", PublicKey: id.Public, UserID: user.ID}, GatewayHeartbeat: true}
	h.Signature = ed25519.Sign(id.Private, h.Message(challenge))
	if err := ws.Write(ctx, websocket.MessageBinary, model.JSON(h)); err != nil {
		t.Fatal(err)
	}
	if _, ready, err := ws.Read(ctx); err != nil || string(ready) != "ready" {
		t.Fatal("registration failed", string(ready), err)
	}
	send := func(kind, session string, data []byte) {
		t.Helper()
		packet, _ := proto.Marshal(&protocol.Packet{Kind: kind, Session: session, Data: data})
		if err := ws.Write(ctx, websocket.MessageBinary, packet); err != nil {
			t.Fatal(err)
		}
	}
	send("node.health", "", model.JSON(model.NodeHealth{ActiveCount: 1}))
	send("update.status", "", model.JSON(update.Status{State: "idle"}))
	g.mu.Lock()
	c := g.peers[id.ID]
	g.mu.Unlock()
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for !ok() {
			select {
			case <-ctx.Done():
				t.Fatal(what)
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	waitFor("reports not received", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return c.health != nil && !c.statusAt.IsZero()
	})
	// Age both reports without making them stale, then answer a challenge.
	age := func(reported time.Duration) (time.Time, time.Time) {
		g.mu.Lock()
		defer g.mu.Unlock()
		old := time.Now().UTC().Add(-3 * time.Second)
		c.healthAt, c.healthReceived, c.statusAt = old, time.Now().UTC().Add(-reported), time.Now().UTC().Add(-reported)
		status := g.updateStatus[id.ID]
		status.SeenAt = old
		g.updateStatus[id.ID] = status
		return c.healthAt, status.SeenAt
	}
	ping := func() string {
		t.Helper()
		c.requestProbe()
		for {
			_, data, err := ws.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var packet protocol.Packet
			if proto.Unmarshal(data, &packet) == nil && packet.Kind == "gateway.ping" {
				return packet.Session
			}
		}
	}
	read := func() (time.Time, time.Time) {
		g.mu.Lock()
		defer g.mu.Unlock()
		return c.healthAt, g.updateStatus[id.ID].SeenAt
	}

	healthBefore, statusBefore := age(time.Second)
	nonce := ping()
	send("gateway.pong", strings.Repeat("0", 32), nil)
	time.Sleep(50 * time.Millisecond)
	if health, status := read(); !health.Equal(healthBefore) || !status.Equal(statusBefore) {
		t.Fatal("a wrong challenge echo confirmed telemetry")
	}
	send("gateway.pong", nonce, nil)
	waitFor("matched echo did not confirm reports", func() bool {
		health, status := read()
		return health.After(healthBefore) && status.After(statusBefore)
	})

	// Reports older than the confirmation limit must be sent again.
	healthBefore, statusBefore = age(telemetryReportLimit + time.Second)
	send("gateway.pong", ping(), nil)
	time.Sleep(50 * time.Millisecond)
	if health, status := read(); !health.Equal(healthBefore) || !status.Equal(statusBefore) {
		t.Fatal("heartbeat revived reports beyond the confirmation limit")
	}

	// A report received on a previous connection is never confirmed.
	g.mu.Lock()
	other := &connection{statusAt: time.Now(), health: c.health, healthReceived: time.Now()}
	g.mu.Unlock()
	healthBefore, statusBefore = age(time.Second)
	g.refreshTelemetry(id.ID, other)
	if health, status := read(); !health.Equal(healthBefore) || !status.Equal(statusBefore) {
		t.Fatal("superseded connection confirmed telemetry")
	}
}
