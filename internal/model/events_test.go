package model

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEventTypesAndPatterns(t *testing.T) {
	long := strings.Repeat("a", 32)
	for typ, valid := range map[string]bool{
		"vpn": true, "vpn.down": true, "0day.a_b-c": true, "a.b.c.d.e.f.g.h": true, long + "." + long + ".a": true,
		"": false, "a.b.c.d.e.f.g.h.i": false, "VPN.down": false, ".vpn": false, "vpn.": false, "vpn..down": false,
		"-vpn": false, "vpn._down": false, "vpn down": false, "vpn.*": false, "*": false, long + "a": false,
		long + "." + long + "." + long: false, "vpn.d\xc3\xb6wn": false, "vpn\n": false,
	} {
		if ValidEventType(typ) != valid {
			t.Errorf("type %q valid = %v", typ, !valid)
		}
	}
	for pattern, valid := range map[string]bool{
		"*": true, "vpn": true, "vpn.*": true, "a.b.c.d.e.f.g.h.*": true,
		"": false, ".*": false, "*.*": false, "vpn*": false, "vpn.*.down": false, "vpn.**": false, "vpn.*.*": false, "**": false,
	} {
		if ValidEventPattern(pattern) != valid {
			t.Errorf("pattern %q valid = %v", pattern, !valid)
		}
	}
	for _, tc := range []struct {
		pattern, typ string
		want         bool
	}{
		{"*", "vpn.down", true}, {"vpn.down", "vpn.down", true}, {"vpn.down", "vpn.down.now", false},
		{"vpn.*", "vpn.down", true}, {"vpn.*", "vpn.down.now", true}, {"vpn.*", "vpn", false}, {"vpn.*", "vpnx.down", false},
		{"vpn", "vpn.down", false},
	} {
		if EventPatternMatches(tc.pattern, tc.typ) != tc.want {
			t.Errorf("%q matches %q = %v", tc.pattern, tc.typ, !tc.want)
		}
	}
	if EventPatternsMatch(nil, "vpn") || !EventPatternsMatch([]string{"disk.*", "vpn"}, "vpn") {
		t.Error("pattern list matching")
	}
	for typ, reserved := range map[string]bool{"control": true, "control.node": true, "controls.node": false, "vpn.control": false} {
		if ReservedEventType(typ) != reserved {
			t.Errorf("type %q reserved = %v", typ, !reserved)
		}
	}
}

func TestEventCursor(t *testing.T) {
	c := EventCursor{Epoch: "abc_1-2", Seq: 18446744073709551615}
	got, err := ParseEventCursor(c.String())
	if err != nil || got != c {
		t.Fatal("round trip", got, err)
	}
	for _, bad := range []string{"", ":", "abc", "abc:", ":1", "abc:-1", "abc:+1", "abc:01", "abc:1:2", "a b:1", "abc:18446744073709551616", "abc:1\n"} {
		if _, err := ParseEventCursor(bad); err == nil {
			t.Errorf("accepted cursor %q", bad)
		}
	}
	at := EventCursor{Epoch: "e", Seq: 5}
	if !at.Reached("e", 5) || at.Reached("e", 6) || at.Reached("other", 1) {
		t.Fatal("cursor comparison")
	}
}

func TestNormalizeEventData(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{"", "", true}, {"null", "", true}, {` { "a" : [ 1 , "<" ] } `, `{"a":[1,"<"]}`, true}, {"{}", "{}", true},
		{"[]", "", false}, {`"text"`, "", false}, {"{", "", false}, {"{} {}", "", false},
		{`{"a":"` + strings.Repeat("x", MaxEventDataBytes-8) + `"}`, `{"a":"` + strings.Repeat("x", MaxEventDataBytes-8) + `"}`, true},
		{`{"a":"` + strings.Repeat("x", MaxEventDataBytes-7) + `"}`, "", false},
	} {
		got, err := NormalizeEventData(json.RawMessage(tc.in))
		if (err == nil) != tc.ok || string(got) != tc.want {
			t.Errorf("%.40q: got %.40q, %v", tc.in, got, err)
		}
	}
}

func TestEventShareValidation(t *testing.T) {
	node := strings.Repeat("a", 64)
	valid := EventShare{ID: "share-1", Types: []string{"vpn.*"}, Readers: []string{node}}
	if err := valid.Validate(); err != nil || !valid.Covers(node) || valid.Covers(strings.Repeat("b", 64)) {
		t.Fatal("named share", err)
	}
	fleet := EventShare{ID: "fleet", Types: []string{"*"}, Fleet: true}
	if err := fleet.Validate(); err != nil || !fleet.Covers(node) {
		t.Fatal("fleet share", err)
	}
	console := EventShare{ID: "console", Types: []string{"*"}, Console: true}
	if err := console.Validate(); err != nil || console.Covers(node) {
		t.Fatal("console share", err)
	}
	for name, change := range map[string]func(*EventShare){
		"no ID":            func(s *EventShare) { s.ID = "" },
		"bad ID":           func(s *EventShare) { s.ID = "a/b" },
		"no types":         func(s *EventShare) { s.Types = nil },
		"bad type":         func(s *EventShare) { s.Types = []string{"vpn*"} },
		"too many types":   func(s *EventShare) { s.Types = make([]string, MaxEventShareTypes+1) },
		"no audience":      func(s *EventShare) { s.Readers = nil },
		"both audiences":   func(s *EventShare) { s.Fleet = true },
		"console as well":  func(s *EventShare) { s.Console = true },
		"all audiences":    func(s *EventShare) { s.Fleet, s.Console = true, true },
		"reader by name":   func(s *EventShare) { s.Readers = []string{"worker"} },
		"too many readers": func(s *EventShare) { s.Readers = make([]string, MaxEventShareReaders+1) },
	} {
		s := valid
		change(&s)
		if s.Validate() == nil {
			t.Error("accepted a share with", name)
		}
	}
	now := time.Now()
	valid.Expires = &now
	if !valid.Expired(now) || valid.Expired(now.Add(-1)) || fleet.Expired(now) {
		t.Fatal("share expiry")
	}
}

