package transport

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

// A rejected credential and an answer that is no decision are told apart from an
// outage.
func TestCheckFleetVaultErrors(t *testing.T) {
	const token = "fleet-vault-check-token-1234567890"
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	q := model.FleetVaultCheck{KeyID: "key", OwnerID: "owner", MachineIDs: []string{id.ID}}
	check := func(url, token string) (model.FleetVaultDecision, error) {
		p := New(Config{Gateway: url, Token: token, Identity: id, Node: model.Node{ID: id.ID, Name: "n", PublicKey: id.Public}}, nil)
		defer func() { _ = p.Close() }()
		return p.CheckFleetVault(t.Context(), q)
	}
	classify := func(err error) string {
		switch {
		case err == nil:
			return "decided"
		case errors.Is(err, ErrGatewayCredential):
			return "credential"
		case errors.Is(err, ErrFleetVaultStatus):
			return "status"
		case errors.Is(err, ErrFleetVaultReply):
			return "reply"
		}
		return "outage"
	}
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{200, `{"allowed":true}`, "decided"},
		{200, `{"allowed":`, "reply"},
		{200, ``, "reply"},
		{200, `{}`, "reply"},
		{200, `null`, "reply"},
		{200, `{"allowed":null}`, "reply"},
		{200, `{"allowed":"true"}`, "reply"},
		{200, `{"allowed":true}{`, "reply"},
		// Complete, but larger than a decision, and cut off at the limit.
		{200, `{"allowed":true}` + strings.Repeat(" ", maxFleetVaultReply-16), "decided"},
		{200, `{"allowed":true}` + strings.Repeat(" ", maxFleetVaultReply), "reply"},
		{400, "", "status"}, {401, "", "credential"}, {403, "", "credential"}, {404, "", "status"},
		{408, "", "outage"}, {429, "", "outage"}, {500, "", "outage"}, {502, "", "outage"}, {503, "", "outage"},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		if decision, err := check(s.URL, token); classify(err) != tc.want || decision.Allowed != (tc.want == "decided") {
			t.Error(tc.status, tc.body[:min(len(tc.body), 20)], err)
		}
		s.Close()
		if _, err := check(s.URL, token); classify(err) != "outage" {
			t.Error("closed server", err)
		}
	}
	// The reply breaks off.
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	defer s.Close()
	if _, err := check(s.URL, token); classify(err) != "outage" {
		t.Error("incomplete reply", err)
	}
	g, err := gateway.New(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	real := httptest.NewServer(g.Handler())
	defer real.Close()
	if decision, err := check(real.URL, token); err != nil || !decision.Allowed {
		t.Error("gateway without a lock", decision, err)
	}
	if _, err := check(real.URL, token+"-revoked"); classify(err) != "credential" {
		t.Error("gateway with a rejected credential", err)
	}
}

// A name for display is whatever was looked up before, and is never asked for.
func TestKnownNameAsksNobody(t *testing.T) {
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer s.Close()
	p := New(Config{Gateway: s.URL, Token: "token", Identity: id, Node: model.Node{ID: id.ID, Name: "n", PublicKey: id.Public}}, nil)
	defer func() { _ = p.Close() }()
	if name := p.KnownName("machine"); name != "" {
		t.Fatal(name)
	}
	p.mu.Lock()
	p.storeLookupLocked(model.Node{ID: "machine", Name: "known", Online: true}, time.Now().Add(-time.Hour), "machine")
	p.mu.Unlock()
	if name := p.KnownName("machine"); name != "known" || requests != 0 {
		t.Fatal(name, requests)
	}
}
