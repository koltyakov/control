package node

import (
	"cmp"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/koltyakov/control/internal/model"
)

const (
	// maxWaitingEvents is how many events a rule knows to wait with in one source:
	// the one it stops at, and others that it only accounts for.
	maxWaitingEvents = 1 + 16
	// maxDecidedEvents is how many decisions about a source a rule remembers. A page
	// has fewer events, but goes on growing while the rule waits and others expire.
	maxDecidedEvents = 128
	// maxStoredOccurrences bounds both for all rules together, so that the state
	// file stays within its limit.
	maxStoredOccurrences = 32768
)

// eventOccurrence identifies one event of a source. Its sequence number alone does
// not: a log that was replaced by an older copy assigns numbers again.
type eventOccurrence struct {
	Epoch string    `json:"epoch"`
	Seq   uint64    `json:"seq"`
	ID    string    `json:"id"`
	Time  time.Time `json:"time"` // By the source's clock.
	// Happened is the same by this node's clock, for an event that a rule waits with.
	Happened time.Time `json:"happened,omitzero"`
}

func occurrenceOf(epoch string, event model.Event) eventOccurrence {
	return eventOccurrence{Epoch: epoch, Seq: event.Seq, ID: event.ID, Time: event.Time.UTC()}
}

func (o eventOccurrence) same(other eventOccurrence) bool {
	return o.Epoch == other.Epoch && o.Seq == other.Seq && o.ID == other.ID && o.Time.Equal(other.Time)
}

func (o eventOccurrence) valid() bool {
	return model.ValidEventID(o.Epoch) && o.Seq != 0 && model.ValidEventID(o.ID) && !o.Time.IsZero() && model.ValidEventTime(o.Time)
}

// waitingEvents drops a wait whose times cannot be read. Its event is decided again.
type waitingEvents []eventOccurrence

func (w *waitingEvents) UnmarshalJSON(data []byte) error {
	var entries []struct {
		eventOccurrence
		Time     json.RawMessage `json:"time"`
		Happened json.RawMessage `json:"happened"`
	}
	if err := model.DecodeParams(data, &entries); err != nil {
		return err
	}
	*w = nil
	for _, entry := range entries {
		o := entry.eventOccurrence
		if json.Unmarshal(entry.Time, &o.Time) == nil && !o.Time.IsZero() && json.Unmarshal(entry.Happened, &o.Happened) == nil {
			*w = append(*w, o)
		}
	}
	return nil
}

// replacedIn reports whether a page of the same log has another event with this
// number.
func (o eventOccurrence) replacedIn(epoch string, events []model.Event) bool {
	if o.Epoch != epoch {
		return false
	}
	i, found := slices.BinarySearchFunc(events, o.Seq, func(event model.Event, seq uint64) int { return cmp.Compare(event.Seq, seq) })
	return found && !o.same(occurrenceOf(epoch, events[i]))
}

// eventOutcome is what became of an event. Several can be counted for one event: a
// definition that replaces another decides unfinished events for itself.
type eventOutcome uint8

const (
	eventSkipped eventOutcome = 1 << iota
	eventExpired
	eventFailed
	eventDenied
	eventActed // It has a task.

	eventOutcomes = eventSkipped | eventExpired | eventFailed | eventDenied | eventActed
)

// eventDecision is the outcome of an event.
type eventDecision struct {
	eventOccurrence
	Rule    string       `json:"rule"` // Revision of the definition that decided last.
	Counted eventOutcome `json:"counted"`
}

