package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

const (
	eventSourceID   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	eventConsumerID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	eventOtherID    = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	eventThirdID    = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

// eventFleet keeps shares and subscriptions as the protocol describes them,
// with conditional share writes and injected failures.
type eventFleet struct {
	t             *testing.T
	shares        map[string][]model.EventShare
	subscriptions map[string][]model.EventSubscription
	monitors      map[string]*model.EventMonitor // One for each node.
	calls         []string
	revisions     int
	principal     string            // Of the client that calls now.
	principals    map[string]string // By share revision.
	// before runs ahead of every call, like another orchestrator would.
	before func(target, method string)
	// fail returns an error for a call. With applied, the change happens first.
	fail func(target, method string) (applied bool, err error)
	// reply changes a successful answer, like a node that breaks the contract.
	reply func(target, method string, value any) any
}

func newEventFleet(t *testing.T) *eventFleet {
	return &eventFleet{t: t, shares: map[string][]model.EventShare{}, subscriptions: map[string][]model.EventSubscription{}, monitors: map[string]*model.EventMonitor{}, principals: map[string]string{}}
}

func (f *eventFleet) events() Events {
	names := map[string]string{"source": eventSourceID, "consumer": eventConsumerID, "other": eventOtherID, "third": eventThirdID}
	return Events{
		resolve: func(_ context.Context, name string) (model.Node, error) {
			for known, id := range names {
				if name == known || name == id {
					return model.Node{ID: id, Name: known}, nil
				}
			}
			return model.Node{}, fmt.Errorf("%w %q", errUnknownEventNode, name)
		},
		call: func(_ context.Context, target, method string, params, result any) error {
			value, err := f.call(target, method, model.JSON(params))
			if err != nil {
				return err
			}
			return json.Unmarshal(model.JSON(value), result)
		},
	}
}

func (f *eventFleet) call(target, method string, params json.RawMessage) (any, error) {
	if f.before != nil {
		f.before(target, method)
	}
	f.calls = append(f.calls, method)
	if f.fail != nil {
		if applied, err := f.fail(target, method); err != nil {
			if applied {
				_, _ = f.serve(target, method, params)
			}
			return nil, err
		}
	}
	value, err := f.serve(target, method, params)
	if err == nil && f.reply != nil {
		value = f.reply(target, method, value)
	}
	return value, err
}

func (f *eventFleet) stored(share model.EventShare) model.EventShare {
	f.revisions++
	share.Owner, share.Created, share.IfRevision, share.Revision = "owner", time.Unix(1, 0).UTC(), "", fmt.Sprintf("r%d", f.revisions)
	f.principals[share.Revision] = f.principal
	return share
}

func (f *eventFleet) share(target, id string) *model.EventShare {
	if i := slices.IndexFunc(f.shares[target], func(s model.EventShare) bool { return s.ID == id }); i >= 0 {
		return &f.shares[target][i]
	}
	return nil
}

func (f *eventFleet) serve(target, method string, params json.RawMessage) (any, error) {
	f.t.Helper()
	for _, field := range []string{`"owner"`, `"created"`, `"revision"`, `"state"`} {
		if strings.Contains(string(params), field) {
			f.t.Errorf("%s sent a field only the node sets: %s", method, params)
		}
	}
	decode := func(value any) {
		if err := model.DecodeParams(params, value); err != nil {
			f.t.Errorf("%s: %v", method, err)
		}
	}
	conflict := &model.RPCError{Code: model.EventShareConflict, Outcome: model.OutcomeNotAccepted, Message: "the share changed", Cause: model.ErrReplied}
	switch method {
	case model.EventsShares:
		return append([]model.EventShare{}, f.shares[target]...), nil
	case model.EventsShare:
		var share model.EventShare
		decode(&share)
		if err := share.Validate(); err != nil {
			f.t.Error(err)
		}
		current := f.share(target, share.ID)
		if strings.HasPrefix(share.ID, managedSharePrefix) && share.IfRevision == "" {
			f.t.Error("unconditional write of a managed share")
		}
		if share.IfRevision == model.EventShareAbsent && current != nil || share.IfRevision != "" && share.IfRevision != model.EventShareAbsent && (current == nil || current.Revision != share.IfRevision) {
			return nil, conflict
		}
		share = f.stored(share)
		if current == nil {
			f.shares[target] = append(f.shares[target], share)
		} else {
			*current = share
		}
		return share, nil
	case model.EventsUnshare:
		var q model.EventUnshareRequest
		decode(&q)
		current := f.share(target, q.ID)
		if strings.HasPrefix(q.ID, managedSharePrefix) && q.IfRevision == "" {
			f.t.Error("unconditional removal of a managed share")
		}
		if current == nil {
			return EventRemoval{}, nil
		}
		if q.IfRevision != "" && q.IfRevision != current.Revision {
			return nil, conflict
		}
		f.shares[target] = slices.DeleteFunc(f.shares[target], func(s model.EventShare) bool { return s.ID == q.ID })
		return EventRemoval{Removed: true}, nil
	case model.EventsSubscriptions:
		entries := []model.EventSubscriptionEntry{}
		for _, s := range f.subscriptions[target] {
			entries = append(entries, model.EventSubscriptionEntry{EventSubscription: s})
		}
		return entries, nil
	case model.EventsSubscribe:
		var s model.EventSubscription
		decode(&s)
		i := slices.IndexFunc(f.subscriptions[target], func(o model.EventSubscription) bool { return o.ID == s.ID })
		if s.IfRevision == "" {
			f.t.Error("unconditional subscribe")
		}
		if s.IfRevision == model.EventShareAbsent && i >= 0 || s.IfRevision != model.EventShareAbsent && (i < 0 || f.subscriptions[target][i].Revision != s.IfRevision) {
			return nil, errSubscriptionChanged
		}
		s = s.Normalize()
		f.revisions++
		s.Owner, s.Created, s.IfRevision, s.Revision = "owner", time.Unix(1, 0).UTC(), "", fmt.Sprintf("s%d", f.revisions)
		if i < 0 {
			f.subscriptions[target] = append(f.subscriptions[target], s)
		} else {
			f.subscriptions[target][i] = s
		}
		return s, nil
	case model.EventsUnsubscribe:
		var q model.EventUnsubscribeRequest
		decode(&q)
		i := slices.IndexFunc(f.subscriptions[target], func(o model.EventSubscription) bool { return o.ID == q.ID })
		if q.IfRevision == "" {
			f.t.Error("unconditional unsubscribe")
		}
		if i < 0 {
			return EventRemoval{}, nil
		}
		if f.subscriptions[target][i].Revision != q.IfRevision {
			return nil, errSubscriptionChanged
		}
		f.subscriptions[target] = slices.Delete(f.subscriptions[target], i, i+1)
		return EventRemoval{Removed: true}, nil
	}
	switch method {
	case model.EventsPause, model.MonitorsPause:
		var q model.EventPauseRequest
		decode(&q)
		if method == model.MonitorsPause {
			f.monitors[target].Disabled = *q.Disabled
			return q, nil
		}
		for i := range f.subscriptions[target] {
			if s := &f.subscriptions[target][i]; s.ID == q.ID {
				s.Disabled = *q.Disabled
			}
		}
		return q, nil
	case model.MonitorsSet:
		var m model.EventMonitor
		decode(&m)
		m = m.Normalize()
		m.Owner, m.Created = "owner", time.Unix(1, 0).UTC()
		f.monitors[target] = &m
		return m, nil
	case model.MonitorsList:
		entries := []model.EventMonitorEntry{}
		if m := f.monitors[target]; m != nil {
			entries = append(entries, model.EventMonitorEntry{EventMonitor: *m})
		}
		return entries, nil
	case model.MonitorsRemove:
		removed := f.monitors[target] != nil
		delete(f.monitors, target)
		return EventRemoval{Removed: removed}, nil
	}
	f.t.Errorf("unexpected method %s", method)
	return nil, errors.New("unexpected method")
}

var errSubscriptionChanged = &model.RPCError{Code: model.EventSubscriptionChanged, Outcome: model.OutcomeNotAccepted, Message: "the subscription changed", Cause: model.ErrReplied}

func testSubscription(id string, types ...string) model.EventSubscription {
	return model.EventSubscription{ID: id, Source: "source", Types: types, Action: model.EventAction{Capability: "exec.run", Args: json.RawMessage(`{"command":"true"}`)}}
}

func (f *eventFleet) subscribe(node string, s model.EventSubscription) (EventSubscriptionReport, error) {
	return f.events().Subscribe(f.t.Context(), EventSubscribeRequest{Node: node, Subscription: s})
}

func (f *eventFleet) mustSubscribe(node string, s model.EventSubscription) EventSubscriptionReport {
	f.t.Helper()
	report, err := f.subscribe(node, s)
	if err != nil || report.Incomplete() {
		f.t.Fatal(report, err)
	}
	return report
}

// seen drops when and how a report's states were observed.
func seen(reports []EventShareReport) []EventShareReport {
	reports = slices.Clone(reports)
	for i := range reports {
		if reports[i].Observed == "" && reports[i].State != EventShareUnknown {
			reports[i].State += " without an observation"
		}
		reports[i].Observed = ""
	}
	return reports
}

// failed checks a failed request: its outcome, and that both the error text and
// its report name the consumer, the subscription and every share.
func failedRule(t *testing.T, err error, outcome, state string, shares ...EventShareReport) EventSubscriptionReport {
	t.Helper()
	var rule *EventSubscriptionError
	var rpc *model.RPCError
	if !errors.As(err, &rule) || !errors.As(err, &rpc) || rpc.Outcome != outcome || rule.Report.State != state || rule.Report.Node != eventConsumerID || rule.Report.ID != "rule" {
		t.Fatalf("error %v\noutcome %+v", err, rpc)
	}
	if len(rule.Report.Shares) != len(shares) {
		t.Fatalf("shares %+v, want %+v", rule.Report.Shares, shares)
	}
	for i, want := range shares {
		got := rule.Report.Shares[i]
		if got.Source != want.Source || got.ID != want.ID || got.State != want.State {
			t.Fatalf("share %+v, want %+v", got, want)
		}
		for _, text := range []string{got.Source, got.ID, got.State, eventConsumerID, "rule"} {
			if !strings.Contains(err.Error(), text) {
				t.Errorf("error does not name %q: %v", text, err)
			}
		}
	}
	return rule.Report
}

var (
	errEventRefused = &model.RPCError{Code: "refused", Outcome: model.OutcomeNotAccepted, Message: "no provider"}
	errEventLost    = model.OperationError(errors.New("connection lost"), "unknown")
	ruleShare       = EventShareID(eventConsumerID, "rule")
)

func failMethod(method string, applied bool, err error) func(string, string) (bool, error) {
	return func(_, called string) (bool, error) {
		if called == method {
			return applied, err
		}
		return false, nil
	}
}

func TestEventSubscribeManagesItsOwnShare(t *testing.T) {
	f := newEventFleet(t)
	report := f.mustSubscribe("consumer", testSubscription("rule", "vpn.up", "vpn.down"))
	if want := []string{model.EventsSubscriptions, model.EventsShares, model.EventsShare, model.EventsSubscribe}; !slices.Equal(f.calls, want) {
		t.Fatal("order of calls", f.calls)
	}
	if share := f.share(eventSourceID, ruleShare); share == nil || !slices.Equal(share.Readers, []string{eventConsumerID}) || !slices.Equal(share.Types, []string{"vpn.down", "vpn.up"}) {
		t.Fatal("share", f.shares)
	}
	if s := f.subscriptions[eventConsumerID][0]; s.Source != eventSourceID || s.Share != ruleShare || report.Node != eventConsumerID || report.State != EventRuleCreated ||
		!reflect.DeepEqual(seen(report.Shares), []EventShareReport{{Source: eventSourceID, ID: ruleShare, State: EventShareCreated}}) {
		t.Fatal("subscription", s, report)
	}
	// Repeating it changes nothing, but proves that the share is there.
	f.calls = nil
	if report = f.mustSubscribe("consumer", testSubscription("rule", "vpn.up", "vpn.down")); report.State != EventRuleReplaced || report.Shares[0].State != EventShareRewritten || !slices.Contains(f.calls, model.EventsShare) {
		t.Fatal("repeated subscribe", report, f.calls)
	}
	// While types change, the share covers both definitions.
	f.before = func(_, method string) {
		if method == model.EventsSubscribe {
			if types := f.share(eventSourceID, ruleShare).Types; !slices.Equal(types, []string{"backup.done", "vpn.down", "vpn.up"}) {
				t.Error("types while the subscription is replaced", types)
			}
		}
	}
	report = f.mustSubscribe("consumer", testSubscription("rule", "backup.done"))
	if types := f.share(eventSourceID, ruleShare).Types; report.Shares[0].State != EventShareUpdated || !slices.Equal(types, []string{"backup.done"}) {
		t.Fatal("types after replacement", report, types)
	}
	f.before = nil

	// Two consumers with one subscription ID do not share a share.
	f.mustSubscribe("other", testSubscription("rule", "vpn.up"))
	if len(f.shares[eventSourceID]) != 2 || !slices.Equal(f.share(eventSourceID, ruleShare).Types, []string{"backup.done"}) {
		t.Fatal("shares of two consumers", f.shares)
	}
	if removed, err := f.events().Unsubscribe(t.Context(), "other", "rule"); err != nil || removed.Shares[0].State != EventShareRemoved || f.share(eventSourceID, ruleShare) == nil {
		t.Fatal("the other consumer's share", removed, err, f.shares)
	}

	// A rule that moves to another source must not leave its old permission.
	moved := testSubscription("rule", "vpn.up")
	moved.Source = "other"
	report = f.mustSubscribe("consumer", moved)
	if !reflect.DeepEqual(seen(report.Shares), []EventShareReport{{Source: eventOtherID, ID: ruleShare, State: EventShareCreated}, {Source: eventSourceID, ID: ruleShare, State: EventShareRemoved}}) ||
		len(f.shares[eventSourceID]) != 0 || len(f.shares[eventOtherID]) != 1 {
		t.Fatal("moved subscription", report, f.shares)
	}
	// Neither must one that stops managing a share.
	q := EventSubscribeRequest{Node: "consumer", Subscription: moved, NoShare: true}
	if report, err := f.events().Subscribe(t.Context(), q); err != nil || report.Shares[0].State != EventShareRemoved || len(f.shares[eventOtherID]) != 0 || f.subscriptions[eventConsumerID][0].Share != "" {
		t.Fatal("unmanaged subscription", report, err, f.shares)
	}
}

func TestEventSubscribeWithoutShare(t *testing.T) {
	for name, change := range map[string]func(*EventSubscribeRequest){
		"noShare":   func(q *EventSubscribeRequest) { q.NoShare = true },
		"anySource": func(q *EventSubscribeRequest) { q.Subscription.Source = "*" },
		"itself":    func(q *EventSubscribeRequest) { q.Subscription.Source = "consumer" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newEventFleet(t)
			// Shares that exist for other reasons stay, whatever they are called.
			manual := f.stored(model.EventShare{ID: "rule", Types: []string{"vpn.*"}, Readers: []string{eventConsumerID}})
			derived := f.stored(model.EventShare{ID: ruleShare, Types: []string{"vpn.*"}, Readers: []string{eventConsumerID}})
			f.shares[eventSourceID] = []model.EventShare{manual, derived}
			q := EventSubscribeRequest{Node: "consumer", Subscription: testSubscription("rule", "vpn.*")}
			q.Subscription.Share = ruleShare // Not the caller's to choose.
			change(&q)
			report, err := f.events().Subscribe(t.Context(), q)
			if err != nil || len(report.Shares) != 0 || report.Subscription.Share != "" {
				t.Fatal(report, err)
			}
			removed, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
			if err != nil || removed.State != EventRuleRemoved || len(removed.Shares) != 0 {
				t.Fatal(removed, err)
			}
			if !reflect.DeepEqual(f.shares[eventSourceID], []model.EventShare{manual, derived}) || slices.Contains(f.calls, model.EventsShare) || slices.Contains(f.calls, model.EventsUnshare) {
				t.Fatal("a share outside the subscription was touched", f.shares, f.calls)
			}
		})
	}
}

