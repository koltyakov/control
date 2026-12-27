package client

import (
	"io"
	"net"
	"net/http/httptest"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
	"github.com/koltyakov/control/internal/transport/transporttest"
	"github.com/koltyakov/control/internal/wire"
)

// scriptedFleet is an account client and workers that speak the peer protocol
// but answer as a test says, like other releases do.
type scriptedFleet struct {
	c     Client
	admin Admin
	token string
}

func newScriptedFleet(t *testing.T) *scriptedFleet {
	t.Helper()
	const common, account = "scripted-worker-key-1234567890123", "scripted-account-key-1234567890123456"
	g, err := gateway.New(t.TempDir(), common, gateway.Options{SuperuserKey: account})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)
	f := &scriptedFleet{admin: Admin{URL: server.URL, Key: account}, token: common}
	f.c = (Client{}).WithStandalone(t.Context(), StandaloneConfig{
		Gateway: f.admin, StateDir: t.TempDir(), RelayOnly: true, AccountRouting: true,
		PeerOptions: []transport.Options{transporttest.Loopback()},
	})
	t.Cleanup(func() { _ = f.c.Close() })
	return f
}

type scriptedWorker struct {
	id   *identity.Identity
	peer *transport.Peer

	mu    sync.Mutex
	calls []string
}

// received returns the methods called since the last time.
func (w *scriptedWorker) received() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	calls := w.calls
	w.calls = nil
	return calls
}

func (w *scriptedWorker) ran(method string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Contains(w.calls, method)
}

// start connects a worker. An answer may block to simulate a hung machine.
func (f *scriptedFleet) start(t *testing.T, name string, id *identity.Identity, software buildinfo.Info, answer func(model.Request) model.Response) *scriptedWorker {
	t.Helper()
	if id == nil {
		var err error
		if id, err = identity.Load(t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	w := &scriptedWorker{id: id}
	w.peer = transport.New(transport.Config{Gateway: f.admin.URL, Token: f.token, Identity: id, RelayOnly: true, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public, OS: runtime.GOOS}},
		func(_ string, conn net.Conn) {
			defer func() { _ = conn.Close() }()
			var request model.Request
			if wire.ReadFrame(conn, &request) != nil {
				return
			}
			w.mu.Lock()
			w.calls = append(w.calls, request.Method)
			w.mu.Unlock()
			if wire.WriteFrame(conn, answer(request)) == nil {
				_, _ = io.Copy(io.Discard, conn) // Until the client has read it.
			}
		}, transporttest.Loopback())
	w.peer.SetSoftware(software)
	t.Cleanup(func() { _ = w.peer.Close() })
	if err := w.peer.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return w
}
