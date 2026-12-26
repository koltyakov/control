package transport

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

func TestPlacementViewSharesReadsNotChoices(t *testing.T) {
	var directory, status atomic.Int32
	var failing atomic.Bool
	nodes := []model.Node{{ID: "a", Name: "a", UserID: "fleet", Online: true}, {ID: "b", Name: "b", UserID: "fleet", Online: true}, {ID: "c", Name: "c", UserID: "fleet", Online: true}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			http.Error(w, "restarting", http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/v1/nodes":
			directory.Add(1)
			_ = json.NewEncoder(w).Encode(nodes)
		case "/v1/status":
			status.Add(1)
			_ = json.NewEncoder(w).Encode(model.PoolActivitySnapshot{Nodes: []model.NodeActivitySnapshot{{ID: "c", Leased: true, ObservedAt: time.Now()}}})
		}
	}))
	defer server.Close()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	p := New(Config{Client: true, Gateway: server.URL, Token: "account-key", Identity: id, Node: model.Node{ID: id.ID, PublicKey: id.Public}}, nil)
	defer func() { _ = p.Close() }()
	p.mu.Lock()
	p.userID = "fleet"
	p.mu.Unlock()

	shared := WithPlacementView(t.Context())
	failing.Store(true)
	if _, err := p.SelectRequest(shared, json.RawMessage(`{}`)); err == nil {
		t.Fatal("selected without a directory")
	}
	failing.Store(false)
	chosen := map[string]bool{}
	for range 100 {
		value, err := p.SelectRequest(shared, json.RawMessage(`{}`))
		if err != nil {
			t.Fatal("a failed read was kept:", err)
		}
		chosen[value.(model.NodeSelection).ID] = true
	}
	if all, err := p.SelectRequest(shared, json.RawMessage(`{"all":true}`)); err != nil || len(all.([]model.NodeSelection)) != 2 {
		t.Fatal("fan-out from a shared view", all, err)
	}
	if directory.Load() != 1 || status.Load() != 1 {
		t.Fatalf("%d directory and %d health reads for one view", directory.Load(), status.Load())
	}
	if len(chosen) != 2 || chosen["c"] {
		t.Fatal("ties must stay random and leased machines excluded", chosen)
	}
	if _, err := p.Select(t.Context(), json.RawMessage(`{}`)); err != nil || directory.Load() != 2 || status.Load() != 2 {
		t.Fatal("a selection outside the view must read again", directory.Load(), status.Load(), err)
	}
	v := p.view(shared)
	v.read = v.read.Add(-placementViewTTL)
	v.mu.Unlock()
	if _, err := p.Select(shared, json.RawMessage(`{}`)); err != nil || directory.Load() != 3 || status.Load() != 3 {
		t.Fatal("an old view was used", directory.Load(), status.Load(), err)
	}
}
