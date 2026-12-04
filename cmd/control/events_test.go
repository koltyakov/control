package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/model"
)

const (
	cliSourceID   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	cliConsumerID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// eventAPI answers event methods and records them as "target method params".
type eventAPI struct {
	mu    sync.Mutex
	calls []string
}

func (a *eventAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var call model.APICall
	if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(model.Response{Result: a.answer(call.Target, call.Method, call.Params)})
}

func (a *eventAPI) answer(target, method string, params json.RawMessage) json.RawMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	if method == "nodes.list" {
		return model.JSON([]model.Node{{ID: cliSourceID, Name: "source", Online: true}, {ID: cliConsumerID, Name: "consumer", Online: true}})
	}
	a.calls = append(a.calls, target+" "+method+" "+string(params))
	switch method {
	case model.EventsEmit, model.MonitorsSet:
		return params
	case model.EventsSubscribe:
		var s model.EventSubscription
		_ = json.Unmarshal(params, &s)
		s.IfRevision, s.Revision = "", "s1"
		return model.JSON(s)
	case model.EventsShare:
		var share model.EventShare
		_ = json.Unmarshal(params, &share)
		share.IfRevision, share.Revision = "", "r1"
		return model.JSON(share)
	case model.EventsRead:
		return model.JSON(model.EventReadResult{Events: []model.Event{}, Cursor: "e:1", Epoch: "e"})
	case model.EventsShares, model.EventsSubscriptions, model.MonitorsList:
		return json.RawMessage(`[]`)
	case model.EventsUnshare, model.EventsUnsubscribe, model.MonitorsRemove:
		return json.RawMessage(`{"removed":true}`)
	}
	return json.RawMessage(`{}`)
}

func (a *eventAPI) take() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	calls := a.calls
	a.calls = nil
	return calls
}

