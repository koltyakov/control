package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// EventSourceAny subscribes to every node that shares matching events.
	EventSourceAny = "*"

	// EventHopsEnv carries an event's causal depth, including the action
	// itself, into an exec.run action. A command that emits an event passes it
	// on as hops.
	EventHopsEnv = "CONTROL_EVENT_HOPS"

	MaxEventSubscriptions = 64
	// MaxEventSubscriptionSources bounds the cursors a subscription to every
	// source retains.
	MaxEventSubscriptionSources = 256
	MaxEventSubscriptionTypes   = 8
	MaxEventMatchFields         = 8
	// MaxEventActionArgsBytes bounds the stored arguments of a standing rule.
	MaxEventActionArgsBytes = 64 << 10

	DefaultEventActionTimeoutSeconds = 300
	MaxEventActionTimeoutSeconds     = 3600
	DefaultEventMaxAgeSeconds        = 600
	MaxEventMaxAgeSeconds            = 86400
	MaxEventCooldownSeconds          = 86400
	DefaultEventMaxPerHour           = 60
	MaxEventMaxPerHour               = 3600

	MaxEventMonitors                   = 32
	DefaultEventMonitorIntervalSeconds = 60
	MinEventMonitorIntervalSeconds     = 10
	MaxEventMonitorIntervalSeconds     = 86400
	DefaultEventProbeTimeoutSeconds    = 30
	MaxEventProbeTimeoutSeconds        = 300
	MaxEventMonitorStableCount         = 10
	MaxEventTitleCharacters            = 120
	// MaxEventMonitorStateBytes bounds one observed stdout state.
	MaxEventMonitorStateBytes = 128

	maxEventMatchBytes = 1024
	// Larger integers are not exact in JSON tools that decode to float64.
	maxEventMatchInteger = 1<<53 - 1
)

// Monitor state modes and the states they produce. EventStateStdout also
// produces the probe's first output line.
const (
	EventStateExit   = "exit"
	EventStateStdout = "stdout"
	EventStateStatus = "status"

	EventStateOK   = "ok"
	EventStateFail = "fail"
)

