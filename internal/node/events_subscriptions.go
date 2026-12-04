package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

const (
	// maxEventDefinitionsBytes bounds all definitions together, so a listing
	// with every cursor still fits one response.
	maxEventDefinitionsBytes = 4 << 20
	maxEventStateBytes       = 32 << 20
	maxEventErrorBytes       = 512
	maxSourceNameBytes       = 128
)

// standingPrincipal is the stable fleet lock principal that answers for a share,
// subscription or monitor. The gateway proved it for the request that wrote the
// current definition; it is never taken from the request itself. Every write
// decides it anew, also one that repeats the definition: nobody answers for what
// a writer stored who proved no principal. While the fleet is locked such a
// record is denied, unless it is a rule of the local API. Pausing and resuming
// write no definition.
type standingPrincipal struct {
	KeyID   string `json:"keyId,omitempty"`
	OwnerID string `json:"ownerId,omitempty"`
}

// standingPrincipalFor returns the principal of the current request, or nil
// when the fleet lock was not enforced for it.
func standingPrincipalFor(ctx context.Context) *standingPrincipal {
	b := fleetVaultBindingFor(ctx)
	if b == nil || b.unchecked || b.keyID == "" && b.ownerID == "" {
		return nil
	}
	return &standingPrincipal{KeyID: b.keyID, OwnerID: b.ownerID}
}

// storedEventSubscription is one record of the definitions file. Instance tells
// a subscription from a later one with the same ID, whose state starts empty.
type storedEventSubscription struct {
	model.EventSubscription
	Instance  string             `json:"instance"`
	Principal *standingPrincipal `json:"principal,omitempty"`
}

// storedEventState is one record of the state file. It holds what the pages up to
// each source's cursor did. Counters, cooldown and hourly budget are exact in
// normal operation and approximate after a crash or a wall-clock rollback: they
// may miss or count twice firings from pages that were not stored. Tasks still
// never run twice while their record or tombstone is retained. Sources replaces
// the embedded Cursors, which only listings fill in.
type storedEventState struct {
	model.EventSubscriptionState
	Instance  string                      `json:"instance"`
	LastFired time.Time                   `json:"lastFired,omitzero"`
	Firings   []eventFirings              `json:"firings,omitempty"`
	Sources   map[string]eventSourceState `json:"sources,omitempty"`
	// order ranks LastFired among firings of this process. Times cannot: the
	// clock may have moved back.
	order uint64
}

// eventFirings counts tasks started within one minute of the Unix clock.
type eventFirings struct {
	Minute int64 `json:"minute"`
	Count  int   `json:"count"`
}

// eventSourceState is a subscription's position in one source's log. Name is
// the source name given to every task after Cursor. Storing it with the cursor
// keeps a task identical when its event is read again, even if the machine was
// renamed in between.
type eventSourceState struct {
	Cursor string `json:"cursor,omitempty"`
	Name   string `json:"name,omitempty"`
	// Since is when this position was begun. An event read again after its
	// position was evicted has a task from before that, which is already counted.
	Since time.Time `json:"since,omitzero"`
	Used  time.Time `json:"used"`
	// progress is what was done after Cursor. A restart forgets it and reads the
	// page again; task IDs then keep its events from running twice while their
	// tasks are retained.
	progress eventProgress
	// wait is set while the next event of this rule has no outcome yet. It ends
	// with the definition it is about, or when the position moves. A restart
	// forgets it.
	wait eventWait
}

// eventWait is why and until when one rule leaves one source's events alone.
// Other rules go on with them.
type eventWait struct {
	version  uint64
	failures int // In a row.
	since    time.Time
	due      time.Time
	// node means that this node accepts no task of any rule. The wait then lasts
	// as long as that does.
	node bool
	// at is the event, and happened its time by the source's clock.
	at       model.EventCursor
	happened time.Time
	expired  bool // Counted.
	// renewed is set once the event was tried again at once because a decision did
	// not hold any more. The next time it waits like any other.
	renewed bool
	text    string
}

