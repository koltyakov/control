package gateway

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/consoleevents"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"google.golang.org/protobuf/proto"
)

// consoleEventNode registers a machine that answers browser reads.
func consoleEventNode(t *testing.T, base, token, name string, supported bool) (*identity.Identity, *websocket.Conn) {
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
	hello := Hello{Version: model.Version, NodeBytes: model.JSON(model.Node{ID: id.ID, PublicKey: id.Public, Name: name, ConsoleEvents: supported})}
	hello.Signature = ed25519.Sign(id.Private, hello.Message(challenge))
	if err := ws.Write(ctx, websocket.MessageBinary, model.JSON(hello)); err != nil {
		t.Fatal(err)
	}
	if _, ready, err := ws.Read(ctx); err != nil || string(ready) != "ready" {
		t.Fatal("registration failed", string(ready), err)
	}
	return id, ws
}

type consoleRead struct {
	private *ecdh.PrivateKey
	request consoleevents.Request
}

func newConsoleRead(t *testing.T) consoleRead {
	t.Helper()
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return consoleRead{private, consoleevents.Request{ID: identity.NewID(), Key: private.PublicKey().Bytes(), Query: consoleevents.Query{Before: "epoch:9", Limit: 20}}}
}

func (c consoleRead) path(node string) string {
	q := url.Values{"id": {c.request.ID}, "key": {base64.RawURLEncoding.EncodeToString(c.request.Key)}, "limit": {strconv.Itoa(c.request.Limit)}, "before": {c.request.Before}}
	return "/console/api/fleet/nodes/" + node + "/events?" + q.Encode()
}

// nextConsoleRequest skips other gateway packets.
func nextConsoleRequest(ctx context.Context, ws *websocket.Conn) (consoleevents.Request, bool) {
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return consoleevents.Request{}, false
		}
		var p protocol.Packet
		var q consoleevents.Request
		if proto.Unmarshal(data, &p) == nil && p.Kind == consoleevents.RequestKind {
			return q, consoleevents.Decode(p.Data, consoleevents.MaxRequestBytes, &q)
		}
	}
}

func consolePosition(t *testing.T, b testBrowser, id string) *model.ConsoleEventPosition {
	t.Helper()
	data, _ := b.request(t, "GET", "/console/api/status", nil, 200)
	var snapshot model.PoolActivitySnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	for _, n := range snapshot.Nodes {
		if n.ID == id {
			return n.ConsoleEvents
		}
	}
	t.Fatal("machine is missing from the snapshot")
	return nil
}

