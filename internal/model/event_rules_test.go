package model

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testSubscription() EventSubscription {
	return EventSubscription{ID: "vpn", Source: strings.Repeat("a", 64), Types: []string{"vpn.*"}, Action: EventAction{Capability: "exec.run", Args: json.RawMessage(`{"command":"true"}`)}}
}

func testMonitor() EventMonitor {
	return EventMonitor{ID: "vpn", Type: "vpn.state", Probe: EventAction{Capability: "exec.run", Args: json.RawMessage(`{"command":"true"}`)}}
}

func TestEventSubscriptionDefaults(t *testing.T) {
	s := testSubscription()
	s.Types = []string{"b", "a", "b"}
	s.Match = map[string]any{"n": json.Number("1.0")}
	expires := time.Now().In(time.FixedZone("elsewhere", 3600))
	s.Expires = &expires
	got := s.Normalize()
	if got.MaxAgeSeconds != 600 || got.CooldownSeconds != 0 || got.MaxPerHour != 60 || got.Action.TimeoutSeconds != 300 || !reflect.DeepEqual(got.Types, []string{"a", "b"}) || got.Match["n"] != 1.0 || got.Expires.Location() != time.UTC {
		t.Fatalf("%+v", got)
	}
	if s.Types[0] != "b" || s.Match["n"] != json.Number("1.0") || s.Expires.Location() == time.UTC {
		t.Fatal("normalization changed its input")
	}
	if !reflect.DeepEqual(got, got.Normalize()) {
		t.Fatal("normalization is not stable")
	}
	if !got.Expired(expires) || got.Expired(expires.Add(-1)) {
		t.Fatal("expiry")
	}
	// The stored form survives a plain JSON round trip.
	var again EventSubscription
	if err := json.Unmarshal(JSON(got), &again); err != nil || again.Validate() != nil || !SameJSON(JSON(again.Normalize()), JSON(got)) {
		t.Fatal(again, err)
	}
}

