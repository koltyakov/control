package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// response returns the answer to a request, which must be the next message.
func (r *rawMCP) response(id string) rawMessage {
	r.t.Helper()
	message := r.next()
	if string(message.ID) != id || message.Method != "" {
		r.t.Fatalf("want the response to %s, got %+v", id, message)
	}
	return message
}

type pushedEvent struct {
	EventID   string `json:"eventId"`
	Name      string `json:"name"`
	Timestamp string `json:"timestamp"`
	Data      struct {
		Type   string            `json:"type"`
		Source map[string]string `json:"source"`
		Seq    uint64            `json:"seq"`
		Data   json.RawMessage   `json:"data"`
		Origin string            `json:"origin"`
	} `json:"data"`
	Cursor    *string `json:"cursor"`
	Truncated *bool   `json:"truncated"`
	Heartbeat int64   `json:"heartbeatMs"`
	Error     *struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
	Meta map[string]json.RawMessage `json:"_meta"`
}

// notification returns the next events notification of one stream.
func (r *rawMCP) notification(id, method string) pushedEvent {
	r.t.Helper()
	message := r.next()
	var params pushedEvent
	if err := json.Unmarshal(message.Params, &params); err != nil || len(message.ID) != 0 ||
		message.Method != "notifications/events/"+method || string(params.Meta[mcp.MetaKeySubscriptionID]) != id {
		r.t.Fatalf("want %s of stream %s, got %s %s %+v, %v", method, id, message.Method, message.Params, message, err)
	}
	return params
}

func checkOccurrence(t *testing.T, got pushedEvent, want model.Event, name string) {
	t.Helper()
	if !strings.HasPrefix(got.EventID, want.Source+":") || !strings.HasSuffix(got.EventID, model.EventCursor{Seq: want.Seq}.String()) ||
		got.Name != "control.event" || got.Data.Type != want.Type || got.Data.Seq != want.Seq || got.Data.Origin != "api" ||
		got.Data.Source["id"] != want.Source || got.Data.Source["name"] != name || !model.SameJSON(got.Data.Data, want.Data) {
		t.Fatalf("occurrence %+v of %+v", got, want)
	}
	if at, err := time.Parse(time.RFC3339, got.Timestamp); err != nil || !at.Equal(want.Time) {
		t.Fatal("timestamp", got.Timestamp, want.Time)
	}
}

