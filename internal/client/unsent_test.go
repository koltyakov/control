package client

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
	"github.com/koltyakov/control/internal/transport/transporttest"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type toolOutcome struct{ Code, Outcome, Message string }

// toolOutcomes calls MCP tools that must fail and returns what they report.
func toolOutcomes(t *testing.T, c Client) func(tool, arguments string) toolOutcome {
	t.Helper()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server, err := c.MCPServer().Connect(t.Context(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "unsent-test", Version: "1"}, nil).Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return func(tool, arguments string) toolOutcome {
		t.Helper()
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: json.RawMessage(arguments)})
		if err != nil {
			t.Fatal(tool, err)
		}
		var failure toolOutcome
		text := result.Content[0].(*mcp.TextContent).Text
		if !result.IsError || json.Unmarshal([]byte(text), &failure) != nil {
			t.Fatalf("%s %s did not fail: %s", tool, arguments, text)
		}
		return failure
	}
}

// Input that a tool refuses itself, and a machine that the directory does not
// know, are reported as not sent.
func TestMCPReportsUnsentRequests(t *testing.T) {
	t.Parallel()
	f := newScriptedFleet(t)
	w := f.start(t, "worker", nil, buildinfo.Info{Version: "v1", SHA256: "a"}, func(request model.Request) model.Response {
		return model.Response{Result: model.JSON(map[string]any{})}
	})
	call := toolOutcomes(t, f.c)
	for _, tc := range []struct{ tool, arguments string }{
		{"control_nodes", `{"node":""}`},
		{"control_nodes", `{"compact":"yes"}`},
		{"control_artifacts", `{"node":7}`},
		{"control_artifacts", `{"node":""}`},
		{"control_browser_view", `{"node":7}`},
		{"control_browser_view", `{"node":"worker","port":70000}`},
		{"control_browser_view", `{"node":"worker","listen":"0.0.0.0:0"}`},
		{"control_browser_view", `{"node":"absent"}`},
		{"control_screen_view", `{"node":7}`},
		{"control_screen_view", `{"node":"worker","listen":"0.0.0.0:0"}`},
		{"control_screen_view", `{"node":"absent"}`},
		{"control_upload", `{"node":7}`},
		{"control_upload", `{"node":"worker","id":"x","localPath":"absent","path":"p","timeoutSeconds":90000}`},
		{"control_upload", `{"node":"absent","id":"x","localPath":"absent","path":"p"}`},
		{"control_upload_status", `{"node":"absent","id":"x"}`},
		{"control_upload_resume", `{"node":7}`},
		{"control_upload_status", `{"node":7}`},
		{"control_upload_abort", `{"id":7}`},
		{"control_runbooks", `{"node":7}`},
		{"control_runbooks", `{"source":"elsewhere"}`},
		{"control_runbooks", `{"source":"worker-user"}`},
		{"control_download", `{"node":7}`},
		{"control_wake", `{"node":7}`},
		{"control_wake", `{"node":""}`},
		{"control_wake", `{"node":"absent"}`},
		{"control_workflow_reconcile", `{"node":7}`},
		{"control_workflow_reconcile", `{"node":"absent","id":"x"}`},
		{"control_speedtest", `{"node":7}`},
		{"control_speedtest", `{"node":""}`},
		{"control_speedtest", `{"node":"worker","samples":1000}`},
		{"control_clipboard_paste", `{"node":7}`},
		{"control_clipboard_paste", `{"node":""}`},
		{"control_clipboard_paste", `{"node":"worker","timeoutSeconds":-1}`},
		{"control_clipboard_paste", `{"node":"absent","reverse":true}`},
		{"control_forward_start", `{"node":7}`},
		{"control_forward_start", `{"node":""}`},
		{"control_forward_start", `{"node":"worker","address":"nonsense"}`},
		{"control_forward_start", `{"node":"worker","address":"127.0.0.1:1","listen":"nonsense"}`},
		{"control_forward_start", `{"node":"worker","socks":true,"httpsProxy":true}`},
		{"control_forward_start", `{"node":"absent","address":"127.0.0.1:1","listen":"127.0.0.1:0","reverse":true}`},
		{"control_forward_stop", `{"id":7}`},
		{"control_forward_stop", `{"id":"absent"}`},
		{"control_tunnel_start", `{"node":7}`},
		{"control_tunnel_start", `{"id":"bad id","node":"worker","address":"127.0.0.1:1","listen":"127.0.0.1:2"}`},
		{"control_tunnel_start", `{"id":"t","node":"worker","address":"127.0.0.1:1","listen":"127.0.0.1:2"}`}, // No tunnel service.
		{"control_tunnel_dispose", `{"id":7}`},
		{"control_tunnel_dispose", `{"id":"bad id"}`},
		{"control_select", `{"minMemoryBytes":"many"}`},
		{"control_call", `{"method":"exec.run"}`},
		{"control_call", `{"node":"worker","method":"shell.open"}`},
		{"control_call", `{"node":"worker","method":"screen.open"}`},
		{"control_call", `{"node":"absent","method":"exec.run","params":{"command":"true"}}`},
		{"control_task_start", `{"node":"absent","task":{"capability":"exec.run"}}`},
		{"control_task_start", `{"node":"absent","task":{"capability":"exec.run","tags":["a"]}}`},
		{"control_tasks", `{"node":"absent","states":["running"]}`},
		{"control_delegate", `{"node":"worker","target":"absent","method":"exec.run","params":{}}`},
		{"control_delegate", `{"node":"worker","target":"absent","method":"tasks.start","params":7}`},
		{"control_artifact_deliver", `{"node":"worker","id":"","target":"worker"}`},
	} {
		if got := call(tc.tool, tc.arguments); got.Outcome != "not_sent" {
			t.Errorf("%s %s: %+v", tc.tool, tc.arguments, got)
		}
	}
	if got := w.received(); len(got) != 0 {
		t.Fatal("a request that was reported as not sent arrived", got)
	}
}