func TestEventSubscriptionValidation(t *testing.T) {
	for name, change := range map[string]func(*EventSubscription){
		"defaults":    func(*EventSubscription) {},
		"any source":  func(s *EventSubscription) { s.Source = "*" },
		"long ID":     func(s *EventSubscription) { s.ID = strings.Repeat("a", 48) },
		"limits":      func(s *EventSubscription) { s.MaxAgeSeconds, s.CooldownSeconds, s.MaxPerHour = 86400, 86400, 3600 },
		"no args":     func(s *EventSubscription) { s.Action = EventAction{Capability: "custom.run", TimeoutSeconds: 3600} },
		"match kinds": func(s *EventSubscription) { s.Match = map[string]any{"s": "", "n": 1 << 52, "f": 0.5, "b": false} },
	} {
		s := testSubscription()
		change(&s)
		if err := s.Validate(); err != nil {
			t.Error(name, err)
		}
	}
	tooMany := map[string]any{}
	for _, field := range strings.Split("a b c d e f g h i", " ") {
		tooMany[field] = true
	}
	for name, change := range map[string]func(*EventSubscription){
		"no ID":          func(s *EventSubscription) { s.ID = "" },
		"long ID":        func(s *EventSubscription) { s.ID = strings.Repeat("a", 49) },
		"no source":      func(s *EventSubscription) { s.Source = "" },
		"source name":    func(s *EventSubscription) { s.Source = "laptop" },
		"no types":       func(s *EventSubscription) { s.Types = nil },
		"many types":     func(s *EventSubscription) { s.Types = strings.Split("a b c d e f g h i", " ") },
		"bad type":       func(s *EventSubscription) { s.Types = []string{"A"} },
		"many matches":   func(s *EventSubscription) { s.Match = tooMany },
		"unnamed match":  func(s *EventSubscription) { s.Match = map[string]any{"": 1} },
		"null match":     func(s *EventSubscription) { s.Match = map[string]any{"a": nil} },
		"object match":   func(s *EventSubscription) { s.Match = map[string]any{"a": map[string]any{}} },
		"inexact match":  func(s *EventSubscription) { s.Match = map[string]any{"a": json.Number("9007199254740993")} },
		"overflow match": func(s *EventSubscription) { s.Match = map[string]any{"a": json.Number("1e999")} },
		"digits match":   func(s *EventSubscription) { s.Match = map[string]any{"a": json.Number("0.10000000000000000001")} },
		"expiry year": func(s *EventSubscription) {
			at := time.Date(9999, 12, 31, 23, 59, 0, 0, time.FixedZone("", -3600))
			s.Expires = &at
		},
		"NaN match":       func(s *EventSubscription) { s.Match = map[string]any{"a": math.NaN()} },
		"long match":      func(s *EventSubscription) { s.Match = map[string]any{"a": strings.Repeat("x", 1025)} },
		"no action":       func(s *EventSubscription) { s.Action = EventAction{} },
		"array args":      func(s *EventSubscription) { s.Action.Args = json.RawMessage(`[]`) },
		"invalid args":    func(s *EventSubscription) { s.Action.Args = json.RawMessage(`{`) },
		"large args":      func(s *EventSubscription) { s.Action.Args = JSON(map[string]string{"a": strings.Repeat("x", 64<<10)}) },
		"timeout":         func(s *EventSubscription) { s.Action.TimeoutSeconds = 3601 },
		"negative time":   func(s *EventSubscription) { s.Action.TimeoutSeconds = -1 },
		"max age":         func(s *EventSubscription) { s.MaxAgeSeconds = 86401 },
		"negative age":    func(s *EventSubscription) { s.MaxAgeSeconds = -1 },
		"cooldown":        func(s *EventSubscription) { s.CooldownSeconds = 86401 },
		"negative cool":   func(s *EventSubscription) { s.CooldownSeconds = -1 },
		"per hour":        func(s *EventSubscription) { s.MaxPerHour = 3601 },
		"negative hourly": func(s *EventSubscription) { s.MaxPerHour = -1 },
	} {
		s := testSubscription()
		change(&s)
		if s.Validate() == nil {
			t.Error("accepted", name)
		}
	}
	for capability, ok := range map[string]bool{
		"exec.run": true, "http.request": true, "agent.run": true, "custom.tasks": true, "taskset.run": true,
		"": false, "peers.call": false, "workflow.run": false, "network.wake": false, "tasks.start": false, "events.emit": false, "monitors.set": false,
		"access.grant": false, "leases.acquire": false, "artifacts.export": false,
	} {
		if (ValidateEventActionCapability(capability) == nil) != ok {
			t.Errorf("action %q allowed = %v", capability, !ok)
		}
		if (ValidateEventProbeCapability(capability) == nil) != (capability == "exec.run" || capability == "http.request") {
			t.Errorf("probe %q", capability)
		}
	}
}

func TestEventSubscriptionSelects(t *testing.T) {
	s := testSubscription()
	event := Event{Type: "vpn.down", Data: json.RawMessage(`{"link":"wan","count":2.0,"up":false,"big":9007199254740992,"nested":{"a":1},"none":null,"tenth":1.0e-1,"small":25E-4,"close":0.1000000000000000055,"zero":-0.0e99999999999,"huge":1e999}`)}
	if !s.Selects(s.Source, event) || s.Selects(strings.Repeat("b", 64), event) || s.Selects(s.Source, Event{Type: "disk.low"}) {
		t.Fatal("source or type")
	}
	s.Source = EventSourceAny
	for _, tc := range []struct {
		match map[string]any
		want  bool
	}{
		{map[string]any{"link": "wan", "count": 2, "up": false}, true},
		{map[string]any{"count": json.Number("2")}, true},
		{map[string]any{"link": "lan"}, false},
		{map[string]any{"link": "wan", "up": true}, false},
		{map[string]any{"count": "2"}, false},
		{map[string]any{"up": "false"}, false},
		{map[string]any{"missing": ""}, false},
		{map[string]any{"none": ""}, false},
		{map[string]any{"nested": "a"}, false},
		{map[string]any{"LINK": "wan"}, false},
		{map[string]any{"big": 1<<53 - 1}, false},
		{map[string]any{"tenth": 0.1, "small": json.Number("0.25e-2")}, true},
		{map[string]any{"close": 0.1}, false},
		{map[string]any{"zero": 0}, true},
		{map[string]any{"huge": 1}, false},
		{map[string]any{"huge": "1e999"}, false},
	} {
		s.Match = tc.match
		if s.Selects("any", event) != tc.want {
			t.Errorf("match %v = %v", tc.match, !tc.want)
		}
	}
	// The literal a definition was written with does not matter.
	s.Match = map[string]any{"count": json.Number("0.2e1")}
	if n := s.Normalize(); !n.Selects("any", event) || n.Match["count"] != 2.0 {
		t.Fatal(n.Match)
	}
	s.Match = map[string]any{"link": "wan"}
	if s.Selects("any", Event{Type: "vpn.down"}) {
		t.Fatal("matched an event without data")
	}
}

