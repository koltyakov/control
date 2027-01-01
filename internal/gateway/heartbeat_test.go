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
	t.Parallel()
	g, server := installationFixture(t)
	user, admin := createTestUser(t, server, "heartbeat-user")
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	// Expiry takes 15 seconds. The rest is room for a busy runner.
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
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
	case <-time.After(gatewayHeartbeatTimeout / 2): // Well before the pong is overdue.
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

// heartbeatWriter runs the gateway's writer in a synctest bubble. The endpoint
// receives packets while read returns true and does not answer by itself. A
// packet it does not receive blocks the writer. ended receives the time after
// which the writer gave the endpoint up.
func heartbeatWriter(t *testing.T, read func(received int) bool) (c *connection, ended <-chan time.Duration) {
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
		for received := 0; read(received); received++ {
			if _, _, err := endpoint.Read(context.Background()); err != nil {
				return
			}
		}
	}()
	c = &connection{ws: <-accepted, heartbeat: true, pong: make(chan string, 1), probe: make(chan struct{}, 1), out: make(chan *protocol.Packet, 1)}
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

func readAll(int) bool { return true }

// dropped checks when the writer gave the endpoint up.
func dropped(t *testing.T, ended <-chan time.Duration, want time.Duration) {
	t.Helper()
	if at := <-ended; at < want || at > want+100*time.Millisecond {
		t.Fatalf("the connection was dropped after %v, want %v", at, want)
	}
}

func notDropped(t *testing.T, ended <-chan time.Duration) {
	t.Helper()
	select {
	case at := <-ended:
		t.Fatalf("the connection was dropped after %v", at)
	default:
	}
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
				c, ended := heartbeatWriter(t, readAll)
				packetsUntil(c, active)
				notDropped(t, ended)
				// The first challenge is due after 5 seconds.
				dropped(t, ended, max(gatewayHeartbeatInterval, active)+gatewayHeartbeatTimeout)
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
				c, ended := heartbeatWriter(t, readAll)
				time.AfterFunc(test.probe, c.requestProbe)
				go packetsUntil(c, time.Minute)
				dropped(t, ended, test.want)
				time.Sleep(time.Minute) // Lets packetsUntil finish.
			})
		})
	}
	// A connection that answers keeps its registration, and later checks are ordinary.
	synctest.Test(t, func(t *testing.T) {
		c, ended := heartbeatWriter(t, readAll)
		time.AfterFunc(2*time.Second, c.requestProbe)
		time.AfterFunc(3*time.Second, func() { c.echoed(*c.challenge.Load()) })
		packetsUntil(c, time.Minute)
		notDropped(t, ended)
	})
}

// A slow endpoint can take longer than the timeout to make room in the socket.
// Only one that also sends nothing is dropped, or one that never reads.
func TestPacketsExtendABlockedWrite(t *testing.T) {
	for active, want := range map[time.Duration]time.Duration{
		0:                gatewayWriteTimeout,
		5 * time.Second:  15 * time.Second,
		30 * time.Second: 40 * time.Second,
		2 * time.Minute:  gatewayWriteMaximum,
	} {
		t.Run(active.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, ended := heartbeatWriter(t, func(int) bool { return false })
				c.out <- &protocol.Packet{Kind: "data"}
				go packetsUntil(c, active)
				dropped(t, ended, want)
				time.Sleep(active) // Lets packetsUntil finish.
			})
		})
	}
	// The connection continues once the endpoint reads again.
	synctest.Test(t, func(t *testing.T) {
		resume := make(chan struct{})
		c, ended := heartbeatWriter(t, func(int) bool { <-resume; return true })
		c.out <- &protocol.Packet{Kind: "data"}
		time.AfterFunc(40*time.Second, func() { close(resume) })
		packetsUntil(c, 2*time.Minute)
		notDropped(t, ended)
	})
}

// A blocked write must not hold up a reconnecting identity, even while packets
// arrive from the old connection.
func TestReconnectCheckEndsABlockedWrite(t *testing.T) {
	for name, test := range map[string]struct {
		read              int // Packets the endpoint reads before it stops.
		data, probe, echo time.Duration
		want              time.Duration
	}{
		"blocked for longer than a check":     {data: 0, probe: 30 * time.Second, want: 30 * time.Second},
		"blocked for as long as a check":      {data: 0, probe: 3 * time.Second, want: 3 * time.Second},
		"just blocked":                        {data: 0, probe: time.Second, want: 3 * time.Second},
		"blocked during the check":            {read: 1, probe: 2 * time.Second, data: 4 * time.Second, want: 5 * time.Second},
		"blocked after an answered check":     {read: 1, probe: 2 * time.Second, echo: 3 * time.Second, data: 4 * time.Second, want: 64 * time.Second},
		"answered while the write is blocked": {read: 1, probe: 2 * time.Second, data: 3 * time.Second, echo: 4 * time.Second, want: 63 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, ended := heartbeatWriter(t, func(received int) bool { return received < test.read })
				time.AfterFunc(test.data, func() { c.out <- &protocol.Packet{Kind: "data"} })
				time.AfterFunc(test.probe, c.requestProbe)
				if test.echo > 0 {
					time.AfterFunc(test.echo, func() { c.echoed(*c.challenge.Load()) })
				}
				go packetsUntil(c, 2*time.Minute)
				dropped(t, ended, test.want)
				time.Sleep(2 * time.Minute) // Lets packetsUntil finish.
			})
		})
	}
}

