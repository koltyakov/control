package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// EventsProtocol is the version advertised in node.describe.
const EventsProtocol = 1

// Event and monitor methods. A node lists the ones it implements in
// node.describe.
const (
	EventsEmit          = "events.emit"
	EventsRead          = "events.read"
	EventsShare         = "events.share"
	EventsShares        = "events.shares"
	EventsUnshare       = "events.unshare"
	EventsSubscribe     = "events.subscribe"
	EventsSubscriptions = "events.subscriptions"
	EventsUnsubscribe   = "events.unsubscribe"
	EventsPause         = "events.pause"
	MonitorsSet         = "monitors.set"
	MonitorsList        = "monitors.list"
	MonitorsRemove      = "monitors.remove"
	MonitorsPause       = "monitors.pause"
)

// Error codes for event and monitor requests. Except for EventStorageFailed,
// EventStepPending and EventSuperseded, whose outcome says what is known, all of them mean nothing was
// stored.
const (
	// EventInvalid refuses a malformed request or definition.
	EventInvalid = "event_invalid"
	// EventNotAuthorized refuses a caller without the authority for the method
	// or for the capability that a rule would run.
	EventNotAuthorized = "event_not_authorized"
	// EventNotAdmitted refuses a change while the node accepts no work.
	EventNotAdmitted = "event_not_admitted"
	// EventCapabilityUnknown refuses a rule this node has no provider for.
	EventCapabilityUnknown = "event_capability_unknown"
	EventStorageFailed     = "event_storage_failed"
	// EventStepPending reports a change that took effect while something that an
	// earlier definition had begun is not finished. Its outcome is unknown.
	EventStepPending = "event_step_pending"
	// EventSuperseded reports a change that took effect and does not hold any more
	// when the node answers, because the record was changed again since. Its outcome
	// is unknown.
	EventSuperseded = "event_superseded"

	EventRateLimited = "event_rate_limited"
	EventLoop        = "event_loop"
	EventConflict    = "event_conflict"
	// EventsNotShared refuses a worker's read that no live share covers.
	EventsNotShared = "events_not_shared"
)

const (
	MaxEventTypeBytes = 96
	MaxEventDataBytes = 16 << 10
	// MaxEventHops is the deepest causal chain of events a node accepts.
	MaxEventHops = 4
	// MaxRetainedEvents bounds a source node's log by count.
	MaxRetainedEvents = 4096

	DefaultEventReadLimit = 64
	MaxEventReadLimit     = 256
	MaxEventReadTypes     = 16
	// MaxEventReadAgeSeconds is also how long a source keeps an event at most.
	MaxEventReadAgeSeconds  = 90 * 24 * 60 * 60
	MaxEventReadWaitSeconds = 30

	MaxEventShares       = 64
	MaxEventShareTypes   = 16
	MaxEventShareReaders = 64

	maxEventTypeSegments = 8
	maxEventSegmentBytes = 32
)

// Event records that something happened on its source node. It is data, never
// an instruction.
type Event struct {
	Seq    uint64          `json:"seq"`
	ID     string          `json:"id"` // Unique within the source log.
	Type   string          `json:"type"`
	Time   time.Time       `json:"time"`             // UTC, set by the source.
	Source string          `json:"source"`           // Source node stable ID.
	Data   json.RawMessage `json:"data,omitempty"`   // JSON object.
	Origin string          `json:"origin,omitempty"` // "api" or "monitor:<id>".
	Hops   int             `json:"hops,omitempty"`   // Causal depth.
}

// Validate checks a complete event, before it is stored and when it is
// recovered from disk.
func (e Event) Validate() error {
	if e.Seq == 0 || !ValidEventID(e.ID) || e.Source == "" || e.Time.IsZero() {
		return errors.New("event requires a sequence number, ID, source and time")
	}
	if !ValidEventType(e.Type) {
		return errors.New("invalid event type")
	}
	if e.Hops < 0 || e.Hops > MaxEventHops {
		return errors.New("invalid event hops")
	}
	if monitor, ok := strings.CutPrefix(e.Origin, "monitor:"); ok && !ValidEventID(monitor) || !ok && e.Origin != "api" {
		return errors.New("invalid event origin")
	}
	if !ValidEventTime(e.Time) {
		return errors.New("invalid event time")
	}
	_, err := NormalizeEventData(e.Data)
	return err
}