func TestEventSubscribeFailureAndShare(t *testing.T) {
	created := func(state string) EventShareReport {
		return EventShareReport{Source: eventSourceID, ID: ruleShare, State: state}
	}
	t.Run("refused", func(t *testing.T) {
		for _, refusal := range []error{errEventRefused, &model.RPCError{Code: model.EventCapabilityUnknown, Outcome: model.OutcomeNotAccepted, Message: "unknown capability"}, model.Response{Error: "caller is not authorized for access.grant"}.Err()} {
			f := newEventFleet(t)
			f.fail = failMethod(model.EventsSubscribe, false, refusal)
			_, err := f.subscribe("consumer", testSubscription("rule", "vpn.up"))
			failedRule(t, err, model.OutcomeNotAccepted, EventRuleRefused, created(EventShareRemoved))
			if len(f.shares[eventSourceID]) != 0 {
				t.Fatal("permission left by a refused subscription", f.shares)
			}
		}
	})
	// Only the node's own refusals prove that nothing was stored.
	for name, test := range map[string]struct {
		err     error
		applied bool
	}{"replied": {model.Response{Error: "store event subscriptions: disk full"}.Err(), false}, "lost": {errEventLost, false}, "lost but applied": {errEventLost, true}} {
		t.Run(name, func(t *testing.T) {
			f := newEventFleet(t)
			f.fail = failMethod(model.EventsSubscribe, test.applied, test.err)
			_, err := f.subscribe("consumer", testSubscription("rule", "vpn.up"))
			failedRule(t, err, "unknown", EventRuleUnknown, created(EventShareCreated))
			if f.share(eventSourceID, ruleShare) == nil || f.calls[len(f.calls)-1] != model.EventsSubscribe {
				t.Fatal("acted after an uncertain outcome", f.shares, f.calls)
			}
		})
	}
	t.Run("share lost", func(t *testing.T) {
		f := newEventFleet(t)
		f.fail = failMethod(model.EventsShare, true, errEventLost)
		_, err := f.subscribe("consumer", testSubscription("rule", "vpn.up"))
		failedRule(t, err, "unknown", EventRuleRefused, created(EventShareUnknown))
		if len(f.subscriptions) != 0 {
			t.Fatal("subscribed without a known share")
		}
		// The next attempt finds that share and finishes.
		f.fail = nil
		f.mustSubscribe("consumer", testSubscription("rule", "backup.done"))
		if types := f.share(eventSourceID, ruleShare).Types; !slices.Equal(types, []string{"backup.done"}) {
			t.Fatal("types left by the earlier attempt", types)
		}
	})
	t.Run("revoked before cleanup", func(t *testing.T) {
		f := newEventFleet(t)
		f.fail = failMethod(model.EventsSubscribe, false, errEventRefused)
		f.before = func(_, method string) {
			if method == model.EventsUnshare {
				f.shares[eventSourceID] = nil // An operator was faster.
			}
		}
		_, err := f.subscribe("consumer", testSubscription("rule", "vpn.up"))
		failedRule(t, err, model.OutcomeNotAccepted, EventRuleRefused, created(EventShareAbsent))
		if len(f.shares[eventSourceID]) != 0 {
			t.Fatal("a revoked permission came back", f.shares)
		}
	})
	t.Run("changed before cleanup", func(t *testing.T) {
		f := newEventFleet(t)
		f.fail = failMethod(model.EventsSubscribe, false, errEventRefused)
		f.before = func(_, method string) {
			if method == model.EventsUnshare {
				f.shares[eventSourceID][0] = f.stored(f.shares[eventSourceID][0])
			}
		}
		_, err := f.subscribe("consumer", testSubscription("rule", "vpn.up"))
		report := failedRule(t, err, "unknown", EventRuleRefused, created(EventShareChanged))
		if report.Shares[0].LastState != EventShareCreated || len(f.shares[eventSourceID]) != 1 || !strings.Contains(report.Shares[0].Detail, "control event unshare "+eventSourceID+" "+ruleShare) {
			t.Fatal(report, f.shares)
		}
	})
	t.Run("revoked during replacement", func(t *testing.T) {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "old"))
		f.fail = failMethod(model.EventsSubscribe, false, errEventRefused)
		f.before = func(_, method string) {
			if method == model.EventsSubscribe {
				f.shares[eventSourceID] = nil
			}
		}
		_, err := f.subscribe("consumer", testSubscription("rule", "new"))
		failedRule(t, err, "unknown", EventRuleRefused, created(EventShareChanged))
		if len(f.shares[eventSourceID]) != 0 {
			t.Fatal("a revoked permission was restored", f.shares)
		}
	})
	t.Run("refused replacement", func(t *testing.T) {
		// A share has one expiry for all types. What was added for the refused
		// definition must not stay readable for as long as the former one lasts.
		soon, later := time.Now().Add(time.Hour).UTC(), time.Now().Add(24*time.Hour).UTC()
		for name, expires := range map[string][2]*time.Time{
			"permanent, temporary": {nil, &soon}, "temporary, permanent": {&soon, nil}, "later, sooner": {&later, &soon}, "sooner, later": {&soon, &later}, "permanent": {nil, nil},
		} {
			t.Run(name, func(t *testing.T) {
				f := newEventFleet(t)
				rule := func(typ string, expires *time.Time) model.EventSubscription {
					s := testSubscription("rule", typ)
					s.Expires = expires
					return s
				}
				f.mustSubscribe("consumer", rule("old", expires[0]))
				f.fail = failMethod(model.EventsSubscribe, false, errEventRefused)
				_, err := f.subscribe("consumer", rule("new", expires[1]))
				report := failedRule(t, err, "unknown", EventRuleRefused, created(EventShareRewritten))
				share := f.share(eventSourceID, ruleShare)
				if report.Incomplete() || !sameShareGrant(*share, model.EventShare{Types: []string{"old"}, Expires: expires[0]}) {
					t.Fatal(report, share)
				}
			})
		}
	})
	t.Run("refused replacement of an expired rule", func(t *testing.T) {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "old"))
		past := time.Now().Add(-time.Hour).UTC()
		f.share(eventSourceID, ruleShare).Expires = &past
		f.fail = failMethod(model.EventsSubscribe, false, errEventRefused)
		_, err := f.subscribe("consumer", testSubscription("rule", "new"))
		failedRule(t, err, model.OutcomeNotAccepted, EventRuleRefused, created(EventShareRemoved))
		if len(f.shares[eventSourceID]) != 0 {
			t.Fatal("an expired permission came back", f.shares)
		}
	})
	t.Run("refused replacement, share not restored", func(t *testing.T) {
		for name, test := range map[string]struct {
			err   error
			state string
		}{"refused": {errEventRefused, EventShareWidened}, "lost": {errEventLost, EventShareUnknown}} {
			t.Run(name, func(t *testing.T) {
				f := newEventFleet(t)
				f.mustSubscribe("consumer", testSubscription("rule", "old"))
				writes := 0
				f.fail = func(_, method string) (bool, error) {
					if method == model.EventsSubscribe {
						return false, errEventRefused
					}
					if method == model.EventsShare {
						if writes++; writes == 2 {
							return false, test.err
						}
					}
					return false, nil
				}
				_, err := f.subscribe("consumer", testSubscription("rule", "new"))
				report := failedRule(t, err, "unknown", EventRuleRefused, created(test.state))
				if !strings.Contains(report.Shares[0].Detail, "types and the expiry added") || writes != 2 {
					t.Fatal(report, writes)
				}
			})
		}
	})
	t.Run("not narrowed", func(t *testing.T) {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "old"))
		writes := 0
		f.fail = func(_, method string) (bool, error) {
			if method == model.EventsShare {
				if writes++; writes == 2 {
					return false, errEventLost
				}
			}
			return false, nil
		}
		_, err := f.subscribe("consumer", testSubscription("rule", "new"))
		var failed *EventSubscriptionError
		if !errors.As(err, &failed) {
			t.Fatal(err)
		}
		report := failed.Report
		if report.State != EventRuleReplaced || report.Subscription == nil || report.Shares[0].State != EventShareUnknown || !report.Incomplete() || writes != 2 {
			t.Fatal(report, err, writes)
		}
	})
	t.Run("concurrent change", func(t *testing.T) {
		f := newEventFleet(t)
		raced := false
		f.before = func(_, method string) {
			if method == model.EventsShare && !raced {
				raced = true
				f.shares[eventSourceID] = append(f.shares[eventSourceID], f.stored(model.EventShare{ID: ruleShare, Types: []string{"theirs"}, Readers: []string{eventConsumerID}}))
			}
		}
		_, err := f.subscribe("consumer", testSubscription("rule", "vpn.up"))
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != model.EventShareConflict || rpc.Outcome != model.OutcomeNotAccepted || len(f.subscriptions) != 0 || !slices.Equal(f.share(eventSourceID, ruleShare).Types, []string{"theirs"}) {
			t.Fatal(err, f.shares)
		}
	})
	t.Run("moved, reply lost", func(t *testing.T) {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
		f.fail = failMethod(model.EventsSubscribe, true, errEventLost)
		moved := testSubscription("rule", "vpn.up")
		moved.Source = "other"
		_, err := f.subscribe("consumer", moved)
		failedRule(t, err, "unknown", EventRuleUnknown, EventShareReport{Source: eventOtherID, ID: ruleShare, State: EventShareCreated}, created(EventShareKept))
	})
	t.Run("moved away from an offline source", func(t *testing.T) {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
		f.fail = func(target, _ string) (bool, error) {
			if target == eventSourceID {
				return false, errors.New("node is offline")
			}
			return false, nil
		}
		moved := testSubscription("rule", "vpn.up")
		moved.Source = "other"
		report, err := f.subscribe("consumer", moved)
		if err != nil || report.State != EventRuleReplaced || report.Shares[1].State != EventShareUnknown || !strings.Contains(report.Shares[1].Detail, "node is offline") {
			t.Fatal(report, err)
		}
	})
	t.Run("older source", func(t *testing.T) {
		f := newEventFleet(t)
		f.shares[eventSourceID] = []model.EventShare{{ID: ruleShare, Types: []string{"old"}, Readers: []string{eventConsumerID}}}
		if _, err := f.subscribe("consumer", testSubscription("rule", "new")); err == nil || !strings.Contains(err.Error(), "usable revision") || slices.Contains(f.calls, model.EventsShare) {
			t.Fatal("changed a share without knowing its revision", err)
		}
	})
	t.Run("older consumer", func(t *testing.T) {
		f := newEventFleet(t)
		f.fail = failMethod(model.EventsSubscriptions, false, model.Response{Error: "unknown capability"}.Err())
		_, err := f.subscribe("consumer", testSubscription("rule", "vpn.up"))
		failedRule(t, err, model.OutcomeNotAccepted, EventRuleRefused)
		if len(f.calls) != 1 {
			t.Fatal("a share was prepared for a node that cannot subscribe", f.calls)
		}
	})
	for name, s := range map[string]model.EventSubscription{
		"unknown source": func() model.EventSubscription {
			s := testSubscription("rule", "vpn.up")
			s.Source = "nowhere"
			return s
		}(),
		"no source": func() model.EventSubscription { s := testSubscription("rule", "vpn.up"); s.Source = ""; return s }(),
		"bad type":  testSubscription("rule", "VPN"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newEventFleet(t)
			if _, err := f.subscribe("consumer", s); err == nil || !eventRefused(err) || len(f.calls) != 0 {
				t.Fatal("invalid subscription was sent", err, f.calls)
			}
		})
	}
}