// An echo that arrived during a write, before the request, does not answer it.
func TestReconnectCheckIgnoresAnEarlierEcho(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ended := heartbeatWriter(t, func(received int) bool {
			if received == 1 {
				time.Sleep(3500 * time.Millisecond)
			}
			return received < 2
		})
		time.AfterFunc(time.Second, c.requestProbe)
		time.AfterFunc(2*time.Second, func() { c.out <- &protocol.Packet{Kind: "data"} })
		time.AfterFunc(3*time.Second, func() { c.echoed(*c.challenge.Load()) })
		time.AfterFunc(4*time.Second, c.requestProbe)
		go packetsUntil(c, 2*time.Minute)
		// The write ends after 4.5 seconds, and a new challenge gets 3 more.
		dropped(t, ended, 7500*time.Millisecond)
		time.Sleep(2 * time.Minute) // Lets packetsUntil finish.
	})
}

// The same through real sockets. The old connection still sends, as packets do
// that were on their way when a machine moved to another network.
func TestReconnectReplacesAConnectionWithABlockedWrite(t *testing.T) {
	g, server := installationFixture(t)
	user, key := createTestUser(t, server, "blocked-write-user")
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	old := rawPeer(t, server.URL, key.Key, "worker", user.ID, id)
	if old == nil {
		t.Fatal("registration failed")
	}
	go func() {
		packet, _ := proto.Marshal(&protocol.Packet{Kind: "data", To: "nobody", Session: strings.Repeat("1", 32)})
		for old.Write(context.Background(), websocket.MessageBinary, packet) == nil {
			time.Sleep(50 * time.Millisecond)
		}
	}()
	g.mu.Lock()
	c := g.peers[id.ID]
	g.mu.Unlock()
	blocked := func() time.Duration {
		c.writing.mu.Lock()
		defer c.writing.mu.Unlock()
		if c.writing.cancel == nil {
			return 0
		}
		return time.Since(c.writing.started)
	}
	// The endpoint does not read, so this fills the socket and then the queue.
	for limit := time.Now().Add(20 * time.Second); blocked() < gatewayProbeTimeout+500*time.Millisecond; {
		if time.Now().After(limit) {
			t.Fatal("the write did not block")
		}
		if !c.enqueue(&protocol.Packet{Kind: "data", From: "peer", Session: strings.Repeat("2", 32), Data: make([]byte, 32<<10)}) {
			time.Sleep(50 * time.Millisecond)
		}
	}
	began := time.Now()
	if rawPeer(t, server.URL, key.Key, "worker", user.ID, id) != nil {
		t.Fatal("the registered connection was replaced without a check")
	}
	waitSessionClosed(t, g, id.ID)
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("the blocked write held up the reconnect for %v", took)
	}
	if rawPeer(t, server.URL, key.Key, "worker", user.ID, id) == nil {
		t.Fatal("the identity could not reconnect")
	}
}

// Almost every moment of a transfer to a slow endpoint falls into some write. A
// duplicate connection attempt must not end a live one for that.
func TestReconnectCheckKeepsABusyConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ended := heartbeatWriter(t, func(int) bool { time.Sleep(900 * time.Millisecond); return true })
		stop := time.Now().Add(time.Minute)
		go func() {
			for time.Now().Before(stop) {
				select {
				case c.out <- &protocol.Packet{Kind: "data"}:
				case <-time.After(5 * time.Second): // The writer ended.
					return
				}
			}
		}()
		var answered *string
		for time.Now().Before(stop) {
			time.Sleep(700 * time.Millisecond)
			c.requestProbe()
			if nonce := c.challenge.Load(); nonce != nil && nonce != answered {
				answered = nonce
				time.AfterFunc(2*time.Second, func() { c.echoed(*nonce) })
			}
		}
		notDropped(t, ended)
		time.Sleep(10 * time.Second) // Lets the sender finish.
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
