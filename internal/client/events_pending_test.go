package client

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/koltyakov/control/internal/model"
)

var errStepPending = &model.RPCError{Code: model.EventStepPending, Outcome: "unknown", Cause: model.ErrReplied,
	Message: `event subscription "rule" is in effect, but a task that an earlier definition was starting has not settled yet and may still appear`}

// plain checks that text says both that a change is in effect and what is open.
func plain(t *testing.T, text string) {
	t.Helper()
	if !strings.Contains(text, "the change is in effect") || !strings.Contains(text, "had not settled when the node answered") {
		t.Errorf("does not tell what is known: %s", text)
	}
}

// A node can give up waiting for an earlier step after a change took effect. That
// is no reason to undo, repeat or stop anything.
func TestEventSubscribeGoesOnWhileAStepIsPending(t *testing.T) {
	share := func(source, state string) EventShareReport {
		return EventShareReport{Source: source, ID: ruleShare, State: state}
	}
	for name, test := range map[string]struct {
		former, source, typ, state string
		shares                     []EventShareReport
		after                      []string // Requests after the subscription was sent.
	}{
		"new":     {"", eventSourceID, "new", EventRuleCreated, []EventShareReport{share(eventSourceID, EventShareCreated)}, []string{model.EventsSubscriptions}},
		"replace": {"old", eventSourceID, "new", EventRuleReplaced, []EventShareReport{share(eventSourceID, EventShareUpdated)}, []string{model.EventsSubscriptions, model.EventsShare}},
		"repeat":  {"new", eventSourceID, "new", EventRuleReplaced, []EventShareReport{share(eventSourceID, EventShareRewritten)}, []string{model.EventsSubscriptions}},
		"move": {"old", eventOtherID, "new", EventRuleReplaced, []EventShareReport{share(eventOtherID, EventShareCreated), share(eventSourceID, EventShareRemoved)},
			[]string{model.EventsSubscriptions, model.EventsUnshare}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEventFleet(t)
			if test.former != "" {
				f.mustSubscribe("consumer", testSubscription("rule", test.former))
			}
			f.calls = nil
			f.fail = failMethod(model.EventsSubscribe, true, errStepPending)
			s := testSubscription("rule", test.typ)
			s.Source = test.source
			report, err := f.subscribe("consumer", s)
			if err != nil || report.Incomplete() || report.State != test.state || !reflect.DeepEqual(seen(report.Shares), test.shares) {
				t.Fatal(report, err)
			}
			plain(t, report.Note)
			plain(t, report.String())
			stored := f.subscriptions[eventConsumerID][0]
			if report.Subscription == nil || report.Subscription.Revision != stored.Revision || report.Subscription.Source != test.source || !slices.Equal(stored.Types, []string{test.typ}) {
				t.Fatal("not what is stored", report.Subscription, stored)
			}
			if i := slices.Index(f.calls, model.EventsSubscribe); !slices.Equal(f.calls[i+1:], test.after) {
				t.Fatal("went on with", f.calls[i+1:], "want", test.after)
			}
			if used := f.share(test.source, ruleShare); used == nil || !slices.Equal(used.Types, []string{test.typ}) || test.source != eventSourceID && f.share(eventSourceID, ruleShare) != nil {
				t.Fatal("shares", f.shares)
			}
		})
	}
	// The node answers because the request's time is over.
	t.Run("caller gone", func(t *testing.T) {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "old"))
		ctx, cancel := context.WithCancel(t.Context())
		e := f.events()
		call := e.call
		e.call = func(ctx context.Context, target, method string, params, result any) error {
			if method == model.EventsSubscribe {
				cancel()
			} else if ctx.Err() != nil {
				return ctx.Err()
			}
			return call(ctx, target, method, params, result)
		}
		f.fail = failMethod(model.EventsSubscribe, true, errStepPending)
		s := testSubscription("rule", "new")
		s.Source = "other"
		if report, err := e.Subscribe(ctx, EventSubscribeRequest{Node: "consumer", Subscription: s}); err != nil || report.Incomplete() || f.share(eventSourceID, ruleShare) != nil {
			t.Fatal(report, err)
		}
	})
}