// ValidEventTime reports whether t can be written as RFC 3339 in UTC. A time
// with an offset can be readable and still fall outside years 0 to 9999 there.
func ValidEventTime(t time.Time) bool {
	year := t.UTC().Year()
	return year >= 0 && year <= 9999
}

// validateEventExpiry accepts an absent expiry.
func validateEventExpiry(expires *time.Time) error {
	if expires != nil && !ValidEventTime(*expires) {
		return errors.New("expires must be within years 0 to 9999 in UTC")
	}
	return nil
}

// EventTaskID names the task a subscription starts for one event. The sequence
// number identifies the occurrence: an event ID may be used again after the
// earlier event left the log, a sequence number never is within an epoch.
func EventTaskID(subscriptionID, sourceID, epoch string, seq uint64) string {
	sum := sha256.Sum256([]byte(sourceID + "\x00" + epoch + "\x00" + strconv.FormatUint(seq, 10)))
	return "evt-" + subscriptionID + "-" + hex.EncodeToString(sum[:])[:24]
}

// EventIDRequest names one monitor. It holds the parameters of monitors.remove.
type EventIDRequest struct {
	ID string `json:"id"`
}

// Validate accepts any ID a share, subscription or monitor can have.
func (q EventIDRequest) Validate() error {
	if !ValidEventID(q.ID) {
		return errors.New("a valid id is required")
	}
	return nil
}

// EventEmitRequest holds the events.emit parameters.
type EventEmitRequest struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data,omitempty"`
	ID   string          `json:"id,omitempty"`
	Hops int             `json:"hops,omitempty"`
}

// EventReadRequest holds the events.read parameters. An empty Cursor starts at
// the current head, or at the oldest event within MaxAgeSeconds when set.
type EventReadRequest struct {
	Cursor        string   `json:"cursor,omitempty"`
	Types         []string `json:"types,omitempty"`
	Limit         int      `json:"limit,omitempty"`
	MaxAgeSeconds int      `json:"maxAgeSeconds,omitempty"`
	WaitSeconds   int      `json:"waitSeconds,omitempty"`
}

// Validate checks bounds and syntax. Zero values select the defaults.
func (q EventReadRequest) Validate() error {
	if q.Cursor != "" {
		if _, err := ParseEventCursor(q.Cursor); err != nil {
			return err
		}
	}
	if q.Limit < 0 || q.Limit > MaxEventReadLimit {
		return fmt.Errorf("event read limit must be 1..%d", MaxEventReadLimit)
	}
	if q.MaxAgeSeconds < 0 || q.MaxAgeSeconds > MaxEventReadAgeSeconds {
		return fmt.Errorf("event read maxAgeSeconds must be 1..%d", MaxEventReadAgeSeconds)
	}
	if q.WaitSeconds < 0 || q.WaitSeconds > MaxEventReadWaitSeconds {
		return fmt.Errorf("event read waitSeconds must be 0..%d", MaxEventReadWaitSeconds)
	}
	return validateEventPatterns(q.Types, 0, MaxEventReadTypes)
}

// EventReadResult is one page of events. Cursor resumes after everything this
// page covered, including events the reader could not see or did not ask for.
type EventReadResult struct {
	Events []Event `json:"events"`
	Cursor string  `json:"cursor"`
	// Truncated means events after the requested cursor are no longer retained.
	Truncated bool `json:"truncated"`
	// HasMore means another matching event is already available.
	HasMore bool   `json:"hasMore"`
	Head    uint64 `json:"head"` // Newest sequence number, 0 when empty.
	Epoch   string `json:"epoch"`
	// Now is the source's clock when it answered. Event times are by the same
	// clock, so it gives their age to a reader whose own clock differs. Sources
	// that predate it leave it out.
	Now time.Time `json:"now,omitzero"`
}

