package gateway

import (
	"context"
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/enrollment"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"google.golang.org/protobuf/proto"
)

func createTestUser(t *testing.T, server *httptest.Server, name string) (User, testAdmin) {
	t.Helper()
	var issued struct {
		User  User
		Token string
	}
	if err := (testAdmin{URL: server.URL, Key: superKey}).JSON(context.Background(), "POST", "/v1/admin/users", map[string]string{"name": name}, &issued); err != nil {
		t.Fatal(err)
	}
	return issued.User, testAdmin{URL: server.URL, Key: issued.Token}
}

// The superuser key's fleet cannot be managed as an account, so an unused one is not
// listed. Its superuser key keeps working, and machines in it stay discoverable.
func TestUnusedOperatorFleetIsNotListed(t *testing.T) {
	g, s := installationFixture(t)
	alice, _ := createTestUser(t, s, "alice")
	list := func() string {
		t.Helper()
		var users []User
		if err := (testAdmin{URL: s.URL, Key: superKey}).JSON(t.Context(), "GET", "/v1/admin/users", nil, &users); err != nil {
			t.Fatal(err)
		}
		ids := ""
		for _, u := range users {
			if u.ID == legacyUser && u.Name != adminLogin {
				t.Fatalf("superuser fleet shown as %q", u.Name)
			}
			ids += u.ID + " "
		}
		return ids
	}
	if got := list(); got != alice.ID+" " {
		t.Fatalf("listed accounts %q", got)
	}
	g.mu.Lock()
	g.nodes["machine"] = model.Node{ID: "machine", UserID: legacyUser, Name: "old"}
	g.mu.Unlock()
	if got := list(); got != legacyUser+" "+alice.ID+" " {
		t.Fatalf("listed accounts with an operator machine %q", got)
	}
}

// Databases, scripts and saved passwords from earlier gateways use @operator.
func TestAdminLoginAcceptsItsEarlierName(t *testing.T) {
	t.Parallel()
	_, s := installationFixture(t)
	super := testAdmin{URL: s.URL, Key: superKey}
	var auth struct{ Username string }
	if err := super.JSON(t.Context(), "GET", "/v1/auth", nil, &auth); err != nil || auth.Username != adminLogin {
		t.Fatalf("superuser login %q: %v", auth.Username, err)
	}
	for _, name := range []string{adminLogin, storedAdminLogin} {
		provisionBrowser(t, super, name)
		for _, typed := range []string{adminLogin, storedAdminLogin} {
			b := browserLogin(t, s.URL, typed, browserPassword)
			if data, _ := b.request(t, "GET", "/console/api/session", nil, 200); !strings.Contains(string(data), `"username":"admin"`) {
				t.Fatalf("session for %s: %s", typed, data)
			}
			data, _ := b.request(t, "GET", "/console/api/audit", nil, 200)
			if !strings.Contains(string(data), `"fleet":"admin"`) || strings.Contains(string(data), storedAdminLogin) {
				t.Fatalf("activity names: %s", data)
			}
		}
	}
}

// An account called admin from before the name was reserved keeps it, so its
// owner and the superuser login never swap sessions or passwords.
func TestExistingAdminAccountKeepsItsName(t *testing.T) {
	t.Parallel()
	g, s := installationFixture(t)
	super := testAdmin{URL: s.URL, Key: superKey}
	if err := super.JSON(t.Context(), "POST", "/v1/admin/users", map[string]string{"name": "admin"}, nil); err == nil {
		t.Fatal("created an account with the superuser login's name")
	}
	user, key := createTestUser(t, s, "renamed")
	g.mu.Lock()
	user.Name = "admin"
	g.users[user.ID] = user
	err := g.commit(change{users: []string{user.ID}})
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	provisionBrowser(t, key, "admin")
	provisionBrowser(t, super, "@operator")
	for typed, want := range map[string]string{"admin": `"role":"user"`, "@operator": `"role":"superuser"`} {
		data, _ := browserLogin(t, s.URL, typed, browserPassword).request(t, "GET", "/console/api/session", nil, 200)
		if !strings.Contains(string(data), want) || !strings.Contains(string(data), `"username":"`+typed+`"`) {
			t.Fatalf("session for %s: %s", typed, data)
		}
	}
}