// Authority is prepared at the destination first. If that fails, the worker
// that would do the work never hears of it.
func TestFailedGrantIsNotSent(t *testing.T) {
	t.Parallel()
	f := newScriptedFleet(t)
	first := f.start(t, "first", nil, buildinfo.Info{Version: "v1", SHA256: "a"}, func(model.Request) model.Response { return model.Response{Result: model.JSON("ran")} })
	second := f.start(t, "second", nil, buildinfo.Info{Version: "v1", SHA256: "a"}, func(model.Request) model.Response {
		return model.Response{Error: "caller is not authorized for access.grant", Code: "operation_failed", Outcome: "unknown"}
	})
	err := f.c.Call(t.Context(), "first", "peers.call", map[string]any{"target": "second", "method": "exec.run", "params": map[string]any{}}, nil)
	var rpc *model.RPCError
	if !errors.As(err, &rpc) || rpc.Outcome != "not_sent" || rpc.Message != "caller is not authorized for access.grant" {
		t.Fatalf("got %#v", err)
	}
	if !eventDenied(err) {
		t.Fatal("the refusal is no longer recognized as one of authority")
	}
	if got := second.received(); !slices.Equal(got, []string{"access.grant"}) {
		t.Fatal(got)
	}
	if got := first.received(); len(got) != 0 {
		t.Fatal("the coordinator was asked without a grant", got)
	}
}

// The outcome stays unknown as soon as a worker may have read the request.
func TestSentRequestStaysUnknown(t *testing.T) {
	t.Parallel()
	f := newScriptedFleet(t)
	var w *scriptedWorker
	w = f.start(t, "worker", nil, buildinfo.Info{Version: "v1", SHA256: "a"}, func(request model.Request) model.Response {
		if request.Method == "exec.run" {
			go func() { _ = w.peer.Close() }()
			<-t.Context().Done()
		}
		return model.Response{Error: "exit status 1", Code: "operation_failed", Outcome: "unknown"}
	})
	call := toolOutcomes(t, f.c)
	if got := call("control_call", `{"node":"worker","method":"files.write","params":{}}`); got.Outcome != "unknown" {
		t.Errorf("the worker's own failure: %+v", got)
	}
	if got := call("control_call", `{"node":"worker","method":"exec.run","params":{}}`); got.Outcome != "unknown" || !w.ran("exec.run") {
		t.Errorf("a lost reply: %+v", got)
	}
}

func TestLocalAPIOutcomes(t *testing.T) {
	t.Parallel()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	const command = `{"node":"worker","method":"exec.run","params":{}}`
	call := toolOutcomes(t, Client{URL: "http://" + closed.Addr().String()})
	for _, tc := range []struct{ tool, arguments string }{
		{"control_call", command},
		{"control_task_start", `{"node":"worker","task":{"capability":"exec.run"}}`},
		{"control_clipboard_paste", `{"node":"worker","reverse":true}`},
	} {
		if got := call(tc.tool, tc.arguments); got.Outcome != "not_sent" || !strings.Contains(got.Message, closed.Addr().String()) {
			t.Errorf("%s without a node: %+v", tc.tool, got)
		}
	}
	for name, tc := range map[string]struct {
		answer  http.HandlerFunc
		outcome string
	}{
		"hangs up": {func(w http.ResponseWriter, _ *http.Request) { panic(http.ErrAbortHandler) }, "unknown"},
		"refuses the token": {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "unauthorized", http.StatusUnauthorized) },
			model.OutcomeNotAccepted},
		"fails": {func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "invalid RPC response", http.StatusInternalServerError)
		}, "unknown"},
	} {
		server := httptest.NewServer(tc.answer)
		if got := toolOutcomes(t, Client{URL: server.URL})("control_call", command); got.Outcome != tc.outcome {
			t.Errorf("a node that %s: %+v", name, got)
		}
		server.Close()
	}
}

// Without a gateway there is no route, so nothing was sent.
func TestUnreachableGatewayIsNotSent(t *testing.T) {
	t.Parallel()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	c := (Client{}).WithStandalone(t.Context(), StandaloneConfig{
		Gateway: Admin{URL: "http://" + closed.Addr().String(), Key: "key"}, StateDir: t.TempDir(), RelayOnly: true, AccountRouting: true,
		PeerOptions: []transport.Options{transporttest.Loopback()},
	})
	t.Cleanup(func() { _ = c.Close() })
	call := toolOutcomes(t, c)
	for _, tc := range []struct{ tool, arguments string }{
		{"control_call", `{"node":"worker","method":"exec.run","params":{}}`},
		{"control_task_start", `{"node":"worker","task":{"capability":"exec.run","tags":["a"]}}`},
		{"control_forward_start", `{"node":"worker","address":"127.0.0.1:1"}`},
		{"control_speedtest", `{"node":"worker"}`},
		{"control_wake", `{"node":"worker"}`},
	} {
		if got := call(tc.tool, tc.arguments); got.Outcome != "not_sent" {
			t.Errorf("%s: %+v", tc.tool, got)
		}
	}
	if err := unsent(nil); err != nil {
		t.Fatal(err)
	}
	if err := unsent(context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatal("lost the cause", err)
	}
}
