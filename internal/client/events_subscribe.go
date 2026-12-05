package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

const (
	// managedSharePrefix marks shares that belong to a subscription.
	managedSharePrefix = "sub-"
	// eventShareTimeout bounds each share request around a subscription change,
	// so an unreachable source cannot hold up the change itself for long.
	eventShareTimeout = 15 * time.Second
)

// EventShareID names the share a subscription relies on. It is unique for the
// consumer and its subscription, so no two subscriptions ever use one share.
func EventShareID(consumer, subscription string) string {
	sum := sha256.Sum256([]byte(consumer + "\x00" + subscription))
	return managedSharePrefix + hex.EncodeToString(sum[:])[:24]
}

// EventSubscribeRequest describes a standing rule for Node to act on events.
type EventSubscribeRequest struct {
	Node string
	// Subscription.Source is a machine name, a stable ID or "*". An empty ID is
	// generated. Owner, Created, Revision and Share are ignored. With
	// IfRevision, nothing happens unless the stored subscription has that
	// revision, or is "absent".
	Subscription model.EventSubscription
	// NoShare manages no share, for types already shared with Node or with the
	// whole fleet.
	NoShare bool
}

// What is known about a subscription after a request.
const (
	EventRuleCreated  = "created"
	EventRuleReplaced = "replaced"
	EventRuleRemoved  = "removed"
	EventRuleAbsent   = "absent"
	EventRuleRefused  = "refused" // Nothing about the subscription changed.
	EventRuleChanged  = "changed" // Someone else changed it, and this request did not.
	EventRuleUnknown  = "unknown" // The request may have taken effect.

	eventRulePresent = "present"
)

// What is known about a share after a request.
const (
	EventShareCreated   = "created"
	EventShareRewritten = "rewritten" // Stored again as it was, under the caller's key.
	EventShareWidened   = "widened"   // It covers more than the subscription needs.
	EventShareUpdated   = "updated"
	EventShareRemoved   = "removed"
	EventShareAbsent    = "absent"
	EventShareKept      = "kept"    // It exists as it was before.
	EventShareChanged   = "changed" // Someone else changed it since it was last seen.
	EventShareUnknown   = "unknown" // Its state could not be established.
)

// When a state was seen. Others can change everything at any time, so a report
// is what this request observed and not how things are now.
const (
	eventSeenBefore    = "before any change"
	eventSeenPrepared  = "before the subscription was sent"
	eventSeenAnswered  = "when the node answered"
	eventSeenAfterward = "after the subscription was changed"
	eventSeenRefused   = "after the subscription was refused"
)

// EventShareReport is what is known about one share on a source node.
type EventShareReport struct {
	Source string `json:"source"` // Source node stable ID.
	ID     string `json:"id"`
	State  string `json:"state"`
	// LastState is the state before someone else changed the share, when State
	// is changed.
	LastState string `json:"lastState,omitempty"`
	// Observed says at which point of the request State, or LastState, was seen.
	Observed string `json:"observed,omitempty"`
	// Detail says what went wrong and is left to do.
	Detail string `json:"detail,omitempty"`
}

// EventSubscriptionReport tells the outcome of the subscription and of each
// share apart. It is complete enough to finish by hand after a lost reply.
type EventSubscriptionReport struct {
	Node      string `json:"node"` // Consumer node stable ID.
	ID        string `json:"id"`
	State     string `json:"state"`
	LastState string `json:"lastState,omitempty"` // As for a share.
	Observed  string `json:"observed,omitempty"`
	// Subscription is the stored definition, or the last one seen when State is
	// changed.
	Subscription *model.EventSubscription `json:"subscription,omitempty"`
	Shares       []EventShareReport       `json:"shares,omitempty"`
	// Note says what else there is to know. With a change that is in effect, it
	// says that an earlier step on the same ID had not settled.
	Note string `json:"note,omitempty"`
}

func (r EventSubscriptionReport) String() string {
	var b strings.Builder
	state := func(state, last, observed, detail string) {
		b.WriteString(state)
		if last != "" {
			b.WriteString(", last seen " + last)
		}
		if observed != "" {
			b.WriteString(" " + observed)
		}
		if detail != "" {
			b.WriteString(" (" + detail + ")")
		}
	}
	fmt.Fprintf(&b, "subscription %s on %s: ", r.ID, r.Node)
	state(r.State, r.LastState, r.Observed, r.Note)
	for _, share := range r.Shares {
		fmt.Fprintf(&b, "; share %s on %s: ", share.ID, share.Source)
		state(share.State, share.LastState, share.Observed, share.Detail)
	}
	return b.String()
}