// current reports whether a definition still has to wait.
func (w eventWait) current(version uint64) bool { return !w.since.IsZero() && w.version == version }

// eventProgress is the part of a page that has an outcome. Decisions hold only
// for the definition that made them. Tasks it started stay started.
type eventProgress struct {
	version uint64                       // The definition that decided.
	reached model.EventCursor            // The last event it decided.
	did     model.EventSubscriptionState // Counts to add, and the latest values.
	// acted holds events after Cursor that have a task.
	acted []model.EventCursor
	// Firings are kept like those of storedEventState.
	lastFired time.Time
	order     uint64
	firings   []eventFirings
}

// renew lets another definition decide the same events, except those that
// already have a task.
func (p *eventProgress) renew(version uint64) {
	if p.version != version {
		p.version, p.reached = version, model.EventCursor{}
		p.did.Skipped, p.did.Expired, p.did.Failed, p.did.Denied = 0, 0, 0, 0
	}
}

// has reports whether an event has an outcome.
func (p *eventProgress) has(at model.EventCursor) bool {
	return p.reached.Reached(at.Epoch, at.Seq) || slices.Contains(p.acted, at)
}

// restored reports whether a rule got further than a log goes now, with its
// position, an unfinished page or a wait. The log was then replaced by an older copy
// and assigns those sequence numbers again, possibly lower ones, too.
func (s eventSourceState) restored(epoch string, head uint64) bool {
	beyond := func(at model.EventCursor) bool { return at.Epoch == epoch && at.Seq > head }
	return beyond(s.cursor()) || beyond(s.wait.at) || beyond(s.progress.reached) || slices.ContainsFunc(s.progress.acted, beyond)
}

// passed ends the wait for an event once that or a later one has an outcome.
func (s *eventSourceState) passed(at model.EventCursor) {
	if s.wait.at.Epoch != at.Epoch || s.wait.at.Seq <= at.Seq {
		s.wait = eventWait{}
	}
}

func (s eventSourceState) cursor() model.EventCursor {
	cursor, _ := model.ParseEventCursor(s.Cursor)
	return cursor
}

// fired accounts for a task started at a given time.
func (p *eventProgress) fired(at time.Time, order uint64) {
	p.firings = addFirings(p.firings, eventFirings{Minute: at.Unix() / 60, Count: 1})
	if order != 0 {
		p.lastFired, p.order = at, order
	}
}

func addFirings(firings []eventFirings, more eventFirings) []eventFirings {
	for i := range firings {
		if firings[i].Minute == more.Minute {
			firings[i].Count += more.Count
			return firings
		}
	}
	return append(firings, more)
}

// add accounts for what a page did.
func (s *storedEventState) add(p eventProgress) {
	s.Fired += p.did.Fired
	s.Skipped += p.did.Skipped
	s.Expired += p.did.Expired
	s.Failed += p.did.Failed
	s.Denied += p.did.Denied
	if !p.did.LastEventAt.IsZero() {
		s.LastEventAt = p.did.LastEventAt
	}
	s.LastTaskID = cmp.Or(p.did.LastTaskID, s.LastTaskID)
	s.LastError = cmp.Or(p.did.LastError, s.LastError)
	if p.order > s.order {
		s.LastFired, s.order = p.lastFired, p.order
	}
	for _, f := range p.firings {
		s.Firings = addFirings(s.Firings, f)
	}
}

// effective is the state including every unfinished page, without Sources.
func (s *storedEventState) effective() storedEventState {
	state := *s
	state.Sources, state.Firings = nil, slices.Clone(s.Firings)
	for _, position := range s.Sources {
		state.add(position.progress)
	}
	return state
}