// eventSourceState is a subscription's position in one source's log. Name is
// the source name given to every task after Cursor. Storing it with the cursor
// keeps a task identical when its event is read again, even if the machine was
// renamed in between.
//
// Everything up to Cursor has an outcome. What is known about events after it is
// part of the stored state, together with the counters, so a page that is read
// again counts nothing twice.
type eventSourceState struct {
	Cursor string `json:"cursor,omitempty"`
	Name   string `json:"name,omitempty"`
	// Since is when this position was begun. An event read again after its
	// position was evicted has a task from before that, which is already counted.
	Since time.Time `json:"since,omitzero"`
	Used  time.Time `json:"used"`
	// Rule is the revision of the definition that Passed and Waiting are about.
	Rule string `json:"rule,omitempty"`
	// Passed is set when Decided had to forget events: everything up to it counts as
	// decided.
	Passed string `json:"passed,omitempty"`
	// Decided holds the latest decisions, by sequence. Those up to Cursor are not
	// stored. They matter only if the log is restored and read from the beginning.
	Decided []eventDecision `json:"decided,omitempty"`
	// Waiting holds events without an outcome, by sequence. The rule stops at the
	// first that its source still sends. The others are remembered to be counted if
	// they become too old.
	Waiting waitingEvents `json:"waiting,omitempty"`
	// retry is not stored: after a restart the rule tries again at once.
	retry eventRetry
}

// eventRetry is why and until when one rule leaves one source's events alone. Other
// rules go on with them.
type eventRetry struct {
	failures int // In a row.
	since    time.Time
	// pull is the one it was tried in. A clock can be too coarse to tell it from the
	// next one.
	pull *pullProgress
	due  time.Time
	// node means that this node accepts no task of any rule. The wait then lasts
	// as long as that does.
	node bool
	// renewed is set once the rule tried again at once because a decision did not
	// hold any more. The next time it waits, until an event has an outcome.
	renewed bool
	text    string
}

func (p eventSourceState) cursor() model.EventCursor {
	cursor, _ := model.ParseEventCursor(p.Cursor)
	return cursor
}

func (p eventSourceState) passed() model.EventCursor {
	passed, _ := model.ParseEventCursor(p.Passed)
	return passed
}

func (p eventSourceState) validate() error {
	for _, cursor := range []string{p.Cursor, p.Passed} {
		if _, err := model.ParseEventCursor(cursor); cursor != "" && err != nil {
			return err
		}
	}
	if len(p.Waiting) > maxWaitingEvents || len(p.Decided) > maxDecidedEvents {
		return errors.New("too many events are remembered")
	}
	for _, o := range p.Waiting {
		if !o.valid() {
			return errors.New("invalid waiting event")
		}
	}
	for _, d := range p.Decided {
		if !d.valid() || d.Counted&^eventOutcomes != 0 {
			return errors.New("invalid decided event")
		}
	}
	return nil
}

// complete returns the position without what a file should not have: a wait would
// end at once without its time, and a decision without an outcome would hide its
// event. Both events are decided again.
func (p eventSourceState) complete() eventSourceState {
	p.Waiting = slices.DeleteFunc(p.Waiting, func(o eventOccurrence) bool { return o.Happened.IsZero() || !model.ValidEventTime(o.Happened) })
	p.Decided = slices.DeleteFunc(p.Decided, func(d eventDecision) bool { return d.Counted == 0 })
	return p
}

// waits reports whether a definition has events without an outcome.
func (p eventSourceState) waits(rule string) bool { return len(p.Waiting) != 0 && p.Rule == rule }

// renew lets another definition decide unfinished events. What was counted about
// them stays.
func (p *eventSourceState) renew(rule string) {
	if p.Rule != rule {
		p.Rule, p.Passed, p.Waiting, p.retry = rule, "", nil, eventRetry{}
	}
}

// has reports whether an event has an outcome for a definition. One with a task has
// it for every definition.
func (p eventSourceState) has(o eventOccurrence, rule string) bool {
	return p.Rule == rule && p.passed().Reached(o.Epoch, o.Seq) ||
		slices.ContainsFunc(p.Decided, func(d eventDecision) bool { return d.same(o) && (d.Rule == rule || d.Counted&eventActed != 0) })
}

// decide records an outcome and reports whether it still has to be counted.
func (p *eventSourceState) decide(o eventOccurrence, rule string, outcome eventOutcome) bool {
	p.Waiting = slices.DeleteFunc(slices.Clone(p.Waiting), o.same)
	p.Decided = slices.Clone(p.Decided)
	for i, d := range p.Decided {
		if d.same(o) {
			p.Decided[i].Rule, p.Decided[i].Counted = rule, d.Counted|outcome
			return d.Counted&outcome == 0
		}
	}
	p.Decided = append(p.Decided, eventDecision{o, rule, outcome})
	slices.SortStableFunc(p.Decided, func(a, b eventDecision) int { return cmp.Compare(a.Seq, b.Seq) })
	if len(p.Decided) > maxDecidedEvents {
		p.forget(1)
	}
	return true
}