func TestEventUnsubscribeRemovesItsShare(t *testing.T) {
	subscribed := func(t *testing.T) *eventFleet {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
		f.calls = nil
		return f
	}
	share := func(state string) EventShareReport {
		return EventShareReport{Source: eventSourceID, ID: ruleShare, State: state}
	}
	t.Run("both", func(t *testing.T) {
		f := subscribed(t)
		report, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
		if err != nil || report.State != EventRuleRemoved || !reflect.DeepEqual(seen(report.Shares), []EventShareReport{share(EventShareRemoved)}) || len(f.shares[eventSourceID])+len(f.subscriptions[eventConsumerID]) != 0 {
			t.Fatal(report, err, f.shares)
		}
		report, err = f.events().Unsubscribe(t.Context(), "consumer", "rule")
		if err != nil || report.State != EventRuleAbsent || len(report.Shares) != 0 || !strings.Contains(report.Note, ruleShare) {
			t.Fatal("repeated unsubscribe", report, err)
		}
	})
	t.Run("reply lost", func(t *testing.T) {
		f := subscribed(t)
		f.fail = failMethod(model.EventsUnsubscribe, true, errEventLost)
		_, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
		report := failedRule(t, err, "unknown", EventRuleUnknown, share(EventShareKept))
		if f.share(eventSourceID, ruleShare) == nil || !strings.Contains(report.Shares[0].Detail, "control event unshare "+eventSourceID+" "+ruleShare) {
			t.Fatal(report, f.shares)
		}
	})
	t.Run("refused", func(t *testing.T) {
		f := subscribed(t)
		f.fail = failMethod(model.EventsUnsubscribe, false, errEventRefused)
		_, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
		failedRule(t, err, model.OutcomeNotAccepted, EventRuleRefused, share(EventShareKept))
	})
	t.Run("source offline", func(t *testing.T) {
		f := subscribed(t)
		f.fail = func(target, _ string) (bool, error) {
			if target == eventSourceID {
				return false, errors.New("node is offline")
			}
			return false, nil
		}
		report, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
		if err != nil || report.State != EventRuleRemoved || report.Shares[0].State != EventShareUnknown || !strings.Contains(report.Shares[0].Detail, "node is offline") || !report.Incomplete() {
			t.Fatal("the subscription was not removed, or its share not reported", report, err)
		}
	})
	t.Run("subscribed again meanwhile", func(t *testing.T) {
		f := subscribed(t)
		f.before = func(_, method string) {
			if method == model.EventsUnshare {
				f.before = nil
				f.shares[eventSourceID][0] = f.stored(f.shares[eventSourceID][0])
			}
		}
		report, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
		if !eventConflict(err) || report.State != EventRuleRemoved || report.Shares[0].State != EventShareChanged || report.Shares[0].LastState != EventShareKept || f.share(eventSourceID, ruleShare) == nil {
			t.Fatal("removed a newer share, or did not tell", report, err)
		}
	})
	// A consumer reports its own records. They must not turn this client
	// against shares that do not belong to the subscription.
	t.Run("record names another share", func(t *testing.T) {
		f := subscribed(t)
		f.shares[eventSourceID] = append(f.shares[eventSourceID], f.stored(model.EventShare{ID: "manual", Types: []string{"*"}, Readers: []string{eventConsumerID}}))
		f.subscriptions[eventConsumerID][0].Share = "manual"
		if report, err := f.events().Unsubscribe(t.Context(), "consumer", "rule"); err != nil || len(report.Shares) != 0 || len(f.shares[eventSourceID]) != 2 {
			t.Fatal(report, err, f.shares)
		}
	})
	t.Run("unreadable record", func(t *testing.T) {
		f := subscribed(t)
		f.fail = failMethod(model.EventsSubscriptions, false, errors.New("node is offline"))
		_, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
		failedRule(t, err, model.OutcomeNotAccepted, EventRuleRefused)
		if len(f.calls) != 1 {
			t.Fatal(f.calls)
		}
	})
}