func TestEventMonitorDefaultsAndValidation(t *testing.T) {
	got := testMonitor().Normalize()
	if got.IntervalSeconds != 60 || got.State != EventStateExit || got.StableCount != 1 || got.Probe.TimeoutSeconds != 30 {
		t.Fatalf("%+v", got)
	}
	short := testMonitor()
	short.IntervalSeconds, short.Probe.Capability = 10, "http.request"
	if got = short.Normalize(); got.State != EventStateStatus || got.Probe.TimeoutSeconds != 10 {
		t.Fatalf("%+v", got)
	}
	for name, change := range map[string]func(*EventMonitor){
		"defaults": func(*EventMonitor) {},
		"limits":   func(m *EventMonitor) { m.IntervalSeconds, m.Probe.TimeoutSeconds, m.StableCount = 86400, 300, 10 },
		"edge":     func(m *EventMonitor) { m.From, m.To = "ok", "fail" },
		"stdout":   func(m *EventMonitor) { m.State, m.From, m.To = "stdout", "fail", "Connected to HQ" },
		"http":     func(m *EventMonitor) { m.Probe.Capability, m.To = "http.request", "fail" },
	} {
		m := testMonitor()
		change(&m)
		if err := m.Validate(); err != nil {
			t.Error(name, err)
		}
	}
	for name, change := range map[string]func(*EventMonitor){
		"no ID":             func(m *EventMonitor) { m.ID = "" },
		"long ID":           func(m *EventMonitor) { m.ID = strings.Repeat("a", 49) },
		"pattern":           func(m *EventMonitor) { m.Type = "vpn.*" },
		"reserved type":     func(m *EventMonitor) { m.Type = "control.vpn" },
		"capability":        func(m *EventMonitor) { m.Probe.Capability = "files.read" },
		"args":              func(m *EventMonitor) { m.Probe.Args = json.RawMessage(`"x"`) },
		"short interval":    func(m *EventMonitor) { m.IntervalSeconds = 9 },
		"negative interval": func(m *EventMonitor) { m.IntervalSeconds = -1 },
		"long interval":     func(m *EventMonitor) { m.IntervalSeconds = 86401 },
		"long probe":        func(m *EventMonitor) { m.IntervalSeconds, m.Probe.TimeoutSeconds = 600, 301 },
		"probe over tick":   func(m *EventMonitor) { m.IntervalSeconds, m.Probe.TimeoutSeconds = 20, 21 },
		"negative probe":    func(m *EventMonitor) { m.Probe.TimeoutSeconds = -1 },
		"stable count":      func(m *EventMonitor) { m.StableCount = 11 },
		"negative stable":   func(m *EventMonitor) { m.StableCount = -1 },
		"mode":              func(m *EventMonitor) { m.State = "stderr" },
		"mode for exec":     func(m *EventMonitor) { m.State = "status" },
		"mode for http":     func(m *EventMonitor) { m.Probe.Capability, m.State = "http.request", "exit" },
		"unreachable state": func(m *EventMonitor) { m.To = "down" },
		"expiry year":       func(m *EventMonitor) { at := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC); m.Expires = &at },
		"same state":        func(m *EventMonitor) { m.From, m.To = "ok", "ok" },
		"control output":    func(m *EventMonitor) { m.State, m.To = "stdout", "a\tb" },
		"long output":       func(m *EventMonitor) { m.State, m.To = "stdout", strings.Repeat("a", 129) },
		"padded output":     func(m *EventMonitor) { m.State, m.To = "stdout", "a " },
	} {
		m := testMonitor()
		change(&m)
		if m.Validate() == nil {
			t.Error("accepted", name)
		}
	}
}