// limited reports whether the cooldown or the hourly budget holds an action
// back. The budget covers the current minute and the sixty before it, so it
// holds for every hour, and a task counts for up to a minute longer. Times far
// ahead were recorded before this node's clock moved back and do not count; the
// next task replaces them.
func (s *storedEventState) limited(sub model.EventSubscription, now time.Time) bool {
	recent := 0
	for _, f := range recentFirings(s.Firings, now) {
		recent += f.Count
	}
	return recent >= sub.MaxPerHour || now.Sub(s.LastFired).Abs() < time.Duration(sub.CooldownSeconds)*time.Second
}

// recentFirings modifies its argument.
func recentFirings(firings []eventFirings, now time.Time) []eventFirings {
	minute := now.Unix() / 60
	return slices.DeleteFunc(firings, func(f eventFirings) bool { return f.Minute < minute-60 || f.Minute > minute+60 })
}

// finish moves to a position after a page and accounts for the page. An earlier
// page can have reached further, if this one is also for rules that select more
// events, and an earlier definition can have acted on events beyond it.
func (s *storedEventState) finish(source string, next eventSourceState, reading map[string]bool) {
	position := s.Sources[source]
	progress := position.progress
	s.add(progress)
	s.Firings = recentFirings(s.Firings, next.Used)
	end := next.cursor()
	for _, at := range progress.acted {
		if at.Epoch == end.Epoch && !end.Reached(at.Epoch, at.Seq) {
			next.progress.acted = append(next.progress.acted, at)
		}
	}
	next.progress.version = progress.version
	if at := progress.reached; at.Epoch == end.Epoch && at.Seq > end.Seq {
		next.progress.reached = at
	}
	if at := position.wait.at; at.Epoch == end.Epoch && at.Seq > end.Seq {
		next.wait = position.wait
	}
	s.put(source, next, reading)
}

