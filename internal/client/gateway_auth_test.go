package client

import (
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/gatewayroute"
	"github.com/koltyakov/control/internal/node"
	"github.com/koltyakov/control/internal/testutil"
)

// Every request and connection that a command makes to its gateway before the
// first reply costs a round trip or more, so this fixes their number.
func TestOneShotCommandGatewayRequests(t *testing.T) {
	const common, account = "one-shot-worker-key-1234567890", "one-shot-account-key-12345678901234567890"
	g, err := gateway.New(t.TempDir(), common, gateway.Options{SuperuserKey: account})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	var mu sync.Mutex
	requests := map[string]int{}
	handler := g.Handler()
	server, pool := testutil.TLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+account {
			path := r.URL.Path
			if strings.HasPrefix(path, "/v1/peers/") {
				path = "/v1/peers"
			}
			mu.Lock()
			requests[path]++
			mu.Unlock()
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(gatewayroute.SetRootCAsForTesting(pool))
	worker, err := node.New(node.Config{Name: "worker", Gateway: server.URL, Token: common, DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Close() })
	if err = worker.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	address := server.Listener.Addr().String()
	proxy := testutil.NewConnectProxy(t, map[string]string{address: address})
	proxied, err := gatewayroute.New(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	run := func(route gatewayroute.Route) map[string]int {
		t.Helper()
		mu.Lock()
		clear(requests)
		mu.Unlock()
		c := (Client{}).WithStandalone(t.Context(), StandaloneConfig{Gateway: Admin{URL: server.URL, Key: account, Route: route}, StateDir: state, RelayOnly: true, AccountRouting: true})
		defer func() { _ = c.Close() }()
		if err := c.Call(t.Context(), "worker", "node.describe", map[string]any{}, nil); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(requests)
	}
	run(gatewayroute.Route{}) // Saves the name hint that later commands use.
	want := map[string]int{"/v1/auth": 1, "/v1/client/connect": 1, "/v1/peers": 1}
	for name, route := range map[string]gatewayroute.Route{"direct": {}, "proxied": proxied} {
		if got := run(route); !maps.Equal(got, want) {
			t.Errorf("%s command made %v, want %v", name, got, want)
		}
	}
	// One pooled connection for requests and one for the WebSocket.
	if tunnels := len(proxy.Targets()); tunnels != 2 {
		t.Errorf("proxied command opened %d proxy connections, want 2", tunnels)
	}
}