// forget drops the oldest decisions. If nothing waits before them, the position
// stands for them from then on.
func (p *eventSourceState) forget(count int) {
	for _, d := range p.Decided[:count] {
		if d.Rule == p.Rule && (len(p.Waiting) == 0 || d.Seq < p.Waiting[0].Seq) {
			p.Passed = model.EventCursor{Epoch: d.Epoch, Seq: d.Seq}.String()
		}
	}
	p.Decided = slices.Clone(p.Decided[count:])
}

// wait remembers an event at which the rule has to stop. If there are too many, it
// forgets the oldest of the others and returns it.
func (p *eventSourceState) wait(o eventOccurrence) (dropped []eventOccurrence) {
	if slices.ContainsFunc(p.Waiting, o.same) {
		return nil
	}
	p.Waiting = append(slices.Clone(p.Waiting), o)
	slices.SortStableFunc(p.Waiting, func(a, b eventOccurrence) int { return cmp.Compare(a.Seq, b.Seq) })
	if len(p.Waiting) <= maxWaitingEvents {
		return nil
	}
	i := 0
	if p.Waiting[0].same(o) {
		i = 1
	}
	dropped = []eventOccurrence{p.Waiting[i]}
	p.Waiting = slices.Delete(p.Waiting, i, i+1)
	return dropped
}

// restored reports whether a page shows that a log was replaced by an older copy
// since: it ends before something this rule knows, or has another event in its
// place. It then assigns sequence numbers again, possibly lower ones, too.
func (p eventSourceState) restored(epoch string, head uint64, events []model.Event) bool {
	gone := func(at model.EventCursor) bool { return at.Epoch == epoch && at.Seq > head }
	other := func(o eventOccurrence) bool {
		return gone(model.EventCursor{Epoch: o.Epoch, Seq: o.Seq}) || o.replacedIn(epoch, events)
	}
	return gone(p.cursor()) || gone(p.passed()) || slices.ContainsFunc(p.Waiting, other) ||
		slices.ContainsFunc(p.Decided, func(d eventDecision) bool { return other(d.eventOccurrence) })
}

// after is the position at the end of a page. A page that is also for rules which
// select more events can end before something that is known already.
func (p eventSourceState) after(end model.EventCursor, name string, now time.Time) eventSourceState {
	p.Cursor, p.Name, p.Used = end.String(), cmp.Or(name, p.Name), now
	p.Waiting = slices.DeleteFunc(slices.Clone(p.Waiting), func(o eventOccurrence) bool { return end.Reached(o.Epoch, o.Seq) || o.Epoch != end.Epoch })
	if passed := p.passed(); passed.Epoch != end.Epoch || passed.Seq <= end.Seq {
		p.Passed = ""
	}
	return p
}

// storedEventState is one record of the state file. Counters, cooldown and hourly
// budget are exact in normal operation and approximate after a crash or a
// wall-clock rollback: they may miss or count twice firings from pages that were
// not stored. Tasks still never run twice while their record or tombstone is
// retained. Sources replaces the embedded Cursors, which only listings fill in.
type storedEventState struct {
	model.EventSubscriptionState
	Instance  string                      `json:"instance"`
	LastFired time.Time                   `json:"lastFired,omitzero"`
	Firings   []eventFirings              `json:"firings,omitempty"`
	Sources   map[string]eventSourceState `json:"sources,omitempty"`
}

// eventFirings counts tasks started within one minute of the Unix clock.
type eventFirings struct {
	Minute int64 `json:"minute"`
	Count  int   `json:"count"`
}

// count records the outcome of an event and adds it to its counter, unless that was
// done before. Tasks are counted by fired.
func (s *storedEventState) count(p *eventSourceState, o eventOccurrence, rule string, outcome eventOutcome) {
	if !p.decide(o, rule, outcome) {
		return
	}
	switch outcome {
	case eventSkipped:
		s.Skipped++
	case eventExpired:
		s.Expired++
	case eventFailed:
		s.Failed++
	case eventDenied:
		s.Denied++
	}
}