// EventShare is an owner-created standing permission to read matching events,
// for other worker nodes or for the fleet owner's web console. Exactly one of
// Readers, Fleet and Console is set.
type EventShare struct {
	ID      string     `json:"id"`
	Owner   string     `json:"owner"`             // Stable owner of the creating account client.
	Types   []string   `json:"types"`             // Type patterns.
	Readers []string   `json:"readers,omitempty"` // Node stable IDs.
	Fleet   bool       `json:"fleet,omitempty"`   // Any enrolled node of this fleet.
	Console bool       `json:"console,omitempty"` // The fleet owner's browser sessions, and no node.
	Created time.Time  `json:"created"`
	Expires *time.Time `json:"expires,omitempty"`
	// Revision identifies this stored version. The node assigns a new one on
	// every create and replace; callers never choose it.
	Revision string `json:"revision,omitempty"`
	// IfRevision is a request-only precondition for events.share and is never
	// stored: empty writes unconditionally, EventShareAbsent requires that no
	// share has this ID, and any other value must equal the stored Revision.
	IfRevision string `json:"ifRevision,omitempty"`
}

// EventShareAbsent is the IfRevision value requiring that the share not exist.
const EventShareAbsent = "absent"

// EventShareConflict is the RPC code for an unmet IfRevision precondition.
// Nothing changed; the caller must read the share again before deciding.
const EventShareConflict = "event_share_conflict"

// EventUnshareRequest holds the events.unshare parameters. A non-empty
// IfRevision removes the share only while its stored Revision still matches.
type EventUnshareRequest struct {
	ID         string `json:"id"`
	IfRevision string `json:"ifRevision,omitempty"`
}

// Validate checks the ID and precondition syntax.
func (q EventUnshareRequest) Validate() error {
	if !ValidEventID(q.ID) {
		return errors.New("a valid id is required")
	}
	if q.IfRevision != "" && !ValidEventID(q.IfRevision) {
		return errors.New("ifRevision must be a share revision")
	}
	return nil
}

var eventReaderID = regexp.MustCompile(`^[a-f0-9]{64}$`)

// Validate checks the fields a share's creator controls. It does not check
// Owner or Created, which the destination sets.
func (s EventShare) Validate() error {
	if !ValidEventID(s.ID) {
		return errors.New("event share ID must be 1-64 ASCII letters, digits, underscores or hyphens")
	}
	if err := validateEventPatterns(s.Types, 1, MaxEventShareTypes); err != nil {
		return err
	}
	audiences := 0
	for _, set := range []bool{len(s.Readers) != 0, s.Fleet, s.Console} {
		if set {
			audiences++
		}
	}
	if audiences != 1 {
		return errors.New("event share requires exactly one of readers, fleet or console")
	}
	if len(s.Readers) > MaxEventShareReaders {
		return fmt.Errorf("event share accepts at most %d readers", MaxEventShareReaders)
	}
	for _, reader := range s.Readers {
		if !eventReaderID.MatchString(reader) {
			return fmt.Errorf("event share reader %q must be a node's stable ID, not a name", reader)
		}
	}
	if s.IfRevision != "" && !ValidEventID(s.IfRevision) {
		return errors.New("ifRevision must be a share revision or \"absent\"")
	}
	return validateEventExpiry(s.Expires)
}

// Expired reports whether the share stopped granting access.
func (s EventShare) Expired(now time.Time) bool {
	return s.Expires != nil && !now.Before(*s.Expires)
}

// Covers reports whether the share names a node, ignoring expiry. The caller
// establishes that node is an enrolled member of this fleet. A console share
// covers no node.
func (s EventShare) Covers(node string) bool {
	return s.Fleet || slices.Contains(s.Readers, node)
}

var eventID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// ValidEventID reports whether id is usable for an event or a share.
func ValidEventID(id string) bool { return eventID.MatchString(id) }