// put stores a source's position, forgetting the least recently used source
// beyond the limit, but none that is being read, and one with a waiting event only
// if all others have one too. An evicted source starts again within maxAgeSeconds.
func (s *storedEventState) put(source string, next eventSourceState, reading map[string]bool) {
	if s.Sources == nil {
		s.Sources = map[string]eventSourceState{}
	}
	s.Sources[source] = next
	for len(s.Sources) > model.MaxEventSubscriptionSources {
		oldest := ""
		for id, state := range s.Sources {
			if id == source || reading[id] {
				continue
			}
			first := s.Sources[oldest]
			if oldest == "" || cmp.Or(compareBool(!state.wait.since.IsZero(), !first.wait.since.IsZero()), state.Used.Compare(first.Used), cmp.Compare(id, oldest)) < 0 {
				oldest = id
			}
		}
		s.add(s.Sources[oldest].progress) // Its page will not be finished.
		delete(s.Sources, oldest)
	}
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

func (s *storedEventState) clone() storedEventState {
	next := *s
	next.Firings, next.Sources = slices.Clone(s.Firings), maps.Clone(s.Sources)
	return next
}

// eventSubscription is a live rule. Its fields are protected by
// eventSubscriptions.mu, except that lifetime, firing and lock never change.
type eventSubscription struct {
	storedEventSubscription
	version uint64 // Changes with the definition.
	// admission ends with the version, for a submission that still waits.
	admission context.Context
	supersede context.CancelFunc
	state     storedEventState
	reading   map[string]bool // Sources that a pull is reading.
	fires     uint64          // Orders firings.
	// lifetime ends when the subscription is removed, cancelling its tasks.
	lifetime context.Context
	remove   context.CancelFunc
	// firing is held while one event is decided and submitted, so events from
	// several sources cannot pass the same cooldown or budget together.
	firing chan struct{}
	lock   standingMemory
	// unread describes why a source cannot be followed now, and ends with its next
	// successful read. It is not stored.
	unread sourceProblem
}

type sourceProblem struct{ source, text string }

func newEventSubscription(stored storedEventSubscription) *eventSubscription {
	rec := &eventSubscription{storedEventSubscription: stored, firing: make(chan struct{}, 1), reading: map[string]bool{}, state: storedEventState{Instance: stored.Instance}}
	rec.lifetime, rec.remove = context.WithCancel(context.Background())
	rec.admission, rec.supersede = context.WithCancel(context.Background())
	return rec
}

// eventSubscriptions holds this node's standing rules and what they have done.
// State has its own file, because it changes with every page of events.
type eventSubscriptions struct {
	standingSet[storedEventSubscription]
	statePath string
	self      string
	now       func() time.Time
	writeFile func(path string, value any) error // store.Write; tests inject faults in state writes.
	// saving serializes writes of the state file outside mu. A new definition
	// takes effect while holding it too, so a page never moves a cursor for a
	// definition it was not read for.
	saving chan struct{}

	// Protected by mu.
	records  map[string]*eventSubscription
	orphaned bool // The state file describes a removed subscription.
	// unstored holds finished pages whose positions could not be stored. No other
	// event is processed before they are, so there are never more than pulls.
	unstored []eventCheckpoint
}

// eventCheckpoint is the end of a page that was given an outcome.
type eventCheckpoint struct {
	page *eventPage
	end  model.EventCursor
	name string
}

// openEventSubscriptions never fails. Definitions that cannot be read are moved
// aside and run nothing until their owners create them again.
func openEventSubscriptions(dir, self string) *eventSubscriptions {
	s := &eventSubscriptions{
		statePath: filepath.Join(dir, "subscription-state.json"), self: self, now: time.Now, writeFile: store.Write,
		saving: make(chan struct{}, 1), records: map[string]*eventSubscription{},
	}
	s.standingSet = newStandingSet(filepath.Join(dir, "subscriptions.json"), maxEventDefinitionsBytes,
		eventRefused("event_subscription_limit", fmt.Sprintf("this node's event subscriptions would exceed %d bytes; shorten action arguments or remove one first", maxEventDefinitionsBytes)),
		subscriptionID, s.definitionsLocked)
	s.paused = func(sub storedEventSubscription) storedEventSubscription { sub.Disabled = true; return sub }
	s.drop = func(id string) {
		if rec := s.records[id]; rec != nil {
			delete(s.records, id)
			s.orphaned = true
			s.changedLocked(rec)
		}
	}
	records, err := readEventDefinitions(s.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("event subscriptions are unreadable; no event runs an action until they are created again", "path", s.path, "error", err)
			if err := moveAside(s.path); err != nil {
				slog.Warn("move unreadable event subscriptions aside", "path", s.path, "error", err)
			}
		}
		return s
	}
	s.records = records
	// Subscriptions from before revisions existed get one to keep.
	for _, rec := range records {
		if rec.Revision == "" {
			rec.Revision = identity.NewID()
			s.stored = 0
		}
	}
	if err := s.storeCurrent(); err != nil {
		slog.Warn("store event subscription revisions", "path", s.path, "error", err)
	}
	states, err := readEventStates(s.statePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("event subscription state is unreadable; recent events are read again and counters start at zero", "path", s.statePath, "error", err)
		if err := moveAside(s.statePath); err != nil {
			slog.Warn("move unreadable event subscription state aside", "path", s.statePath, "error", err)
		}
	}
	for id, state := range states {
		if rec := s.records[id]; rec != nil && rec.Instance == state.Instance {
			rec.state = state
		}
	}
	return s
}

func subscriptionID(sub storedEventSubscription) string { return sub.ID }