func TestFleetAccountsAndInvitationsAreIsolated(t *testing.T) {
	g, s := installationFixture(t)
	_, a := createTestUser(t, s, "alice")
	bob, b := createTestUser(t, s, "bob")
	ctx := context.Background()
	var ka, kb struct {
		Key   APIKey
		Token string
	}
	for c, out := range map[testAdmin]*struct {
		Key   APIKey
		Token string
	}{a: &ka, b: &kb} {
		if err := c.JSON(ctx, "POST", "/v1/fleet/keys", map[string]string{"name": "host"}, out); err != nil {
			t.Fatal(err)
		}
	}
	if ka.Key.UserID == kb.Key.UserID {
		t.Fatal("accounts share a fleet")
	}
	var keys []APIKey
	if err := a.JSON(ctx, "GET", "/v1/fleet/keys", nil, &keys); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if k.UserID != ka.Key.UserID {
			t.Fatal("foreign credential disclosed")
		}
	}
	if err := a.JSON(ctx, "DELETE", "/v1/fleet/keys/"+kb.Key.ID, nil, nil); err == nil {
		t.Fatal("foreign key revoked")
	}
	if err := a.JSON(ctx, "PATCH", "/v1/fleet/keys/"+kb.Key.ID, map[string]string{"name": "taken"}, nil); err == nil {
		t.Fatal("foreign key renamed")
	}
	var renamed APIKey
	if err := a.JSON(ctx, "PATCH", "/v1/fleet/keys/"+ka.Key.ID, map[string]string{"name": "build host"}, &renamed); err != nil || renamed.Name != "build host" {
		t.Fatalf("rename own key: %+v %v", renamed, err)
	}
	if err := a.JSON(ctx, "PATCH", "/v1/fleet/keys/"+ka.Key.ID, map[string]string{"name": ""}, nil); err == nil {
		t.Fatal("empty key name accepted")
	}
	var ia, ib enrollment.Link
	q := enrollment.Request{Name: "worker", OS: "linux", Arch: "amd64", Gateway: s.URL}
	if err := a.JSON(ctx, "POST", "/v1/fleet/installations", q, &ia); err != nil {
		t.Fatal(err)
	}
	if err := b.JSON(ctx, "POST", "/v1/fleet/installations", q, &ib); err != nil {
		t.Fatal("name must be reusable in another fleet", err)
	}
	var list []enrollment.Invitation
	if err := a.JSON(ctx, "GET", "/v1/fleet/installations", nil, &list); err != nil || len(list) != 1 || list[0].ID != ia.ID {
		t.Fatalf("foreign invitation disclosed: %+v %v", list, err)
	}
	if err := a.JSON(ctx, "DELETE", "/v1/fleet/installations/"+ib.ID, nil, nil); err == nil {
		t.Fatal("foreign invitation revoked")
	}
	for _, route := range []string{"/v1/admin/users", "/v1/admin/updates", "/v1/admin/keys"} {
		if err := a.JSON(ctx, "GET", route, nil, nil); err == nil {
			t.Fatal("user obtained gateway administration", route)
		}
	}
	if err := (testAdmin{URL: s.URL, Key: ka.Token}).JSON(ctx, "POST", "/v1/fleet/installations", q, nil); err == nil {
		t.Fatal("machine key gained fleet administration")
	}
	if err := (testAdmin{URL: s.URL, Key: superKey}).JSON(ctx, "DELETE", "/v1/admin/users/"+bob.ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	if p := g.authenticate(b.Key); p.Role != "" {
		t.Fatal("disabled account authenticates")
	}
	if p := g.authenticate(kb.Token); p.Role != "" {
		t.Fatal("disabled account's machine key authenticates")
	}
	resp, err := http.Get(ib.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Fatal("disabled account's invitation remains active")
	}
	if err := a.JSON(ctx, "GET", "/v1/fleet/keys", nil, nil); err != nil {
		t.Fatal("revoking Bob affected Alice", err)
	}
}