// The gateway relays a read for the signed-in owner of the machine and returns
// what only that browser can open.
func TestConsoleEventReadIsRelayedSealed(t *testing.T) {
	g, server := installationFixture(t)
	_, alice := createTestUser(t, server, "alice")
	_, bob := createTestUser(t, server, "bob")
	provisionBrowser(t, alice, "")
	provisionBrowser(t, bob, "")
	owner, foreign := browserLogin(t, server.URL, "alice", browserPassword), browserLogin(t, server.URL, "bob", browserPassword)
	id, ws := consoleEventNode(t, server.URL, alice.Key, "source", true)
	old, _ := consoleEventNode(t, server.URL, alice.Key, "old", false)
	page := consoleevents.Page{Events: []model.Event{{Seq: 8, ID: "e", Type: "vpn.down", Data: json.RawMessage(`{"title":"private title"}`)}}, Epoch: "epoch", Head: 9}
	refusal := make(chan string, 1)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			q, ok := nextConsoleRequest(ctx, ws)
			if !ok {
				return
			}
			reply := consoleevents.Reply{ID: q.ID}
			select {
			case reply.Error = <-refusal:
			default:
				var err error
				if reply.Sealed, err = consoleevents.Seal(id.ID, q, page); err != nil || !q.Valid(time.Now()) {
					t.Error("invalid relayed request", q, err)
				}
			}
			data, _ := proto.Marshal(&protocol.Packet{Kind: consoleevents.ResultKind, Data: model.JSON(reply)})
			if ws.Write(ctx, websocket.MessageBinary, data) != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })

	read := newConsoleRead(t)
	data, headers := owner.request(t, "GET", read.path(id.ID), nil, 200)
	var sealed consoleevents.Sealed
	if err := json.Unmarshal(data, &sealed); err != nil || bytes.Contains(data, []byte("private")) || bytes.Contains(data, []byte("vpn")) || headers.Get("Cache-Control") != "no-store" {
		t.Fatal("readable or cacheable reply", string(data), err)
	}
	if opened, err := consoleevents.Open(read.private, id.ID, read.request, sealed); err != nil || string(model.JSON(opened)) != string(model.JSON(page)) {
		t.Fatal("browser cannot open its page", opened, err)
	}
	for reason, status := range map[string]int{consoleevents.RefusedDenied: 403, consoleevents.RefusedNotShared: 409, consoleevents.RefusedBusy: 503, consoleevents.RefusedInvalid: 502} {
		refusal <- reason
		owner.request(t, "GET", newConsoleRead(t).path(id.ID), nil, status)
	}

	foreign.request(t, "GET", newConsoleRead(t).path(id.ID), nil, 404)
	owner.request(t, "GET", newConsoleRead(t).path(old.ID), nil, 409)
	(testBrowser{URL: server.URL}).request(t, "GET", newConsoleRead(t).path(id.ID), nil, 401)
	owner.request(t, "POST", newConsoleRead(t).path(id.ID), nil, 405)
	for name, change := range map[string]func(*consoleRead){
		"key": func(c *consoleRead) { c.request.Key = []byte("short") }, "id": func(c *consoleRead) { c.request.ID = "x" },
		"limit": func(c *consoleRead) { c.request.Limit = 51 }, "before": func(c *consoleRead) { c.request.Before = "x" },
	} {
		bad := newConsoleRead(t)
		change(&bad)
		if body, _ := owner.request(t, "GET", bad.path(id.ID), nil, 400); !strings.Contains(string(body), "invalid event read") {
			t.Error(name, string(body))
		}
	}
	// No bearer key reads events through the gateway, at either address.
	for _, path := range []string{newConsoleRead(t).path(id.ID), strings.Replace(newConsoleRead(t).path(id.ID), "/console/api/", "/v1/", 1)} {
		r, _ := http.NewRequest("GET", server.URL+path, nil)
		r.Header.Set("Authorization", "Bearer "+alice.Key)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode == 200 {
			t.Error("account key read events through", path)
		}
	}
	g.mu.Lock()
	n := g.nodes[id.ID]
	n.Disabled = true
	g.nodes[id.ID] = n
	g.mu.Unlock()
	owner.request(t, "GET", newConsoleRead(t).path(id.ID), nil, 409)
	if m := g.metricsSnapshot(); m.ConsoleEventReads != 5 {
		t.Fatal("relayed reads", m.ConsoleEventReads)
	}
	if audit := readAudit(t, alice, ""); bytes.Contains(model.JSON(audit), []byte("events")) {
		t.Fatal("reads entered the audit log")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.consoleReads) != 0 {
		t.Fatal("finished reads are kept", g.consoleReads)
	}
}