func TestEventCommands(t *testing.T) {
	t.Setenv(model.EventHopsEnv, "")
	api := &eventAPI{}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	control := func(args ...string) (string, error) {
		return captureUpdatePushOutput(t, func() error {
			return run(t.Context(), append([]string{"--api", server.URL}, args...))
		})
	}
	subscription := `{"id":"r","source":"source","types":["vpn.up"],"action":{"capability":"exec.run","args":{"command":"true"}}}`
	for _, test := range []struct {
		args string // Separated by "|".
		want []string
	}{
		{`event|emit|vpn.up|{"b":1}|--id|e1`, []string{` events.emit {"type":"vpn.up","data":{"b":1},"id":"e1"}`}},
		{`event|emit|--id|e1|--node|source|vpn.up`, []string{`source events.emit {"type":"vpn.up","id":"e1"}`}},
		{`event|read|source|--cursor|e:1|--type|a.*|--type|b|--limit|5|--max-age|1h`, []string{`source events.read {"cursor":"e:1","types":["a.*","b"],"limit":5,"maxAgeSeconds":3600}`}},
		{`event|share|source|{"id":"s","types":["a"],"readers":["consumer"]}`, []string{`source events.share {"id":"s","readers":["` + cliConsumerID + `"],"types":["a"]}`}},
		{`event|shares|source`, []string{`source events.shares {}`}},
		{`event|unshare|source|s`, []string{`source events.unshare {"id":"s"}`}},
		{`event|subscribe|consumer|` + subscription, []string{
			cliConsumerID + ` events.subscriptions {}`, cliSourceID + ` events.shares {}`,
			cliSourceID + ` events.share {"id":"sub-cd15fdfb6cb8848a7846fb44","ifRevision":"absent","readers":["` + cliConsumerID + `"],"types":["vpn.up"]}`,
			cliConsumerID + ` events.subscribe {"action":{"capability":"exec.run","args":{"command":"true"}},"id":"r","ifRevision":"absent","share":"sub-cd15fdfb6cb8848a7846fb44","source":"` + cliSourceID + `","types":["vpn.up"]}`,
		}},
		{`event|subscribe|--no-share|consumer|` + subscription, []string{
			cliConsumerID + ` events.subscriptions {}`,
			cliConsumerID + ` events.subscribe {"action":{"capability":"exec.run","args":{"command":"true"}},"id":"r","ifRevision":"absent","source":"` + cliSourceID + `","types":["vpn.up"]}`,
		}},
		{`event|subscriptions|consumer`, []string{`consumer events.subscriptions {}`}},
		{`event|unsubscribe|consumer|r`, []string{cliConsumerID + ` events.subscriptions {}`}},
		{`event|pause|consumer|r`, []string{`consumer events.pause {"id":"r","disabled":true}`}},
		{`event|resume|consumer|r`, []string{`consumer events.pause {"id":"r","disabled":false}`}},
		{`monitor|set|source|{"id":"m","type":"a","probe":{"capability":"exec.run","args":{"command":"true"}}}`, []string{`source monitors.set {"id":"m","intervalSeconds":0,"probe":{"capability":"exec.run","args":{"command":"true"}},"type":"a"}`}},
		{`monitor|list|source`, []string{`source monitors.list {}`}},
		{`monitor|remove|source|m`, []string{`source monitors.remove {"id":"m"}`}},
		{`monitor|pause|source|m`, []string{`source monitors.pause {"id":"m","disabled":true}`}},
		{`monitor|resume|source|m`, []string{`source monitors.pause {"id":"m","disabled":false}`}},
	} {
		output, err := control(strings.Split(test.args, "|")...)
		if got := api.take(); err != nil || !slices.Equal(got, test.want) || !json.Valid([]byte(output)) {
			t.Errorf("%s: %v\n got %q\nwant %q\noutput %s", test.args, err, got, test.want, output)
		}
	}
	for _, args := range []string{
		`event|emit`, `event|emit|control.x`, `event|emit|a|[1]`, `event|emit|a|{}|extra`, `event|read`, `event|read|source|--limit|0`, `event|read|source|--max-age|1500ms`,
		`event|share|source`, `event|share|source|{"type":"a"}`, `event|share|source|{"id":"sub-x","types":["a"],"fleet":true}`, `event|subscribe|consumer|{"id":"r","cooldown":5}`, `event|subscribe|nowhere|` + subscription,
		`event|pause|consumer`, `event|unknown|x`, `event|follow|source`, `event|follow|--cursor|e:1`, `event|follow|--type|A`,
		`monitor|set|source|{"id":"m"}`, `monitor|list`, `monitor|unknown|source`, `monitor|remove|source`,
	} {
		if _, err := control(strings.Split(args, "|")...); err == nil {
			t.Errorf("%s accepted", args)
		}
		if calls := api.take(); len(calls) != 0 {
			t.Errorf("%s sent %q", args, calls)
		}
	}
	for _, args := range [][]string{{"event"}, {"monitor", "--help"}, {"event", "read", "--help"}} {
		if _, err := control(args...); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// An action that emits must stay within the chain of events that started it.
func TestEventEmitForwardsHops(t *testing.T) {
	api := &eventAPI{}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	emit := func() error {
		_, err := captureUpdatePushOutput(t, func() error {
			return run(t.Context(), []string{"--api", server.URL, "event", "emit", "a", "--id", "e"})
		})
		return err
	}
	t.Setenv(model.EventHopsEnv, "3")
	if err := emit(); err != nil || !slices.Equal(api.take(), []string{` events.emit {"type":"a","id":"e","hops":3}`}) {
		t.Fatal(err)
	}
	for _, value := range []string{"-1", "many", "3 "} {
		t.Setenv(model.EventHopsEnv, value)
		if err := emit(); err == nil || len(api.take()) != 0 {
			t.Errorf("hops %q: %v", value, err)
		}
	}
}

// Without --node an event belongs to this host, even with an account login.
func TestEventEmitUsesLocalNode(t *testing.T) {
	t.Setenv(model.EventHopsEnv, "")
	api := &eventAPI{}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("gateway request %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(gateway.Close)
	c := (client.Client{URL: server.URL}).WithStandalone(t.Context(), client.StandaloneConfig{Gateway: client.Admin{URL: gateway.URL, Key: "key"}, StateDir: t.TempDir(), AccountRouting: true})
	t.Cleanup(func() { _ = c.Close() })
	if _, err := captureUpdatePushOutput(t, func() error { return newEventCLI(c).event(t.Context(), []string{"emit", "a", "--id", "e"}) }); err != nil {
		t.Fatal(err)
	}
	if calls := api.take(); !slices.Equal(calls, []string{` events.emit {"type":"a","id":"e"}`}) {
		t.Fatal(calls)
	}
}

func TestEventFollowOutput(t *testing.T) {
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	for _, asJSON := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		var reads int
		var mu sync.Mutex
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var call model.APICall
			_ = json.NewDecoder(r.Body).Decode(&call)
			var q model.EventReadRequest
			if call.Method == "nodes.list" {
				_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON([]model.Node{{ID: cliSourceID, Name: "source", Online: true}})})
				return
			}
			if call.Method == "node.describe" {
				_, _ = w.Write([]byte(`{"result":{"events":{"protocol":1,"methods":["events.read"]}}}`))
				return
			}
			_ = json.Unmarshal(call.Params, &q)
			mu.Lock()
			defer mu.Unlock()
			reads++
			page := model.EventReadResult{Events: []model.Event{}, Cursor: "e:1", Epoch: "e", Head: 1}
			if reads == 2 {
				// The payload tries to rewrite the terminal.
				page.Cursor, page.Head = "e:2", 2
				page.Events = append(page.Events, model.Event{Seq: 2, ID: "x", Type: "a.b", Time: at, Source: cliSourceID, Origin: "api", Data: json.RawMessage("{\"m\":\"\u009b2Jok\u202e\"}")})
			}
			if reads > 2 {
				cancel() // Interrupt once the event has been printed.
				page.Cursor, page.Head = "e:2", 2
			}
			_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON(page)})
		}))
		var stdout, stderr bytes.Buffer
		err := followEvents(ctx, client.Client{URL: server.URL}, client.EventFollowQuery{}, asJSON, &stdout, &stderr)
		server.Close()
		cancel()
		if err != nil {
			t.Fatal("an interrupted follow is not an error", err)
		}
		line, rest, _ := strings.Cut(stdout.String(), "\n")
		if rest != "" || strings.ContainsAny(line, "\u009b\u202e") || !strings.Contains(line, `\u009b2Jok\u202e`) {
			t.Fatalf("output %q", stdout.String())
		}
		cursor, ok := strings.CutPrefix(strings.TrimSpace(stderr.String()), "cursor ")
		if !ok || cursor == "" {
			t.Fatalf("no cursor to continue from: %q", stderr.String())
		}
		if !asJSON {
			if want := at.Local().Format(time.DateTime) + `  source  a.b  {"m":`; !strings.HasPrefix(line, want) {
				t.Fatalf("line %q, want %q", line, want)
			}
			continue
		}
		var event struct {
			model.Event
			SourceName, Epoch, Cursor string
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil || event.Seq != 2 || event.SourceName != "source" || event.Epoch != "e" || event.Cursor != cursor || !strings.Contains(string(event.Data), `\u009b`) {
			t.Fatal(event, err, cursor)
		}
	}
}