// writesAfter lists the changes sent after a request failed.
func writesAfter(calls []string, failed string) []string {
	i := len(calls) - 1
	for ; i >= 0 && calls[i] != failed; i-- {
	}
	return slices.DeleteFunc(slices.Clone(calls[i+1:]), func(method string) bool {
		return method == model.EventsShares || method == model.EventsSubscriptions
	})
}

// Two orchestrators move one subscription at the same time. One wins. The other
// stops where it notices, and tells what it left.
func TestEventSubscriptionMovedByTwoOrchestrators(t *testing.T) {
	f := newEventFleet(t)
	f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
	move := func(source string) (EventSubscriptionReport, error) {
		s := testSubscription("rule", "vpn.up")
		s.Source = source
		return f.subscribe("consumer", s)
	}
	var winner EventSubscriptionReport
	f.before = func(_, method string) {
		if method != model.EventsSubscribe {
			return
		}
		// Both have prepared their shares. The other request gets in first.
		f.before = nil
		var err error
		if winner, err = move("third"); err != nil {
			t.Error(err)
		}
		f.calls = nil
	}
	_, err := move("other")
	report := failedRule(t, err, "unknown", EventRuleChanged,
		EventShareReport{Source: eventOtherID, ID: ruleShare, State: EventShareCreated}, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareKept})
	var rpc *model.RPCError
	if !errors.As(err, &rpc) || rpc.Code != model.EventSubscriptionChanged {
		t.Fatal(rpc)
	}
	if left := writesAfter(f.calls, model.EventsSubscribe); len(left) != 0 {
		t.Fatal("went on after the conflict", left)
	}
	if report.LastState != eventRulePresent || report.Observed != eventSeenBefore || report.Subscription == nil || report.Subscription.Source != eventSourceID ||
		report.Shares[0].Observed != eventSeenPrepared || report.Shares[1].Observed != eventSeenBefore {
		t.Fatalf("observations %+v", report)
	}
	if winner.State != EventRuleReplaced || winner.Incomplete() || f.subscriptions[eventConsumerID][0].Source != eventThirdID || f.share(eventThirdID, ruleShare) == nil || f.share(eventSourceID, ruleShare) != nil {
		t.Fatal("winner", winner, f.shares)
	}
	// The loser may not clean up, so its share has to be named with a remedy.
	if f.share(eventOtherID, ruleShare) == nil || !strings.Contains(report.Shares[0].Detail, "control event unshare "+eventOtherID+" "+ruleShare) {
		t.Fatal("an unrecorded share is not reported", report.Shares[0], f.shares)
	}
	// Repeating the request moves the subscription for good.
	if report, err := move("other"); err != nil || report.Incomplete() || len(f.shares[eventThirdID]) != 0 || len(f.shares[eventOtherID]) != 1 {
		t.Fatal(report, err, f.shares)
	}
}