// ValidEventType reports whether typ is 1-8 dot-separated segments of
// lowercase letters, digits, underscores and hyphens.
func ValidEventType(typ string) bool {
	if len(typ) == 0 || len(typ) > MaxEventTypeBytes || strings.Count(typ, ".") >= maxEventTypeSegments {
		return false
	}
	for segment := range strings.SplitSeq(typ, ".") {
		if len(segment) == 0 || len(segment) > maxEventSegmentBytes || segment[0] == '_' || segment[0] == '-' {
			return false
		}
		for _, c := range []byte(segment) {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' {
				return false
			}
		}
	}
	return true
}

// ReservedEventType reports types only Control itself may emit.
func ReservedEventType(typ string) bool {
	return typ == "control" || strings.HasPrefix(typ, "control.")
}

// ValidEventPattern accepts an exact type, "*" for everything, or "prefix.*".
func ValidEventPattern(pattern string) bool {
	return pattern == "*" || ValidEventType(strings.TrimSuffix(pattern, ".*"))
}

// EventPatternMatches reports whether a valid pattern selects typ. "prefix.*"
// matches one or more further segments, not the prefix itself.
func EventPatternMatches(pattern, typ string) bool {
	if pattern == "*" || pattern == typ {
		return true
	}
	prefix, ok := strings.CutSuffix(pattern, "*")
	return ok && strings.HasSuffix(prefix, ".") && len(typ) > len(prefix) && strings.HasPrefix(typ, prefix)
}

// EventPatternsMatch reports whether any pattern selects typ. An empty list
// matches nothing.
func EventPatternsMatch(patterns []string, typ string) bool {
	return slices.ContainsFunc(patterns, func(pattern string) bool { return EventPatternMatches(pattern, typ) })
}

func validateEventPatterns(patterns []string, minimum, maximum int) error {
	if len(patterns) < minimum || len(patterns) > maximum {
		return fmt.Errorf("event types must list %d..%d patterns", minimum, maximum)
	}
	for _, pattern := range patterns {
		if !ValidEventPattern(pattern) {
			return fmt.Errorf("invalid event type pattern %q; use an exact type, prefix.* or *", pattern)
		}
	}
	return nil
}

// NormalizeEventData returns event data in canonical form. Absent data and JSON
// null both mean no data.
func NormalizeEventData(data json.RawMessage) (json.RawMessage, error) {
	if len(data) == 0 {
		return nil, nil
	}
	canonical, err := CanonicalJSON(data)
	if err != nil {
		return nil, fmt.Errorf("invalid event data: %w", err)
	}
	if string(canonical) == "null" {
		return nil, nil
	}
	if canonical[0] != '{' {
		return nil, errors.New("event data must be a JSON object")
	}
	if len(canonical) > MaxEventDataBytes {
		return nil, fmt.Errorf("event data exceeds %d bytes; store large content as an artifact or file and reference it", MaxEventDataBytes)
	}
	return canonical, nil
}

// EventCursor is a decoded read position: the last sequence number a reader
// consumed within one log epoch. Its string form is opaque to callers of
// events.read.
type EventCursor struct {
	Epoch string
	Seq   uint64
}

func (c EventCursor) String() string { return c.Epoch + ":" + strconv.FormatUint(c.Seq, 10) }

// Reached reports whether a reader at c has already consumed the event seq of
// epoch. A position in another epoch says nothing about this one.
func (c EventCursor) Reached(epoch string, seq uint64) bool {
	return c.Epoch == epoch && c.Seq >= seq
}

// ParseEventCursor decodes a cursor returned by events.read.
func ParseEventCursor(cursor string) (EventCursor, error) {
	epoch, number, ok := strings.Cut(cursor, ":")
	seq, err := strconv.ParseUint(number, 10, 64)
	c := EventCursor{Epoch: epoch, Seq: seq}
	if !ok || err != nil || !ValidEventID(epoch) || c.String() != cursor {
		return EventCursor{}, errors.New("invalid event cursor")
	}
	return c, nil
}