// Incomplete reports a share that may grant more than it should.
func (r EventSubscriptionReport) Incomplete() bool {
	return slices.ContainsFunc(r.Shares, func(s EventShareReport) bool { return s.Detail != "" })
}

// EventSubscriptionError is a failed subscribe or unsubscribe with everything
// known about what it changed. Its outcome is for the whole request: it is only
// known not to be accepted if nothing this request did remains.
type EventSubscriptionError struct {
	Report EventSubscriptionReport
	Err    error
}

func (e *EventSubscriptionError) Error() string {
	return e.Err.Error() + ". Observed: " + e.Report.String()
}

func (e *EventSubscriptionError) Unwrap() error { return e.Err }

// eventConflict reports an unmet precondition. Someone else is changing the
// same records, so a flow that meets one changes nothing more.
func eventConflict(err error) bool {
	var rpc *model.RPCError
	return errors.As(err, &rpc) && (rpc.Code == model.EventShareConflict || rpc.Code == model.EventSubscriptionChanged)
}

// subscription returns a node's record and its version, or nil and
// absentRecord.
func (e Events) subscription(ctx context.Context, node, id string) (*model.EventSubscriptionEntry, recordVersion, error) {
	entries, err := e.Subscriptions(ctx, node)
	if err != nil {
		return nil, recordVersion{}, err
	}
	version := absentRecord
	entry, err := selectEvent(entries, "subscriptions", id, func(entry model.EventSubscriptionEntry) string { return entry.ID }, func(entry model.EventSubscriptionEntry) error {
		var err error
		if version, err = versionAt(entry.Revision); err != nil {
			return err
		}
		return entry.Validate()
	})
	if err != nil {
		return nil, recordVersion{}, err
	}
	return entry, version, nil
}

// managedShare is one share that this client changes for a subscription. Every
// change is conditional on the revision it last saw, so anything another person
// or process did in between stands.
type managedShare struct {
	events   conditionalEvents
	source   string
	id       string
	consumer string
	report   *EventShareReport
	found    *model.EventShare // As last read or written; nil when absent.
	version  recordVersion     // Of found. Usable only without readErr.
	readErr  error
	former   *model.EventShare // What this call widened.
	created  bool              // By this call.
	effect   bool              // Something this call did to it remains.
}

// openShare reads the current share. A failure is kept for the step that needs
// the answer.
func (e Events) openShare(ctx context.Context, source, consumer, id string) *managedShare {
	s := &managedShare{events: conditionalEvents{e}, source: source, id: id, consumer: consumer, report: &EventShareReport{Source: source, ID: id, State: EventShareUnknown}}
	ctx, cancel := context.WithTimeout(ctx, eventShareTimeout)
	defer cancel()
	shares, err := e.Shares(ctx, source)
	if err != nil {
		s.readErr = err
		return s
	}
	version := absentRecord
	found, err := selectEvent(shares, "shares", id, func(share model.EventShare) string { return share.ID }, func(share model.EventShare) error {
		var err error
		if version, err = versionAt(share.Revision); err != nil {
			return err
		}
		if share.Fleet || share.Console || !slices.Equal(share.Readers, []string{consumer}) {
			return errors.New("the share does not name exactly this subscription's machine, so it is not managed here")
		}
		return share.Validate()
	})
	if err != nil {
		s.readErr = err
		return s
	}
	s.found, s.version = found, version
	s.saw(EventShareAbsent, eventSeenBefore)
	if found != nil {
		s.saw(EventShareKept, eventSeenBefore)
	}
	return s
}

// unusable returns an error if the source answered with something that nothing
// can be decided by. A source that could not be asked only matters to the step
// that needs its share.
func (s *managedShare) unusable() error {
	if s == nil || !eventReplyUnconfirmed(s.readErr) {
		return nil
	}
	s.report.Detail = fmt.Sprintf("%v; check it. If nothing needs it, %s removes it whatever it says, and this request can be repeated", s.readErr, s.unshareCommand())
	return s.readErr
}