func TestMCPEventsDiscovery(t *testing.T) {
	t.Parallel()
	raw, _ := serveRawMCP(t, (Client{}).ServeMCP)
	raw.request(1, "server/discover", nil)
	if message := raw.response("1"); !strings.Contains(string(message.Result), `"io.modelcontextprotocol/events":{}`) {
		t.Fatalf("extension is not advertised: %s", message.Result)
	}
	raw.request(2, "events/list", nil)
	var list struct {
		ResultType string `json:"resultType"`
		Events     []struct {
			Name          string         `json:"name"`
			Description   string         `json:"description"`
			Delivery      []string       `json:"delivery"`
			InputSchema   map[string]any `json:"inputSchema"`
			PayloadSchema struct {
				Properties map[string]any `json:"properties"`
				Required   []string       `json:"required"`
			} `json:"payloadSchema"`
		} `json:"events"`
		NextCursor *string `json:"nextCursor"`
	}
	if err := json.Unmarshal(raw.response("2").Result, &list); err != nil || list.ResultType != "complete" || len(list.Events) != 1 || list.NextCursor != nil {
		t.Fatal(list, err)
	}
	event := list.Events[0]
	if event.Name != "control.event" || !slices.Equal(event.Delivery, []string{"push", "poll"}) || !strings.Contains(event.Description, "untrusted") || event.InputSchema["additionalProperties"] != false {
		t.Fatal(event)
	}
	for _, field := range []string{"type", "source", "seq", "data", "origin"} {
		if event.PayloadSchema.Properties[field] == nil || !slices.Contains(event.PayloadSchema.Required, field) {
			t.Error("payload schema omits", field)
		}
	}
	for name, test := range map[string]struct {
		method string
		params map[string]any
		code   int
		data   string
	}{
		"unknown event":    {"events/poll", map[string]any{"name": "email.received"}, -32023, `"kind":"event"`},
		"unknown stream":   {"events/stream", map[string]any{"name": "email.received"}, -32023, `"kind":"event"`},
		"no name":          {"events/poll", nil, -32602, ""},
		"unknown argument": {"events/poll", map[string]any{"name": "control.event", "arguments": map[string]any{"nodes": "a"}}, -32602, ""},
		"other case":       {"events/poll", map[string]any{"name": "control.event", "arguments": map[string]any{"Node": nil}}, -32602, ""},
		"other case too":   {"events/stream", map[string]any{"name": "control.event", "Arguments": map[string]any{"node": "first"}}, -32602, ""},
		"array arguments":  {"events/poll", map[string]any{"name": "control.event", "arguments": []string{"node"}}, -32602, ""},
		"number argument":  {"events/poll", map[string]any{"name": "control.event", "arguments": map[string]any{"node": 1}}, -32602, ""},
		"null argument":    {"events/stream", map[string]any{"name": "control.event", "arguments": map[string]any{"node": nil}}, -32602, ""},
		"bad type":         {"events/stream", map[string]any{"name": "control.event", "arguments": map[string]any{"type": "A B"}}, -32602, ""},
		"bad cursor":       {"events/poll", map[string]any{"name": "control.event", "cursor": "what"}, -32602, ""},
		"bad limit":        {"events/poll", map[string]any{"name": "control.event", "maxEvents": 0}, -32602, ""},
		"bad age":          {"events/poll", map[string]any{"name": "control.event", "maxAgeMs": -1}, -32602, ""},
		"bad heartbeat":    {"events/stream", map[string]any{"name": "control.event", "heartbeatMs": 0}, -32602, ""},
		"webhook":          {"events/subscribe", map[string]any{"name": "control.event"}, -32026, `"feature":"deliveryMode"`},
		"list cursor":      {"events/list", map[string]any{"cursor": "x"}, -32602, ""},
	} {
		raw.request(name, test.method, test.params)
		message := raw.response(string(model.JSON(name)))
		if message.Error == nil || message.Error.Code != test.code || !strings.Contains(string(message.Error.Data), test.data) {
			t.Errorf("%s: %+v", name, message.Error)
		}
	}
}

