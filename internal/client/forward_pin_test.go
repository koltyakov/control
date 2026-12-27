package client

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
)

// New sockets of a forward go to the machine it was started for, whichever
// machine has that name by then, as those of a retained tunnel do.
func TestForwardStaysOnItsMachine(t *testing.T) {
	for _, mode := range []string{"address", "socks", "https proxy"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newScriptedFleet(t)
			var original, other *scriptedWorker
			answer := func(w **scriptedWorker) func(model.Request) model.Response {
				return func(request model.Request) model.Response {
					if request.Method == "node.describe" {
						return model.Response{Result: model.JSON(map[string]string{"id": (*w).id.ID})}
					}
					return model.Response{Error: "connection refused", Code: "operation_failed", Outcome: "unknown"}
				}
			}
			build := buildinfo.Info{Version: "v1", SHA256: "a"}
			original = f.start(t, "worker", nil, build, answer(&original))
			other = f.start(t, "spare", nil, build, answer(&other))

			spec := ForwardSpec{Node: "worker", Address: "127.0.0.1:1"}
			if mode != "address" {
				spec = ForwardSpec{Node: "worker", SOCKS: mode == "socks", HTTPSProxy: mode != "socks"}
			}
			forward, err := f.c.StartForward(t.Context(), spec)
			if err != nil {
				t.Fatal(err)
			}
			defer forward.Close()
			if info := forward.Info(); info.Node != "worker" || info.NodeID != original.id.ID {
				t.Fatalf("%+v", info)
			}
			connect := func() { t.Helper(); openForward(t, forward.Info()) }
			connect()
			if !original.ran("tcp.open") {
				t.Fatal("the forward did not reach its machine", forward.Info())
			}

			for _, move := range []struct{ id, name string }{{original.id.ID, "retired"}, {other.id.ID, "worker"}} {
				if err := f.admin.RenameMachine(t.Context(), move.id, move.name); err != nil {
					t.Fatal(err)
				}
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				var described struct{ ID string }
				if err := f.c.Call(t.Context(), "worker", "node.describe", map[string]any{}, &described); err == nil && described.ID == other.id.ID {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the name did not move")
				}
			}
			original.received()
			connect()
			if !original.ran("tcp.open") || other.ran("tcp.open") {
				t.Fatal("a renamed machine lost its forward", forward.Info())
			}

			if err := f.admin.ManageMachine(t.Context(), original.id.ID, "unregister"); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); !strings.Contains(forward.Info().LastError, "unknown node"); time.Sleep(10 * time.Millisecond) {
				connect()
				if time.Now().After(deadline) {
					t.Fatal("the missing machine is not reported", forward.Info())
				}
			}
			if got := other.received(); slices.Contains(got, "tcp.open") {
				t.Fatal("the forward moved to another machine", got)
			}
		})
	}
}

// openForward connects once and waits until the forward has given up on it.
func openForward(t *testing.T, info ForwardInfo) {
	t.Helper()
	if info.HTTPSProxy {
		protocols := new(http.Protocols)
		protocols.SetHTTP2(true)
		transport := &http.Transport{Protocols: protocols, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // The test's own listener.
		defer transport.CloseIdleConnections()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, info.ProxyURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host = "127.0.0.1:1"
		response, err := transport.RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return
	}
	conn, err := net.Dial("tcp", info.Listen)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if info.SOCKS {
		_, _ = conn.Write([]byte{5, 1, 0, 5, 1, 0, 1, 127, 0, 0, 1, 0, 1})
	}
	_, _ = io.Copy(io.Discard, conn)
}

// A local API resolves names itself, so its machine list tells the ID. That
// works for an offline machine too.
func TestForwardThroughLocalAPIIsPinned(t *testing.T) {
	id := strings.Repeat("a", machineIDLength)
	targets := make(chan string, 4)
	c := localAPIForForward(t, id, targets)
	forward, err := c.StartForward(t.Context(), ForwardSpec{Node: "worker", Address: "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	defer forward.Close()
	openForward(t, forward.Info())
	if got := <-targets; got != id || forward.Info().NodeID != id {
		t.Fatal(got, forward.Info())
	}
}

func localAPIForForward(t *testing.T, id string, targets chan string) Client {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tunnel" {
			targets <- r.URL.Query().Get("target")
			http.Error(w, "connection refused", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON([]model.Node{{ID: id, Name: "worker"}})})
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	c := (Client{URL: fmt.Sprintf("http://%s", listener.Addr())}).WithLifetime(t.Context())
	t.Cleanup(func() { _ = c.Close() })
	return c
}