// A title is shown to people, so it cannot hold text that reads differently from
// what it says.
func TestEventMonitorTitle(t *testing.T) {
	for title, ok := range map[string]bool{
		"": true, "Office VPN": true, "Büro-VPN 東京": true, strings.Repeat("é", MaxEventTitleCharacters): true,
		strings.Repeat("é", MaxEventTitleCharacters+1): false, " padded": false, "two\nlines": false, "bell\a": false, "\u202egnp.exe": false, "zero\u200bwidth": false, "\xff": false,
	} {
		m := testMonitor()
		m.Title = title
		if err := m.Validate(); (err == nil) != ok {
			t.Errorf("%q: %v", title, err)
		}
	}
}

// Other components decode these records by field name.
func TestEventRuleJSON(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		value any
		want  string
	}{
		{EventSubscriptionEntry{
			EventSubscription: EventSubscription{ID: "s", Owner: "o", Source: "*", Types: []string{"a"}, Match: map[string]any{"k": 1}, Action: EventAction{Capability: "c", Args: json.RawMessage(`{}`), TimeoutSeconds: 1}, MaxAgeSeconds: 2, CooldownSeconds: 3, MaxPerHour: 4, Disabled: true, Created: at, Expires: &at},
			State:             EventSubscriptionState{Fired: 1, Skipped: 2, Expired: 3, Failed: 4, Denied: 5, LastEventAt: at, LastTaskID: "t", LastError: "e", Cursors: map[string]string{"n": "e:1"}},
		}, `{"id":"s","owner":"o","source":"*","types":["a"],"match":{"k":1},"action":{"capability":"c","args":{},"timeoutSeconds":1},"maxAgeSeconds":2,"cooldownSeconds":3,"maxPerHour":4,"disabled":true,"created":"2026-01-02T03:04:05Z","expires":"2026-01-02T03:04:05Z","state":{"fired":1,"skipped":2,"expired":3,"failed":4,"denied":5,"lastEventAt":"2026-01-02T03:04:05Z","lastTaskId":"t","lastError":"e","cursors":{"n":"e:1"}}}`},
		{EventMonitorEntry{
			EventMonitor: EventMonitor{ID: "m", Owner: "o", Type: "a", Title: "T", IntervalSeconds: 10, Probe: EventAction{Capability: "c"}, State: "stdout", From: "x", To: "y", StableCount: 2, Created: at},
			Status:       EventMonitorState{State: "x", Since: at, LastProbeAt: at, LastError: "e", Probes: 1, ProbeErrors: 2, Emitted: 3},
		}, `{"id":"m","owner":"o","type":"a","title":"T","intervalSeconds":10,"probe":{"capability":"c"},"state":"stdout","from":"x","to":"y","stableCount":2,"created":"2026-01-02T03:04:05Z","status":{"state":"x","since":"2026-01-02T03:04:05Z","lastProbeAt":"2026-01-02T03:04:05Z","lastError":"e","probes":1,"probeErrors":2,"emitted":3}}`},
		{EventSubscriptionState{}, `{"fired":0,"skipped":0,"expired":0,"failed":0,"denied":0}`},
		{EventMonitorState{}, `{"probes":0,"probeErrors":0,"emitted":0}`},
		{EventPauseRequest{ID: "s", Disabled: new(false)}, `{"id":"s","disabled":false}`},
	} {
		if got := string(JSON(tc.value)); got != tc.want {
			t.Errorf("got  %s\nwant %s", got, tc.want)
		}
	}
	if (EventPauseRequest{ID: "s"}).Validate() == nil || (EventPauseRequest{Disabled: new(true)}).Validate() == nil || (EventPauseRequest{ID: "s", Disabled: new(false)}).Validate() != nil {
		t.Error("pause request validation")
	}
	if (EventIDRequest{}).Validate() == nil || (EventIDRequest{ID: "sub-" + strings.Repeat("a", 48)}).Validate() != nil {
		t.Error("ID request validation")
	}
}