// Without the stored record, the rule is in effect and nothing else is known. The
// request then stops, and takes back nothing that the rule needs.
func TestEventSubscribeStopsWhenAPendingChangeCannotBeConfirmed(t *testing.T) {
	for name, test := range map[string]struct {
		read  func(f *eventFleet) (any, error) // The answer to the second listing.
		state string
		code  string
	}{
		"offline":    {func(*eventFleet) (any, error) { return nil, errors.New("node is offline") }, EventRuleReplaced, model.EventStepPending},
		"unreadable": {func(*eventFleet) (any, error) { return json.RawMessage(`{}`), nil }, EventRuleReplaced, EventReplyInvalid},
		"no revision": {func(f *eventFleet) (any, error) {
			s := f.subscriptions[eventConsumerID][0]
			s.Revision = ""
			return []model.EventSubscription{s}, nil
		}, EventRuleReplaced, EventReplyInvalid},
		"former revision": {func(f *eventFleet) (any, error) {
			s := f.subscriptions[eventConsumerID][0]
			s.Revision = "s2"
			return []model.EventSubscription{s}, nil
		}, EventRuleChanged, model.EventSubscriptionChanged},
		"another definition": {func(f *eventFleet) (any, error) {
			s := f.subscriptions[eventConsumerID][0]
			s.MaxPerHour = 1
			return []model.EventSubscription{s}, nil
		}, EventRuleChanged, model.EventSubscriptionChanged},
		"removed": {func(*eventFleet) (any, error) { return []model.EventSubscription{}, nil }, EventRuleChanged, model.EventSubscriptionChanged},
	} {
		for _, source := range []string{eventSourceID, eventOtherID} {
			t.Run(name+" "+source[:1], func(t *testing.T) {
				f := newEventFleet(t)
				if former := f.mustSubscribe("consumer", testSubscription("rule", "old")); former.Subscription.Revision != "s2" {
					t.Fatal(former.Subscription.Revision)
				}
				f.calls = nil
				sent := false
				e := f.events()
				call := e.call
				e.call = func(ctx context.Context, target, method string, params, result any) error {
					if method != model.EventsSubscriptions || !sent {
						sent = sent || method == model.EventsSubscribe
						return call(ctx, target, method, params, result)
					}
					f.calls = append(f.calls, method)
					value, err := test.read(f)
					if err != nil {
						return err
					}
					return json.Unmarshal(model.JSON(value), result)
				}
				f.fail = failMethod(model.EventsSubscribe, true, errStepPending)
				s := testSubscription("rule", "new")
				s.Source = source
				_, err := e.Subscribe(t.Context(), EventSubscribeRequest{Node: "consumer", Subscription: s})
				var failed *EventSubscriptionError
				var rpc *model.RPCError
				if !errors.As(err, &failed) || !errors.As(err, &rpc) || rpc.Outcome != "unknown" || rpc.Code != test.code || failed.Report.State != test.state {
					t.Fatal(err)
				}
				if test.state == EventRuleChanged {
					if failed.Report.LastState != EventRuleReplaced || !strings.Contains(err.Error(), "took effect") || !strings.Contains(failed.Report.Note, "had not settled") {
						t.Fatal(err)
					}
				} else {
					plain(t, err.Error())
					plain(t, failed.Report.Note)
				}
				if strings.Contains(err.Error(), "refused") || strings.Contains(err.Error(), "not accepted") {
					t.Error("reads as a refusal", err)
				}
				if len(writesAfter(f.calls, model.EventsSubscribe)) != 0 || f.share(source, ruleShare) == nil || f.share(eventSourceID, ruleShare) == nil {
					t.Fatal("went on", f.calls, f.shares)
				}
				// Both the share that is too wide and the one that is left are named.
				if last := failed.Report.Shares[len(failed.Report.Shares)-1]; last.Source != eventSourceID || last.Detail == "" {
					t.Error(failed.Report.Shares)
				}
				if first := failed.Report.Shares[0]; source == eventOtherID && test.state != EventRuleChanged && (first.State != EventShareCreated || first.Detail != "") {
					t.Error("the share that the rule uses is reported as left", first)
				}
			})
		}
	}
}

