package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// rawMCP is the client end of a stdio MCP session, speaking exact JSON-RPC
// lines. The SDK client drops notifications it does not know, and these tests
// check what is on the wire.
type rawMCP struct {
	t     *testing.T
	in    *io.PipeWriter
	lines chan rawMessage
	done  chan error // Result of the server's run, once.
}

type rawMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

func serveRawMCP(t *testing.T, run func(context.Context, mcp.Transport) error) (*rawMCP, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	clientIn, serverOut := io.Pipe()
	serverIn, clientOut := io.Pipe()
	raw := &rawMCP{t: t, in: clientOut, lines: make(chan rawMessage, 256), done: make(chan error, 1)}
	go func() { raw.done <- run(ctx, &mcp.IOTransport{Reader: serverIn, Writer: serverOut}) }()
	go func() {
		defer close(raw.lines)
		scanner := bufio.NewScanner(clientIn)
		scanner.Buffer(nil, 16<<20)
		for scanner.Scan() {
			var message rawMessage
			if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
				t.Errorf("server wrote a line that is not one JSON-RPC message: %v: %.200s", err, scanner.Text())
				return
			}
			raw.lines <- message
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = clientOut.Close()
		_ = clientIn.Close()
	})
	return raw, cancel
}

func (r *rawMCP) write(message string) {
	r.t.Helper()
	if _, err := io.WriteString(r.in, message+"\n"); err != nil {
		r.t.Fatal(err)
	}
}