func TestVaultFrontendEventCommands(t *testing.T) {
	t.Setenv(model.EventHopsEnv, "")
	api := &eventAPI{}
	peer := &frontPeer{respond: func(op string, params json.RawMessage) (json.RawMessage, error) {
		if op == client.VaultOpMachines {
			return api.answer("", "nodes.list", params), nil
		}
		var call client.VaultCall
		if op != client.VaultOpCall || json.Unmarshal(params, &call) != nil {
			return nil, errors.New("unexpected operation " + op)
		}
		return api.answer(call.Target, call.Method, call.Params), nil
	}}
	stdout, _, err := runFront(t, peer, "event", "share", "source", `{"id":"s","types":["a"],"readers":["consumer"]}`)
	if err != nil || !strings.Contains(stdout, cliConsumerID) {
		t.Fatal(stdout, err)
	}
	if _, _, err := runFront(t, peer, "monitor", "list", "source"); err != nil {
		t.Fatal(err)
	}
	if calls := api.take(); len(calls) != 2 {
		t.Fatal(calls)
	}
	// Neither this host's node credential nor a held session is available.
	for _, args := range [][]string{{"event", "emit", "a"}, {"event", "follow"}} {
		if _, _, err := runFront(t, peer, args...); err == nil || !strings.Contains(err.Error(), "vault mode") || len(api.take()) != 0 {
			t.Fatal(args, err)
		}
	}
}

