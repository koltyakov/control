package model

import (
	"encoding/json"
	"errors"
	"slices"
)

const (
	// EventHintKind is the gateway packet kind carrying an EventHint.
	EventHintKind = "events.available"
	// MaxEventHintBytes bounds an encoded EventHint on every hop. Every valid
	// hint fits: the epoch, type count and type lengths are bounded.
	MaxEventHintBytes = 512
	// MaxEventHintTypes is how many exact types one hint can name.
	MaxEventHintTypes = 4
)

// EventHint tells a fleet that a source node has newer events than before. It
// carries no event payload and confers no authority: a receiver still has to
// read the events from the source, which decides what it may see.
type EventHint struct {
	Epoch string   `json:"epoch"`           // log epoch, 1-64 characters of [a-zA-Z0-9_-]
	Seq   uint64   `json:"seq"`             // newest sequence number at the source
	Types []string `json:"types,omitempty"` // up to 4 exact types since the last hint; absent = unspecified
}

var errEventHintEpoch = errors.New("event hint epoch must be 1-64 ASCII letters, digits, underscores or hyphens")

// EncodeEventHint returns the packet data for a hint. Types only narrow what a
// receiver pulls, so a list that is too long or names anything but exact types
// is left out entirely, which receivers read as "any type". A type list
// therefore never prevents an announcement; only an invalid epoch does.
func EncodeEventHint(hint EventHint) ([]byte, error) {
	if !ValidEventID(hint.Epoch) {
		return nil, errEventHintEpoch
	}
	if !validEventHintTypes(hint.Types) {
		hint.Types = nil
	}
	return json.Marshal(hint)
}

// DecodeEventHint parses packet data written by another node. Unlike the
// encoder it rejects an invalid type list, which no valid sender produces.
func DecodeEventHint(data []byte) (EventHint, error) {
	if len(data) > MaxEventHintBytes {
		return EventHint{}, errors.New("event hint is too large")
	}
	var wire struct {
		Epoch string   `json:"epoch"`
		Seq   *uint64  `json:"seq"` // Distinguishes a missing position from zero.
		Types []string `json:"types"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return EventHint{}, err
	}
	if !ValidEventID(wire.Epoch) {
		return EventHint{}, errEventHintEpoch
	}
	if wire.Seq == nil {
		return EventHint{}, errors.New("event hint has no sequence number")
	}
	if !validEventHintTypes(wire.Types) {
		return EventHint{}, errors.New("event hint types must be at most 4 exact event types")
	}
	return EventHint{Epoch: wire.Epoch, Seq: *wire.Seq, Types: wire.Types}, nil
}

func validEventHintTypes(types []string) bool {
	return len(types) <= MaxEventHintTypes && !slices.ContainsFunc(types, func(typ string) bool { return !ValidEventType(typ) })
}