// request sends one call under protocol revision 2026-07-28, which carries its
// version and client capabilities in every request.
func (r *rawMCP) request(id any, method string, params map[string]any) {
	r.t.Helper()
	all := map[string]any{"_meta": map[string]any{
		mcp.MetaKeyProtocolVersion: "2026-07-28", mcp.MetaKeyClientCapabilities: map[string]any{},
		mcp.MetaKeyClientInfo: map[string]any{"name": "raw", "version": "1"},
	}}
	for key, value := range params {
		all[key] = value
	}
	r.write(string(model.JSON(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": all})))
}

func (r *rawMCP) cancel(id any) {
	r.t.Helper()
	r.write(string(model.JSON(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": id, "reason": "test"}})))
}

func (r *rawMCP) next() rawMessage {
	r.t.Helper()
	select {
	case message, ok := <-r.lines:
		if !ok {
			r.t.Fatal("server closed the session")
		}
		return message
	case <-time.After(20 * time.Second):
		r.t.Fatal("no message from the server")
	}
	return rawMessage{}
}

func (r *rawMCP) quiet(d time.Duration) {
	r.t.Helper()
	select {
	case message, ok := <-r.lines:
		if ok {
			r.t.Fatalf("unexpected message %+v", message)
		}
	case <-time.After(d):
	}
}

// blockedWriter stops like a host that no longer reads its pipe.
type blockedWriter struct {
	entered chan struct{}
	once    sync.Once
	release chan struct{}
}

func (w *blockedWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	return len(p), nil
}

func (w *blockedWriter) Close() error { return nil }

// A host that stops reading must not keep followers, sessions or stream places.
func TestMCPEventsStreamSurvivesBlockedOutput(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"cancelled", "disconnected", "full", "stopped"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			cluster := newEventCluster(t, true, "first")
			out := &blockedWriter{entered: make(chan struct{}), release: make(chan struct{})}
			t.Cleanup(func() { close(out.release) })
			serverIn, clientOut := io.Pipe()
			ctx, stop := context.WithCancel(t.Context())
			t.Cleanup(stop)
			served := make(chan error, 1)
			go func() {
				served <- cluster.c.serveMCP(ctx, &mcp.IOTransport{Reader: serverIn, Writer: out}, time.Second)
			}()
			raw := &rawMCP{t: t, in: clientOut}
			raw.request(1, "events/stream", map[string]any{"name": "control.event", "heartbeatMs": 1000})
			select {
			case <-out.entered: // The first notification is stuck.
			case <-time.After(20 * time.Second):
				t.Fatal("nothing was written")
			}
			following := func() bool {
				cluster.c.eventSessions.mu.Lock()
				defer cluster.c.eventSessions.mu.Unlock()
				return cluster.c.eventSessions.current != nil
			}
			if !following() {
				t.Fatal("the stream does not follow")
			}
			started := time.Now()
			switch how {
			case "cancelled":
				raw.cancel(1)
			case "disconnected":
				_ = clientOut.Close()
			case "stopped":
				stop()
			case "full":
				// Each event is close to the largest, so a few fill the queue.
				data := model.JSON(map[string]string{"text": strings.Repeat("x", 15<<10)})
				for i := range 70 {
					if _, err := cluster.c.Events().Emit(cluster.ctx, "first", model.EventEmitRequest{Type: "a", Data: data, ID: fmt.Sprint("e", i)}); err != nil {
						break // The node limits how fast it records events.
					}
				}
			}
			waitFor(t, func() bool { return !following() })
			if elapsed := time.Since(started); how != "full" && elapsed > 3*time.Second {
				t.Fatal("released after", elapsed)
			}
			if how == "stopped" {
				stop()
			} else {
				_ = clientOut.Close()
			}
			select {
			case <-served:
			case <-time.After(10 * time.Second):
				t.Fatal("a stuck write kept the server from stopping")
			}
		})
	}
}

func TestEventOutputBoundsOneStreamOnly(t *testing.T) {
	t.Parallel()
	var written []string
	gate := make(chan struct{})
	out := newEventOutput(t.Context(), func(_ context.Context, message jsonrpc.Message) error {
		<-gate
		written = append(written, string(message.(*jsonrpc.Request).Params))
		return nil
	})
	id := func(v any) jsonrpc.ID {
		id, err := jsonrpc.MakeID(v)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	full, other := out.stream(id("full")), out.stream(id("other"))
	for i := range maxMCPStreamMessages {
		if err := full.send(t.Context(), "event", map[string]any{"n": i}); err != nil {
			t.Fatal(i, err)
		}
	}
	started := time.Now()
	if err := full.send(t.Context(), "event", map[string]any{"n": -1}); !errors.Is(err, errEventOutput) || time.Since(started) < mcpStreamStall {
		t.Fatal("full queue", err, time.Since(started))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := full.send(ctx, "event", map[string]any{}); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled send", err)
	}
	if err := other.send(t.Context(), "event", map[string]any{"n": "other"}); err != nil {
		t.Fatal("another stream", err)
	}
	// What a finished stream queued is not delivered, except the one in writing.
	full.discard()
	close(gate)
	other.flush(t.Context())
	out.mu.Lock()
	defer out.mu.Unlock()
	if len(written) != 2 || !strings.Contains(written[0], `"n":0`) || !strings.Contains(written[1], `"n":"other"`) || full.messages != 0 || full.bytes != 0 || other.messages != 0 {
		t.Fatal(written, full.messages, full.bytes, other.messages)
	}
}

// versionedTransport can serve only some protocol versions.
type versionedTransport struct{ mcp.Transport }

func (versionedTransport) SupportsProtocolVersion(version string) bool {
	return version == "2025-11-25"
}

func TestMCPPushNeedsAVerifiedTransport(t *testing.T) {
	t.Parallel()
	if c := (&connectionCapture{Transport: versionedTransport{}}); c.SupportsProtocolVersion("2026-07-28") || !c.SupportsProtocolVersion("2025-11-25") {
		t.Fatal("the transport's versions are hidden")
	}
	if c := (&connectionCapture{Transport: &mcp.StdioTransport{}}); !c.SupportsProtocolVersion("2026-07-28") {
		t.Fatal("a transport without the method supports every version")
	}
	raw, _ := serveRawMCP(t, func(ctx context.Context, transport mcp.Transport) error {
		return (Client{}).ServeMCP(ctx, struct{ mcp.Transport }{transport})
	})
	raw.request(1, "events/list", nil)
	if result := string(raw.response("1").Result); !strings.Contains(result, `"delivery":["poll"]`) {
		t.Fatal("push on an unknown transport", result)
	}
}

type pushProbeParams struct {
	mcp.ParamsBase
	requestID jsonrpc.ID
	Count     int `json:"count"`
}

type pushProbeResult struct {
	mcp.ResultBase
}

// The SDK has no exported way to send a notification it does not define. These
// are the properties events/stream needs from it instead, checked without any
// Control code: a custom request handler runs alongside other requests, learns
// its own request ID, can write notifications to the transport connection while
// it is open, and ends on a peer's cancellation or when the peer goes away.
func TestSDKCustomRequestCanStreamNotifications(t *testing.T) {
	ended := make(chan error, 4)
	run := func(ctx context.Context, transport mcp.Transport) error {
		server := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "1"}, nil)
		capture := &connectionCapture{Transport: transport}
		server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if method == "probe/stream" {
					req.GetParams().(*pushProbeParams).requestID = req.GetID()
				}
				return next(ctx, method, req)
			}
		})
		err := mcp.AddReceivingCustomMethod(server, "probe/stream", func(ctx context.Context, _ *mcp.ServerSession, probe *pushProbeParams) (*pushProbeResult, error) {
			for i := range probe.Count {
				params := model.JSON(map[string]any{"n": i, "_meta": map[string]any{mcp.MetaKeySubscriptionID: probe.requestID.Raw()}})
				if err := capture.connection().Write(ctx, &jsonrpc.Request{Method: "notifications/probe", Params: params}); err != nil {
					return nil, err
				}
			}
			<-ctx.Done()
			ended <- context.Cause(ctx)
			return &pushProbeResult{}, nil
		})
		if err != nil {
			return err
		}
		return server.Run(ctx, capture)
	}
	raw, _ := serveRawMCP(t, run)
	// Two streams with different ID types share the connection.
	raw.request(7, "probe/stream", map[string]any{"count": 2})
	raw.request("b", "probe/stream", map[string]any{"count": 2})
	counts := map[string]int{}
	for range 4 {
		message := raw.next()
		var params struct {
			N    int                        `json:"n"`
			Meta map[string]json.RawMessage `json:"_meta"`
		}
		if err := json.Unmarshal(message.Params, &params); err != nil || message.Method != "notifications/probe" || len(message.ID) != 0 {
			t.Fatalf("not a notification: %+v, %v", message, err)
		}
		id := string(params.Meta[mcp.MetaKeySubscriptionID])
		if params.N != counts[id] {
			t.Fatalf("stream %s is out of order: %d", id, params.N)
		}
		counts[id]++
	}
	if counts["7"] != 2 || counts[`"b"`] != 2 {
		t.Fatal("subscription IDs do not match the requests", counts)
	}
	// Open streams do not hold up other requests.
	raw.request(8, "tools/list", nil)
	if message := raw.next(); string(message.ID) != "8" || message.Error != nil {
		t.Fatalf("request beside open streams: %+v", message)
	}
	raw.cancel(7)
	select {
	case cause := <-ended:
		if !errors.Is(cause, context.Canceled) {
			t.Fatal("cancellation cause", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not reach the handler")
	}
	// This revision sends no response to a cancelled request.
	raw.quiet(200 * time.Millisecond)
	raw.request(9, "tools/list", nil)
	if message := raw.next(); string(message.ID) != "9" {
		t.Fatalf("session after a cancelled stream: %+v", message)
	}
	// The remaining stream ends when the client goes away.
	if err := raw.in.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case cause := <-ended:
		if cause == nil {
			t.Fatal("no cause after the client disconnected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a disconnected client's stream kept running")
	}
	select {
	case err := <-raw.done:
		if err != nil {
			t.Fatal("server run", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server still running")
	}
}