func TestConsoleEventReadLimitsAndForgedReplies(t *testing.T) {
	g, server := installationFixture(t)
	_, alice := createTestUser(t, server, "alice")
	provisionBrowser(t, alice, "")
	owner := browserLogin(t, server.URL, "alice", browserPassword)
	id, _ := consoleEventNode(t, server.URL, alice.Key, "source", true)
	g.mu.Lock()
	n, peer := g.nodes[id.ID], g.peers[id.ID]
	pending := pendingConsoleRead{node: n.ID, user: n.UserID, peer: peer, reply: make(chan consoleevents.Reply, 1)}
	fill := func(count int, node, user string) {
		g.consoleReads = map[string]pendingConsoleRead{}
		for range count {
			g.consoleReads[identity.NewID()] = pendingConsoleRead{node: node, user: user}
		}
	}
	g.mu.Unlock()
	for name, tc := range map[string]struct {
		count      int
		node, user string
	}{"node": {consoleevents.MaxNodeReads, n.ID, n.UserID}, "fleet": {consoleReadsPerFleet, "other", n.UserID}, "gateway": {consoleReadsTotal, "other", "other"}} {
		g.mu.Lock()
		fill(tc.count, tc.node, tc.user)
		g.mu.Unlock()
		if body, _ := owner.request(t, "GET", newConsoleRead(t).path(id.ID), nil, 429); len(body) == 0 {
			t.Error(name)
		}
	}
	read := newConsoleRead(t)
	g.mu.Lock()
	g.consoleReads = map[string]pendingConsoleRead{read.request.ID: pending}
	g.mu.Unlock()
	owner.request(t, "GET", read.path(id.ID), nil, 429) // The ID is in use.
	sealed, err := consoleevents.Seal(id.ID, read.request, consoleevents.Page{Epoch: "epoch"})
	if err != nil {
		t.Fatal(err)
	}
	valid := model.JSON(consoleevents.Reply{ID: read.request.ID, Sealed: sealed})
	unsupported := n
	unsupported.ConsoleEvents = false
	if g.receiveConsoleEvents(model.Node{ID: "forged", ConsoleEvents: true}, peer, valid) || g.receiveConsoleEvents(n, &connection{}, valid) || g.receiveConsoleEvents(unsupported, peer, valid) ||
		g.receiveConsoleEvents(n, peer, model.JSON(consoleevents.Reply{ID: read.request.ID, Error: "private diagnostic"})) || len(pending.reply) != 0 {
		t.Fatal("forged reply or arbitrary diagnostic accepted")
	}
	for range 2 {
		if !g.receiveConsoleEvents(n, peer, valid) || len(pending.reply) != 1 {
			t.Fatal("reply or its repetition closed the connection")
		}
	}
	if !g.receiveConsoleEvents(n, peer, model.JSON(consoleevents.Reply{ID: identity.NewID(), Error: consoleevents.RefusedBusy})) {
		t.Fatal("late reply closed the connection")
	}
}