func TestEventSubscriptionReplacedDuringUnsubscribe(t *testing.T) {
	f := newEventFleet(t)
	f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
	f.before = func(_, method string) {
		if method != model.EventsUnsubscribe {
			return
		}
		f.before = nil
		moved := testSubscription("rule", "vpn.up")
		moved.Source = "other"
		f.mustSubscribe("consumer", moved)
		f.calls = nil
	}
	_, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
	report := failedRule(t, err, model.OutcomeNotAccepted, EventRuleChanged, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareKept})
	if !eventConflict(err) || len(writesAfter(f.calls, model.EventsUnsubscribe)) != 0 || report.LastState != eventRulePresent || report.Subscription.Source != eventSourceID {
		t.Fatal(report, err, f.calls)
	}
	if len(f.subscriptions[eventConsumerID]) != 1 || f.share(eventOtherID, ruleShare) == nil {
		t.Fatal("the replacement was removed", f.subscriptions, f.shares)
	}
}

// A conflict in the last steps of a move must not hide that the subscription
// is stored, nor let the request go on.
func TestEventSubscribeStopsWhenTheShareChanges(t *testing.T) {
	prepare := func(t *testing.T) (*eventFleet, model.EventSubscription) {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
		// An earlier attempt left a wider share at the new source.
		f.shares[eventOtherID] = []model.EventShare{f.stored(model.EventShare{ID: ruleShare, Types: []string{"old", "vpn.up"}, Readers: []string{eventConsumerID}})}
		moved := testSubscription("rule", "vpn.up")
		moved.Source = "other"
		return f, moved
	}
	t.Run("narrowing", func(t *testing.T) {
		f, moved := prepare(t)
		accepted := false
		f.before = func(_, method string) {
			if method == model.EventsShare && accepted {
				f.shares[eventOtherID][0] = f.stored(f.shares[eventOtherID][0])
			}
			accepted = accepted || method == model.EventsSubscribe
		}
		_, err := f.subscribe("consumer", moved)
		report := failedRule(t, err, "unknown", EventRuleReplaced,
			EventShareReport{Source: eventOtherID, ID: ruleShare, State: EventShareChanged}, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareKept})
		if !eventConflict(err) || f.calls[len(f.calls)-1] != model.EventsShare || f.share(eventSourceID, ruleShare) == nil {
			t.Fatal("went on after the conflict", f.calls)
		}
		if report.Subscription == nil || report.Subscription.Source != eventOtherID || report.Shares[0].LastState != EventShareRewritten || report.Shares[0].Observed != eventSeenPrepared ||
			!strings.Contains(report.Shares[1].Detail, "control event unshare "+eventSourceID) {
			t.Fatalf("%+v", report)
		}
	})
	t.Run("former share", func(t *testing.T) {
		f, moved := prepare(t)
		f.before = func(target, method string) {
			if method == model.EventsUnshare && target == eventSourceID {
				f.shares[eventSourceID][0] = f.stored(f.shares[eventSourceID][0])
			}
		}
		_, err := f.subscribe("consumer", moved)
		failedRule(t, err, "unknown", EventRuleReplaced,
			EventShareReport{Source: eventOtherID, ID: ruleShare, State: EventShareUpdated}, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareChanged})
	})
	// The share already covers everything, so only writing it tells that it is
	// gone by now.
	t.Run("covering share revoked", func(t *testing.T) {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
		f.calls = nil
		f.before = func(_, method string) {
			if method == model.EventsShare {
				f.shares[eventSourceID] = nil
			}
		}
		_, err := f.subscribe("consumer", testSubscription("rule", "vpn.up"))
		report := failedRule(t, err, model.OutcomeNotAccepted, EventRuleRefused, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareChanged})
		if !eventConflict(err) || report.Shares[0].LastState != EventShareKept || f.calls[len(f.calls)-1] != model.EventsShare || len(f.shares[eventSourceID]) != 0 {
			t.Fatal(report, f.calls, f.shares)
		}
	})
	t.Run("created by someone else", func(t *testing.T) {
		f := newEventFleet(t)
		f.before = func(_, method string) {
			if method == model.EventsShare && f.share(eventSourceID, ruleShare) == nil {
				f.shares[eventSourceID] = []model.EventShare{f.stored(model.EventShare{ID: ruleShare, Types: []string{"theirs"}, Readers: []string{eventConsumerID}})}
			}
		}
		_, err := f.subscribe("consumer", testSubscription("rule", "vpn.up"))
		report := failedRule(t, err, model.OutcomeNotAccepted, EventRuleRefused, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareChanged})
		if report.Shares[0].LastState != EventShareAbsent || report.Shares[0].Observed != eventSeenBefore {
			t.Fatalf("a stale absence looks current: %+v", report)
		}
	})
}

// A successful reply is only worth something if it establishes what is stored
// and at which revision. Otherwise the write is uncertain and the last one.
func TestEventSubscribeStopsAtAnUnconfirmedReply(t *testing.T) {
	moved := func() model.EventSubscription {
		s := testSubscription("rule", "vpn.up")
		s.Source = "other"
		return s
	}
	// uncertain runs a request whose last write got a reply that proves nothing.
	uncertain := func(t *testing.T, f *eventFleet, s model.EventSubscription, last, state string, shares ...EventShareReport) EventSubscriptionReport {
		t.Helper()
		f.calls = nil
		_, err := f.subscribe("consumer", s)
		report := failedRule(t, err, "unknown", state, shares...)
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != EventReplyInvalid {
			t.Fatal(err)
		}
		if f.calls[len(f.calls)-1] != last {
			t.Fatal("went on after an uncertain write", f.calls)
		}
		return report
	}
	shareReply := func(change func(target string, share *model.EventShare)) func(string, string, any) any {
		return func(target, method string, value any) any {
			if share, ok := value.(model.EventShare); ok && method == model.EventsShare {
				change(target, &share)
				return share
			}
			return value
		}
	}
	unknown := func(source string) EventShareReport {
		return EventShareReport{Source: source, ID: ruleShare, State: EventShareUnknown}
	}

	// Former nodes kept the revision of an identical share. Another request that
	// read it before could then remove the share that this one relies on.
	t.Run("identical rewrite keeps the revision", func(t *testing.T) {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
		kept := f.share(eventSourceID, ruleShare).Revision
		f.reply = shareReply(func(target string, share *model.EventShare) {
			share.Revision = kept
			f.share(target, ruleShare).Revision = kept
		})
		uncertain(t, f, testSubscription("rule", "vpn.up"), model.EventsShare, EventRuleRefused, unknown(eventSourceID))
		if !slices.Equal(f.calls, []string{model.EventsSubscriptions, model.EventsShares, model.EventsShare}) {
			t.Fatal(f.calls)
		}
	})
	for name, change := range map[string]func(*model.EventShare){
		"no revision":     func(s *model.EventShare) { s.Revision = "" },
		"absent revision": func(s *model.EventShare) { s.Revision = model.EventShareAbsent },
		"other ID":        func(s *model.EventShare) { s.ID = "another" },
		"other reader":    func(s *model.EventShare) { s.Readers = []string{eventThirdID} },
		"other types":     func(s *model.EventShare) { s.Types = []string{"else"} },
		"empty":           func(s *model.EventShare) { *s = model.EventShare{} },
	} {
		// The share covers the former types too, so the flow would narrow it
		// next, conditional on this reply.
		t.Run("prepared, "+name, func(t *testing.T) {
			f := newEventFleet(t)
			f.mustSubscribe("consumer", testSubscription("rule", "old"))
			f.reply = shareReply(func(_ string, share *model.EventShare) { change(share) })
			uncertain(t, f, testSubscription("rule", "new"), model.EventsShare, EventRuleRefused, unknown(eventSourceID))
			if len(writesAfter(f.calls, "")) != 1 || f.subscriptions[eventConsumerID][0].Types[0] != "old" {
				t.Fatal(f.calls, f.subscriptions)
			}
		})
	}
	t.Run("narrowed, no revision", func(t *testing.T) {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
		f.shares[eventOtherID] = []model.EventShare{f.stored(model.EventShare{ID: ruleShare, Types: []string{"old", "vpn.up"}, Readers: []string{eventConsumerID}})}
		writes := 0
		f.reply = shareReply(func(_ string, share *model.EventShare) {
			if writes++; writes == 2 {
				share.Revision = ""
			}
		})
		report := uncertain(t, f, moved(), model.EventsShare, EventRuleReplaced, unknown(eventOtherID), EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareKept})
		if report.Subscription == nil || report.Subscription.Source != eventOtherID || report.Shares[1].Detail == "" || f.share(eventSourceID, ruleShare) == nil {
			t.Fatal(report)
		}
	})
	// The former share only goes when the consumer confirmed that it uses the
	// new one.
	former := ""
	for name, change := range map[string]func(*model.EventSubscription){
		"no revision":     func(s *model.EventSubscription) { s.Revision = "" },
		"former revision": func(s *model.EventSubscription) { s.Revision = former },
		"other ID":        func(s *model.EventSubscription) { s.ID = "another" },
		"former source":   func(s *model.EventSubscription) { s.Source = eventSourceID },
		"no share":        func(s *model.EventSubscription) { s.Share = "" },
		"types":           func(s *model.EventSubscription) { s.Types = []string{"vpn.down"} },
		"match":           func(s *model.EventSubscription) { s.Match = map[string]any{"n": 1} },
		"capability":      func(s *model.EventSubscription) { s.Action.Capability = "http.request" },
		"action args":     func(s *model.EventSubscription) { s.Action.Args = json.RawMessage(`{"command":"false"}`) },
		"action timeout":  func(s *model.EventSubscription) { s.Action.TimeoutSeconds = 1 },
		"maximum age":     func(s *model.EventSubscription) { s.MaxAgeSeconds = 1 },
		"cooldown":        func(s *model.EventSubscription) { s.CooldownSeconds = 1 },
		"hourly limit":    func(s *model.EventSubscription) { s.MaxPerHour = 1 },
		"disabled":        func(s *model.EventSubscription) { s.Disabled = true },
		"expiry":          func(s *model.EventSubscription) { s.Expires = new(time.Now().Add(time.Hour)) },
		"empty":           func(s *model.EventSubscription) { *s = model.EventSubscription{} },
	} {
		t.Run("subscribed, "+name, func(t *testing.T) {
			f := newEventFleet(t)
			former = f.mustSubscribe("consumer", testSubscription("rule", "vpn.up")).Subscription.Revision
			f.reply = func(_, method string, value any) any {
				if s, ok := value.(model.EventSubscription); ok && method == model.EventsSubscribe {
					change(&s)
					return s
				}
				return value
			}
			report := uncertain(t, f, moved(), model.EventsSubscribe, EventRuleUnknown,
				EventShareReport{Source: eventOtherID, ID: ruleShare, State: EventShareCreated}, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareKept})
			if report.Subscription != nil || f.share(eventSourceID, ruleShare) == nil || f.share(eventOtherID, ruleShare) == nil {
				t.Fatal(report, f.shares)
			}
		})
	}
}

