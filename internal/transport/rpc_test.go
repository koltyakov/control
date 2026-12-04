package transport

import (
	"context"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/wire"
)

func TestLongPollsStayOffTheControlLane(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const token = "long-poll-lane-fixture-token-1234567890"
	g, err := gateway.New(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)
	makePeer := func(name string, handler func(string, net.Conn)) *Peer {
		id, err := identity.Generate()
		if err != nil {
			t.Fatal(err)
		}
		p := New(Config{Gateway: server.URL, Token: token, Identity: id, RelayOnly: true, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public}}, handler)
		p.networkSnapshot = func() (string, error) { return "unchanged", nil }
		t.Cleanup(func() { _ = p.Close() })
		if err := p.Start(ctx); err != nil {
			t.Fatal(err)
		}
		return p
	}
	worker := makePeer("worker", func(_ string, conn net.Conn) {
		var request model.Request
		if wire.ReadFrame(conn, &request) == nil {
			_ = wire.WriteFrame(conn, model.Response{Result: request.Params})
		}
	})
	caller := makePeer("caller", nil)
	for _, tc := range []struct {
		name, method string
		params       any
		lane         Lane
	}{
		{"waiting event read", model.EventsRead, model.EventReadRequest{Cursor: "epoch:1", WaitSeconds: 30}, InteractiveLane},
		{"event read", model.EventsRead, model.EventReadRequest{Cursor: "epoch:1"}, ControlLane},
		{"event read with zero wait", model.EventsRead, map[string]any{"waitSeconds": 0}, ControlLane},
		{"event read without params", model.EventsRead, nil, ControlLane},
		{"waiting task read", "tasks.get", map[string]any{"id": "task", "waitSeconds": 30}, InteractiveLane},
		{"task read", "tasks.get", map[string]any{"id": "task"}, ControlLane},
		{"followed logs", "tasks.logs", map[string]any{"id": "task", "follow": true}, InteractiveLane},
		{"logs", "tasks.logs", map[string]any{"id": "task"}, ControlLane},
		{"other method", "node.describe", map[string]any{"waitSeconds": 30}, ControlLane},
	} {
		conn, _, err := caller.OpenRPC(ctx, worker.IdentityID(), tc.method, tc.params)
		if err != nil {
			t.Fatal(tc.name, err)
		}
		if got := conn.(*sessionStream).session.lane; got != tc.lane {
			t.Errorf("%s used the %s lane, want %s", tc.name, got, tc.lane)
		}
		_ = conn.Close()
	}
}
