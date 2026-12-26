package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

	// follow reads the sources of a rule that took effect. The engine sets it.
	follow func(model.EventSubscription)

	// Protected by mu.
	records  map[string]*eventSubscription
	orphaned map[string]bool // Removed subscriptions that the state file describes.
	// unstored holds finished pages whose positions could not be stored. No other
	// page is begun before they are, so there are never more than pulls.
	unstored []eventCheckpoint
	// unwritable is set from a failed write of the state file, whatever it was for,
	// until one succeeds. Nothing is begun meanwhile.
	unwritable bool
	// touched counts changes of the states. The file has them up to written.
	touched, written uint64
}

// holdsBackLocked reports whether positions could not be stored. No action is begun
// until they are. Caller holds mu.
func (s *eventSubscriptions) holdsBackLocked() bool { return s.unwritable || len(s.unstored) != 0 }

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
		saving: make(chan struct{}, 1), records: map[string]*eventSubscription{}, orphaned: map[string]bool{}, follow: func(model.EventSubscription) {},
	}
	s.standingSet = newStandingSet(filepath.Join(dir, "subscriptions.json"), maxEventDefinitionsBytes,
		eventRefused("event_subscription_limit", fmt.Sprintf("this node's event subscriptions would exceed %d bytes; shorten action arguments or remove one first", maxEventDefinitionsBytes)),
		subscriptionID, s.definitionsLocked)
	s.paused = func(sub storedEventSubscription) storedEventSubscription { sub.Disabled = true; return sub }
	s.drop = func(id string) {
		if rec := s.records[id]; rec != nil {
			delete(s.records, id)
			s.orphaned[id] = true
			s.changedLocked(rec)
		}
	}
	records, err := readEventDefinitions(s.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("event subscriptions are unreadable; no event runs an action until they are created again", "path", s.path, "error", err)
			if err := store.MoveAside(s.path); err != nil {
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
	s.loadStates()
	return s
}

func (s *eventSubscriptions) loadStates() {
	states, err := readEventStates(s.statePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("event subscription state is unreadable; recent events are read again and counters start at zero", "path", s.statePath, "error", err)
		if err := store.MoveAside(s.statePath); err != nil {
			slog.Warn("move unreadable event subscription state aside", "path", s.statePath, "error", err)
		}
	}
	for id, state := range states {
		if rec := s.records[id]; rec != nil && rec.Instance == state.Instance {
			rec.state = state
		}
	}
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
			if position.validate() != nil || source == model.EventSourceAny || !model.ValidEventSource(source) {
				return nil, fmt.Errorf("invalid source position for %q", bounded(id, 64))
			}
			state.Sources[source] = position.complete()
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
		state := rec.state.EventSubscriptionState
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
			sub.Expires = ended(sub.Created)
			entries = append(entries, model.EventSubscriptionEntry{EventSubscription: sub.EventSubscription, State: model.EventSubscriptionState{LastError: removalPending}})
		}
	}
	return sortedByID(entries, func(e model.EventSubscriptionEntry) string { return e.ID })
}