// Only an explicit answer tells that a record is gone.
func TestEventRemovalNeedsAnExplicitReply(t *testing.T) {
	replies := map[string]json.RawMessage{
		"empty": json.RawMessage(`{}`), "null": json.RawMessage(`null`), "null value": json.RawMessage(`{"removed":null}`),
		"repeated": json.RawMessage(`{"removed":true,"removed":null}`),
		"text":     json.RawMessage(`{"removed":"true"}`), "number": json.RawMessage(`{"removed":1}`), "list": json.RawMessage(`[]`),
	}
	answer := func(f *eventFleet, failed string, reply json.RawMessage) {
		f.calls = nil
		f.reply = func(_, method string, value any) any {
			if method == failed {
				return reply
			}
			return value
		}
	}
	invalid := func(t *testing.T, f *eventFleet, err error, last string) {
		t.Helper()
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != EventReplyInvalid || rpc.Outcome != "unknown" {
			t.Fatal(err)
		}
		if f.calls[len(f.calls)-1] != last {
			t.Fatal("went on after an uncertain removal", f.calls)
		}
	}
	for name, reply := range replies {
		t.Run("unsubscribe, "+name, func(t *testing.T) {
			f := newEventFleet(t)
			f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
			answer(f, model.EventsUnsubscribe, reply)
			_, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
			report := failedRule(t, err, "unknown", EventRuleUnknown, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareKept})
			invalid(t, f, err, model.EventsUnsubscribe)
			if f.share(eventSourceID, ruleShare) == nil || report.Shares[0].Detail == "" {
				t.Fatal("the share of a rule that may exist was removed or not reported", report, f.shares)
			}
		})
		t.Run("unshare after unsubscribe, "+name, func(t *testing.T) {
			f := newEventFleet(t)
			f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
			answer(f, model.EventsUnshare, reply)
			_, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
			report := failedRule(t, err, "unknown", EventRuleRemoved, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareUnknown})
			invalid(t, f, err, model.EventsUnshare)
			if !strings.Contains(report.Shares[0].Detail, "control event unshare "+eventSourceID+" "+ruleShare) {
				t.Fatal(report)
			}
		})
		t.Run("unshare after a move, "+name, func(t *testing.T) {
			f := newEventFleet(t)
			f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
			answer(f, model.EventsUnshare, reply)
			moved := testSubscription("rule", "vpn.up")
			moved.Source = "other"
			_, err := f.subscribe("consumer", moved)
			failedRule(t, err, "unknown", EventRuleReplaced, EventShareReport{Source: eventOtherID, ID: ruleShare, State: EventShareCreated}, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareUnknown})
			invalid(t, f, err, model.EventsUnshare)
		})
		t.Run("unshare after a refusal, "+name, func(t *testing.T) {
			f := newEventFleet(t)
			answer(f, model.EventsUnshare, reply)
			f.fail = failMethod(model.EventsSubscribe, false, errEventRefused)
			_, err := f.subscribe("consumer", testSubscription("rule", "vpn.up"))
			failedRule(t, err, "unknown", EventRuleRefused, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareUnknown})
			invalid(t, f, err, model.EventsUnshare)
			if !strings.Contains(err.Error(), errEventRefused.Error()) {
				t.Fatal("the refusal is lost", err)
			}
		})
		t.Run("unshare, "+name, func(t *testing.T) {
			f := newEventFleet(t)
			answer(f, model.EventsUnshare, reply)
			_, err := f.events().Unshare(t.Context(), "source", "manual")
			invalid(t, f, err, model.EventsUnshare)
		})
		t.Run("monitor, "+name, func(t *testing.T) {
			e := Events{call: func(_ context.Context, _, _ string, _, result any) error { return json.Unmarshal(reply, result) }}
			removal, err := e.RemoveMonitor(t.Context(), "consumer", "probe")
			var rpc *model.RPCError
			if !errors.As(err, &rpc) || rpc.Code != EventReplyInvalid || rpc.Outcome != "unknown" || removal.Removed {
				t.Fatal(removal, err)
			}
		})
	}
	// A request that was not sent has no reply, whatever stopped it.
	e := Events{call: func(context.Context, string, string, any, any) error { return eventInput(io.ErrUnexpectedEOF) }}
	if _, err := e.Unshare(t.Context(), "source", "manual"); !eventRefused(err) {
		t.Error("not sent", err)
	}
}

// An empty response is a reply that confirms nothing. Without a response there
// is no reply, and other callers see the same error for both.
func TestEventWriteTellsAnEmptyReplyFromNone(t *testing.T) {
	answer := func(http.ResponseWriter) {}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { answer(w) }))
	defer server.Close()
	c := Client{URL: server.URL}
	var rpc *model.RPCError
	if _, err := c.Events().Unshare(t.Context(), "source", "manual"); !errors.As(err, &rpc) || rpc.Code != EventReplyInvalid || rpc.Outcome != "unknown" {
		t.Error("empty reply", err)
	}
	if err := c.Call(t.Context(), "source", model.EventsShares, map[string]any{}, &[]model.EventShare{}); !errors.Is(err, io.EOF) || err.Error() != io.EOF.Error() || errors.As(err, &rpc) {
		t.Error("another caller", err)
	}
	answer = func(http.ResponseWriter) { panic(http.ErrAbortHandler) }
	if _, err := c.Events().Unshare(t.Context(), "source", "manual"); err == nil || eventReplyUnconfirmed(err) || eventRefused(err) {
		t.Error("lost reply", err)
	}
}