func (s *managedShare) saw(state, when string) {
	s.report.State, s.report.Observed = state, when
}

// failed records what an error says about the share. effect tells whether the
// request can have changed it.
func (s *managedShare) failed(err error) {
	switch {
	case eventConflict(err):
		if s.report.State != EventShareChanged {
			s.report.LastState, s.report.State = s.report.State, EventShareChanged
		}
	case !eventRefused(err):
		s.report.State, s.report.Observed, s.effect = EventShareUnknown, "", true
	}
}

// write stores want if the share is still as last seen.
func (s *managedShare) write(ctx context.Context, want model.EventShare, state, when string) error {
	want.ID, want.Readers = s.id, []string{s.consumer}
	stored, version, err := s.events.writeShare(ctx, s.source, s.version, want)
	if err != nil {
		s.failed(err)
		return err
	}
	s.created = s.created || s.found == nil
	s.effect, s.found, s.version = true, &stored, version
	s.saw(state, when)
	return nil
}

// remove withdraws the share if it is still as last seen. It returns only a
// conflict or a reply that confirms nothing; anything else is in the report.
func (s *managedShare) remove(ctx context.Context) error {
	if s.found == nil && s.readErr == nil {
		return nil // Already absent.
	}
	err := s.readErr
	if err == nil {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventShareTimeout)
		defer cancel()
		var removal EventRemoval
		removal, err = s.events.removeShare(ctx, s.source, s.version, s.id)
		if err == nil {
			s.effect = false
			s.saw(EventShareRemoved, eventSeenAfterward)
			if !removal.Removed {
				s.saw(EventShareAbsent, eventSeenAfterward)
			}
			return nil
		}
		s.failed(err)
	}
	s.report.Detail = fmt.Sprintf("not removed: %v; check it and run %s if nothing needs it", err, s.unshareCommand())
	if eventConflict(err) || eventReplyUnconfirmed(err) {
		return err
	}
	return nil
}

func (s *managedShare) unshareCommand() string {
	return fmt.Sprintf("control event unshare %s %s", s.source, s.id)
}

// unionShare grants what either share does.
func unionShare(a, b model.EventShare) model.EventShare {
	a.Types = slices.Compact(slices.Sorted(slices.Values(slices.Concat(a.Types, b.Types))))
	if a.Expires == nil || b.Expires == nil {
		a.Expires = nil
	} else if b.Expires.After(*a.Expires) {
		a.Expires = b.Expires
	}
	return a
}

func sameShareGrant(a, b model.EventShare) bool {
	return slices.Equal(a.Types, b.Types) && (a.Expires == nil && b.Expires == nil || a.Expires != nil && b.Expires != nil && a.Expires.Equal(*b.Expires))
}

// prepare makes the share cover want before the subscription exists. Nothing is
// taken away yet: a former definition may stay in effect. It also writes a share
// that covers want already. That proves the share is still there, and makes the
// caller the one who answers for it under a fleet lock.
func (s *managedShare) prepare(ctx context.Context, want model.EventShare) error {
	if s.readErr != nil {
		return s.readErr
	}
	if s.found == nil {
		return s.write(ctx, want, EventShareCreated, eventSeenPrepared)
	}
	union, former := unionShare(*s.found, want), s.found
	if sameShareGrant(union, *former) {
		return s.write(ctx, union, EventShareRewritten, eventSeenPrepared)
	}
	err := s.write(ctx, union, EventShareWidened, eventSeenPrepared)
	if err == nil {
		s.former = former
	}
	return err
}

// restore takes back what prepare did for a definition that the node refused. One
// expiry holds for all types of a share, so a widened one can let the node read the
// new types for longer than the refused definition asked for. Like remove, it
// returns only a conflict or a reply that confirms nothing.
func (s *managedShare) restore(ctx context.Context) error {
	switch {
	case s == nil || s.former == nil && !s.created:
		return nil
	case s.created || s.former.Expired(time.Now()):
		return s.remove(ctx) // It granted nothing before.
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventShareTimeout)
	defer cancel()
	err := s.write(ctx, *s.former, EventShareRewritten, eventSeenRefused)
	if err != nil {
		s.report.Detail = fmt.Sprintf("it may keep the types and the expiry added here, because it was not restored: %v; check it, and repeat the intended subscription to narrow it", err)
	}
	if eventConflict(err) || eventReplyUnconfirmed(err) {
		return err
	}
	return nil
}