func readEventDefinitions(path string) (map[string]*eventSubscription, error) {
	data, err := readBoundedFile(path, maxEventDefinitionsBytes)
	if err != nil {
		return nil, err
	}
	var stored []storedEventSubscription
	if err := model.DecodeParams(data, &stored); err != nil {
		return nil, err
	}
	if len(data) == 0 || stored == nil || len(stored) > model.MaxEventSubscriptions {
		return nil, errors.New("missing or too many records")
	}
	records := make(map[string]*eventSubscription, len(stored))
	for _, sub := range stored {
		if records[sub.ID] != nil || sub.Owner == "" || sub.Instance == "" || sub.Created.IsZero() || sub.IfRevision != "" || sub.Revision != "" && !model.ValidEventID(sub.Revision) || sub.Validate() != nil || validateEventDelivery(sub.Action) != nil {
			return nil, fmt.Errorf("invalid record %q", bounded(sub.ID, 64))
		}
		sub.EventSubscription = sub.Normalize()
		records[sub.ID] = newEventSubscription(sub)
	}
	return records, nil
}

func readEventStates(path string) (map[string]storedEventState, error) {
	data, err := readBoundedFile(path, maxEventStateBytes)
	if err != nil {
		return nil, err
	}
	var states map[string]storedEventState
	if err := model.DecodeParams(data, &states); err != nil {
		return nil, err
	}
	if len(data) == 0 || states == nil {
		return nil, errors.New("missing records")
	}
	for id, state := range states {
		if len(state.Sources) > model.MaxEventSubscriptionSources || state.Cursors != nil {
			return nil, fmt.Errorf("invalid state for %q", bounded(id, 64))
		}
		for source, position := range state.Sources {
			if _, err := model.ParseEventCursor(position.Cursor); position.Cursor != "" && err != nil || source == model.EventSourceAny || !model.ValidEventSource(source) {
				return nil, fmt.Errorf("invalid source position for %q", bounded(id, 64))
			}
		}
	}
	return states, nil
}

// covers reports whether a live subscription reads source. Any source means
// any other node: a node follows its own events only when named. Caller holds
// mu.
func (s *eventSubscriptions) covers(rec *eventSubscription, source string, now time.Time) bool {
	return !rec.Disabled && !rec.Expired(now) && (rec.Source == source || rec.Source == model.EventSourceAny && source != s.self)
}

func (s *eventSubscriptions) list() []model.EventSubscriptionEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := make([]model.EventSubscriptionEntry, 0, len(s.records))
	for _, rec := range s.records {
		effective := rec.state.effective()
		state := effective.EventSubscriptionState
		state.LastError = cmp.Or(rec.unread.text, rec.waitingLocked(), state.LastError)
		state.Cursors = map[string]string{}
		for source, position := range rec.state.Sources {
			if position.Cursor != "" {
				state.Cursors[source] = position.Cursor
			}
		}
		entries = append(entries, model.EventSubscriptionEntry{EventSubscription: rec.EventSubscription, State: state})
	}
	for id, sub := range s.removing {
		if s.records[id] == nil {
			entries = append(entries, model.EventSubscriptionEntry{EventSubscription: sub.EventSubscription, State: model.EventSubscriptionState{LastError: removalPending}})
		}
	}
	return sortedByID(entries, func(e model.EventSubscriptionEntry) string { return e.ID })
}

// waitingLocked explains the wait that began last. Caller holds mu.
func (rec *eventSubscription) waitingLocked() string {
	var last eventWait
	for _, position := range rec.state.Sources {
		if w := position.wait; w.current(rec.version) && w.since.After(last.since) {
			last = w
		}
	}
	return last.text
}

// Caller holds mu.
func (s *eventSubscriptions) definitionsLocked() []storedEventSubscription {
	definitions := make([]storedEventSubscription, 0, len(s.records))
	for _, rec := range s.records {
		definitions = append(definitions, rec.storedEventSubscription)
	}
	return sortedByID(definitions, subscriptionID)
}

// Caller holds mu.
func (s *eventSubscriptions) changedLocked(rec *eventSubscription) {
	s.revision++
	rec.version = s.revision
	rec.supersede()
	rec.admission, rec.supersede = context.WithCancel(context.Background())
}

