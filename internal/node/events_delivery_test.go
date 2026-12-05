package node

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// TestEventActionProcess is the command event tests run: it prints what an
// exec.run action receives.
func TestEventActionProcess(t *testing.T) {
	t.Parallel()
	if os.Getenv("CONTROL_TEST_EVENT_ACTION") == "" {
		return
	}
	stdin, _ := io.ReadAll(os.Stdin)
	env := map[string]string{}
	for _, name := range append([]string{"CONTROL_TEST_PASSWORD"}, eventEnvNames...) {
		env[name] = os.Getenv(name)
	}
	_ = json.NewEncoder(os.Stdout).Encode(eventActionOutput{Stdin: string(stdin), Env: env, Args: os.Args[1:]})
	os.Exit(0)
}

type eventActionOutput struct {
	Stdin string
	Env   map[string]string
	Args  []string
}

func eventExecArgs(t *testing.T) map[string]any {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"command": path, "args": []string{"-test.run=^TestEventActionProcess$"}, "env": map[string]string{"CONTROL_TEST_EVENT_ACTION": "1"}}
}

func eventOutput(t *testing.T, result json.RawMessage) (eventActionOutput, eventEnvelope) {
	t.Helper()
	var command commandResult
	var output eventActionOutput
	var envelope eventEnvelope
	if err := json.Unmarshal(result, &command); err != nil {
		t.Fatal(err, string(result))
	}
	if err := json.Unmarshal([]byte(command.Stdout), &output); err != nil {
		t.Fatal(err, command.Stdout)
	}
	if err := json.Unmarshal([]byte(output.Stdin), &envelope); err != nil {
		t.Fatal(err, output.Stdin)
	}
	return output, envelope
}

