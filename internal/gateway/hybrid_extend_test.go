package gateway

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/koltyakov/control/internal/enrollment"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

// extensionFixture has an online, prepared standalone System worker and a
// redeemed, not yet connected User extension of it.
type extensionFixture struct {
	g                  *Gateway
	server             *httptest.Server
	admin              testAdmin
	system, user       *identity.Identity
	systemCredential   string
	userCredential     string
	original, extended enrollment.Link
}

func newExtensionFixture(t *testing.T) extensionFixture {
	t.Helper()
	g, server := installationFixture(t)
	f := extensionFixture{g: g, server: server, admin: testAdmin{URL: server.URL, Key: superKey}}
	q := enrollment.Request{Name: "existing", OS: "linux", Arch: "amd64", Gateway: server.URL, ServiceMode: "system"}
	if err := f.admin.JSON(t.Context(), "POST", "/v1/fleet/installations", q, &f.original); err != nil {
		t.Fatal(err)
	}
	f.system, f.systemCredential, _ = hybridRedeem(t, f.original)
	// Report prepared System execution without an existing gateway pair.
	prepared := f.original
	prepared.HybridRole = "system"
	hybridConnect(t, server, prepared, f.system, f.systemCredential, true)
	q.Name, q.ServiceMode, q.ExtendSystem = "existing-user", "hybrid", f.system.ID
	if err := f.admin.JSON(t.Context(), "POST", "/v1/fleet/installations", q, &f.extended); err != nil {
		t.Fatal(err)
	}
	f.user, f.userCredential, _ = hybridRedeem(t, f.extended)
	return f
}

func TestExtendedHybridRenameKeepsSystemName(t *testing.T) {
	f := newExtensionFixture(t)
	hybridConnect(t, f.server, f.extended, f.user, f.userCredential, true)
	var pool model.PoolActivitySnapshot
	if err := f.admin.JSON(t.Context(), "GET", "/v1/status", nil, &pool); err != nil {
		t.Fatal(err)
	}
	extended := 0
	for _, n := range pool.Nodes {
		if n.HybridExtended && n.HybridID == f.extended.ID {
			extended++
		}
	}
	if extended != 2 {
		t.Fatalf("status marks %d extended contexts, want both", extended)
	}
	// Longer than a gateway-created pair permits: only User is renamed.
	name := strings.Repeat("u", 60)
	if err := f.admin.JSON(t.Context(), "PATCH", "/v1/fleet/nodes/"+f.user.ID, map[string]any{"name": name}, nil); err != nil {
		t.Fatal(err)
	}
	f.g.mu.Lock()
	user, system := f.g.nodes[f.user.ID], f.g.nodes[f.system.ID]
	f.g.mu.Unlock()
	if user.Name != name || system.Name != "existing" || system.HybridID != f.extended.ID {
		t.Fatalf("rename changed the extended System: user=%q system=%q", user.Name, system.Name)
	}
	if err := f.admin.JSON(t.Context(), "PATCH", "/v1/fleet/nodes/"+f.system.ID, map[string]any{"name": "existing-renamed"}, nil); err != nil {
		t.Fatal(err)
	}
	f.g.mu.Lock()
	user, system = f.g.nodes[f.user.ID], f.g.nodes[f.system.ID]
	f.g.mu.Unlock()
	if user.Name != name || system.Name != "existing-renamed" {
		t.Fatal("renaming the extended System changed its User context")
	}
}

func TestGatewayHybridRenameStillMovesCompanion(t *testing.T) {
	g, server := installationFixture(t)
	links := hybridInvite(t, g, server)
	ids := [2]*identity.Identity{}
	for index, link := range links {
		id, credential, _ := hybridRedeem(t, link)
		hybridConnect(t, server, link, id, credential, true)
		ids[index] = id
	}
	if err := (testAdmin{URL: server.URL, Key: superKey}).JSON(context.Background(), "PATCH", "/v1/fleet/nodes/"+ids[0].ID, map[string]any{"name": "renamed"}, nil); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.nodes[ids[0].ID].Name != "renamed" || g.nodes[ids[1].ID].Name != "renamed-system" {
		t.Fatal("gateway-created Hybrid rename no longer renames its companion")
	}
}

func TestExtensionRequiresCompletedUserInvitation(t *testing.T) {
	f := newExtensionFixture(t)
	// A stray record sharing the pair ID prevents completion. The System
	// binding must not be committed on its own.
	stray := enrollment.Hash("stray-" + identity.NewID())
	f.g.mu.Lock()
	f.g.installations[stray] = installation{Invitation: enrollment.Invitation{UserID: f.extended.UserID, ID: identity.NewID(), Name: "stray", HybridID: f.extended.ID, HybridRole: "system", RedeemedID: identity.NewID(), ExpiresAt: f.extended.ExpiresAt}}
	f.g.mu.Unlock()
	hybridConnect(t, f.server, f.extended, f.user, f.userCredential, false)
	f.g.mu.Lock()
	system := f.g.nodes[f.system.ID]
	bound := f.g.installations[f.g.systemEnrollment(system)]
	_, userRegistered := f.g.nodes[f.user.ID]
	var pending installation
	for _, i := range f.g.installations {
		if i.ID == f.extended.ID {
			pending = i
		}
	}
	delete(f.g.installations, stray)
	f.g.mu.Unlock()
	if system.HybridID != "" || system.HybridRole != "" || bound.HybridID != "" || userRegistered || pending.HybridComplete {
		t.Fatalf("partial pairing was applied: system=%+v bound=%q user=%t", system, bound.HybridID, userRegistered)
	}
	// Expiry retires only the incomplete User attempt.
	if err := f.g.cleanupHybridInstallations(f.extended.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	if f.g.authenticate(f.systemCredential).Role == "" {
		t.Fatal("original System credential was lost")
	}
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	if f.g.machineStates[f.system.ID].Unregistered || f.g.nodes[f.system.ID].Name != "existing" {
		t.Fatal("original System worker was retired")
	}
}