func TestEventUnsubscribeGoesOnWhileAStepIsPending(t *testing.T) {
	f := newEventFleet(t)
	f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
	f.calls = nil
	f.fail = failMethod(model.EventsUnsubscribe, true, errStepPending)
	report, err := f.events().Unsubscribe(t.Context(), "consumer", "rule")
	if err != nil || report.Incomplete() || report.State != EventRuleRemoved || !reflect.DeepEqual(seen(report.Shares), []EventShareReport{{Source: eventSourceID, ID: ruleShare, State: EventShareRemoved}}) {
		t.Fatal(report, err)
	}
	plain(t, report.Note)
	if !slices.Equal(f.calls, []string{model.EventsSubscriptions, model.EventsShares, model.EventsUnsubscribe, model.EventsUnshare}) || f.share(eventSourceID, ruleShare) != nil {
		t.Fatal(f.calls, f.shares)
	}
	// What goes wrong later does not hide it.
	f = newEventFleet(t)
	f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
	f.fail = func(_, method string) (bool, error) {
		switch method {
		case model.EventsUnsubscribe:
			return true, errStepPending
		case model.EventsUnshare:
			return false, &model.RPCError{Code: model.EventShareConflict, Outcome: model.OutcomeNotAccepted, Message: "the share changed"}
		}
		return false, nil
	}
	_, err = f.events().Unsubscribe(t.Context(), "consumer", "rule")
	failedRule(t, err, "unknown", EventRuleRemoved, EventShareReport{Source: eventSourceID, ID: ruleShare, State: EventShareChanged})
	plain(t, err.Error())
}

func TestEventPauseWhileAStepIsPending(t *testing.T) {
	for _, disabled := range []bool{true, false} {
		f := newEventFleet(t)
		f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
		f.monitors[eventConsumerID] = &model.EventMonitor{ID: "rule"}
		for method, pause := range map[string]func() (EventPauseResult, error){
			model.EventsPause: func() (EventPauseResult, error) {
				return f.events().Pause(t.Context(), eventConsumerID, "rule", disabled)
			},
			model.MonitorsPause: func() (EventPauseResult, error) {
				return f.events().PauseMonitor(t.Context(), eventConsumerID, "rule", disabled)
			},
		} {
			f.calls, f.fail = nil, failMethod(method, true, errStepPending)
			result, err := pause()
			if err != nil || result.ID != "rule" || result.Disabled != disabled || !slices.Equal(f.calls, []string{method}) {
				t.Fatal(method, result, err, f.calls)
			}
			plain(t, result.Note)
			f.fail = failMethod(method, false, errEventRefused)
			if result, err := pause(); !eventRefused(err) || result != (EventPauseResult{}) {
				t.Fatal("a refusal", result, err)
			}
		}
	}
}