// settle reduces the share to want once the subscription needs no more. It
// returns an error unless the share is known to be narrowed or as it was, since
// nothing may follow a conflict or an uncertain write.
func (s *managedShare) settle(ctx context.Context, want model.EventShare) error {
	if sameShareGrant(*s.found, want) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventShareTimeout)
	defer cancel()
	err := s.write(ctx, want, EventShareUpdated, eventSeenAfterward)
	if err != nil {
		s.report.Detail = fmt.Sprintf("not narrowed to the subscribed types: %v; check it, and repeat the subscription to narrow it", err)
	}
	if eventConflict(err) || !eventRefused(err) {
		return err
	}
	return nil
}

// left explains a share that this call prepared for a definition that did not
// take effect and may not take back.
func (s *managedShare) left(reason string) {
	switch {
	case s == nil || !s.effect || s.report.State == EventShareUnknown:
	case s.created:
		s.report.Detail = fmt.Sprintf("left in place, %s; run %s unless the current subscription uses it", reason, s.unshareCommand())
	case s.report.State == EventShareWidened:
		s.report.Detail = fmt.Sprintf("it keeps the types and the expiry added here, %s; repeat the intended subscription to narrow it", reason)
	}
}

// eventRuleFlow is one change of a subscription and the shares that go with it.
type eventRuleFlow struct {
	report EventSubscriptionReport
	shares []*managedShare
	effect bool // The subscription was changed, whatever it is now.
}

func (f *eventRuleFlow) finish() EventSubscriptionReport {
	f.report.Shares = nil
	for _, share := range f.shares {
		if share.report.State == EventShareUnknown && share.report.Detail == "" {
			share.report.Detail = "the last request may have taken effect; check its types and expiry"
			if share.readErr != nil {
				share.report.Detail = "it could not be read: " + share.readErr.Error()
			}
		}
		f.report.Shares = append(f.report.Shares, *share.report)
	}
	return f.report
}

// fail reports err with the outcome of the request as a whole.
func (f *eventRuleFlow) fail(err error, message string) (EventSubscriptionReport, error) {
	outcome := model.OutcomeNotAccepted
	var rpc *model.RPCError
	if errors.As(err, &rpc) && rpc.Outcome == "not_sent" {
		outcome = rpc.Outcome
	}
	switch f.report.State {
	case EventRuleCreated, EventRuleReplaced, EventRuleRemoved, EventRuleUnknown:
		outcome = "unknown"
	}
	if f.effect || eventReplyUnconfirmed(err) || slices.ContainsFunc(f.shares, func(s *managedShare) bool { return s.effect }) {
		outcome = "unknown"
	}
	report := f.finish()
	return report, &EventSubscriptionError{Report: report, Err: eventError(err, outcome, message)}
}

// changed records that someone else changed the subscription since former.
func (f *eventRuleFlow) changed(former *model.EventSubscriptionEntry) {
	f.report.State, f.report.LastState, f.report.Observed = EventRuleChanged, EventRuleAbsent, eventSeenBefore
	if former != nil {
		f.report.LastState, f.report.Subscription = eventRulePresent, &former.EventSubscription
	}
}