func rawPeer(t *testing.T, serverURL, token, name, userID string, id *identity.Identity, trickle ...bool) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, serverURL+"/v1/connect", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	_, challenge, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := model.Node{ID: id.ID, PublicKey: id.Public, Name: name, UserID: userID}
	n.TrickleICE = len(trickle) != 0 && trickle[0]
	hello := Hello{Version: model.Version, Node: n, Signature: ed25519.Sign(id.Private, append(challenge, model.JSON(n)...))}
	if err = ws.Write(ctx, websocket.MessageBinary, model.JSON(hello)); err != nil {
		t.Fatal(err)
	}
	_, ready, err := ws.Read(ctx)
	if err != nil || string(ready) != "ready" {
		_ = ws.CloseNow()
		return nil
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

func TestGatewayBlocksForgedCrossFleetRoutingAndIdentityTransfer(t *testing.T) {
	g, s := installationFixture(t)
	alice, a := createTestUser(t, s, "alice")
	bob, b := createTestUser(t, s, "bob")
	ids := make([]*identity.Identity, 3)
	for i := range ids {
		var err error
		ids[i], err = identity.Load(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
	}
	wa := rawPeer(t, s.URL, a.Key, "host", alice.ID, ids[0], true)
	wb := rawPeer(t, s.URL, b.Key, "host", bob.ID, ids[1])
	wc := rawPeer(t, s.URL, b.Key, "worker", bob.ID, ids[2], true)
	if wa == nil || wb == nil || wc == nil {
		t.Fatal("fleet peer registration failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var nodes []model.Node
	if err := a.JSON(ctx, "GET", "/v1/nodes", nil, &nodes); err != nil || len(nodes) != 1 || nodes[0].ID != ids[0].ID {
		t.Fatalf("directory isolation: %+v %v", nodes, err)
	}
	if err := a.JSON(ctx, "DELETE", "/v1/fleet/nodes/"+ids[1].ID, nil, nil); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatal("foreign machine existence disclosed", err)
	}
	send := func(ws *websocket.Conn, p *protocol.Packet) {
		t.Helper()
		data, err := proto.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if err = ws.Write(ctx, websocket.MessageBinary, data); err != nil {
			t.Fatal(err)
		}
	}
	read := func(ws *websocket.Conn) *protocol.Packet {
		t.Helper()
		_, data, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var p protocol.Packet
		if err = proto.Unmarshal(data, &p); err != nil {
			t.Fatal(err)
		}
		return &p
	}
	// Bypass directory resolution. An attacker knows Bob's IDs and sends raw
	// signaling/relay packets with a forged same-fleet From field.
	for _, kind := range []string{"open", "answer", "data", "close", "ice"} {
		send(wa, &protocol.Packet{Kind: kind, From: ids[2].ID, To: ids[1].ID, Session: "attack", Data: []byte("private")})
		if kind == "open" {
			if p := read(wa); p.Kind != "close" {
				t.Fatal("cross-fleet open not rejected")
			}
		}
	}
	send(wa, &protocol.Packet{Kind: "open", To: "missing", Session: "barrier"})
	if p := read(wa); p.Session != "barrier" {
		t.Fatal("routing barrier failed")
	}
	// A same-fleet message is the read barrier. No attacker packet may precede it.
	send(wc, &protocol.Packet{Kind: "open", To: ids[1].ID, Session: "allowed"})
	if p := read(wb); p.Session != "allowed" || p.From != ids[2].ID {
		t.Fatalf("cross-fleet packet escaped filtering: %+v", p)
	}
	send(wc, &protocol.Packet{Kind: "ice", From: ids[0].ID, To: ids[1].ID, Session: "allowed", Data: []byte(`{"candidate":"fixture"}`)})
	if p := read(wb); p.Kind != "ice" || p.Session != "allowed" || p.From != ids[2].ID {
		t.Fatal("ICE forwarding did not bind the authenticated sender", p)
	}
	_ = wa.CloseNow()
	for {
		g.mu.Lock()
		offline := g.peers[ids[0].ID] == nil
		g.mu.Unlock()
		if offline {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := a.JSON(ctx, "DELETE", "/v1/fleet/nodes/"+ids[0].ID, nil, nil); err != nil {
		t.Fatal(err)
	}
	send(wc, &protocol.Packet{Kind: "open", To: ids[1].ID, Session: "after-offline"})
	if p := read(wb); p.Session != "after-offline" {
		t.Fatal("foreign offline event disclosed", p.Kind)
	}
	if ws := rawPeer(t, s.URL, b.Key, "stolen", bob.ID, ids[0]); ws != nil {
		t.Fatal("forgotten identity transferred to another fleet")
	}
	if ws := rawPeer(t, s.URL, a.Key, "spoofed", bob.ID, ids[0]); ws != nil {
		t.Fatal("client-supplied userId escaped credential scope")
	}
}
