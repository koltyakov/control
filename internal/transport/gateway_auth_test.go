package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

// authFixture counts /v1/auth reads and can change the replies.
type authFixture struct {
	url    string
	reads  atomic.Int32
	change atomic.Pointer[func(map[string]any)]
	refuse atomic.Bool // Refuse WebSocket logins.
}

const authFixtureToken = "auth-reply-fixture-token-1234567890"

func newAuthFixture(t *testing.T) *authFixture {
	t.Helper()
	g, err := gateway.New(t.TempDir(), authFixtureToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	f, handler := &authFixture{}, g.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.refuse.Load() && strings.HasSuffix(r.URL.Path, "/connect") {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		if r.URL.Path != "/v1/auth" {
			handler.ServeHTTP(w, r)
			return
		}
		f.reads.Add(1)
		recorded := httptest.NewRecorder()
		handler.ServeHTTP(recorded, r)
		reply := map[string]any{}
		_ = json.Unmarshal(recorded.Body.Bytes(), &reply)
		if change := f.change.Load(); change != nil {
			(*change)(reply)
		}
		w.WriteHeader(recorded.Code)
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(server.Close)
	f.url = server.URL
	return f
}

func (f *authFixture) peer(t *testing.T, client bool, auth *GatewayAuth) *Peer {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	name := "worker"
	if client {
		name = "cli-" + id.ID[:16]
	}
	p := New(Config{Client: client, Gateway: f.url, Token: authFixtureToken, Identity: id, Auth: auth, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}}, nil)
	p.networkSnapshot = func() (string, error) { return "unchanged", nil }
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// read returns the current reply, as a client reads it before Start.
func (f *authFixture) read(t *testing.T) *GatewayAuth {
	t.Helper()
	p := f.peer(t, true, nil)
	auth, err := p.gatewayAuth(t.Context(), http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	auth.ReadAt = time.Now()
	f.reads.Store(0)
	return &auth
}

func TestFirstClientConnectionUsesTheGivenAuthReplyOnce(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newAuthFixture(t)
	p := f.peer(t, true, f.read(t))
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if reads := f.reads.Load(); reads != 0 || !p.relayWindow.Load() {
		t.Fatalf("first connection read the reply %d times, relay window %v", reads, p.relayWindow.Load())
	}
	// The gateway may be another version after a reconnect.
	older := func(reply map[string]any) { delete(reply, "relayWindow") }
	f.change.Store(&older)
	p.republishRegistration()
	waitFor(t, ctx, func() bool { return p.Stats().GatewayReconnects == 1 })
	if reads := f.reads.Load(); reads != 1 || p.relayWindow.Load() {
		t.Fatalf("reconnect read the reply %d times, relay window %v", reads, p.relayWindow.Load())
	}
	// The credential may not move a running peer to another fleet.
	moved := func(reply map[string]any) { reply["userId"] = "another-fleet" }
	f.change.Store(&moved)
	p.republishRegistration()
	waitFor(t, ctx, func() bool { return p.Stats().GatewayConnectFailures > 0 })
	p.mu.Lock()
	userID, connected := p.userID, p.ws != nil
	p.mu.Unlock()
	if userID != "legacy" || connected {
		t.Fatalf("peer moved to fleet %q, connected %v", userID, connected)
	}
}

func TestStaleOrUnsuitableAuthReplyIsReadAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		client bool
		age    time.Duration
	}{"old reply": {true, authReuse}, "node": {false, 0}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAuthFixture(t)
			auth := f.read(t)
			auth.UserID, auth.ReadAt = "former-fleet", auth.ReadAt.Add(-tc.age)
			p := f.peer(t, tc.client, auth)
			if err := p.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if reads := f.reads.Load(); reads != 1 || p.userID != "legacy" {
				t.Fatalf("%d reads, fleet %q", reads, p.userID)
			}
		})
	}
}

// A reply without a fleet, or for a gateway that cannot serve this client, stops
// the client before it logs in.
func TestGivenAuthReplyIsStillChecked(t *testing.T) {
	t.Parallel()
	f := newAuthFixture(t)
	for want, change := range map[string]func(*GatewayAuth){
		"fleet membership":        func(a *GatewayAuth) { a.UserID = "" },
		"support client sessions": func(a *GatewayAuth) { a.ClientSessions = false },
	} {
		auth := f.read(t)
		change(auth)
		if err := f.peer(t, true, auth).Start(t.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q, got %v", want, err)
		}
	}
	// The gateway decides about the login itself, whatever the reply said.
	auth := f.read(t)
	f.refuse.Store(true)
	p := f.peer(t, true, auth)
	if err := p.Start(t.Context()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatal("refused login succeeded", err)
	}
	if p.cfg.Auth != nil || f.reads.Load() != 0 {
		t.Fatal("failed login kept the reply or repeated the read")
	}
}
