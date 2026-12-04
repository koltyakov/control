package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
)

type receivedHint struct {
	source string
	hint   model.EventHint
}

// eventHintPeer starts a peer whose handler reports every hint it receives.
func eventHintPeer(t *testing.T, ctx context.Context, url, token, name string, client, optIn bool) (*Peer, chan receivedHint) {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if client {
		name = "cli-" + id.ID[:16]
	}
	p := New(Config{Gateway: url, Token: token, Client: client, EventHints: optIn, Identity: id, RelayOnly: true, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}}, nil)
	p.networkSnapshot = func() (string, error) { return "unchanged", nil }
	hints := make(chan receivedHint, 16)
	p.SetEventHintHandler(func(source string, hint model.EventHint) { hints <- receivedHint{source, hint} })
	t.Cleanup(func() { _ = p.Close() })
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return p, hints
}

// helloGateway runs a real gateway behind a WebSocket proxy that records each
// registration as sent, and can withhold the eventHints capability.
type helloGateway struct {
	url       string
	supported atomic.Bool
	hellos    chan []byte
	handler   http.Handler
	superuser string
}

func newHelloGateway(t *testing.T, token string) *helloGateway {
	t.Helper()
	h := &helloGateway{hellos: make(chan []byte, 16), superuser: "superuser-" + token}
	h.supported.Store(true)
	g, err := gateway.New(t.TempDir(), token, gateway.Options{SuperuserKey: h.superuser})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	h.handler = g.Handler()
	upstream := httptest.NewServer(h.handler)
	t.Cleanup(upstream.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth":
			record := httptest.NewRecorder()
			h.handler.ServeHTTP(record, r)
			var auth map[string]any
			if err := json.Unmarshal(record.Body.Bytes(), &auth); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if !h.supported.Load() {
				delete(auth, "eventHints")
			}
			_, _ = w.Write(model.JSON(auth))
		case "/v1/connect", "/v1/client/connect":
			h.proxy(w, r, upstream.URL)
		default:
			h.handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	h.url = server.URL
	return h
}

func (h *helloGateway) proxy(w http.ResponseWriter, r *http.Request, upstream string) {
	peer, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = peer.CloseNow() }()
	gw, _, err := websocket.Dial(r.Context(), "ws"+strings.TrimPrefix(upstream, "http")+r.URL.Path, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": r.Header["Authorization"]}})
	if err != nil {
		return
	}
	defer func() { _ = gw.CloseNow() }()
	peer.SetReadLimit(1 << 20)
	gw.SetReadLimit(1 << 20)
	forward := func(dst, src *websocket.Conn) bool {
		kind, data, err := src.Read(r.Context())
		return err == nil && dst.Write(r.Context(), kind, data) == nil
	}
	if !forward(peer, gw) { // The gateway's challenge.
		return
	}
	kind, hello, err := peer.Read(r.Context())
	if err != nil {
		return
	}
	h.hellos <- hello
	if gw.Write(r.Context(), kind, hello) != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = peer.CloseNow() }()
		for forward(peer, gw) {
		}
	}()
	for forward(gw, peer) {
	}
	_ = gw.CloseNow()
	<-done
}

// expectHello checks the next recorded registration. An older gateway rebuilds
// the proof without the opt-in, so the field must be absent, not false.
func (h *helloGateway) expectHello(t *testing.T, ctx context.Context, name string, optIn bool) {
	t.Helper()
	var data []byte
	select {
	case data = <-h.hellos:
	case <-ctx.Done():
		t.Fatal(name, "sent no registration")
	}
	var hello map[string]json.RawMessage
	if err := json.Unmarshal(data, &hello); err != nil {
		t.Fatal(err)
	}
	value, present := hello["eventHints"]
	if present != optIn || (optIn && string(value) != "true") {
		t.Fatalf("%s registered with eventHints %q, present %v; want opt-in %v", name, value, present, optIn)
	}
}

// accepted returns how many hints the gateway accepted from nodes.
func (h *helloGateway) accepted(t *testing.T) int64 {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/v1/admin/metrics", nil)
	r.Header.Set("Authorization", "Bearer "+h.superuser)
	record := httptest.NewRecorder()
	h.handler.ServeHTTP(record, r)
	var metrics gateway.GatewayMetrics
	if err := json.Unmarshal(record.Body.Bytes(), &metrics); err != nil || record.Code != http.StatusOK {
		t.Fatal("read gateway metrics", record.Code, err)
	}
	return metrics.EventHints
}