// Content from other machines must not reach the terminal as control
// characters, in results and errors alike, and JSON must stay JSON.
func TestEventOutputIsSafeToPrint(t *testing.T) {
	const hostile = "\u009b2J\u202e\u001b]0;x\u0007"
	reply := model.Response{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(server.Close)
	event := model.Event{Seq: 1, ID: "e", Type: "a", Time: time.Now().UTC(), Source: cliSourceID, Origin: "api", Data: model.JSON(map[string]string{"m": hostile})}
	for name, test := range map[string]struct {
		result any
		args   []string
	}{
		"read": {model.EventReadResult{Events: []model.Event{event}, Cursor: "e:1", Epoch: "e", Head: 1}, []string{"event", "read", "source"}},
		"emit": {event, []string{"event", "emit", "a"}},
		"list": {[]model.EventMonitorEntry{{Status: model.EventMonitorState{LastError: hostile}}}, []string{"monitor", "list", "source"}},
	} {
		reply = model.Response{Result: model.JSON(test.result)}
		output, err := captureUpdatePushOutput(t, func() error { return run(t.Context(), append([]string{"--api", server.URL}, test.args...)) })
		if err != nil || strings.ContainsAny(output, "\u009b\u202e\u001b\u0007") || !json.Valid([]byte(output)) || !strings.Contains(output, `\u009b2J`) {
			t.Errorf("%s: %q %v", name, output, err)
		}
		var decoded any
		if json.Unmarshal([]byte(output), &decoded) != nil || !model.SameJSON([]byte(output), reply.Result) {
			t.Errorf("%s changed the content: %s", name, output)
		}
	}
	reply = model.Response{Error: hostile}
	if err := run(t.Context(), []string{"--api", server.URL, "event", "read", "source"}); err == nil || strings.ContainsAny(err.Error(), "\u009b\u202e\u001b\u0007") {
		t.Errorf("error %q", err)
	}
	var stdout, stderr bytes.Buffer
	err := followEvents(t.Context(), client.Client{URL: server.URL}, client.EventFollowQuery{Cursor: "c1." + hostile}, false, &stdout, &stderr)
	if err == nil || stdout.Len()+stderr.Len() != 0 {
		t.Errorf("invalid cursor printed: %q %q %v", stdout.String(), stderr.String(), err)
	}
}

// A change that took effect is a success, also when the node could not wait for an
// earlier step. The output says both.
func TestEventCommandsWhileAStepIsPending(t *testing.T) {
	rule := model.EventSubscription{ID: "r", Source: "*", Types: []string{"x"}, Action: model.EventAction{Capability: "exec.run"}, Revision: "s1"}
	monitor := model.EventMonitor{ID: "m", Type: "x", Probe: model.EventAction{Capability: "exec.run"}}
	listed := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call model.APICall
		_ = json.NewDecoder(r.Body).Decode(&call)
		var response model.Response
		switch call.Method {
		case "nodes.list":
			response.Result = model.JSON([]model.Node{{ID: cliConsumerID, Name: "consumer"}})
		case model.EventsSubscriptions:
			entries := []model.EventSubscriptionEntry{}
			if listed {
				entries = append(entries, model.EventSubscriptionEntry{EventSubscription: rule})
			}
			response.Result = model.JSON(entries)
		case model.MonitorsList:
			response.Result = model.JSON([]model.EventMonitorEntry{{EventMonitor: monitor}})
		default:
			listed = true
			response = model.ErrorResponse(&model.RPCError{Code: model.EventStepPending, Outcome: "unknown", Message: "it is in effect, but a task has not settled yet"})
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()
	for _, args := range [][]string{
		{"event", "subscribe", "consumer", `{"id":"r","source":"*","types":["x"],"action":{"capability":"exec.run"}}`},
		{"event", "pause", "consumer", "r"},
		{"event", "resume", "consumer", "r"},
		{"event", "unsubscribe", "consumer", "r"},
		{"monitor", "set", "consumer", `{"id":"m","type":"x","probe":{"capability":"exec.run"}}`},
		{"monitor", "pause", "consumer", "m"},
		{"monitor", "resume", "consumer", "m"},
		{"monitor", "remove", "consumer", "m"},
	} {
		output, err := captureUpdatePushOutput(t, func() error { return run(t.Context(), append([]string{"--api", server.URL}, args...)) })
		var printed struct{ Note string }
		if err != nil || json.Unmarshal([]byte(output), &printed) != nil || !strings.Contains(printed.Note, "the change is in effect") || !strings.Contains(printed.Note, "had not settled when the node answered") {
			t.Errorf("%v: %v\n%s", args, err, output)
		}
	}
}

// After a lost reply the output is all that tells which shares to look at.
func TestEventRuleFailuresNameTheirShares(t *testing.T) {
	share := client.EventShareID(cliConsumerID, "r")
	moved := `{"id":"r","source":"other","types":["vpn.up"],"action":{"capability":"exec.run","args":{"command":"true"}}}`
	const otherID = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	for name, test := range map[string]struct {
		lost string
		args []string
		want []client.EventShareReport
	}{
		"unsubscribe": {model.EventsUnsubscribe, []string{"event", "unsubscribe", "consumer", "r"}, []client.EventShareReport{{Source: cliSourceID, ID: share, State: client.EventShareKept}}},
		"move": {model.EventsSubscribe, []string{"event", "subscribe", "consumer", moved}, []client.EventShareReport{
			{Source: otherID, ID: share, State: client.EventShareCreated}, {Source: cliSourceID, ID: share, State: client.EventShareKept}}},
	} {
		api := &eventAPI{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var call model.APICall
			_ = json.NewDecoder(r.Body).Decode(&call)
			var result any
			switch {
			case call.Method == test.lost:
				_ = api.answer(call.Target, call.Method, call.Params) // Applied, but the reply is lost.
				panic(http.ErrAbortHandler)
			case call.Method == "nodes.list":
				result = []model.Node{{ID: cliSourceID, Name: "source"}, {ID: cliConsumerID, Name: "consumer"}, {ID: otherID, Name: "other"}}
			case call.Method == model.EventsSubscriptions:
				result = []model.EventSubscriptionEntry{{EventSubscription: model.EventSubscription{ID: "r", Source: cliSourceID, Share: share, Types: []string{"vpn.up"}, Action: model.EventAction{Capability: "exec.run"}, Revision: "s0"}}}
			case call.Method == model.EventsShares && call.Target == cliSourceID:
				result = []model.EventShare{{ID: share, Types: []string{"vpn.up"}, Readers: []string{cliConsumerID}, Revision: "r0"}}
			default:
				result = api.answer(call.Target, call.Method, call.Params)
			}
			_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON(result)})
		}))
		output, err := captureUpdatePushOutput(t, func() error { return run(t.Context(), append([]string{"--api", server.URL}, test.args...)) })
		server.Close()
		var report client.EventSubscriptionReport
		if err == nil || json.Unmarshal([]byte(output), &report) != nil || report.State != client.EventRuleUnknown || report.Node != cliConsumerID || report.ID != "r" || len(report.Shares) != len(test.want) {
			t.Fatalf("%s: %v\n%s", name, err, output)
		}
		for i, want := range test.want {
			if got := report.Shares[i]; got.Source != want.Source || got.ID != want.ID || got.State != want.State {
				t.Errorf("%s: share %+v, want %+v", name, got, want)
			}
			for _, text := range []string{want.Source, want.ID, want.State, cliConsumerID} {
				if !strings.Contains(err.Error(), text) {
					t.Errorf("%s: the error does not name %s: %v", name, text, err)
				}
			}
		}
		if calls := strings.Join(api.take(), "\n"); strings.Contains(calls, model.EventsUnshare) {
			t.Errorf("%s: a share was removed after an uncertain outcome: %s", name, calls)
		}
	}
}