// Subscribe stores a standing rule on q.Node. For one named source it first
// shares the subscribed types with that node, so the rule works as soon as it
// exists, and afterwards takes away what a former definition needed. Every step
// is conditional on what was read at the start. If someone else changes the
// subscription or one of its shares meanwhile, or a reply does not confirm a
// write, Subscribe stops there and reports how far it got. Failures are
// *EventSubscriptionError once the rule is known to be valid. A node can answer
// that the subscription is in effect while an earlier step on its ID has not
// settled. Subscribe then reads it back and goes on.
func (e Events) Subscribe(ctx context.Context, q EventSubscribeRequest) (EventSubscriptionReport, error) {
	s := q.Subscription
	if s.ID == "" {
		s.ID = identity.NewID()
	}
	consumer, err := e.machine(ctx, q.Node)
	if err != nil {
		return EventSubscriptionReport{}, err
	}
	if s.Source != model.EventSourceAny {
		if s.Source == "" {
			return EventSubscriptionReport{}, eventInput(errors.New("subscription source must be a machine name, a stable ID or *"))
		}
		source, err := e.machine(ctx, s.Source)
		if err != nil {
			return EventSubscriptionReport{}, err
		}
		s.Source = source.ID
	}
	shareID := EventShareID(consumer.ID, s.ID)
	s.Share = ""
	// A node reads its own log without a share.
	if !q.NoShare && s.Source != model.EventSourceAny && s.Source != consumer.ID {
		s.Share = shareID
	}
	if err := s.Validate(); err != nil {
		return EventSubscriptionReport{}, eventInput(err)
	}
	f := &eventRuleFlow{report: EventSubscriptionReport{Node: consumer.ID, ID: s.ID, State: EventRuleRefused}}

	// A node without subscriptions refuses here, before anything changes.
	former, version, err := e.subscription(ctx, consumer.ID, s.ID)
	if err != nil {
		return f.fail(err, "read the node's subscriptions; nothing was changed")
	}
	if s.IfRevision != "" && s.IfRevision != version.revision {
		f.changed(former)
		return f.fail(&model.RPCError{Code: model.EventSubscriptionChanged, Outcome: model.OutcomeNotAccepted, Message: "the subscription does not have the required revision"}, "nothing was changed")
	}
	// The former share goes once the node confirmed the new definition.
	var old, share *managedShare
	if former != nil && former.Share == shareID && (former.Source != s.Source || s.Share == "") {
		old = e.openShare(ctx, former.Source, consumer.ID, shareID)
		f.shares = append(f.shares, old)
	}
	want := model.EventShare{Types: s.Normalize().Types, Expires: s.Expires}
	if s.Share != "" {
		share = e.openShare(ctx, s.Source, consumer.ID, shareID)
		f.shares = append([]*managedShare{share}, f.shares...)
	}
	for _, opened := range f.shares {
		if err := opened.unusable(); err != nil {
			return f.fail(err, "read the subscription's shares; nothing was changed")
		}
	}
	if share != nil {
		if err := share.prepare(ctx, want); err != nil {
			return f.fail(err, "share the events with the subscribing node; the subscription was not sent")
		}
	}

	done := EventRuleCreated
	if former != nil {
		done = EventRuleReplaced
	}
	stored, err := conditionalEvents{e}.writeSubscription(ctx, consumer.ID, version, s)
	if note := eventStepNote(s.ID, err); note != "" {
		f.effect = true
		f.report.State, f.report.Observed, f.report.Note = done, eventSeenAnswered, note
		listed, confirmed, readErr := conditionalEvents{e}.storedSubscription(ctx, consumer.ID, version, s)
		if !confirmed {
			const stopped = "No share was taken back; list the node's subscriptions and these shares before deciding what to keep"
			if old != nil && old.found != nil {
				old.report.Detail = fmt.Sprintf("not removed, because this request stopped; run %s unless the current subscription uses it", old.unshareCommand())
			}
			if readErr != nil {
				// The subscription uses the share, which may only be too wide.
				if share != nil && !sameShareGrant(*share.found, want) {
					share.report.Detail = "not narrowed to the subscribed types, because this request stopped; repeat the subscription to narrow it"
				}
				if eventReplyUnconfirmed(readErr) {
					err = readErr
				}
				return f.fail(err, fmt.Sprintf("the subscription is in effect, but could not be read back (%v), and this request stopped. %s", readErr, stopped))
			}
			f.report.State, f.report.LastState, f.report.Subscription = EventRuleChanged, done, listed
			f.report.Note = fmt.Sprintf("the change took effect, and the subscription was changed or removed since; an earlier step on %s had not settled when the node answered", s.ID)
			share.left("because the subscription was changed again")
			return f.fail(&model.RPCError{Code: model.EventSubscriptionChanged, Outcome: "unknown", Message: "the node lists another definition, or none"}, "the subscription took effect, but was changed or removed since, and this request stopped. "+stopped)
		}
		stored, err = *listed, nil
	}
	if err != nil {
		switch {
		case eventConflict(err):
			// The winner may rely on the very share prepared here.
			f.changed(former)
			share.left("because someone else changed the subscription")
			return f.fail(err, "the subscription was not changed, and this request stopped")
		case !eventRefused(err):
			f.report.State = EventRuleUnknown
			return f.fail(err, "the subscription may have been stored. No share was taken back; list the node's subscriptions and these shares before deciding what to keep")
		}
		// This is the last step. Whatever else goes wrong is in the share's report.
		if cleanup := share.restore(ctx); eventReplyUnconfirmed(cleanup) {
			return f.fail(cleanup, fmt.Sprintf("the subscription was not accepted (%v), and its share is not known to be as it was before", err))
		}
		return f.fail(err, "the subscription was not accepted")
	}
	f.report.State, f.report.Observed, f.report.Subscription = done, eventSeenAnswered, &stored
	if share != nil {
		if err := share.settle(ctx, want); err != nil {
			if old != nil && old.found != nil {
				old.report.Detail = fmt.Sprintf("not removed, because this request stopped; run %s unless the current subscription uses it", old.unshareCommand())
			}
			return f.fail(err, "the subscription is stored, but its share is not known to be narrowed, and this request stopped")
		}
	}
	if old != nil {
		if err := old.remove(ctx); err != nil {
			return f.fail(err, "the subscription is stored, but its former share is not known to be removed, and this request stopped")
		}
	}
	return f.finish(), nil
}