// put stores next and puts it into effect, in the place of reclaimed. Caller holds
// writing.
func (s *eventSubscriptions) put(ctx context.Context, next storedEventSubscription, reclaimed ...string) error {
	select {
	case s.saving <- struct{}{}:
	case <-ctx.Done():
		return authorityEnded(ctx)
	}
	adopted, err := s.adoptAs(ctx, next, func(next storedEventSubscription) {
		rec := s.records[next.ID]
		if rec == nil {
			rec = newEventSubscription(next)
			s.records[next.ID] = rec
		}
		if rec.Source != next.Source {
			rec.unread = sourceProblem{}
		}
		rec.storedEventSubscription = next
		s.changedLocked(rec)
	}, reclaimed...)
	<-s.saving
	if !adopted {
		return err // Nothing was replaced.
	}
	// With the clock set back during the write, a reclaimed one can have begun a step.
	for _, id := range append(reclaimed, next.ID) {
		s.awaitCommits(id)
	}
	return err
}

var (
	errRuleEnded   = errors.New("the rule that submitted this task has changed or expired")
	errEventTooOld = errors.New("the event became too old before its task was accepted")
)

// accept returns the last decision on a task for one version of a rule, after
// everything that can take time: the rule is in effect, its event is not too old,
// and what the fleet lock allowed still holds. The version cannot change, and no
// change of it returns, before the task is accepted or not.
func (s *eventSubscriptions) accept(rec *eventSubscription, version uint64, expires time.Time, binding *fleetVaultBinding) func() (func(), error) {
	return func() (func(), error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		now := s.now()
		switch {
		case s.records[rec.ID] != rec || rec.version != version || rec.Disabled || rec.Expired(now):
			return nil, errRuleEnded
		case now.After(expires):
			return nil, errEventTooOld
		case !binding.stillAllowed():
			return nil, errAskAgain
		}
		return s.commitLocked(rec.ID), nil
	}
}

func eventSubscriptionChanged(id string) error {
	return eventRefused(model.EventSubscriptionChanged, fmt.Sprintf("event subscription %q is not in the state required by ifRevision; read it again", id))
}

func eventSubscriptionOwned(id string) error {
	return eventRefused("event_subscription_owned", fmt.Sprintf("event subscription %q belongs to another orchestrator; remove it or use another ID", id))
}

// set creates a subscription, or replaces its definition and keeps its cursors
// and counters. owner and principal come from the authenticated caller. Every
// write gets a revision of its own, as with shares. Holding the writer makes the
// precondition and the write one step for every other change. The precondition is
// about what a listing shows. Only then an expired rule makes way, also for
// another owner.
func (s *eventSubscriptions) set(ctx context.Context, owner string, principal *standingPrincipal, sub model.EventSubscription) (model.EventSubscription, error) {
	if sub.ID == "" {
		sub.ID = identity.NewID()
	}
	if err := sub.Validate(); err != nil {
		return model.EventSubscription{}, err
	}
	if err := validateEventDelivery(sub.Action); err != nil {
		return model.EventSubscription{}, err
	}
	sub = sub.Normalize()
	required := sub.IfRevision
	if err := s.lock(ctx); err != nil {
		return model.EventSubscription{}, err
	}
	defer s.unlock()
	now := s.now().UTC().Round(0)
	sub.Owner, sub.Created, sub.Revision, sub.IfRevision = owner, now, identity.NewID(), ""
	if sub.Expired(now) {
		return model.EventSubscription{}, errors.New("event subscription expiry must be in the future")
	}
	next := storedEventSubscription{EventSubscription: sub, Instance: identity.NewID(), Principal: principal}
	s.mu.Lock()
	// An expired subscription stays listed until its place is needed. Its
	// remaining tasks were started in time and run to their end.
	var reclaimed []string
	listed, shown := s.removing[sub.ID]
	if rec := s.records[sub.ID]; rec != nil {
		listed, shown = rec.storedEventSubscription, true
	}
	existing, conflict := storedEventSubscription{}, ""
	for id, rec := range s.records {
		switch {
		case !strings.EqualFold(id, sub.ID):
		case (id != sub.ID || rec.Owner != owner) && rec.Expired(now):
			reclaimed = append(reclaimed, id)
		case id == sub.ID:
			existing = rec.storedEventSubscription
		default:
			conflict = id
		}
	}
	exists := existing.ID != ""
	for id, rec := range s.records {
		if !exists && len(s.records)-len(reclaimed) >= model.MaxEventSubscriptions && rec.Expired(now) && !slices.Contains(reclaimed, id) {
			reclaimed = append(reclaimed, id)
		}
	}
	count := len(s.records) - len(reclaimed)
	s.mu.Unlock()
	switch {
	case !revisionHolds(required, listed.Revision, shown):
		return model.EventSubscription{}, eventSubscriptionChanged(sub.ID)
	case conflict != "":
		// Their tasks for one event would differ only by case, which task
		// storage does not allow.
		return model.EventSubscription{}, eventRefused("event_subscription_conflict", fmt.Sprintf("event subscription %q already exists; IDs must differ by more than case", conflict))
	case exists && existing.Owner != owner:
		return model.EventSubscription{}, eventSubscriptionOwned(sub.ID)
	case !exists && count >= model.MaxEventSubscriptions:
		return model.EventSubscription{}, eventRefused("event_subscription_limit", fmt.Sprintf("this node already has %d event subscriptions; remove one first", model.MaxEventSubscriptions))
	}
	if exists {
		next.Instance = existing.Instance
		if existing.Source == sub.Source {
			// Events of a newly named source from before this request stay out.
			next.Created = existing.Created
		}
	}
	// An expired subscription begins nothing more.
	for _, id := range reclaimed {
		s.awaitCommits(id)
	}
	if err := s.put(ctx, next, reclaimed...); err != nil {
		return model.EventSubscription{}, err
	}
	return next.EventSubscription, nil
}

