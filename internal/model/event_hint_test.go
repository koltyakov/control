package model

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestEventHintRoundTrip(t *testing.T) {
	// The longest valid type: 96 characters in segments of at most 32.
	long := strings.Repeat(strings.Repeat("t", 31)+".", 3)
	long = long[:len(long)-1] + "t"
	if len(long) != MaxEventTypeBytes || !ValidEventType(long) {
		t.Fatal("fixture is not the longest valid type", len(long))
	}
	for name, want := range map[string]EventHint{
		"smallest": {Epoch: "e"},
		"charset":  {Epoch: "aZ09_-", Seq: 1, Types: []string{"vpn.up"}},
		"largest":  {Epoch: strings.Repeat("e", 64), Seq: math.MaxUint64, Types: []string{long, long, long, long}},
	} {
		data, err := EncodeEventHint(want)
		if err != nil {
			t.Fatal(name, err)
		}
		if len(data) > MaxEventHintBytes {
			t.Errorf("%s: valid hint encodes to %d bytes, over the packet bound", name, len(data))
		}
		if got, err := DecodeEventHint(data); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: decoded %+v, %v; want %+v", name, got, err, want)
		}
	}
}

// Dropping the type list widens a hint, so it is always safe; dropping single
// entries would hide events from a receiver that filters by the list.
func TestEncodeEventHintOmitsUnusableTypes(t *testing.T) {
	for name, types := range map[string][]string{
		"too many": {"a", "b", "c", "d", "e"},
		"pattern":  {"vpn.up", "vpn.*"},
		"wildcard": {"*"},
		"empty":    {""},
		"too long": {"vpn.up", strings.Repeat("t", MaxEventTypeBytes+1)},
	} {
		data, err := EncodeEventHint(EventHint{Epoch: "epoch", Seq: 5, Types: types})
		if err != nil {
			t.Fatalf("%s: type list prevented an announcement: %v", name, err)
		}
		if got, err := DecodeEventHint(data); err != nil || got.Types != nil || got.Seq != 5 {
			t.Errorf("%s: decoded %+v, %v", name, got, err)
		}
	}
}

func TestEventHintRejectsInvalidData(t *testing.T) {
	for name, data := range map[string]string{
		"empty":         "",
		"not JSON":      "epoch",
		"no epoch":      `{"seq":1}`,
		"no seq":        `{"epoch":"e"}`,
		"null seq":      `{"epoch":"e","seq":null}`,
		"negative seq":  `{"epoch":"e","seq":-1}`,
		"pattern":       `{"epoch":"e","seq":1,"types":["vpn.*"]}`,
		"wildcard":      `{"epoch":"e","seq":1,"types":["*"]}`,
		"empty type":    `{"epoch":"e","seq":1,"types":[""]}`,
		"null type":     `{"epoch":"e","seq":1,"types":[null]}`,
		"too many":      `{"epoch":"e","seq":1,"types":["a","b","c","d","e"]}`,
		"trailing data": `{"epoch":"e","seq":1}{}`,
		"oversized":     `{"epoch":"e","seq":1}` + strings.Repeat(" ", MaxEventHintBytes),
	} {
		if hint, err := DecodeEventHint([]byte(data)); err == nil {
			t.Errorf("%s: accepted %+v", name, hint)
		}
	}
	for _, epoch := range []string{"", strings.Repeat("e", 65), "a:b", "a b", "a.b", "é", "e\n"} {
		if _, err := EncodeEventHint(EventHint{Epoch: epoch, Seq: 1}); err == nil {
			t.Errorf("encoded epoch %q", epoch)
		}
		if _, err := DecodeEventHint(JSON(EventHint{Epoch: epoch, Seq: 1})); err == nil {
			t.Errorf("decoded epoch %q", epoch)
		}
	}
}