// Unsubscribe removes a subscription and the tasks it started, and then the
// share recorded with it. It removes only what it read at the start, and stops
// when someone else changed that or a reply does not confirm a removal. The
// report tells the subscription and the share apart. A share that stays for
// another reason is not an error: the subscription is already gone. So it is when
// the node answers that an earlier step of it has not settled.
func (e Events) Unsubscribe(ctx context.Context, node, id string) (EventSubscriptionReport, error) {
	if !model.ValidEventRuleID(id) {
		return EventSubscriptionReport{}, eventInput(errors.New("a valid subscription ID is required"))
	}
	consumer, err := e.machine(ctx, node)
	if err != nil {
		return EventSubscriptionReport{}, err
	}
	f := &eventRuleFlow{report: EventSubscriptionReport{Node: consumer.ID, ID: id, State: EventRuleRefused}}
	// Only the record says which share belongs to the subscription and where.
	entry, version, err := e.subscription(ctx, consumer.ID, id)
	if err != nil {
		return f.fail(err, "read the subscription; nothing was changed")
	}
	shareID := EventShareID(consumer.ID, id)
	if entry == nil {
		f.report.State, f.report.Observed = EventRuleAbsent, eventSeenBefore
		f.report.Note = fmt.Sprintf("no subscription is recorded, so neither is its source. If an earlier attempt lost its reply, look for share %s on that source", shareID)
		return f.finish(), nil
	}
	var share *managedShare
	// The record comes from the consumer. It cannot direct this client at any
	// share but the one derived for it.
	if entry.Share == shareID && entry.Source != consumer.ID && entry.Source != model.EventSourceAny {
		share = e.openShare(ctx, entry.Source, consumer.ID, shareID)
		f.shares = append(f.shares, share)
	}
	if err := share.unusable(); err != nil {
		return f.fail(err, "read the subscription's share; nothing was changed")
	}
	removed, err := conditionalEvents{e}.removeSubscription(ctx, consumer.ID, version, id)
	if err != nil {
		if eventConflict(err) {
			f.changed(entry)
			return f.fail(err, "the subscription was not removed, and this request stopped")
		}
		message := "the subscription was not removed"
		if !eventRefused(err) {
			f.report.State, message = EventRuleUnknown, "the subscription may have been removed"
		}
		if share != nil && share.found != nil {
			share.report.Detail = fmt.Sprintf("left in place; once the subscription is gone run %s", share.unshareCommand())
		}
		return f.fail(err, message)
	}
	f.report.State, f.report.Observed, f.report.Note = EventRuleAbsent, eventSeenAnswered, removed.Note
	if removed.Removed {
		f.report.State = EventRuleRemoved
	}
	if share != nil {
		if err := share.remove(ctx); err != nil {
			return f.fail(err, "the subscription is gone, but its share is not known to be removed, and this request stopped")
		}
	}
	return f.finish(), nil
}
