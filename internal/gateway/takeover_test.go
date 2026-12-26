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
	"google.golang.org/protobuf/proto"
)

// login registers a machine as one attempt of a running peer. It returns nil if
// the gateway refuses. tamper changes the login after it was signed.
func login(t *testing.T, serverURL, token string, id *identity.Identity, instance string, attempt uint64, tamper func(*Hello)) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, serverURL+"/v1/connect", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	_, challenge, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := Hello{Version: model.Version, Node: model.Node{ID: id.ID, PublicKey: id.Public, Name: "worker"}, GatewayHeartbeat: true, Instance: instance, Attempt: attempt}
	hello.Signature = ed25519.Sign(id.Private, hello.Message(challenge))
	if tamper != nil {
		tamper(&hello)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, model.JSON(hello)); err != nil {
		t.Fatal(err)
	}
	if _, ready, err := ws.Read(ctx); err != nil || string(ready) != "ready" {
		_ = ws.CloseNow()
		return nil
	}
	return ws
}

// serveEchoes answers heartbeats until the connection ends.
func serveEchoes(ws *websocket.Conn) <-chan struct{} {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for {
			_, data, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			var packet protocol.Packet
			if proto.Unmarshal(data, &packet) == nil && packet.Kind == "gateway.ping" {
				echo, _ := proto.Marshal(&protocol.Packet{Kind: "gateway.pong", Session: packet.Session})
				_ = ws.Write(context.Background(), websocket.MessageBinary, echo)
			}
		}
	}()
	return ended
}

func takeoverFixture(t *testing.T) (g *Gateway, serverURL, token string, id *identity.Identity) {
	t.Helper()
	g, server := installationFixture(t)
	_, key := createTestUser(t, server, "takeover-user")
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return g, server.URL, key.Key, id
}

// A machine that moved to another network has given its old connection up. It
// must not wait for a check, even while a write to the old one is in progress.
func TestALaterLoginOfTheSamePeerReplacesItsConnection(t *testing.T) {
	g, server, token, id := takeoverFixture(t)
	instance := identity.NewID()
	// This endpoint reads nothing, so a write to it blocks.
	if login(t, server, token, id, instance, 1, nil) == nil {
		t.Fatal("registration failed")
	}
	g.mu.Lock()
	c := g.peers[id.ID]
	g.mu.Unlock()
	writing := func() bool {
		c.writing.mu.Lock()
		defer c.writing.mu.Unlock()
		return c.writing.cancel != nil && time.Since(c.writing.started) > 200*time.Millisecond
	}
	for limit := time.Now().Add(20 * time.Second); !writing(); {
		if time.Now().After(limit) {
			t.Fatal("the write did not block")
		}
		if !c.enqueue(&protocol.Packet{Kind: "data", From: "peer", Session: strings.Repeat("2", 32), Data: make([]byte, 32<<10)}) {
			time.Sleep(20 * time.Millisecond)
		}
	}
	began := time.Now()
	replacement := login(t, server, token, id, instance, 2, nil)
	if replacement == nil {
		t.Fatal("the machine could not replace its own connection")
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("replacing the connection took %v", took)
	}
	serveEchoes(replacement)
	g.mu.Lock()
	current := g.peers[id.ID]
	g.mu.Unlock()
	if current == nil || current == c || current.attempt != 2 || g.route(id.ID, current.userID) != current {
		t.Fatal("the new connection is not the registered one")
	}
}

// Everything else must leave a live connection alone.
func TestOtherLoginsDoNotReplaceALiveConnection(t *testing.T) {
	g, server, token, id := takeoverFixture(t)
	instance := identity.NewID()
	live := login(t, server, token, id, instance, 5, nil)
	if live == nil {
		t.Fatal("registration failed")
	}
	ended := serveEchoes(live)
	for name, attempt := range map[string]func() *websocket.Conn{
		"copied identity":             func() *websocket.Conn { return login(t, server, token, id, identity.NewID(), 9, nil) },
		"older peer":                  func() *websocket.Conn { return login(t, server, token, id, "", 0, nil) },
		"attempt without an instance": func() *websocket.Conn { return login(t, server, token, id, "", 9, nil) },
		"login given up earlier":      func() *websocket.Conn { return login(t, server, token, id, instance, 4, nil) },
		"repeated login":              func() *websocket.Conn { return login(t, server, token, id, instance, 5, nil) },
		"malformed instance":          func() *websocket.Conn { return login(t, server, token, id, strings.Repeat("x", 32), 9, nil) },
		"unsigned attempt": func() *websocket.Conn {
			return login(t, server, token, id, instance, 4, func(h *Hello) { h.Attempt = 6 })
		},
		"unsigned instance": func() *websocket.Conn {
			return login(t, server, token, id, identity.NewID(), 6, func(h *Hello) { h.Instance = instance })
		},
	} {
		if attempt() != nil {
			t.Fatalf("%s: the login was accepted", name)
		}
	}
	select {
	case <-ended:
		t.Fatal("the live connection was ended")
	case <-time.After(gatewayProbeTimeout + time.Second): // A check that failed would have ended it.
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if c := g.peers[id.ID]; c == nil || c.attempt != 5 {
		t.Fatal("the live connection is no longer registered")
	}
}

func TestInstanceExtendsTheProofOnlyWhenPresent(t *testing.T) {
	challenge := []byte("challenge")
	h := Hello{Node: model.Node{ID: "node"}, GatewayHeartbeat: true}
	plain := string(h.Message(challenge))
	h.Attempt = 7
	if string(h.Message(challenge)) != plain {
		t.Fatal("the proof of a peer without an instance changed")
	}
	h.Instance = strings.Repeat("a", 32)
	seven := string(h.Message(challenge))
	h.Attempt = 8
	if seven == plain || string(h.Message(challenge)) == seven {
		t.Fatal("the proof does not cover the instance and the attempt")
	}
}

func TestReplacementStaysWithinTheUser(t *testing.T) {
	ended := false
	c := &connection{userID: "alice", instance: strings.Repeat("a", 32), attempt: 1, cancel: func() { ended = true }, gone: make(chan struct{})}
	close(c.gone)
	g := &Gateway{peers: map[string]*connection{"node": c}}
	later := Hello{Instance: c.instance, Attempt: 2}
	if g.retireReplaced(t.Context(), "node", "bob", later); ended {
		t.Fatal("another user's login ended the connection")
	}
	if g.retireReplaced(t.Context(), "node", "alice", later); !ended {
		t.Fatal("the connection was not ended")
	}
}