func TestEventMonitorWhileAStepIsPending(t *testing.T) {
	monitor := model.EventMonitor{ID: "m", Type: "vpn.up", Probe: model.EventAction{Capability: "exec.run", Args: json.RawMessage(`{"command":"true"}`)}}
	f := newEventFleet(t)
	f.fail = failMethod(model.MonitorsSet, true, errStepPending)
	for _, interval := range []int{0, 30} { // Created, then replaced.
		f.calls, monitor.IntervalSeconds = nil, interval
		result, err := f.events().SetMonitor(t.Context(), eventConsumerID, monitor)
		if err != nil || !reflect.DeepEqual(result.EventMonitor, *f.monitors[eventConsumerID]) || result.Owner != "owner" || !slices.Equal(f.calls, []string{model.MonitorsSet, model.MonitorsList}) {
			t.Fatal(result, err, f.calls)
		}
		plain(t, result.Note)
	}
	for name, test := range map[string]struct {
		reply any
		code  string
	}{
		"offline": {nil, model.EventStepPending}, "unreadable": {json.RawMessage(`{}`), EventReplyInvalid}, "removed": {[]model.EventMonitorEntry{}, model.EventStepPending},
		"another": {[]model.EventMonitorEntry{{EventMonitor: model.EventMonitor{ID: "m", Type: "vpn.down", Probe: monitor.Probe}}}, model.EventStepPending},
	} {
		f.reply = func(_, method string, value any) any {
			if method == model.MonitorsList {
				return test.reply
			}
			return value
		}
		f.fail = func(_, method string) (bool, error) {
			if method == model.MonitorsList && test.reply == nil {
				return false, errors.New("node is offline")
			}
			return true, map[string]error{model.MonitorsSet: errStepPending}[method]
		}
		_, err := f.events().SetMonitor(t.Context(), eventConsumerID, monitor)
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != test.code || rpc.Outcome != "unknown" || strings.Contains(err.Error(), "may exist") {
			t.Fatal(name, err)
		}
		plain(t, err.Error())
	}
	f.reply, f.calls = nil, nil
	f.fail = failMethod(model.MonitorsRemove, true, errStepPending)
	removed, err := f.events().RemoveMonitor(t.Context(), eventConsumerID, "m")
	if err != nil || !removed.Removed || f.monitors[eventConsumerID] != nil || !slices.Equal(f.calls, []string{model.MonitorsRemove}) {
		t.Fatal(removed, err, f.calls)
	}
	plain(t, removed.Note)
}

func TestMCPEventToolsTellAboutAPendingStep(t *testing.T) {
	f := newEventFleet(t)
	f.fail = func(_, method string) (bool, error) {
		if slices.Contains([]string{model.EventsSubscribe, model.EventsUnsubscribe, model.MonitorsSet, model.MonitorsRemove}, method) {
			return true, errStepPending
		}
		return false, nil
	}
	for _, call := range []struct{ tool, arguments string }{
		{"control_event_subscribe", `{"node":"consumer","subscription":{"id":"rule","source":"source","types":["x"],"action":{"capability":"exec.run"}}}`},
		{"control_event_unsubscribe", `{"node":"consumer","id":"rule"}`},
		{"control_monitor_set", `{"node":"consumer","monitor":{"id":"m","type":"x","probe":{"capability":"exec.run"}}}`},
		{"control_monitor_remove", `{"node":"consumer","id":"m"}`},
	} {
		i := slices.IndexFunc(eventTools, func(tool eventTool) bool { return tool.name == call.tool })
		value, err := eventTools[i].call(t.Context(), f.events(), json.RawMessage(call.arguments))
		if err != nil {
			t.Fatal(call.tool, err)
		}
		plain(t, string(model.JSON(value)))
	}
}

func TestMCPEventToolErrorsTellAboutAPendingStep(t *testing.T) {
	f, sent := newEventFleet(t), false
	f.fail = func(_, method string) (bool, error) {
		switch {
		case method == model.EventsSubscribe:
			sent = true
			return true, errStepPending
		case method == model.EventsSubscriptions && sent:
			return false, errors.New("node is offline")
		}
		return false, nil
	}
	_, err := f.subscribe("consumer", testSubscription("rule", "x"))
	result := toolError(err)
	var payload struct {
		Code, Outcome, Message string
		Result                 EventSubscriptionReport
	}
	if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &payload); err != nil || payload.Code != model.EventStepPending || payload.Outcome != "unknown" || payload.Result.State != EventRuleCreated {
		t.Fatal(payload, err)
	}
	plain(t, payload.Message)
	plain(t, payload.Result.Note)
}