func TestEventHintsReachNodesAndOptedInClients(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const token = "event-hint-fixture-token-1234567890"
	h := newHelloGateway(t, token)
	source, _ := eventHintPeer(t, ctx, h.url, token, "source", false, false)
	h.expectHello(t, ctx, "node", true)
	_, nodeHints := eventHintPeer(t, ctx, h.url, token, "consumer", false, false)
	h.expectHello(t, ctx, "node", true)
	follower, followHints := eventHintPeer(t, ctx, h.url, token, "", true, true)
	h.expectHello(t, ctx, "following client", true)
	// The gateway tests cover that a peer without the opt-in receives nothing.
	_, _ = eventHintPeer(t, ctx, h.url, token, "", true, false)
	h.expectHello(t, ctx, "command client", false)
	if !source.EventHints() || !follower.EventHints() {
		t.Fatal("gateway support not recorded")
	}
	expect := func(name string, hints chan receivedHint, want model.EventHint) {
		t.Helper()
		select {
		case got := <-hints:
			if got.source != source.IdentityID() || string(model.JSON(got.hint)) != string(model.JSON(want)) {
				t.Fatalf("%s received %+v", name, got)
			}
		case <-ctx.Done():
			t.Fatal(name, "received no hint")
		}
	}
	// A client's announcement is dropped locally: sending it would cost the
	// client its gateway connection.
	if err := follower.AnnounceEvents(ctx, model.EventHint{Epoch: "forged", Seq: 9}); err != nil {
		t.Fatal("client announcement is not a no-op:", err)
	}
	for seq := range uint64(2) {
		hint := model.EventHint{Epoch: "epoch", Seq: seq + 1, Types: []string{"vpn.up"}}
		if err := source.AnnounceEvents(ctx, hint); err != nil {
			t.Fatal(err)
		}
		expect("node", nodeHints, hint)
		expect("following client", followHints, hint)
	}
	if follower.GatewaySession() != 1 || source.GatewaySession() != 1 {
		t.Fatal("a hint cost a peer its gateway connection")
	}
}

func TestAnnounceEventsNeedsGatewaySupport(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const token = "event-hint-legacy-token-1234567890"
	h := newHelloGateway(t, token)
	p, _ := eventHintPeer(t, ctx, h.url, token, "source", false, false)
	h.expectHello(t, ctx, "node", true)
	<-p.GatewayConnected()
	select {
	case <-p.EventsConnected():
	default:
		t.Fatal("GatewayConnected consumed the event consumer's signal")
	}
	hint := model.EventHint{Epoch: "epoch", Seq: 1}
	if err := p.AnnounceEvents(ctx, hint); err != nil {
		t.Fatal(err)
	}
	waitFor(t, ctx, func() bool { return h.accepted(t) == 1 })
	// Reconnect to a gateway that no longer advertises hints.
	h.supported.Store(false)
	p.mu.Lock()
	ws := p.ws
	p.mu.Unlock()
	_ = ws.CloseNow()
	select {
	case <-p.EventsConnected():
	case <-ctx.Done():
		t.Fatal("reconnect was not signalled")
	}
	h.expectHello(t, ctx, "node on an older gateway", false)
	if p.EventHints() {
		t.Fatal("stale gateway support after reconnect")
	}
	if err := p.AnnounceEvents(ctx, hint); err != nil {
		t.Fatal("announcement without support is not a no-op:", err)
	}
	// The generic send has no support check, so it must refuse the kind.
	if err := p.SendControl(ctx, model.EventHintKind, model.JSON(hint)); err == nil {
		t.Fatal("SendControl bypassed the gateway support check")
	}
	// The gateway closes on this malformed report only after reading everything
	// sent before it, so the next connection proves no hint was in flight.
	if err := p.SendControl(ctx, "node.health", []byte("{")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.EventsConnected():
	case <-ctx.Done():
		t.Fatal("second reconnect was not signalled")
	}
	h.expectHello(t, ctx, "node on an older gateway", false)
	if got := h.accepted(t); got != 1 {
		t.Fatal("sent a hint to a gateway that did not advertise support")
	}
	_, _ = eventHintPeer(t, ctx, h.url, token, "", true, true)
	h.expectHello(t, ctx, "following client on an older gateway", false)
}