// Subscription and monitor IDs are shorter than event IDs because task and
// share IDs are derived from them.
var eventRuleID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,48}$`)

// ValidEventRuleID reports whether id is usable for a subscription or monitor.
func ValidEventRuleID(id string) bool { return eventRuleID.MatchString(id) }

// ValidEventSource reports whether source is a node stable ID or "*".
func ValidEventSource(source string) bool {
	return source == EventSourceAny || eventReaderID.MatchString(source)
}

// EventAction is the exact instruction a subscription or monitor runs on its
// own node.
type EventAction struct {
	Capability     string          `json:"capability"`
	Args           json.RawMessage `json:"args,omitempty"`
	TimeoutSeconds int             `json:"timeoutSeconds,omitempty"`
}

func (a EventAction) normalize(timeout int) EventAction {
	if len(a.Args) != 0 {
		if canonical, err := CanonicalJSON(a.Args); err == nil {
			a.Args = canonical
		}
		if string(a.Args) == "null" {
			a.Args = nil
		}
	}
	if a.TimeoutSeconds == 0 {
		a.TimeoutSeconds = timeout
	}
	return a
}

func (a EventAction) validateArgs() error {
	if len(a.Args) == 0 {
		return nil
	}
	canonical, err := CanonicalJSON(a.Args)
	if err != nil || canonical[0] != '{' {
		return errors.New("args must be a JSON object")
	}
	if len(canonical) > MaxEventActionArgsBytes {
		return fmt.Errorf("args exceed %d bytes", MaxEventActionArgsBytes)
	}
	return nil
}

// ValidateEventActionCapability refuses capabilities no subscription may run:
// those that reach other machines of the fleet, and Control's own state and
// authority.
// The node also requires a registered and authorized provider.
func ValidateEventActionCapability(capability string) error {
	if capability == "" {
		return errors.New("an action capability is required")
	}
	if capability == "peers.call" || capability == "workflow.run" || capability == "network.wake" {
		return fmt.Errorf("%s cannot be an event action; subscriptions act only on their own node", capability)
	}
	for _, prefix := range []string{"tasks.", "events.", "monitors.", "access.", "leases.", "artifacts."} {
		if strings.HasPrefix(capability, prefix) {
			return fmt.Errorf("%s cannot be an event action", capability)
		}
	}
	return nil
}

// ValidateEventProbeCapability accepts only capabilities whose result a
// monitor can turn into a state.
func ValidateEventProbeCapability(capability string) error {
	if capability != "exec.run" && capability != "http.request" {
		return errors.New("a monitor probe must use exec.run or http.request")
	}
	return nil
}

// EventSubscription is an owner-created standing rule on a consumer node: which
// events to act on and the one action to run for each.
type EventSubscription struct {
	ID     string   `json:"id"`
	Owner  string   `json:"owner"`
	Source string   `json:"source"` // Node stable ID, or "*".
	Types  []string `json:"types"`
	// Match requires equality with top-level data fields. Values are strings,
	// numbers or bools.
	Match           map[string]any `json:"match,omitempty"`
	Action          EventAction    `json:"action"`
	MaxAgeSeconds   int            `json:"maxAgeSeconds,omitempty"`
	CooldownSeconds int            `json:"cooldownSeconds,omitempty"`
	MaxPerHour      int            `json:"maxPerHour,omitempty"`
	Disabled        bool           `json:"disabled,omitempty"`
	Created         time.Time      `json:"created"`
	Expires         *time.Time     `json:"expires,omitempty"`
	// Share is the ID of the share on the source that the creating client
	// manages for this subscription, empty when it manages none. The node
	// stores it unchanged and never acts on it; it tells a later client which
	// share belongs to this subscription.
	Share string `json:"share,omitempty"`
	// Revision identifies this stored version. The node assigns a new one on
	// every create and replace; callers never choose it.
	Revision string `json:"revision,omitempty"`
	// IfRevision is a request-only precondition for events.subscribe and is
	// never stored: empty writes unconditionally, EventShareAbsent requires
	// that no subscription has this ID, and any other value must equal the
	// stored Revision.
	IfRevision string `json:"ifRevision,omitempty"`
}

// EventSubscriptionChanged is the RPC code for an unmet IfRevision
// precondition on a subscription. Nothing changed; the caller must read the
// subscription again before deciding.
const EventSubscriptionChanged = "event_subscription_changed"

// EventUnsubscribeRequest holds the events.unsubscribe parameters. A
// non-empty IfRevision removes the subscription only while its stored
// Revision still matches.
type EventUnsubscribeRequest struct {
	ID         string `json:"id"`
	IfRevision string `json:"ifRevision,omitempty"`
}

// Validate checks the ID and precondition syntax.
func (q EventUnsubscribeRequest) Validate() error {
	if !ValidEventRuleID(q.ID) {
		return errors.New("a valid id is required")
	}
	if q.IfRevision != "" && !ValidEventID(q.IfRevision) {
		return errors.New("ifRevision must be a subscription revision")
	}
	return nil
}

// Normalize fills in defaults and puts equivalent definitions in one form. It
// does not change the receiver or values it refers to.
func (s EventSubscription) Normalize() EventSubscription {
	s.Types = sortedStrings(s.Types)
	if s.Match != nil {
		match := make(map[string]any, len(s.Match))
		for field, value := range s.Match {
			// An inexact number keeps its literal, which Validate refuses.
			if number, ok := eventNumber(value); ok {
				value = number
			}
			match[field] = value
		}
		s.Match = match
	}
	s.Action = s.Action.normalize(DefaultEventActionTimeoutSeconds)
	if s.MaxAgeSeconds == 0 {
		s.MaxAgeSeconds = DefaultEventMaxAgeSeconds
	}
	if s.MaxPerHour == 0 {
		s.MaxPerHour = DefaultEventMaxPerHour
	}
	s.Expires = utcTime(s.Expires)
	return s
}

// Validate checks the fields a subscription's creator controls, treating zero
// limits as their defaults. It does not check Owner or Created, which the node
// sets, or whether the action's capability exists there.
func (s EventSubscription) Validate() error {
	s = s.Normalize()
	if !ValidEventRuleID(s.ID) {
		return errors.New("subscription ID must be 1-48 ASCII letters, digits, underscores or hyphens")
	}
	if !ValidEventSource(s.Source) {
		return errors.New("subscription source must be a node's stable ID or *")
	}
	if s.Share != "" && (!ValidEventID(s.Share) || s.Source == EventSourceAny) {
		return errors.New("subscription share must be a share ID on an explicit source")
	}
	if s.IfRevision != "" && !ValidEventID(s.IfRevision) {
		return errors.New("ifRevision must be a subscription revision or \"absent\"")
	}
	if err := validateEventPatterns(s.Types, 1, MaxEventSubscriptionTypes); err != nil {
		return err
	}
	if len(s.Match) > MaxEventMatchFields {
		return fmt.Errorf("subscription match accepts at most %d fields", MaxEventMatchFields)
	}
	for field, value := range s.Match {
		if err := validateEventMatch(field, value); err != nil {
			return err
		}
	}
	if err := ValidateEventActionCapability(s.Action.Capability); err != nil {
		return err
	}
	if err := s.Action.validateArgs(); err != nil {
		return fmt.Errorf("subscription action %w", err)
	}
	return errors.Join(
		eventRange("action timeoutSeconds", s.Action.TimeoutSeconds, 1, MaxEventActionTimeoutSeconds),
		eventRange("maxAgeSeconds", s.MaxAgeSeconds, 1, MaxEventMaxAgeSeconds),
		eventRange("cooldownSeconds", s.CooldownSeconds, 0, MaxEventCooldownSeconds),
		eventRange("maxPerHour", s.MaxPerHour, 1, MaxEventMaxPerHour),
		validateEventExpiry(s.Expires),
	)
}

// Expired reports whether the subscription's absolute lifetime has ended.
func (s EventSubscription) Expired(now time.Time) bool {
	return s.Expires != nil && !now.Before(*s.Expires)
}

// Selects reports whether source, type patterns and match fit an event read
// from source. It ignores Disabled, expiry, age and rate limits.
func (s EventSubscription) Selects(source string, event Event) bool {
	if s.Source != EventSourceAny && s.Source != source || !EventPatternsMatch(s.Types, event.Type) {
		return false
	}
	if len(s.Match) == 0 {
		return true
	}
	// Other fields stay undecoded, so nothing in them can hide a match.
	var data map[string]json.RawMessage
	if json.Unmarshal(event.Data, &data) != nil {
		return false
	}
	for field, want := range s.Match {
		if !equalEventValue(want, data[field]) {
			return false
		}
	}
	return true
}

func equalEventValue(want any, raw json.RawMessage) bool {
	if number, ok := eventNumber(want); ok {
		a, okA := canonicalDecimal(strconv.FormatFloat(number, 'g', -1, 64))
		b, okB := canonicalDecimal(string(raw))
		return okA && okB && a == b
	}
	switch want := want.(type) {
	case string:
		var got *string
		return len(raw) != 0 && json.Unmarshal(raw, &got) == nil && got != nil && *got == want
	case bool:
		return string(raw) == strconv.FormatBool(want)
	}
	return false
}

// eventNumber returns a match number that a float64 holds exactly, in the sense
// that writing it again gives the same decimal value.
func eventNumber(value any) (float64, bool) {
	var literal string
	switch value := value.(type) {
	case float64:
		return value, !math.IsNaN(value) && !math.IsInf(value, 0)
	case int:
		literal = strconv.Itoa(value)
	case json.Number:
		literal = value.String()
	default:
		return 0, false
	}
	number, err := strconv.ParseFloat(literal, 64)
	if err != nil {
		return 0, false
	}
	a, okA := canonicalDecimal(literal)
	b, okB := canonicalDecimal(strconv.FormatFloat(number, 'g', -1, 64))
	return number, okA && okB && a == b
}

// canonicalDecimal rewrites a JSON number so that equal values have one form:
// the significant digits and a power of ten. It refuses anything else, and
// exponents beyond any a match can hold.
func canonicalDecimal(literal string) (string, bool) {
	rest, negative := strings.CutPrefix(literal, "-")
	if rest == "" || rest[0] < '0' || rest[0] > '9' {
		return "", false
	}
	mantissa, power := rest, 0
	if i := strings.IndexAny(rest, "eE"); i >= 0 {
		var err error
		if mantissa = rest[:i]; strings.Trim(mantissa, "0.") != "" {
			if power, err = strconv.Atoi(rest[i+1:]); err != nil || power < -1e6 || power > 1e6 {
				return "", false
			}
		}
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if strings.Trim(digits, "0123456789") != "" {
		return "", false
	}
	if digits == "" {
		return "0", true
	}
	significant := strings.TrimRight(digits, "0")
	power += len(digits) - len(significant) - len(fraction)
	if negative {
		significant = "-" + significant
	}
	return significant + "e" + strconv.Itoa(power), true
}

func validateEventMatch(field string, value any) error {
	if field == "" || len(field) > maxEventMatchBytes || !utf8.ValidString(field) {
		return errors.New("subscription match fields need a name")
	}
	if number, ok := eventNumber(value); ok {
		if math.Abs(number) > maxEventMatchInteger {
			return fmt.Errorf("subscription match %q: numbers beyond 2^53-1 are not exact in every tool; use a string", field)
		}
		return nil
	}
	switch value := value.(type) {
	case bool:
		return nil
	case string:
		if len(value) <= maxEventMatchBytes && utf8.ValidString(value) {
			return nil
		}
	}
	return fmt.Errorf("subscription match %q must be a bool, a number that keeps its decimal value as a 64-bit float or a string of at most %d bytes", field, maxEventMatchBytes)
}

// EventSubscriptionState is what a subscription has done so far.
type EventSubscriptionState struct {
	Fired       uint64    `json:"fired"`
	Skipped     uint64    `json:"skipped"`
	Expired     uint64    `json:"expired"`
	Failed      uint64    `json:"failed"`
	Denied      uint64    `json:"denied"`
	LastEventAt time.Time `json:"lastEventAt,omitzero"`
	LastTaskID  string    `json:"lastTaskId,omitempty"`
	LastError   string    `json:"lastError,omitempty"`
	// Cursors maps a source node's stable ID to the position read from it.
	Cursors map[string]string `json:"cursors,omitempty"`
}

// EventSubscriptionEntry is one record of events.subscriptions.
type EventSubscriptionEntry struct {
	EventSubscription
	State EventSubscriptionState `json:"state"`
}

// EventMonitor is an owner-created periodic probe that emits an event when the
// state it observes changes.
type EventMonitor struct {
	ID              string      `json:"id"`
	Owner           string      `json:"owner"`
	Type            string      `json:"type"`            // Event type to emit.
	Title           string      `json:"title,omitempty"` // Display name, included in the event's data.
	IntervalSeconds int         `json:"intervalSeconds"`
	Probe           EventAction `json:"probe"`
	State           string      `json:"state,omitempty"` // How a probe result becomes a state.
	From            string      `json:"from,omitempty"`  // Emit only when leaving this state.
	To              string      `json:"to,omitempty"`    // Emit only when entering this state.
	// StableCount is how many consecutive probes must agree on a new state.
	StableCount int        `json:"stableCount,omitempty"`
	Disabled    bool       `json:"disabled,omitempty"`
	Created     time.Time  `json:"created"`
	Expires     *time.Time `json:"expires,omitempty"`
}

// Normalize fills in defaults and puts equivalent definitions in one form.
func (m EventMonitor) Normalize() EventMonitor {
	if m.IntervalSeconds == 0 {
		m.IntervalSeconds = DefaultEventMonitorIntervalSeconds
	}
	m.Probe = m.Probe.normalize(min(DefaultEventProbeTimeoutSeconds, m.IntervalSeconds))
	if m.State == "" {
		switch m.Probe.Capability {
		case "exec.run":
			m.State = EventStateExit
		case "http.request":
			m.State = EventStateStatus
		}
	}
	if m.StableCount == 0 {
		m.StableCount = 1
	}
	m.Expires = utcTime(m.Expires)
	return m
}

// Validate checks the fields a monitor's creator controls, treating zero values
// as their defaults. It does not check Owner or Created, which the node sets.
func (m EventMonitor) Validate() error {
	m = m.Normalize()
	if !ValidEventRuleID(m.ID) {
		return errors.New("monitor ID must be 1-48 ASCII letters, digits, underscores or hyphens")
	}
	if !ValidEventType(m.Type) || ReservedEventType(m.Type) {
		return errors.New("monitor type must be a valid event type outside control")
	}
	if !validEventTitle(m.Title) {
		return fmt.Errorf("monitor title must be at most %d printable characters without surrounding spaces", MaxEventTitleCharacters)
	}
	if err := ValidateEventProbeCapability(m.Probe.Capability); err != nil {
		return err
	}
	if err := m.Probe.validateArgs(); err != nil {
		return fmt.Errorf("monitor probe %w", err)
	}
	modes := []string{EventStateExit, EventStateStdout}
	if m.Probe.Capability == "http.request" {
		modes = []string{EventStateStatus}
	}
	if !slices.Contains(modes, m.State) {
		return fmt.Errorf("monitor state for %s must be %s", m.Probe.Capability, strings.Join(modes, " or "))
	}
	for _, state := range []string{m.From, m.To} {
		if state != "" && !m.Observes(state) {
			return fmt.Errorf("monitor with state %s never observes %q", m.State, state)
		}
	}
	if m.From != "" && m.From == m.To {
		return errors.New("monitor from and to must differ")
	}
	if err := eventRange("intervalSeconds", m.IntervalSeconds, MinEventMonitorIntervalSeconds, MaxEventMonitorIntervalSeconds); err != nil {
		return err
	}
	return errors.Join(
		eventRange("probe timeoutSeconds", m.Probe.TimeoutSeconds, 1, min(MaxEventProbeTimeoutSeconds, m.IntervalSeconds)),
		eventRange("stableCount", m.StableCount, 1, MaxEventMonitorStableCount),
		validateEventExpiry(m.Expires),
	)
}

// validEventTitle accepts an absent title. Formatting characters are refused
// because they can make text read differently from what it says.
func validEventTitle(title string) bool {
	return utf8.ValidString(title) && utf8.RuneCountInString(title) <= MaxEventTitleCharacters && strings.TrimSpace(title) == title &&
		!strings.ContainsFunc(title, func(r rune) bool { return !unicode.IsPrint(r) })
}

// Observes reports whether a probe of this monitor can produce state.
func (m EventMonitor) Observes(state string) bool {
	if m.State != EventStateStdout {
		return state == EventStateOK || state == EventStateFail
	}
	return ValidEventMonitorOutput(state)
}

// ValidEventMonitorOutput reports whether a trimmed output line is usable as a
// state: 1-128 printable ASCII characters.
func ValidEventMonitorOutput(line string) bool {
	if line == "" || len(line) > MaxEventMonitorStateBytes || strings.TrimSpace(line) != line {
		return false
	}
	for _, c := range []byte(line) {
		if c < ' ' || c > '~' {
			return false
		}
	}
	return true
}

// Expired reports whether the monitor's absolute lifetime has ended.
func (m EventMonitor) Expired(now time.Time) bool {
	return m.Expires != nil && !now.Before(*m.Expires)
}

// EventMonitorState is what a monitor has observed so far. An empty State means
// no probe has produced a known reading yet.
type EventMonitorState struct {
	State       string    `json:"state,omitempty"`
	Since       time.Time `json:"since,omitzero"`
	LastProbeAt time.Time `json:"lastProbeAt,omitzero"`
	LastError   string    `json:"lastError,omitempty"`
	Probes      uint64    `json:"probes"`
	ProbeErrors uint64    `json:"probeErrors"`
	Emitted     uint64    `json:"emitted"`
}

// EventMonitorEntry is one record of monitors.list. The observed state is under
// status because a monitor definition already has a state field, its mode.
type EventMonitorEntry struct {
	EventMonitor
	Status EventMonitorState `json:"status"`
}

// EventPauseRequest holds the events.pause and monitors.pause parameters.
// Disabled is required: omitting it must not resume a rule.
type EventPauseRequest struct {
	ID       string `json:"id"`
	Disabled *bool  `json:"disabled"`
}

// Validate requires both fields.
func (q EventPauseRequest) Validate() error {
	if !ValidEventRuleID(q.ID) {
		return errors.New("a valid id is required")
	}
	if q.Disabled == nil {
		return errors.New("disabled must be true or false")
	}
	return nil
}

func eventRange(name string, value, minimum, maximum int) error {
	if value < minimum || value > maximum {
		return fmt.Errorf("%s must be %d..%d", name, minimum, maximum)
	}
	return nil
}

func sortedStrings(values []string) []string {
	values = slices.Clone(values)
	slices.Sort(values)
	return slices.Compact(values)
}

func utcTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}