func TestConsoleEventPositionValidation(t *testing.T) {
	for _, p := range []ConsoleEventPosition{{}, {Epoch: "e"}, {Epoch: "e", Seq: 3}} {
		if !p.Valid() {
			t.Error("refused", p)
		}
	}
	for _, p := range []ConsoleEventPosition{{Seq: 3}, {Epoch: "a:b", Seq: 3}} {
		if p.Valid() {
			t.Error("accepted", p)
		}
	}
}

func TestEventReadRequestBounds(t *testing.T) {
	for _, q := range []EventReadRequest{{}, {Cursor: "e:0", Types: []string{"*"}, Limit: 256, MaxAgeSeconds: 7776000, WaitSeconds: 30}} {
		if err := q.Validate(); err != nil {
			t.Error(q, err)
		}
	}
	for _, q := range []EventReadRequest{
		{Cursor: "bad"}, {Types: make([]string, 17)}, {Types: []string{""}}, {Limit: -1}, {Limit: 257},
		{MaxAgeSeconds: -1}, {MaxAgeSeconds: 7776001}, {WaitSeconds: -1}, {WaitSeconds: 31},
	} {
		if q.Validate() == nil {
			t.Error("accepted", q)
		}
	}
}

func TestEventTaskID(t *testing.T) {
	// First 24 hex digits of SHA-256 over source, NUL, epoch, NUL, 42.
	const want = "evt-sub-1-1b12d78939266e590f52218a"
	if got := EventTaskID("sub-1", "source", "epoch", 42); got != want {
		t.Fatal(got)
	}
	seen := map[string]bool{}
	for _, id := range []string{
		EventTaskID("a", "s", "e", 1), EventTaskID("b", "s", "e", 1), EventTaskID("a", "t", "e", 1),
		EventTaskID("a", "s", "f", 1), EventTaskID("a", "s", "e", 2), EventTaskID("a", "s", "e", 12), EventTaskID("a", "se", "", 1),
	} {
		if seen[id] {
			t.Fatal("collision", id)
		}
		seen[id] = true
	}
	if longest := EventTaskID(strings.Repeat("s", 48), strings.Repeat("a", 64), strings.Repeat("e", 64), 1<<63); !TaskIDPattern.MatchString(longest) {
		t.Fatal("not a task ID", longest)
	}
}

func TestEventValidation(t *testing.T) {
	valid := Event{Seq: 1, ID: "a", Type: "a.b", Time: time.Now(), Source: "node", Origin: "monitor:vpn", Hops: MaxEventHops, Data: json.RawMessage(`{"a":1}`)}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Event){
		"sequence": func(e *Event) { e.Seq = 0 }, "ID": func(e *Event) { e.ID = "" }, "type": func(e *Event) { e.Type = "*" },
		"time": func(e *Event) { e.Time = time.Time{} }, "source": func(e *Event) { e.Source = "" }, "hops": func(e *Event) { e.Hops = 5 },
		"negative hops": func(e *Event) { e.Hops = -1 }, "origin": func(e *Event) { e.Origin = "" }, "monitor": func(e *Event) { e.Origin = "monitor:" },
		"data": func(e *Event) { e.Data = json.RawMessage(`1`) },
	} {
		e := valid
		change(&e)
		if e.Validate() == nil {
			t.Error("accepted event with bad", name)
		}
	}
}

func TestDecodeParamsUsesCanonicalForm(t *testing.T) {
	type params struct {
		ID    string          `json:"id"`
		Any   any             `json:"any"`
		Raw   json.RawMessage `json:"raw"`
		Types []string        `json:"types"`
	}
	for _, tc := range []struct {
		raw  string
		want params
		ok   bool
	}{
		{`{"id":"x","id":null}`, params{}, true},
		{`{"id":null,"id":"x"}`, params{ID: "x"}, true},
		{`{"types":["a","b"],"types":["c"]}`, params{Types: []string{"c"}}, true},
		{`{"any":12345678901234567890,"raw":{ "b":1.50,"a":"<","a":"&" }}`, params{Any: json.Number("12345678901234567890"), Raw: json.RawMessage(`{"a":"&","b":1.50}`)}, true},
		{``, params{}, true}, {`null`, params{}, true}, {` {} `, params{}, true},
		{`{"idd":"x"}`, params{}, false}, {`[]`, params{}, false}, {`{"id":1}`, params{}, false}, {`{} {}`, params{}, false}, {`{`, params{}, false},
	} {
		var got params
		err := DecodeParams(json.RawMessage(tc.raw), &got)
		if (err == nil) != tc.ok || tc.ok && !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, %v", tc.raw, got, err)
		}
	}
}