// pause stops a subscription from running actions at once, without waiting for
// a write in progress, and then makes that durable even if the caller has gone.
// It has succeeded if the subscription was removed meanwhile.
func (s *eventSubscriptions) pause(ctx context.Context, id string) (model.EventSubscription, error) {
	var paused model.EventSubscription
	if err := s.halt(ctx, id, false, func() {
		if rec := s.records[id]; rec != nil {
			if !rec.Disabled {
				rec.Disabled = true
				s.changedLocked(rec)
			}
			paused = rec.EventSubscription
		}
	}); err != nil {
		return model.EventSubscription{}, err
	}
	defer s.unlock()
	defer s.awaitCommits(id)
	if err := s.storeCurrent(); err != nil {
		return model.EventSubscription{}, err
	}
	if paused.ID == "" {
		return model.EventSubscription{}, eventSubscriptionMissing(id)
	}
	return paused, nil
}

func eventSubscriptionMissing(id string) error {
	return eventRefused("event_subscription_not_found", fmt.Sprintf("event subscription %q does not exist", id))
}

// resume enables a subscription again for its owner or the local API. Events
// that arrived while it was paused still run if they are within maxAgeSeconds.
func (s *eventSubscriptions) resume(ctx context.Context, owner, id string) (model.EventSubscription, error) {
	if err := s.lock(ctx); err != nil {
		return model.EventSubscription{}, err
	}
	defer s.unlock()
	s.mu.Lock()
	var next storedEventSubscription
	if rec := s.records[id]; rec != nil {
		next = rec.storedEventSubscription
	}
	clean := s.stored == s.revision
	s.mu.Unlock()
	switch {
	case next.ID == "":
		return model.EventSubscription{}, eventSubscriptionMissing(id)
	case next.Owner != owner && owner != s.self:
		return model.EventSubscription{}, eventSubscriptionOwned(id)
	case next.Expired(s.now()):
		return model.EventSubscription{}, errors.New("event subscription has expired; create it again")
	case !next.Disabled && clean:
		return next.EventSubscription, nil
	}
	next.Disabled = false
	if err := s.put(ctx, next); err != nil {
		return model.EventSubscription{}, err
	}
	return next.EventSubscription, nil
}