// A position belongs to a connection and to the owner of the machine.
func TestConsoleEventPositions(t *testing.T) {
	g, server := installationFixture(t)
	_, alice := createTestUser(t, server, "alice")
	provisionBrowser(t, alice, "")
	owner := browserLogin(t, server.URL, "alice", browserPassword)
	var auth struct {
		ConsoleEvents bool `json:"consoleEvents"`
	}
	if err := alice.JSON(t.Context(), http.MethodGet, "/v1/auth", nil, &auth); err != nil || !auth.ConsoleEvents {
		t.Fatal("gateway does not advertise console events", err)
	}
	id, ws := consoleEventNode(t, server.URL, alice.Key, "source", true)
	_, peer := eventHintNode(t, server.URL, alice.Key, "peer")
	until := func(what string, check func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !check(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}
	send := func(position model.ConsoleEventPosition) {
		sendEventPacket(t, ws, &protocol.Packet{Kind: consoleevents.PositionKind, Data: model.JSON(position)})
	}
	if consolePosition(t, owner, id.ID) != nil {
		t.Fatal("position without a report")
	}
	at := model.ConsoleEventPosition{Epoch: "epoch", Seq: 4}
	send(at)
	until("position is not shown", func() bool { p := consolePosition(t, owner, id.ID); return p != nil && *p == at })
	// Other publications of the same machine keep it, and it is not part of the
	// directory that peers read.
	g.mu.Lock()
	g.publishObservations(id.ID)
	g.mu.Unlock()
	if p := consolePosition(t, owner, id.ID); p == nil || *p != at {
		t.Fatal("publishing the machine lost its position", p)
	}
	var directory json.RawMessage
	if err := alice.JSON(t.Context(), http.MethodGet, "/v1/nodes", nil, &directory); err != nil || strings.Contains(string(directory), `"seq"`) {
		t.Fatal("position in the directory", err)
	}
	// Common keys see machines, not what their owner may read about them.
	var created struct {
		Token string `json:"token"`
	}
	if err := alice.JSON(t.Context(), http.MethodPost, "/v1/fleet/keys", map[string]string{"name": "worker"}, &created); err != nil {
		t.Fatal(err)
	}
	var snapshot json.RawMessage
	if err := (testAdmin{URL: server.URL, Key: created.Token}).JSON(t.Context(), http.MethodGet, "/v1/status", nil, &snapshot); err != nil || strings.Contains(string(snapshot), "consoleEvents\":{") {
		t.Fatal("common key sees a position", err)
	}
	send(model.ConsoleEventPosition{})
	until("withdrawn position is still shown", func() bool { return consolePosition(t, owner, id.ID) == nil })
	// No other machine hears of any of this.
	sendEventPacket(t, ws, &protocol.Packet{Kind: "open", To: peerID(t, g, "peer"), Session: "marker"})
	if p := nextEventPacket(t, peer); p.Kind != "open" {
		t.Fatal("position reached another machine", p)
	}
	for seq := range uint64(3 * eventHintBurst) {
		send(model.ConsoleEventPosition{Epoch: "epoch", Seq: seq + 1})
	}
	until("rate limit", func() bool { return g.metricsSnapshot().ConsolePositionsDropped > 0 })
	until("position after a burst", func() bool { return consolePosition(t, owner, id.ID) != nil })
	_ = ws.Close(websocket.StatusNormalClosure, "")
	until("position outlives its connection", func() bool { return consolePosition(t, owner, id.ID) == nil })
}

func peerID(t *testing.T, g *Gateway, name string) string {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, n := range g.nodes {
		if n.Name == name {
			return id
		}
	}
	t.Fatal("no machine", name)
	return ""
}

func TestConsoleEventProtocolViolationsCloseTheSender(t *testing.T) {
	_, server := installationFixture(t)
	_, alice := createTestUser(t, server, "alice")
	for name, tc := range map[string]struct {
		supported bool
		packet    *protocol.Packet
	}{
		"position without support": {false, &protocol.Packet{Kind: consoleevents.PositionKind, Data: []byte(`{}`)}},
		"result without support":   {false, &protocol.Packet{Kind: consoleevents.ResultKind, Data: model.JSON(consoleevents.Reply{ID: identity.NewID(), Error: consoleevents.RefusedBusy})}},
		"position with content":    {true, &protocol.Packet{Kind: consoleevents.PositionKind, Data: []byte(`{"epoch":"e","seq":1,"title":"x"}`)}},
		"invalid epoch":            {true, &protocol.Packet{Kind: consoleevents.PositionKind, Data: []byte(`{"epoch":"a b","seq":1}`)}},
		"large position":           {true, &protocol.Packet{Kind: consoleevents.PositionKind, Data: []byte(`{}` + strings.Repeat(" ", consoleevents.MaxPositionBytes))}},
		"readable result":          {true, &protocol.Packet{Kind: consoleevents.ResultKind, Data: []byte(`{"id":"` + identity.NewID() + `","events":[]}`)}},
	} {
		_, ws := consoleEventNode(t, server.URL, alice.Key, strings.ReplaceAll(name, " ", "-"), tc.supported)
		sendEventPacket(t, ws, tc.packet)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		for {
			if _, _, err := ws.Read(ctx); err != nil {
				if ctx.Err() != nil {
					t.Error(name, "kept its connection")
				}
				break
			}
		}
		cancel()
	}
}