// A reply with repeated fields means what its canonical form says. Decoding it
// as it is would merge their values.
func TestEventRepliesWithRepeatedFields(t *testing.T) {
	for name, test := range map[string]struct {
		method, field, repeated string
		confirms                bool
	}{
		"match emptied":      {model.EventsSubscribe, `"match":{"n":0.1}`, `"match":{"n":0.1},"match":{}`, false},
		"match replaced":     {model.EventsSubscribe, `"match":{"n":0.1}`, `"match":{"m":1},"match":{"n":0.1}`, true},
		"action emptied":     {model.EventsSubscribe, `"action":{`, `"action":{"capability":"exec.run","args":{"command":"true"},"timeoutSeconds":300},"action":{},"was":{`, false},
		"share revision":     {model.EventsShare, `"id":`, `"revision":"new","revision":null,"id":`, false},
		"share ID replaced":  {model.EventsShare, `"id":`, `"id":"another","id":`, true},
		"unknown new fields": {model.EventsSubscribe, `"id":`, `"new":1,"new":{"x":2},"id":`, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEventFleet(t)
			f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
			f.calls = nil
			f.reply = func(_, method string, value any) any {
				if method != test.method {
					return value
				}
				raw := string(model.JSON(value))
				if share, ok := value.(model.EventShare); ok && name == "share revision" {
					share.Revision = ""
					raw = string(model.JSON(share))
				}
				if strings.Count(raw, test.field) != 1 {
					t.Fatal(raw)
				}
				return json.RawMessage(strings.Replace(raw, test.field, test.repeated, 1))
			}
			moved := testSubscription("rule", "vpn.up")
			moved.Source, moved.Match = "other", map[string]any{"n": 0.1}
			report, err := f.subscribe("consumer", moved)
			if test.confirms {
				if err != nil || report.Incomplete() || f.share(eventSourceID, ruleShare) != nil {
					t.Fatal(report, err)
				}
				return
			}
			if !eventReplyUnconfirmed(err) || f.calls[len(f.calls)-1] != test.method || f.share(eventSourceID, ruleShare) == nil {
				t.Fatal(err, f.calls)
			}
		})
	}
}

// Match numbers are equal when their decimal values are, as for the node. The
// nearest float64 of two different ones can be the same.
func TestEventSubscribeComparesMatchNumbersByDecimalValue(t *testing.T) {
	for _, test := range []struct {
		sent, stored string
		same         bool
	}{
		{"0.1", "0.1000000000000000055", false},
		{"0.1", "0.2", false},
		{"0.1", `"0.1"`, false},
		{"9007199254740991", "9007199254740991.1", false},
		{"0.1", "0.1", true},
		{"0.1", "0.10", true},
		{"0.1", "1e-1", true},
		{"0.10", "0.1", true},
		{"1e-1", "0.10", true},
		{"100", "1E+2", true},
		{"0", "-0", true},
		{"-0", "0", true},
		{"-0.0", "0e5", true},
		{"0", "false", false},
		{"0", "1e-300", false},
	} {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
		f.calls = nil
		f.reply = func(_, method string, value any) any {
			if s, ok := value.(model.EventSubscription); ok && method == model.EventsSubscribe {
				s.Match = map[string]any{"n": json.RawMessage(test.stored)}
				return s
			}
			return value
		}
		moved := testSubscription("rule", "vpn.up")
		moved.Source, moved.Match = "other", map[string]any{"n": json.Number(test.sent)}
		report, err := f.subscribe("consumer", moved)
		if test.same {
			if err != nil || report.Incomplete() || f.share(eventSourceID, ruleShare) != nil {
				t.Errorf("%s stored as %s: %v %v", test.sent, test.stored, report, err)
			}
			continue
		}
		if !eventReplyUnconfirmed(err) || f.calls[len(f.calls)-1] != model.EventsSubscribe || f.share(eventSourceID, ruleShare) == nil {
			t.Errorf("%s stored as %s: %v %v", test.sent, test.stored, err, f.calls)
			continue
		}
		failedRule(t, err, "unknown", EventRuleUnknown, EventShareReport{Source: eventOtherID, ID: ruleShare, State: EventShareCreated}, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareKept})
	}
}

// Leaving out the version must not turn a conditional change into an
// unconditional one.
func TestEventConditionalChangesNeedAVersion(t *testing.T) {
	f := newEventFleet(t)
	c := conditionalEvents{f.events()}
	share := model.EventShare{ID: ruleShare, Types: []string{"x"}, Readers: []string{eventConsumerID}}
	s := testSubscription("rule", "x")
	s.Source = eventSourceID
	for name, change := range map[string]func(recordVersion) error{
		"share":     func(v recordVersion) error { _, _, err := c.writeShare(t.Context(), "source", v, share); return err },
		"unshare":   func(v recordVersion) error { _, err := c.removeShare(t.Context(), "source", v, ruleShare); return err },
		"subscribe": func(v recordVersion) error { _, err := c.writeSubscription(t.Context(), "consumer", v, s); return err },
		"unsubscribe": func(v recordVersion) error {
			_, err := c.removeSubscription(t.Context(), "consumer", v, "rule")
			return err
		},
	} {
		var rpc *model.RPCError
		if err := change(recordVersion{}); !errors.As(err, &rpc) || rpc.Outcome != "not_sent" {
			t.Error(name, err)
		}
	}
	if _, err := c.events.setShare(t.Context(), "source", share); err == nil {
		t.Error("a subscription's share was written unconditionally")
	}
	for _, revision := range []string{"", model.EventShareAbsent, "not a revision"} {
		if version, err := versionAt(revision); err == nil || version != (recordVersion{}) {
			t.Errorf("revision %q names version %v", revision, version)
		}
	}
	if len(f.calls) != 0 {
		t.Fatal("sent", f.calls)
	}
}

// Under a fleet lock the client that wrote the share answers for its reads.
// Subscribing again with another key has to put that key in place.
func TestEventResubscribeRewritesTheShareForItsCaller(t *testing.T) {
	f := newEventFleet(t)
	f.principal = "old key"
	f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
	before := f.share(eventSourceID, ruleShare).Revision
	f.principal = "new key"
	report := f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
	share := f.share(eventSourceID, ruleShare)
	if report.Shares[0].State != EventShareRewritten || share.Revision == before || f.principals[share.Revision] != "new key" || !slices.Equal(share.Types, []string{"vpn.up"}) {
		t.Fatal(report, share, f.principals)
	}
}

// A caller can insist on the definition it decided about.
func TestEventSubscribeHonoursACallersRevision(t *testing.T) {
	f := newEventFleet(t)
	first := f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
	next := testSubscription("rule", "vpn.down")
	next.IfRevision = first.Subscription.Revision
	f.mustSubscribe("consumer", next)
	f.calls = nil
	for _, revision := range []string{first.Subscription.Revision, model.EventShareAbsent} {
		next.IfRevision = revision
		_, err := f.subscribe("consumer", next)
		failedRule(t, err, model.OutcomeNotAccepted, EventRuleChanged)
		if !eventConflict(err) || len(writesAfter(f.calls, "")) != 0 {
			t.Fatal(err, f.calls)
		}
	}
	// Nothing can be made conditional on a node without revisions.
	f.subscriptions[eventConsumerID][0].Revision = ""
	if _, err := f.subscribe("consumer", testSubscription("rule", "vpn.up")); err == nil || !strings.Contains(err.Error(), "upgrade") {
		t.Fatal(err)
	}
	if _, err := f.events().Unsubscribe(t.Context(), "consumer", "rule"); err == nil || len(f.subscriptions[eventConsumerID]) != 1 {
		t.Fatal(err)
	}
}

func TestEventManagedShareIDsAreReserved(t *testing.T) {
	if id := EventShareID(eventConsumerID, "rule"); !model.ValidEventID(id) || len(id) != 28 || id == EventShareID(eventOtherID, "rule") || id == EventShareID(eventConsumerID, "rule2") {
		t.Fatal(id)
	}
	f := newEventFleet(t)
	share := model.EventShare{ID: "sub-mine", Types: []string{"a"}, Readers: []string{"consumer"}}
	if _, err := f.events().Share(t.Context(), eventSourceID, share); err == nil || !eventRefused(err) || len(f.calls) != 0 {
		t.Fatal("reserved ID accepted", err)
	}
	share.ID = "mine"
	if stored, err := f.events().Share(t.Context(), eventSourceID, share); err != nil || !slices.Equal(stored.Readers, []string{eventConsumerID}) {
		t.Fatal(stored, err)
	}
	// Listing and removing managed shares stays possible.
	f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
	if shares, err := f.events().Shares(t.Context(), eventSourceID); err != nil || len(shares) != 2 {
		t.Fatal(shares, err)
	}
	f.shares[eventSourceID] = f.shares[eventSourceID][:1]
	if removed, err := f.events().Unshare(t.Context(), eventSourceID, "mine"); err != nil || !removed.Removed {
		t.Fatal(removed, err)
	}
}