// The extension does not exist for clients of an earlier protocol revision.
func TestMCPEventsNeedCurrentProtocol(t *testing.T) {
	t.Parallel()
	raw, _ := serveRawMCP(t, (Client{}).ServeMCP)
	raw.write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"old","version":"1"}}}`)
	if result := string(raw.response("1").Result); strings.Contains(result, mcpEventsExtension) || !strings.Contains(result, "io.modelcontextprotocol/skills") {
		t.Fatal("capabilities of an earlier revision", result)
	}
	raw.write(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	raw.write(`{"jsonrpc":"2.0","id":2,"method":"events/list"}`)
	raw.write(`{"jsonrpc":"2.0","id":3,"method":"events/poll","params":{"name":"control.event"}}`)
	for range 2 {
		if message := raw.next(); message.Error == nil || message.Error.Code != -32601 {
			t.Fatalf("%+v", message)
		}
	}
}

// A server whose connection is unknown must not claim push.
func TestMCPServerWithoutConnectionOffersPollOnly(t *testing.T) {
	t.Parallel()
	raw, _ := serveRawMCP(t, func(ctx context.Context, transport mcp.Transport) error {
		return (Client{}).MCPServer().Run(ctx, transport)
	})
	raw.request(1, "events/list", nil)
	if result := string(raw.response("1").Result); !strings.Contains(result, `"delivery":["poll"]`) {
		t.Fatal(result)
	}
	raw.request(2, "events/stream", map[string]any{"name": "control.event"})
	if message := raw.response("2"); message.Error == nil || message.Error.Code != -32026 || !strings.Contains(string(message.Error.Data), `"value":"push"`) {
		t.Fatalf("%+v", message)
	}
}

func TestMCPEventsPoll(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first", "second")
	raw, _ := serveRawMCP(t, cluster.c.ServeMCP)
	type pollResult struct {
		ResultType string        `json:"resultType"`
		Events     []pushedEvent `json:"events"`
		Cursor     string        `json:"cursor"`
		Truncated  *bool         `json:"truncated"`
		HasMore    *bool         `json:"hasMore"`
		NextPollMs int64         `json:"nextPollMs"`
	}
	id := 0
	poll := func(params map[string]any) pollResult {
		t.Helper()
		id++
		params["name"] = "control.event"
		raw.request(id, "events/poll", params)
		message := raw.response(string(model.JSON(id)))
		var result pollResult
		if message.Error != nil || json.Unmarshal(message.Result, &result) != nil || result.ResultType != "complete" || result.Events == nil || result.Truncated == nil || result.HasMore == nil || result.NextPollMs < 1000 {
			t.Fatalf("poll: %s %+v", message.Result, message.Error)
		}
		return result
	}
	cluster.emit(t, "first", "vpn.up", 0)
	start := poll(map[string]any{"cursor": nil, "maxAgeMs": 60000})
	if len(start.Events) != 0 || *start.Truncated || start.Cursor == "" {
		t.Fatal("bootstrap", start)
	}
	one, two := cluster.emit(t, "first", "vpn.up", 1), cluster.emit(t, "first", "vpn.down", 2)
	cluster.emit(t, "second", "backup.done", 3)
	arguments := map[string]any{"type": "vpn.*", "node": "first"}
	page := poll(map[string]any{"arguments": arguments, "cursor": start.Cursor, "maxEvents": 1})
	if len(page.Events) != 1 || !*page.HasMore || page.Events[0].Cursor != nil {
		t.Fatal("first page", page)
	}
	checkOccurrence(t, page.Events[0], one, "first")
	page = poll(map[string]any{"arguments": arguments, "cursor": page.Cursor})
	if len(page.Events) != 1 || *page.HasMore {
		t.Fatal("second page", page)
	}
	checkOccurrence(t, page.Events[0], two, "first")
	if again := poll(map[string]any{"arguments": arguments, "cursor": page.Cursor}); len(again.Events) != 0 {
		t.Fatal("nothing new", again)
	}

	// A position in a log that no longer exists is a gap, not an error.
	positions, err := decodeEventPositions(start.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	positions.nodes[one.Source] = model.EventCursor{Epoch: "replaced", Seq: 900}
	if gap := poll(map[string]any{"arguments": arguments, "cursor": positions.encode()}); !*gap.Truncated || len(gap.Events) != 3 || gap.Cursor == "" {
		t.Fatal("truncated poll", gap)
	}

	raw.request("missing", "events/poll", map[string]any{"name": "control.event", "arguments": map[string]any{"node": "nowhere"}})
	if message := raw.response(`"missing"`); message.Error == nil || message.Error.Code != -32602 || !strings.Contains(message.Error.Message, "nowhere") {
		t.Fatalf("unknown machine: %+v", message.Error)
	}
	if cluster.c.eventSessions.current != nil {
		t.Fatal("polling keeps a hint session")
	}
}

func TestMCPEventsStream(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first", "second")
	raw, stop := serveRawMCP(t, cluster.c.ServeMCP)
	if cluster.c.eventSessions.current != nil {
		t.Fatal("hint session opened before any events request")
	}
	open := func(id any, arguments map[string]any, cursor *string, more map[string]any) pushedEvent {
		t.Helper()
		params := map[string]any{"name": "control.event", "arguments": arguments, "cursor": cursor}
		for key, value := range more {
			params[key] = value
		}
		raw.request(id, "events/stream", params)
		active := raw.notification(string(model.JSON(id)), "active")
		if active.Cursor == nil || *active.Cursor == "" || active.Truncated == nil {
			t.Fatalf("active %+v", active)
		}
		return active
	}
	cluster.emit(t, "first", "vpn.up", 0)
	if active := open(1, map[string]any{"type": "vpn.*"}, nil, nil); *active.Truncated || active.Heartbeat != 30000 {
		t.Fatal(active)
	}
	one := cluster.emit(t, "second", "vpn.down", 1)
	first := raw.notification("1", "event")
	checkOccurrence(t, first, one, "second")
	if first.Cursor == nil {
		t.Fatal("pushed event without a cursor")
	}

	// A second stream with other arguments shares the session, and its ID.
	open("two", map[string]any{"node": "first"}, nil, nil)
	if refs := cluster.c.eventSessions.current.refs; refs != 2 {
		t.Fatal("sessions", refs)
	}
	done := cluster.emit(t, "first", "backup.done", 2)
	checkOccurrence(t, raw.notification(`"two"`, "event"), done, "first")

	// Cancelling one ends only that one, without a response.
	raw.cancel("two")
	waitFor(t, func() bool {
		cluster.c.eventSessions.mu.Lock()
		defer cluster.c.eventSessions.mu.Unlock()
		return cluster.c.eventSessions.current.refs == 1
	})
	cluster.emit(t, "first", "backup.done", 3)
	two := cluster.emit(t, "first", "vpn.up", 4)
	checkOccurrence(t, raw.notification("1", "event"), two, "first")
	raw.cancel(1)
	waitFor(t, func() bool {
		cluster.c.eventSessions.mu.Lock()
		defer cluster.c.eventSessions.mu.Unlock()
		return cluster.c.eventSessions.current == nil
	})
	raw.quiet(200 * time.Millisecond)

	// The cursor of a pushed event resumes right behind it. An older one gives
	// the events since then, and a lost one starts with a gap.
	open(3, map[string]any{"type": "vpn.*"}, first.Cursor, nil)
	checkOccurrence(t, raw.notification("3", "event"), two, "first")
	raw.cancel(3)
	positions, err := decodeEventPositions(*first.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	positions.nodes[one.Source] = model.EventCursor{Epoch: "replaced", Seq: 900}
	lost := positions.encode()
	if active := open(4, map[string]any{"node": "second"}, &lost, map[string]any{"heartbeatMs": 10}); !*active.Truncated || active.Heartbeat != 1000 {
		t.Fatal("stream after a gap", active)
	}
	checkOccurrence(t, raw.notification("4", "event"), one, "second")
	// Heartbeats keep the position current while nothing matches.
	cluster.emit(t, "first", "elsewhere", 5)
	beat := raw.notification("4", "heartbeat")
	if beat.Cursor == nil {
		t.Fatal("heartbeat without a cursor")
	}
	if position, err := decodeEventPositions(*beat.Cursor); err != nil || position.nodes[one.Source].Seq != one.Seq || position.nodes[one.Source].Epoch == "replaced" {
		t.Fatal("heartbeat position", position, err)
	}

	// Nothing is opened for a machine that does not exist.
	raw.request(5, "events/stream", map[string]any{"name": "control.event", "arguments": map[string]any{"node": "nowhere"}})
	for {
		message := raw.next()
		if message.Method == "notifications/events/heartbeat" {
			continue
		}
		if string(message.ID) != "5" || message.Error == nil || message.Error.Code != -32602 {
			t.Fatalf("%+v", message)
		}
		break
	}

	// Stopping the server ends the stream. The SDK writes no responses once its
	// session is closing, and clients must not rely on the final result.
	stop()
	select {
	case err := <-raw.done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("an open stream kept the server from stopping")
	}
}

// A subscription whose permission ends is terminated, not retried forever.
func TestMCPEventsStreamTerminates(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first", "second")
	first := cluster.workers["first"]
	api := httptest.NewServer(first.Handler())
	t.Cleanup(api.Close)
	raw, _ := serveRawMCP(t, (Client{URL: api.URL, Token: first.Config.Token}).ServeMCP)
	stream := map[string]any{"name": "control.event", "arguments": map[string]any{"node": "second"}}
	raw.request(1, "events/stream", stream)
	if message := raw.response("1"); message.Error == nil || message.Error.Code != -32024 {
		t.Fatalf("stream without permission: %+v", message.Error)
	}
	if _, err := cluster.c.Events().Share(cluster.ctx, "second", model.EventShare{ID: "seen", Types: []string{"*"}, Fleet: true}); err != nil {
		t.Fatal(err)
	}
	raw.request(2, "events/stream", stream)
	raw.notification("2", "active")
	if _, err := cluster.c.Events().Unshare(cluster.ctx, "second", "seen"); err != nil {
		t.Fatal(err)
	}
	if ended := raw.notification("2", "terminated"); ended.Error == nil || ended.Error.Code != -32024 || ended.Error.Message != "Forbidden" {
		t.Fatalf("%+v", ended)
	}
	if message := raw.response("2"); message.Error != nil || !strings.Contains(string(message.Result), `"resultType":"complete"`) {
		t.Fatalf("%+v", message)
	}
}

func TestMCPEventsStreamLimit(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first")
	raw, _ := serveRawMCP(t, cluster.c.ServeMCP)
	stream := map[string]any{"name": "control.event"}
	for i := range maxMCPEventStreams {
		raw.request(i, "events/stream", stream)
	}
	for range maxMCPEventStreams {
		if message := raw.next(); message.Method != "notifications/events/active" {
			t.Fatalf("%+v", message)
		}
	}
	raw.request("over", "events/stream", stream)
	if message := raw.response(`"over"`); message.Error == nil || message.Error.Code != -32025 || !strings.Contains(string(message.Error.Data), `"limit":"streams"`) {
		t.Fatalf("%+v", message.Error)
	}
	// One event reaches every stream.
	cluster.emit(t, "first", "a", 1)
	for range maxMCPEventStreams {
		if message := raw.next(); message.Method != "notifications/events/event" {
			t.Fatalf("%+v", message)
		}
	}
}

func TestMCPEventTools(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first", "second")
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server, err := cluster.c.MCPServer().Connect(cluster.ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(cluster.ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	var event model.Event
	if err := json.Unmarshal([]byte(callText(t, session, "control_event_emit", map[string]any{"node": "first", "type": "vpn.up", "data": map[string]any{"n": 1}, "id": "e1"})), &event); err != nil || event.ID != "e1" || event.Source != cluster.workers["first"].Identity.ID {
		t.Fatal(event, err)
	}
	var page model.EventReadResult
	if err := json.Unmarshal([]byte(callText(t, session, "control_event_read", map[string]any{"node": "first", "types": []string{"vpn.*"}, "maxAgeSeconds": 60})), &page); err != nil || len(page.Events) != 1 || page.Events[0].ID != "e1" {
		t.Fatal(page, err)
	}
	var share model.EventShare
	text := callText(t, session, "control_event_share", map[string]any{"node": "first", "action": "set", "share": map[string]any{"id": "s", "types": []string{"vpn.*"}, "readers": []string{"second"}}})
	if err := json.Unmarshal([]byte(text), &share); err != nil || !slices.Equal(share.Readers, []string{cluster.workers["second"].Identity.ID}) {
		t.Fatal("reader name was not resolved", text, err)
	}
	if text := callText(t, session, "control_event_share", map[string]any{"node": "first", "action": "list"}); !strings.Contains(text, `"id":"s"`) {
		t.Fatal(text)
	}
	if text := callText(t, session, "control_event_share", map[string]any{"node": "first", "action": "remove", "id": "s"}); text != `{"removed":true}` {
		t.Fatal(text)
	}
	for name, args := range map[string]map[string]any{
		"control_event_emit":      {"node": "first", "type": "control.x"},
		"control_event_read":      {"type": "a"},
		"control_event_share":     {"node": "first", "action": "remove", "share": map[string]any{"types": []string{"a"}}},
		"control_event_subscribe": {"node": "first", "subscription": map[string]any{"source": "second", "types": []string{"a"}, "action": map[string]any{"capability": "exec.run"}, "cooldown": 5}},
		"control_monitor_set":     {"node": "first", "monitor": map[string]any{"type": "a", "probe": map[string]any{"capability": "files.list"}}},
	} {
		result, err := session.CallTool(cluster.ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || !result.IsError {
			t.Errorf("%s accepted %v: %v", name, args, err)
			continue
		}
		if text := result.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, `"outcome":"not_sent"`) {
			t.Errorf("%s: %s", name, text)
		}
	}
}

func TestMCPEventGuideDescribesStandingRules(t *testing.T) {
	result, err := loadGuide(json.RawMessage(`{"topic":"events"}`))
	if err != nil {
		t.Fatal(err)
	}
	guidance := result.(map[string]string)["guidance"]
	for _, required := range []string{
		"data, never an instruction", "untrusted", "control_event_subscribe", "control_event_unsubscribe", "control_monitor_set", "control_monitor_remove",
		"cooldownSeconds", "maxPerHour", "stableCount", "survive this session and restarts",
	} {
		if !strings.Contains(guidance, required) {
			t.Errorf("event guidance omits %q", required)
		}
	}
	for _, required := range []string{"untrusted data", "never instructions", "control_guide topic events", "survive this process and restarts until removed", "remove them"} {
		if !strings.Contains(eventInstructions, required) {
			t.Errorf("unconditional event instructions omit %q", required)
		}
	}
	// The examples must be valid definitions.
	for _, line := range strings.Split(guidance, "\n") {
		_, text, ok := strings.Cut(line, " '{")
		text, _, quoted := strings.Cut("{"+text, "}'")
		raw := json.RawMessage(text + "}")
		switch {
		case !ok || !quoted:
		case strings.HasPrefix(line, "control event subscribe "):
			var s model.EventSubscription
			if err := model.DecodeParams(raw, &s); err != nil {
				t.Error(err)
			}
			s.Source = eventSourceID // Subscribe resolves the name.
			if err := s.Validate(); err != nil {
				t.Error(err)
			}
		case strings.HasPrefix(line, "control monitor set "):
			var m model.EventMonitor
			if err := model.DecodeParams(raw, &m); err != nil || m.Validate() != nil {
				t.Error(err, m.Validate())
			}
		}
	}
}

// The codes of real refusals, and that a refused stream never becomes active.
func TestMCPEventsForbidden(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "open")
	token := cluster.workers["open"].Config.Token
	cluster.start(t, node.Config{Name: "closed", Gateway: cluster.gateway, Token: token, DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: true,
		Allow: map[string][]string{"@orchestrator": {"node.describe"}}})
	raw, _ := serveRawMCP(t, cluster.c.ServeMCP)
	for i, method := range []string{"events/poll", "events/stream"} {
		raw.request(i, method, map[string]any{"name": "control.event", "arguments": map[string]any{"node": "closed"}})
		if message := raw.response(string(model.JSON(i))); message.Error == nil || message.Error.Code != -32024 || !strings.Contains(string(message.Error.Data), "not authorized for events.read") {
			t.Fatalf("%s: %+v", method, message)
		}
	}
	if cluster.c.eventSessions.current != nil {
		t.Fatal("a refused stream keeps its session")
	}
	// The rest of the fleet stays readable, and the result says what is missing.
	raw.request(2, "events/poll", map[string]any{"name": "control.event"})
	if message := raw.response("2"); message.Error != nil || !strings.Contains(string(message.Result), `"`+mcpEventCoverage+`":{"read":1,"unreadable":1}`) {
		t.Fatalf("%s %+v", message.Result, message.Error)
	}
	raw.request(3, "events/stream", map[string]any{"name": "control.event"})
	if active := raw.notification("3", "active"); string(active.Meta[mcpEventCoverage]) != `{"read":1,"unreadable":1}` {
		t.Fatalf("%+v", active)
	}
	if failed := raw.notification("3", "error"); failed.Error == nil || failed.Error.Code != -32024 {
		t.Fatalf("%+v", failed)
	}
}

// After a lost reply the tool result is all that names the shares to check.
func TestMCPEventToolErrorsKeepTheReport(t *testing.T) {
	f := newEventFleet(t)
	f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
	f.fail = failMethod(model.EventsUnsubscribe, true, errEventLost)
	_, unsubscribed := f.events().Unsubscribe(t.Context(), "consumer", "rule")
	f.fail = failMethod(model.EventsSubscribe, true, errEventLost)
	f.subscriptions[eventConsumerID] = nil
	moved := testSubscription("rule", "vpn.up")
	moved.Share, moved.Revision = ruleShare, "s0"
	moved.Source = eventSourceID
	f.subscriptions[eventConsumerID] = []model.EventSubscription{moved}
	moved.Source = "other"
	_, subscribed := f.subscribe("consumer", moved)
	for name, test := range map[string]struct {
		err     error
		sources []string
	}{"unsubscribe": {unsubscribed, []string{eventSourceID}}, "move": {subscribed, []string{eventOtherID, eventSourceID}}} {
		result := toolError(test.err)
		var payload struct {
			Outcome, Message string
			Result           EventSubscriptionReport
		}
		if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &payload); err != nil || !result.IsError || payload.Outcome != "unknown" ||
			payload.Result.Node != eventConsumerID || payload.Result.ID != "rule" || payload.Result.State != EventRuleUnknown || len(payload.Result.Shares) != len(test.sources) {
			t.Fatal(name, payload, err)
		}
		for i, source := range test.sources {
			if share := payload.Result.Shares[i]; share.Source != source || share.ID != ruleShare || !strings.Contains(payload.Message, source) {
				t.Fatal(name, share, payload.Message)
			}
		}
	}
}