// waitingLocked explains the wait that began last. Caller holds mu.
func (rec *eventSubscription) waitingLocked() string {
	var last eventRetry
	for _, position := range rec.state.Sources {
		if !rec.Disabled && position.waits(rec.Revision) && position.retry.since.After(last.since) {
			last = position.retry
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

// abandonLocked ends the waits for events of sources that a rule does not follow any
// more. Caller holds mu.
func (s *eventSubscriptions) abandonLocked(rec *eventSubscription, followed string) {
	for source, position := range rec.state.Sources {
		if len(position.Waiting) != 0 && source != followed && followed != model.EventSourceAny {
			position.Waiting = nil
			rec.state.Sources[source] = position
			s.touched++
		}
	}
}

// put stores next and puts it into effect, in the place of reclaimed. Caller holds
// writing, which release ends before put waits for anything but the file.
func (s *eventSubscriptions) put(ctx context.Context, release func(), next storedEventSubscription, resuming bool, reclaimed ...string) error {
	select {
	case s.saving <- struct{}{}:
	case <-ctx.Done():
		return authorityEnded(ctx)
	}
	var version uint64 // Of the definition, if it took effect.
	var current model.EventSubscription
	var changed *eventSubscription
	adopted, steps, err := s.adoptAs(ctx, next, func(next storedEventSubscription) {
		rec := s.records[next.ID]
		if rec == nil {
			rec = newEventSubscription(next)
			s.records[next.ID] = rec
		}
		if rec.Source != next.Source {
			rec.unread = sourceProblem{}
			s.abandonLocked(rec, next.Source)
		}
		rec.storedEventSubscription = next
		s.changedLocked(rec)
		changed, version, current = rec, rec.version, next.EventSubscription
	}, func() {
		if changed != nil {
			s.follow(current) // Whatever the answer will be, and when.
		}
	}, reclaimed...)
	<-s.saving
	if !adopted {
		return err // Nothing was replaced.
	}
	release()
	// With the clock set back during the write, a reclaimed one can have begun a step.
	record := fmt.Sprintf("event subscription %q", next.ID)
	return s.settled(ctx, err, steps, eventTaskStep, record+" is in effect", func() (string, string) {
		rec := s.records[next.ID]
		exists := rec != nil
		return overtakenBy(record, "event_subscription_not_found", exists, rec == changed, exists && rec.Disabled && !next.Disabled, false, exists && rec.version != version && !resuming)
	})
}

const eventTaskStep = "a task that an earlier definition was starting"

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
	release := sync.OnceFunc(s.unlock)
	defer release()
	now := s.now().UTC().Round(0)
	sub.Owner, sub.Created, sub.Revision, sub.IfRevision = owner, now, identity.NewID(), ""
	if sub.Expired(now) {
		return model.EventSubscription{}, errors.New("event subscription expiry must be in the future")
	}
	next := storedEventSubscription{EventSubscription: sub, Instance: identity.NewID(), Principal: principal}
	s.mu.Lock()
	s.adopting.id = sub.ID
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
	s.mu.Lock()
	steps := s.stepsLocked(reclaimed...)
	s.mu.Unlock()
	if len(steps) != 0 {
		// An expired subscription begins nothing more. Others can make changes while
		// this waits, so everything is decided anew after it.
		release()
		if err := s.await(ctx, steps); err != nil {
			return model.EventSubscription{}, err
		}
		sub.IfRevision = required
		return s.set(ctx, owner, principal, sub)
	}
	if err := s.put(ctx, release, next, false, reclaimed...); err != nil {
		return model.EventSubscription{}, err
	}
	return next.EventSubscription, nil
}

// pause stops a subscription from running actions at once, without waiting for
// a write in progress, and then makes that durable even if the caller has gone.
func (s *eventSubscriptions) pause(ctx context.Context, id string) (model.EventSubscription, error) {
	var paused *eventSubscription
	w, err := s.halt(ctx, id, false, func() bool {
		rec := s.records[id]
		if rec == nil {
			return false
		}
		if !rec.Disabled {
			rec.Disabled = true
			s.changedLocked(rec)
		}
		paused = rec
		return true
	})
	if err != nil {
		return model.EventSubscription{}, err
	}
	if w.absent {
		return model.EventSubscription{}, eventSubscriptionMissing(id)
	}
	if err = w.unstored; err == nil {
		err = s.storeCurrent()
		s.unlock()
	}
	if paused == nil {
		return model.EventSubscription{}, cmp.Or(err, eventSubscriptionMissing(id))
	}
	record := fmt.Sprintf("event subscription %q", id)
	var stored model.EventSubscription
	if err := s.settled(ctx, err, w.steps, eventTaskStep, record+" is paused", func() (string, string) {
		rec := s.records[id]
		stored = paused.EventSubscription
		return overtakenBy(record, "event_subscription_not_found", rec != nil, rec == paused, false, !paused.Disabled, false)
	}); err != nil {
		return model.EventSubscription{}, err
	}
	return stored, nil
}

func eventSubscriptionMissing(id string) error {
	return eventRefused("event_subscription_not_found", fmt.Sprintf("event subscription %q does not exist", id))
}

// resume enables a subscription again for its owner or the local API. Events
// that arrived while it was paused still run if they are within maxAgeSeconds.
func (s *eventSubscriptions) resume(ctx context.Context, owner, id string) (model.EventSubscription, error) {
	s.mu.Lock()
	absent := s.records[id] == nil && s.adopting.id != id
	s.mu.Unlock()
	if absent {
		return model.EventSubscription{}, eventSubscriptionMissing(id)
	}
	if err := s.lock(ctx); err != nil {
		return model.EventSubscription{}, err
	}
	release := sync.OnceFunc(s.unlock)
	defer release()
	s.mu.Lock()
	s.adopting.id = id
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
		release()
		s.follow(next.EventSubscription)
		return next.EventSubscription, nil
	}
	next.Disabled = false
	if err := s.put(ctx, release, next, true); err != nil {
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
	withdraw := func() bool {
		if rec := s.records[q.ID]; rec != nil {
			delete(s.records, q.ID)
			s.orphaned[q.ID] = true
			s.changedLocked(rec)
			rec.remove()
			s.removing[q.ID] = rec.storedEventSubscription
		}
		_, ok := s.removing[q.ID]
		removed = removed || ok
		return ok || s.orphaned[q.ID] // Its recorded state may be left.
	}
	var w withdrawal
	if q.IfRevision == "" {
		var err error
		if w, err = s.halt(ctx, q.ID, true, withdraw); err != nil || w.absent {
			return false, err
		}
	} else {
		absent := false
		if err := s.withdraw(ctx, func() {
			absent = s.records[q.ID] == nil && s.absentLocked(q.ID) && !s.orphaned[q.ID]
		}); err != nil || absent {
			return false, err
		}
		if err := s.lock(ctx); err != nil {
			return false, err
		}
		changed := false
		if err := s.withdraw(ctx, func() {
			current, exists := s.removing[q.ID]
			if rec := s.records[q.ID]; rec != nil {
				current, exists = rec.storedEventSubscription, true
			}
			if changed = exists && current.Revision != q.IfRevision; !changed && withdraw() {
				w.steps = s.stepsLocked(q.ID)
			}
		}); err != nil || changed {
			s.unlock()
			return false, cmp.Or(err, eventSubscriptionChanged(q.ID))
		}
	}
	err := w.unstored
	if err == nil {
		if err = s.storeCurrent(); err == nil {
			err = s.dropState()
		}
		s.unlock()
	}
	if !removed {
		return false, err // There is nothing whose steps would matter.
	}
	record := fmt.Sprintf("event subscription %q", q.ID)
	return true, s.settled(ctx, err, w.steps, eventTaskStep, record+" is removed", func() (string, string) {
		if s.records[q.ID] == nil {
			return "", ""
		}
		return model.EventSuperseded, record + " was removed, but has been created again since"
	})
}

// dropState rewrites the state file without removed subscriptions.
func (s *eventSubscriptions) dropState() error {
	s.mu.Lock()
	orphaned := len(s.orphaned)
	s.mu.Unlock()
	if orphaned == 0 {
		return nil
	}
	if err := s.saveStates(context.Background(), keepStates); err != nil {
		return eventStorageFailed("unknown", "the subscription is removed but its recorded state is not; "+repeatWithdrawal, err)
	}
	return nil
}

// close stores what is known about unfinished pages and waiting events, so that a
// restart goes on with it. Nothing changes the states any more.
func (s *eventSubscriptions) close() {
	s.mu.Lock()
	stored := s.touched == s.written
	s.mu.Unlock()
	if stored {
		return
	}
	if err := cmp.Or(s.flush(context.Background()), s.saveStates(context.Background(), keepStates)); err != nil {
		slog.Warn("store event subscription state; events can be counted again after a restart", "path", s.statePath, "error", err)
	}
}

// statesStoredLocked notes whether a subscription was removed while its state
// was written. Caller holds saving and mu.
func (s *eventSubscriptions) statesStoredLocked(states map[string]storedEventState) {
	clear(s.orphaned)
	for id := range states {
		if s.records[id] == nil {
			s.orphaned[id] = true
		}
	}
}

// statesLocked copies every state for the file, after change. Caller holds mu.
func (s *eventSubscriptions) statesLocked(change func(*eventSubscription, *storedEventState)) map[string]storedEventState {
	states := make(map[string]storedEventState, len(s.records))
	for id, rec := range s.records {
		state := rec.state.clone()
		change(rec, &state)
		states[id] = state
	}
	return states
}

// eventStateError tells a failure to store positions from one to read a source.
type eventStateError struct{ error }

func (e eventStateError) Unwrap() error { return e.error }

// keepStates is a plan that stores the states as they are.
func keepStates() func(*eventSubscription, *storedEventState) {
	return func(*eventSubscription, *storedEventState) {}
}

// saveStates makes a change of positions durable and only then applies it. plan
// runs with mu held and returns the change, which is applied twice, with the same
// result, or nil if there is nothing to store. The file gets everything else as it
// is then, so counters and what they counted always belong together. A failed write
// leaves everything in place.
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
	states, touched := s.statesLocked(change), s.touched
	s.mu.Unlock()
	boundOccurrences(states, maxStoredOccurrences)
	err := s.directory.ensure()
	if err == nil {
		err = s.writeFile(s.statePath, states)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unwritable = err != nil; s.unwritable {
		return eventStateError{fmt.Errorf("store event subscription state: %w", err)}
	}
	s.statesStoredLocked(states)
	s.written = touched
	for _, rec := range s.records {
		change(rec, &rec.state)
	}
	return nil
}