func TestEventEmitKeepsOneIDPerRequest(t *testing.T) {
	var sent []model.EventEmitRequest
	var failure error
	e := Events{call: func(_ context.Context, _, _ string, params, result any) error {
		sent = append(sent, params.(model.EventEmitRequest))
		if failure != nil {
			return failure
		}
		*result.(*model.Event) = model.Event{ID: sent[0].ID}
		return nil
	}}
	if event, err := e.Emit(t.Context(), "n", model.EventEmitRequest{Type: "a.b", Data: json.RawMessage(`{ "b":1, "a":2 }`)}); err != nil || !model.ValidEventID(event.ID) || string(sent[0].Data) != `{"a":2,"b":1}` {
		t.Fatal(event, err, sent)
	}
	failure = model.OperationError(errors.New("connection lost"), "unknown")
	if _, err := e.Emit(t.Context(), "n", model.EventEmitRequest{Type: "a.b"}); err == nil || len(sent) != 2 || !strings.Contains(err.Error(), sent[1].ID) || !strings.Contains(err.Error(), "only recognized while") {
		t.Fatal("an uncertain result does not name its ID, or was sent again", err, len(sent))
	}
	failure = &model.RPCError{Code: model.EventRateLimited, Outcome: model.OutcomeNotAccepted, Message: "too fast"}
	if _, err := e.Emit(t.Context(), "n", model.EventEmitRequest{Type: "a.b"}); !errors.Is(err, failure) || err.Error() != "too fast" {
		t.Fatal("refusal was rewritten", err)
	}
	for _, q := range []model.EventEmitRequest{{Type: "control.x"}, {Type: "A"}, {Type: "a", ID: "no spaces"}, {Type: "a", Data: json.RawMessage(`[]`)}} {
		if _, err := e.Emit(t.Context(), "n", q); err == nil || !eventRefused(err) || len(sent) != 3 {
			t.Fatal("invalid event was sent", q, err)
		}
	}
}

func TestEventCursorRoundTrip(t *testing.T) {
	positions := eventPositions{since: time.UnixMilli(1_790_000_000_123), nodes: map[string]model.EventCursor{
		eventSourceID: {Epoch: "0123456789abcdef", Seq: 1 << 62}, eventConsumerID: {Epoch: strings.Repeat("E", 64)},
	}}
	cursor := positions.encode()
	decoded, err := decodeEventPositions(cursor)
	if err != nil || !decoded.since.Equal(positions.since) || !reflect.DeepEqual(decoded.nodes, positions.nodes) || decoded.encode() != cursor {
		t.Fatal(decoded, err)
	}
	for n := range len(cursor) {
		if damaged, err := decodeEventPositions(cursor[:n]); err == nil {
			t.Fatal("truncated cursor accepted", n, damaged)
		}
	}
	for _, bad := range []string{"", "c1.", "c2" + cursor[2:], cursor + "A", cursor + "=", "epoch:4", eventCursorPrefix + strings.Repeat("A", MaxFollowCursorBytes)} {
		if _, err := decodeEventPositions(bad); !errors.Is(err, ErrEventCursor) {
			t.Fatalf("%.40q accepted: %v", bad, err)
		}
	}
	ahead := eventPositions{since: time.Now().Add(maxEventCursorSkew + time.Minute)}
	if ValidEventCursor(ahead.encode()) {
		t.Fatal("cursor from the far future accepted")
	}
	if ahead.since = time.Now().Add(time.Minute); !ValidEventCursor(ahead.encode()) {
		t.Fatal("cursor of a slightly different clock refused")
	}
	full := eventPositions{since: time.Now(), nodes: map[string]model.EventCursor{}}
	for i := range MaxFollowedEventNodes {
		full.nodes[fmt.Sprintf("%064x", i)] = model.EventCursor{Epoch: strings.Repeat("e", 64), Seq: ^uint64(0)}
	}
	if cursor := full.encode(); len(cursor) > MaxFollowCursorBytes {
		t.Fatal("longest cursor", len(cursor))
	} else if decoded, err := decodeEventPositions(cursor); err != nil || len(decoded.nodes) != MaxFollowedEventNodes {
		t.Fatal(err)
	}
}

func FuzzEventCursor(f *testing.F) {
	f.Add(eventPositions{since: time.UnixMilli(1), nodes: map[string]model.EventCursor{eventSourceID: {Epoch: "e", Seq: 3}}}.encode())
	f.Fuzz(func(t *testing.T, cursor string) {
		positions, err := decodeEventPositions(cursor)
		if err != nil {
			return
		}
		again, err := decodeEventPositions(positions.encode())
		if err != nil || !reflect.DeepEqual(again, positions) {
			t.Fatal(positions, again, err)
		}
	})
}

func TestEventPageRefusesWhatWouldCorruptPositions(t *testing.T) {
	event := func(seq uint64) model.Event {
		return model.Event{Seq: seq, ID: "e", Type: "a", Time: time.Unix(1, 0), Source: eventSourceID, Origin: "api"}
	}
	position := model.EventCursor{Epoch: "e", Seq: 4}
	good := model.EventReadResult{Events: []model.Event{event(5), event(7)}, Cursor: "e:8", Epoch: "e", Head: 8, Now: time.Unix(1, 0)}
	request := model.EventReadRequest{Cursor: position.String(), Types: []string{"a", "b.*"}, Limit: 2}
	if err := checkEventPage(eventSourceID, position, request, good); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*model.EventReadResult){
		"more waiting":          func(r *model.EventReadResult) { r.HasMore, r.Head = true, 9 },
		"without a clock":       func(r *model.EventReadResult) { r.Now = time.Time{} },
		"clock set back":        func(r *model.EventReadResult) { r.Now = time.Unix(1, 0).AddDate(-1, 0, 0) },
		"older events are gone": func(r *model.EventReadResult) { r.Truncated = true },
		"log replaced":          func(r *model.EventReadResult) { r.Truncated, r.Epoch, r.Cursor = true, "f", "f:8" },
		"older copy of the log": func(r *model.EventReadResult) {
			r.Truncated, r.Head, r.Cursor = true, 3, "e:3"
			r.Events[0].Seq, r.Events[1].Seq = 1, 3
		},
	} {
		page := good
		page.Events = slices.Clone(good.Events)
		change(&page)
		if err := checkEventPage(eventSourceID, position, request, page); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string]func(*model.EventReadResult){
		"cursor":          func(r *model.EventReadResult) { r.Cursor = "x" },
		"cursor epoch":    func(r *model.EventReadResult) { r.Cursor = "f:8" },
		"backwards":       func(r *model.EventReadResult) { r.Events, r.Cursor = nil, "e:3" },
		"new epoch":       func(r *model.EventReadResult) { r.Cursor, r.Epoch = "f:8", "f" },
		"repeated event":  func(r *model.EventReadResult) { r.Events[0].Seq = 4 },
		"order":           func(r *model.EventReadResult) { r.Events[0].Seq = 7 },
		"beyond cursor":   func(r *model.EventReadResult) { r.Cursor = "e:6" },
		"another machine": func(r *model.EventReadResult) { r.Events[1].Source = eventOtherID },
		"too many":        func(r *model.EventReadResult) { r.Events = append(r.Events, event(8)) },
		"unasked type":    func(r *model.EventReadResult) { r.Events[1].Type = "b" },
		"beyond head":     func(r *model.EventReadResult) { r.Head = 7 },
		"short of head":   func(r *model.EventReadResult) { r.Head = 9 },
		"more at head":    func(r *model.EventReadResult) { r.HasMore = true },
		"false rewind":    func(r *model.EventReadResult) { r.Truncated, r.Events[0].Seq = true, 2 },
		"silent rewind":   func(r *model.EventReadResult) { r.Events, r.Head, r.Cursor = nil, 3, "e:3" },
		"no progress":     func(r *model.EventReadResult) { r.Events, r.HasMore = nil, true },
	} {
		bad := good
		bad.Events = slices.Clone(good.Events)
		change(&bad)
		if checkEventPage(eventSourceID, position, request, bad) == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