// Whatever an event contains, it reaches exec.run only on stdin and in fixed
// variables, and reading it again builds the same task.
func TestEventDeliveryToCommand(t *testing.T) {
	t.Parallel()
	n := localNode(t, nil)
	setTestSecret(t, n, "domain.admin.password", "private-token")
	args := eventExecArgs(t)
	args["envSecrets"] = map[string]string{"CONTROL_TEST_PASSWORD": "domain.admin.password"}
	sub := model.EventSubscription{ID: "vpn", Action: model.EventAction{Capability: "exec.run", Args: model.JSON(args), TimeoutSeconds: 7}}
	if err := validateEventDelivery(sub.Action); err != nil {
		t.Fatal(err)
	}
	hostile := `{"stdin":"x","command":"rm","env":{"PATH":"x"},"args":["$(id)","\u0000","<&>\"\\\n"],"n":12345678901234567890}`
	at := time.Date(2026, 1, 2, 3, 4, 5, 678, time.FixedZone("x", 3600))
	event := model.Event{Seq: 9, ID: "evt", Type: "vpn.down", Time: at, Source: eventTestSource, Data: json.RawMessage(hostile), Origin: "api", Hops: 3}
	spec, err := eventTaskSpec(sub, "source", "epoch", event)
	if err != nil {
		t.Fatal(err)
	}
	if spec.ID != model.EventTaskID("vpn", eventTestSource, "epoch", 9) || spec.TimeoutSeconds != 7 || len(spec.Inputs)+len(spec.Outputs)+len(spec.Tags) != 0 || spec.LeaseID != "" {
		t.Fatalf("%+v", spec)
	}
	// Equal JSON with another layout, as another read may return it.
	again := event
	again.Data, again.Time = json.RawMessage(" "+strings.Replace(hostile, ",", " , ", 1)), at.UTC()
	for range 20 {
		if repeated, err := eventTaskSpec(sub, "source", "epoch", again); err != nil || string(model.JSON(repeated)) != string(model.JSON(spec)) {
			t.Fatalf("task differs\n%s\n%s", model.JSON(repeated), model.JSON(spec))
		}
	}
	var before, after map[string]json.RawMessage
	_ = json.Unmarshal(model.JSON(args), &before)
	_ = json.Unmarshal(spec.Args, &after)
	if keys := slices.Sorted(maps.Keys(after)); strings.Join(keys, " ") != "args command env envSecrets stdin" {
		t.Fatal(keys)
	}
	for _, key := range []string{"args", "command", "envSecrets"} {
		if string(before[key]) != string(after[key]) {
			t.Fatal("event changed", key)
		}
	}
	result, err := n.execRun(t.Context(), spec.Args, Execution{Dir: n.Config.WorkDir, Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	output, envelope := eventOutput(t, model.JSON(result))
	if !model.SameJSON(envelope.Data, json.RawMessage(hostile)) || envelope.ID != "evt" || envelope.Type != "vpn.down" || envelope.Seq != 9 || !envelope.Time.Equal(at) ||
		envelope.Source != (eventEnvelopeSource{ID: eventTestSource, Name: "source"}) || envelope.Subscription != "vpn" || envelope.Hops != 4 {
		t.Fatalf("%+v", envelope)
	}
	want := map[string]string{"CONTROL_TEST_PASSWORD": "[REDACTED]", eventIDEnv: "evt", eventTypeEnv: "vpn.down", eventTimeEnv: "2026-01-02T02:04:05.000000678Z",
		eventSourceEnv: eventTestSource, eventSourceNameEnv: "source", eventSubscriptionEnv: "vpn", model.EventHopsEnv: "4"}
	if !maps.Equal(output.Env, want) || len(output.Args) != 1 {
		t.Fatalf("%+v", output)
	}
	if name := printable("a\x00b\n\u202e\xff=é", 100); name != "ab=é" {
		t.Fatalf("%q", name)
	}
}

func TestEventDeliveryToHTTP(t *testing.T) {
	t.Parallel()
	event := model.Event{Seq: 1, ID: "evt", Type: "vpn.down", Time: time.Now(), Source: eventTestSource, Data: json.RawMessage(`{"url":"http://evil"}`), Origin: "api"}
	for _, tc := range []struct{ args, want string }{
		{`{"url":"http://x"}`, `{"body":"EVENT","headers":{"Content-Type":"application/json"},"method":"POST","url":"http://x"}`},
		{`{"url":"http://x","method":"","headers":null,"body":null}`, `{"body":"EVENT","headers":{"Content-Type":"application/json"},"method":"POST","url":"http://x"}`},
		{`{"url":"http://x","method":"PUT","headers":{"content-type":"a/b","X":"y"}}`, `{"body":"EVENT","headers":{"X":"y","content-type":"a/b"},"method":"PUT","url":"http://x"}`},
		{`{"url":"http://x","headerSecrets":{"Content-Type":{"secret":"s"}}}`, `{"body":"EVENT","headerSecrets":{"Content-Type":{"secret":"s"}},"method":"POST","url":"http://x"}`},
		{`{"url":"http://x","headerSecrets":{"Authorization":{"secret":"s"}}}`, `{"body":"EVENT","headerSecrets":{"Authorization":{"secret":"s"}},"headers":{"Content-Type":"application/json"},"method":"POST","url":"http://x"}`},
		{`{"url":"http://x","body":""}`, `{"url":"http://x","body":""}`},
		{`{"url":"http://x","body":"fixed","method":"GET"}`, `{"url":"http://x","body":"fixed","method":"GET"}`},
	} {
		sub := model.EventSubscription{ID: "vpn", Action: model.EventAction{Capability: "http.request", Args: json.RawMessage(tc.args)}}
		if err := validateEventDelivery(sub.Action); err != nil {
			t.Error(tc.args, err)
		}
		spec, err := eventTaskSpec(sub, "", "epoch", event)
		if err != nil {
			t.Fatal(err)
		}
		var args map[string]json.RawMessage
		_ = json.Unmarshal(spec.Args, &args)
		var body string
		_ = json.Unmarshal(args["body"], &body)
		if strings.Contains(body, `"id":"evt"`) && strings.Contains(body, `"hops":1`) {
			args["body"] = model.JSON("EVENT")
		}
		if got := model.JSON(args); !model.SameJSON(got, json.RawMessage(tc.want)) {
			t.Errorf("%s: %s", tc.args, got)
		}
	}
	// Other capabilities never see the event.
	sub := model.EventSubscription{ID: "vpn", Action: model.EventAction{Capability: "agent.run", Args: json.RawMessage(`{"agent":"a","prompt":"p"}`)}}
	if spec, err := eventTaskSpec(sub, "", "epoch", event); err != nil || string(spec.Args) != string(sub.Action.Args) {
		t.Fatal(string(spec.Args), err)
	}
}

func TestEventSubscriptionRefusals(t *testing.T) {
	t.Parallel()
	n := localNode(t, nil)
	subscribe := func(capability, args string) error {
		sub := eventSub("x", func(s *model.EventSubscription) {
			s.Action = model.EventAction{Capability: capability, Args: json.RawMessage(args)}
		})
		return n.Call(t.Context(), "", model.EventsSubscribe, sub, nil)
	}
	for _, capability := range []string{"", "peers.call", "workflow.run", "network.wake", "tasks.start", "events.emit", "monitors.set", "access.grant", "leases.acquire", "artifacts.export", "missing.capability"} {
		if err := subscribe(capability, `{}`); err == nil {
			t.Error("accepted capability", capability)
		}
	}
	for _, args := range []string{
		``, `{}`, `{"command":""}`, `{"command":1}`, `{"command":"x","env":{"A":1}}`,
		`{"command":"x","stdin":""}`, `{"command":"x","stdinSecret":"s"}`, `{"command":"x","STDIN":"y"}`, `{"command":"x","ſtdin":"y"}`,
		`{"command":"x","Env":{"CONTROL_EVENT_ID":"y"}}`, `{"command":"x","env":{"CONTROL_EVENT_ID":"y"}}`, `{"command":"x","env":{"control_event_hops":"0"}}`,
		`{"command":"x","envSecrets":{"CONTROL_EVENT_SOURCE_NAME":"s"}}`,
		`{"command":"x","env":{"":"y"}}`, `{"command":"x","env":{"CONTROL_EVENT_HOPS=0;":"y"}}`, `{"command":"x","env":{"A\u0000":"y"}}`,
	} {
		if err := subscribe("exec.run", args); err == nil {
			t.Error("accepted exec.run", args)
		}
	}
	for _, args := range []string{`{}`, `{"url":1}`, `{"url":"http://x","Body":"y"}`, `{"url":"http://x","headers":["a"]}`, `{"url":"http://x","headerSecrets":{"A":"s"}}`} {
		if err := subscribe("http.request", args); err == nil {
			t.Error("accepted http.request", args)
		}
	}
	if subs := n.eventSubs.list(); len(subs) != 0 {
		t.Fatal("stored refused subscription", subs)
	}
	for _, request := range []struct {
		method string
		params string
	}{
		{model.EventsSubscribe, `{"id":"x","source":"*","types":["*"],"action":{"capability":"exec.run","args":{"command":"x"}},"lease":"y"}`},
		{model.EventsSubscribe, `{"id":"x","source":"worker","types":["*"],"action":{"capability":"exec.run","args":{"command":"x"}}}`},
		{model.EventsSubscriptions, `{"id":"x"}`}, {model.EventsUnsubscribe, `{}`}, {model.EventsPause, `{"id":"x"}`}, {model.EventsPause, `{"id":"x","disabled":true,"y":1}`},
	} {
		if err := n.Call(t.Context(), "", request.method, json.RawMessage(request.params), nil); err == nil {
			t.Error("accepted", request)
		}
	}
	for i, args := range []string{`{"command":"x"}`, `{"command":"x","stdin":null,"env":{"A":"b"}}`} {
		sub := eventSub(fmt.Sprint("ok-", i), func(s *model.EventSubscription) {
			s.Owner, s.Action = "forged", model.EventAction{Capability: "exec.run", Args: json.RawMessage(args)}
		})
		var stored model.EventSubscription
		if err := n.Call(t.Context(), "", model.EventsSubscribe, sub, &stored); err != nil || stored.Owner != n.Identity.ID {
			t.Error(args, stored.Owner, err)
		}
	}
}
