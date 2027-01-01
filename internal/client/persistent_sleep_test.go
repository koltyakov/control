package client

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

// Timers stand still while the host sleeps. A tunnel whose time passed meanwhile
// accepts nothing after the host wakes, and is soon gone with its sockets.
func TestTunnelExpiresWhileTheHostSleeps(t *testing.T) {
	t.Parallel()
	for _, use := range []string{"new connection", "open connection", "failing state write"} {
		t.Run(use, func(t *testing.T) {
			t.Parallel()
			f := newScriptedFleet(t)
			var worker *scriptedWorker
			worker = f.start(t, "worker", nil, buildinfo.Info{Version: "v1"}, func(request model.Request) model.Response {
				if request.Method == "node.describe" {
					return model.Response{Result: model.JSON(map[string]string{"id": worker.id.ID})}
				}
				return model.Response{Result: model.JSON(map[string]any{})}
			})
			dir := filepath.Join(t.TempDir(), "service")
			cfg := f.c.routing.cfg
			cfg.StateDir = t.TempDir()
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			m, err := newTunnelService(t.Context(), dir, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer m.close()
			spec := PersistentTunnelSpec{ID: "sleeper", TTLSeconds: 3600, ForwardSpec: ForwardSpec{Node: "worker", Address: "127.0.0.1:1", Listen: fixedTunnelAddress(t)}}
			if _, err := m.create(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			wait := func(what string, limit time.Duration, done func() bool) {
				t.Helper()
				for deadline := time.Now().Add(limit); !done(); time.Sleep(10 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal(what)
					}
				}
			}
			wait("the tunnel did not start", 10*time.Second, func() bool {
				infos := m.list()
				return len(infos) == 1 && infos[0].State == "active"
			})
			connect := func() net.Conn {
				t.Helper()
				conn, err := net.Dial("tcp", spec.Listen)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
				return conn
			}
			open := connect()
			wait("the tunnel did not connect", 10*time.Second, func() bool { return worker.ran("tcp.open") })
			worker.received()

			m.mu.Lock()
			entry := m.entries[spec.ID]
			entry.info.Expires = time.Now().Add(-time.Minute)
			m.mu.Unlock()
			if use == "failing state write" {
				m.mu.Lock()
				m.dir = filepath.Join(dir, "missing", "\x00")
				m.mu.Unlock()
			}
			if use == "new connection" {
				if _, err := connect().Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !isReset(err) {
					t.Fatal("the expired tunnel accepted a connection", err)
				}
				if worker.ran("tcp.open") {
					t.Fatal("the expired tunnel reached its machine")
				}
			}
			if _, err := m.create(t.Context(), spec); err == nil {
				t.Error("an expired tunnel was reported as retained")
			}
			if _, err := open.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !isReset(err) {
				t.Fatal("an open connection outlived the tunnel", err)
			}
			wait("the listener is still there", tunnelExpiryCheck+5*time.Second, func() bool {
				listener, err := net.Listen("tcp", spec.Listen)
				if err == nil {
					_ = listener.Close()
				}
				return err == nil
			})
			if use == "failing state write" {
				return
			}
			wait("the definition was not removed", tunnelExpiryCheck+5*time.Second, func() bool {
				var infos []PersistentTunnelInfo
				return store.Read(filepath.Join(dir, "tunnels.json"), &infos) == nil && len(infos) == 0
			})
			if _, err := m.create(t.Context(), spec); err != nil {
				t.Fatal("the ID was not released", err)
			}
		})
	}
}

func isReset(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && !op.Timeout()
}