// fired accounts for a task started at a given time. A task that was found to exist
// can be older than the last one.
func (s *storedEventState) fired(at time.Time, now bool) {
	minute := at.Unix() / 60
	if i := slices.IndexFunc(s.Firings, func(f eventFirings) bool { return f.Minute == minute }); i >= 0 {
		s.Firings[i].Count++
	} else {
		s.Firings = append(s.Firings, eventFirings{Minute: minute, Count: 1})
	}
	if now || at.After(s.LastFired) {
		s.LastFired = at
	}
}

// limited reports whether the cooldown or the hourly budget holds an action
// back. The budget covers the current minute and the sixty before it, so it
// holds for every hour, and a task counts for up to a minute longer. Times far
// ahead were recorded before this node's clock moved back and do not count; the
// next task replaces them.
func (s *storedEventState) limited(sub model.EventSubscription, now time.Time) bool {
	recent := 0
	for _, f := range recentFirings(slices.Clone(s.Firings), now) {
		recent += f.Count
	}
	return recent >= sub.MaxPerHour || now.Sub(s.LastFired).Abs() < time.Duration(sub.CooldownSeconds)*time.Second
}

// recentFirings modifies its argument.
func recentFirings(firings []eventFirings, now time.Time) []eventFirings {
	minute := now.Unix() / 60
	return slices.DeleteFunc(firings, func(f eventFirings) bool { return f.Minute < minute-60 || f.Minute > minute+60 })
}

// evictable returns the least recently used source that can make way for another:
// not one that is being read, nor one with an event that still waits. Without any,
// a new source has to stay out until a wait ends, which it does at the latest when
// the event is too old.
func (s *storedEventState) evictable(reading map[string]bool) string {
	oldest := ""
	for id, position := range s.Sources {
		if !reading[id] && len(position.Waiting) == 0 && (oldest == "" || cmp.Or(position.Used.Compare(s.Sources[oldest].Used), cmp.Compare(id, oldest)) < 0) {
			oldest = id
		}
	}
	return oldest
}

// admits reports whether a source has a position or can get one.
func (s *storedEventState) admits(source string, reading map[string]bool) bool {
	_, known := s.Sources[source]
	return known || len(s.Sources) < model.MaxEventSubscriptionSources || s.evictable(reading) != ""
}

// put stores a source's position, evicting another one beyond the limit. It does
// nothing if there is no place for a new source.
func (s *storedEventState) put(source string, next eventSourceState, reading map[string]bool) {
	if !s.admits(source, reading) {
		return
	}
	if s.Sources == nil {
		s.Sources = map[string]eventSourceState{}
	}
	if _, known := s.Sources[source]; !known && len(s.Sources) >= model.MaxEventSubscriptionSources {
		delete(s.Sources, s.evictable(reading))
	}
	s.Sources[source] = next
}

func (s *storedEventState) clone() storedEventState {
	next := *s
	next.Firings, next.Sources = slices.Clone(s.Firings), maps.Clone(s.Sources)
	return next
}

// boundOccurrences leaves out of the copies that are written what a restart does
// not need, and what would exceed the file's limit. That costs accuracy only after
// a restart.
func boundOccurrences(states map[string]storedEventState, limit int) {
	total := 0
	for _, state := range states {
		for source, position := range state.Sources {
			cursor := position.cursor()
			position.Decided = slices.DeleteFunc(slices.Clone(position.Decided), func(d eventDecision) bool { return cursor.Reached(d.Epoch, d.Seq) })
			state.Sources[source] = position
			total += len(position.Decided) + len(position.Waiting)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(states)) {
		for _, source := range slices.Sorted(maps.Keys(states[id].Sources)) {
			if total <= limit {
				return
			}
			position := states[id].Sources[source]
			total -= len(position.Decided)
			if len(position.Decided) != 0 {
				position.forget(len(position.Decided))
			}
			if len(position.Waiting) > 1 {
				total -= len(position.Waiting) - 1
				position.Waiting = position.Waiting[:1]
			}
			states[id].Sources[source] = position
		}
	}
}