// remove ends a subscription at once, cancels the tasks it started that are not
// finished, and drops its state. It then makes the removal durable even if the
// caller has gone. Repeating a request whose write failed writes again. With a
// precondition it first waits for the writer, as set does.
func (s *eventSubscriptions) remove(ctx context.Context, q model.EventUnsubscribeRequest) (bool, error) {
	removed := false
	withdraw := func() {
		if rec := s.records[q.ID]; rec != nil {
			delete(s.records, q.ID)
			s.orphaned = true
			s.changedLocked(rec)
			rec.remove()
			s.removing[q.ID] = rec.storedEventSubscription
		}
		_, ok := s.removing[q.ID]
		removed = removed || ok
	}
	if q.IfRevision == "" {
		if err := s.halt(ctx, q.ID, true, withdraw); err != nil {
			return false, err
		}
	} else {
		if err := s.lock(ctx); err != nil {
			return false, err
		}
		changed := false
		if err := s.withdraw(ctx, func() {
			current, exists := s.removing[q.ID]
			if rec := s.records[q.ID]; rec != nil {
				current, exists = rec.storedEventSubscription, true
			}
			if changed = exists && current.Revision != q.IfRevision; !changed {
				withdraw()
			}
		}); err != nil || changed {
			s.unlock()
			return false, cmp.Or(err, eventSubscriptionChanged(q.ID))
		}
	}
	defer s.unlock()
	defer s.awaitCommits(q.ID)
	if err := s.storeCurrent(); err != nil {
		return removed, err
	}
	return removed, s.dropState()
}

// dropState rewrites the state file without removed subscriptions.
func (s *eventSubscriptions) dropState() error {
	s.saving <- struct{}{}
	defer func() { <-s.saving }()
	s.mu.Lock()
	orphaned, states := s.orphaned, s.statesLocked(nil)
	s.mu.Unlock()
	if !orphaned {
		return nil
	}
	if err := s.writeFile(s.statePath, states); err != nil {
		return eventStorageFailed("unknown", "the subscription is removed but its recorded state is not; repeat the removal", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statesStoredLocked(states)
	return nil
}

// statesStoredLocked notes whether a subscription was removed while its state
// was written. Caller holds saving and mu.
func (s *eventSubscriptions) statesStoredLocked(states map[string]storedEventState) {
	s.orphaned = false
	for id := range states {
		s.orphaned = s.orphaned || s.records[id] == nil
	}
}

// statesLocked copies every state for the file, after change. Caller holds mu.
func (s *eventSubscriptions) statesLocked(change func(*eventSubscription, *storedEventState)) map[string]storedEventState {
	states := make(map[string]storedEventState, len(s.records))
	for id, rec := range s.records {
		state := rec.state.clone()
		if change != nil {
			change(rec, &state)
		}
		states[id] = state
	}
	return states
}

// eventStateError tells a failure to store positions from one to read a source.
type eventStateError struct{ error }

func (e eventStateError) Unwrap() error { return e.error }

// saveStates makes a change of the stored states durable and only then applies
// it. plan runs with mu held and returns the change, which is applied twice, with
// the same result, or nil if there is nothing to store. A failed write leaves
// everything in place.
func (s *eventSubscriptions) saveStates(ctx context.Context, plan func() func(*eventSubscription, *storedEventState)) error {
	select {
	case s.saving <- struct{}{}:
		defer func() { <-s.saving }()
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	change := plan()
	if change == nil {
		s.mu.Unlock()
		return nil
	}
	states := s.statesLocked(change)
	s.mu.Unlock()
	if err := s.writeFile(s.statePath, states); err != nil {
		return eventStateError{fmt.Errorf("store event subscription state: %w", err)}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statesStoredLocked(states)
	for _, rec := range s.records {
		change(rec, &rec.state)
	}
	return nil
}