const eventHintSource = "0b5621ebc737bda02bf2f4a4178d188d063774f75bdbcdf3d09b076668947cad"

// eventHintReceiver returns a peer that can run handlers without a gateway.
func eventHintReceiver(t *testing.T) *Peer {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	p := New(Config{Identity: id, Node: model.Node{ID: id.ID, Name: "receiver", PublicKey: id.Public}}, nil)
	p.ctx, p.cancel = context.WithCancel(t.Context())
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestReceiveEventHintValidation(t *testing.T) {
	t.Parallel()
	p := eventHintReceiver(t)
	valid := model.JSON(model.EventHint{Epoch: "epoch", Seq: 4})
	// Without a handler a hint is ignored.
	p.receive(&protocol.Packet{Kind: model.EventHintKind, From: eventHintSource, Data: valid})
	hints := make(chan receivedHint, 16) // More than this test can deliver.
	p.SetEventHintHandler(func(source string, hint model.EventHint) { hints <- receivedHint{source, hint} })
	for name, msg := range map[string]*protocol.Packet{
		"gateway sender": {From: update.GatewaySender, Data: valid},
		"own hint":       {From: p.IdentityID(), Data: valid},
		"no sender":      {Data: valid},
		"oversized":      {From: eventHintSource, Data: append(append([]byte{}, valid...), strings.Repeat(" ", model.MaxEventHintBytes)...)},
		"invalid JSON":   {From: eventHintSource, Data: []byte(`{"epoch":`)},
		"no epoch":       {From: eventHintSource, Data: []byte(`{"seq":1}`)},
		"no seq":         {From: eventHintSource, Data: []byte(`{"epoch":"epoch"}`)},
		"type pattern":   {From: eventHintSource, Data: []byte(`{"epoch":"epoch","seq":1,"types":["vpn.*"]}`)},
	} {
		msg.Kind = model.EventHintKind
		p.receive(msg)
		p.wg.Wait()
		if len(hints) != 0 {
			t.Errorf("%s reached the handler: %+v", name, <-hints)
		}
	}
	p.receive(&protocol.Packet{Kind: model.EventHintKind, From: eventHintSource, Data: valid})
	p.wg.Wait()
	if len(hints) != 1 {
		t.Fatal("valid hint did not reach the handler")
	}
	if got := <-hints; got.source != eventHintSource || got.hint.Epoch != "epoch" || got.hint.Seq != 4 || got.hint.Types != nil {
		t.Fatalf("handler received %+v", got)
	}
	if gatewayOnlyKind(model.EventHintKind) {
		t.Fatal("event hints come from nodes, not the gateway")
	}
}

// Handlers that do not return occupy their own slots only, and receive keeps
// returning to the gateway reader.
func TestReceiveEventHintSaturation(t *testing.T) {
	t.Parallel()
	p := eventHintReceiver(t)
	blocked := make(chan struct{})
	release := sync.OnceFunc(func() { close(blocked) })
	defer release() // Before Close waits for the handlers, also on failure.
	var ran atomic.Int32
	p.SetEventHintHandler(func(string, model.EventHint) { ran.Add(1); <-blocked })
	slots := cap(p.eventHintSlots)
	for range 2 * slots {
		p.receive(&protocol.Packet{Kind: model.EventHintKind, From: eventHintSource, Data: model.JSON(model.EventHint{Epoch: "epoch", Seq: 4})})
	}
	if len(p.eventHintSlots) != slots || len(p.controlSlots) != 0 {
		t.Fatal("hint handlers are not bounded in their own slots", len(p.eventHintSlots), len(p.controlSlots))
	}
	release()
	p.wg.Wait()
	if int(ran.Load()) != slots || len(p.eventHintSlots) != 0 {
		t.Fatalf("%d handlers ran with %d slots still held, want %d and 0", ran.Load(), len(p.eventHintSlots), slots)
	}
}
