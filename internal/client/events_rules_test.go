package client

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
)

// requireEventMethods skips a test of a node feature that this build does not
// have, as seen by every client: from the node's description.
func requireEventMethods(t *testing.T, cluster *eventCluster, name string, methods ...string) {
	t.Helper()
	var description struct {
		Events struct {
			Methods []string `json:"methods"`
		} `json:"events"`
	}
	if err := cluster.c.Call(cluster.ctx, name, "node.describe", map[string]any{}, &description); err != nil {
		t.Fatal(err)
	}
	for _, method := range methods {
		if !slices.Contains(description.Events.Methods, method) {
			t.Skipf("this node does not implement %s yet", method)
		}
	}
}

// requireShareRevisions skips a test that depends on the node enforcing
// ifRevision. A node that does returns a revision for every share.
func requireShareRevisions(t *testing.T, cluster *eventCluster, name string) {
	t.Helper()
	share, err := cluster.c.Events().Share(cluster.ctx, name, model.EventShare{ID: "revision-probe", Types: []string{"probe"}, Fleet: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cluster.c.Events().Unshare(cluster.ctx, name, share.ID); err != nil {
		t.Fatal(err)
	}
	if share.Revision == "" {
		t.Skip("this node does not enforce ifRevision on shares yet")
	}
}

// requireSubscriptionRevisions skips a test that depends on the node enforcing
// ifRevision on subscriptions.
func requireSubscriptionRevisions(t *testing.T, cluster *eventCluster, name string) {
	t.Helper()
	probe := model.EventSubscription{ID: "revision-probe", Source: cluster.workers[name].Identity.ID, Types: []string{"probe"}, Action: model.EventAction{Capability: "test.owner"}}
	params, err := eventRuleParams(probe)
	if err != nil {
		t.Fatal(err)
	}
	var stored model.EventSubscription
	if err := cluster.c.Call(cluster.ctx, name, model.EventsSubscribe, params, &stored); err != nil {
		t.Fatal(err)
	}
	if err := cluster.c.Call(cluster.ctx, name, model.EventsUnsubscribe, model.EventUnsubscribeRequest{ID: probe.ID}, nil); err != nil {
		t.Fatal(err)
	}
	if stored.Revision == "" {
		t.Skip("this node does not enforce ifRevision on subscriptions yet")
	}
}

func TestEventSubscriptionPreconditionsOnNode(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "consumer")
	if err := cluster.workers["consumer"].Register(ownerProvider{}); err != nil {
		t.Fatal(err)
	}
	requireSubscriptionRevisions(t, cluster, "consumer")
	subscribe := func(revision, typ string) (model.EventSubscription, error) {
		t.Helper()
		params, err := eventRuleParams(model.EventSubscription{ID: "rule", Source: cluster.workers["consumer"].Identity.ID, Types: []string{typ}, Action: model.EventAction{Capability: "test.owner"}, IfRevision: revision})
		if err != nil {
			t.Fatal(err)
		}
		var stored model.EventSubscription
		return stored, cluster.c.Call(cluster.ctx, "consumer", model.EventsSubscribe, params, &stored)
	}
	unsubscribe := func(revision string) (EventRemoval, error) {
		var removed EventRemoval
		return removed, cluster.c.Call(cluster.ctx, "consumer", model.EventsUnsubscribe, model.EventUnsubscribeRequest{ID: "rule", IfRevision: revision}, &removed)
	}
	conflict := func(err error) {
		t.Helper()
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != model.EventSubscriptionChanged || rpc.Outcome != model.OutcomeNotAccepted {
			t.Fatal("unmet precondition", err)
		}
	}
	first, err := subscribe(model.EventShareAbsent, "a")
	if err != nil || first.Revision == "" || first.IfRevision != "" {
		t.Fatal(first, err)
	}
	_, err = subscribe(model.EventShareAbsent, "b")
	conflict(err)
	second, err := subscribe(first.Revision, "b")
	if err != nil || second.Revision == first.Revision {
		t.Fatal(second, err)
	}
	_, err = subscribe(first.Revision, "c")
	conflict(err)
	_, err = unsubscribe(first.Revision)
	conflict(err)
	// Pausing is not a change of the definition.
	if _, err := cluster.c.Events().Pause(cluster.ctx, "consumer", "rule", true); err != nil {
		t.Fatal(err)
	}
	entry, _, err := cluster.c.Events().subscription(cluster.ctx, "consumer", "rule")
	if err != nil || entry.Revision != second.Revision || entry.IfRevision != "" || !slices.Equal(entry.Types, []string{"b"}) {
		t.Fatal(entry, err)
	}
	for _, want := range []bool{true, false} {
		if removed, err := unsubscribe(second.Revision); err != nil || removed.Removed != want {
			t.Fatal(removed, err)
		}
	}
}

// A node answers with the form it stores. However a definition is written, that
// has to count as the one sent.
func TestEventSubscriptionReplyConfirmsAnyFormOnNodes(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "consumer", "a", "b")
	if err := cluster.workers["consumer"].Register(ownerProvider{}); err != nil {
		t.Fatal(err)
	}
	requireSubscriptionRevisions(t, cluster, "consumer")
	expires := time.Now().Add(time.Hour).In(time.FixedZone("", 5400))
	args := json.RawMessage(`{ "z": 1.50, "a": ["<&>", "\u00e9\u2028", null],
		"n": 12345678901234567890, "e": 1E2, "o": {"y": {}, "b": false} }`)
	for name, change := range map[string]func(*model.EventSubscription){
		"minimal": func(*model.EventSubscription) {},
		"unordered": func(s *model.EventSubscription) {
			s.Types = []string{"x.y", "a.*", "x.y"}
			s.Match = map[string]any{"z": 2, "f": 1.5, "j": json.Number("1e2"), "ok": true, "text": "<&>"}
			s.Action.Args, s.Expires = args, &expires
		},
		"limits": func(s *model.EventSubscription) {
			s.Action.TimeoutSeconds, s.MaxAgeSeconds, s.CooldownSeconds, s.MaxPerHour, s.Disabled = 7, 8, 9, 10, true
		},
		"defaults written out": func(s *model.EventSubscription) {
			s.Action.TimeoutSeconds, s.MaxAgeSeconds, s.MaxPerHour = model.DefaultEventActionTimeoutSeconds, model.DefaultEventMaxAgeSeconds, model.DefaultEventMaxPerHour
		},
		"empty values": func(s *model.EventSubscription) {
			s.Match, s.Action.Args = map[string]any{}, json.RawMessage(`{}`)
		},
		"null args": func(s *model.EventSubscription) { s.Action.Args = json.RawMessage(`null`) },
	} {
		// Created, moved and repeated.
		for _, source := range []string{"a", "b", "b"} {
			s := model.EventSubscription{ID: "rule", Source: source, Types: []string{"x"}, Action: model.EventAction{Capability: "test.owner"}}
			change(&s)
			report, err := cluster.c.Events().Subscribe(cluster.ctx, EventSubscribeRequest{Node: "consumer", Subscription: s})
			if err != nil || report.Incomplete() {
				t.Errorf("%s from %s: %v %v", name, source, report, err)
			}
		}
	}
}

// Two orchestrators move one subscription between real nodes.
func TestEventSubscriptionMovedTwiceOnNodes(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "consumer", "a", "b", "c")
	if err := cluster.workers["consumer"].Register(ownerProvider{}); err != nil {
		t.Fatal(err)
	}
	requireShareRevisions(t, cluster, "a")
	requireSubscriptionRevisions(t, cluster, "consumer")
	e := cluster.c.Events()
	move := func(e Events, source string) (EventSubscriptionReport, error) {
		return e.Subscribe(cluster.ctx, EventSubscribeRequest{Node: "consumer", Subscription: model.EventSubscription{ID: "rule", Source: source, Types: []string{"x"}, Action: model.EventAction{Capability: "test.owner"}}})
	}
	if _, err := move(e, "a"); err != nil {
		t.Fatal(err)
	}
	var after []string
	raced := false
	slow := e
	slow.call = func(ctx context.Context, target, method string, params, result any) error {
		if method == model.EventsSubscribe && !raced {
			raced = true
			if report, err := move(e, "c"); err != nil || report.Incomplete() {
				t.Error(report, err)
			}
		} else if raced {
			after = append(after, method)
		}
		return e.call(ctx, target, method, params, result)
	}
	report, err := move(slow, "b")
	if !eventConflict(err) || report.State != EventRuleChanged || report.Shares[0].State != EventShareCreated || report.Shares[0].Detail == "" || len(after) != 0 {
		t.Fatal(report, err, after)
	}
	for node, want := range map[string]int{"a": 0, "b": 1, "c": 1} {
		if shares, err := e.Shares(cluster.ctx, node); err != nil || len(shares) != want {
			t.Fatal(node, shares, err)
		}
	}
	if report, err := move(e, "b"); err != nil || report.Incomplete() {
		t.Fatal(report, err)
	}
	if removed, err := e.Unsubscribe(cluster.ctx, "consumer", "rule"); err != nil || removed.Incomplete() {
		t.Fatal(removed, err)
	}
	for _, node := range []string{"a", "b", "c"} {
		if shares, err := e.Shares(cluster.ctx, node); err != nil || len(shares) != 0 {
			t.Fatal("orphaned share on", node, shares, err)
		}
	}
}

// One process moves a rule from a to b. Before it cleans up a, another process
// with the same key moves the rule back. The share it finds on a already has the
// right content and key, so only its new revision protects it from the cleanup.
func TestEventSubscriptionMovedBackDuringCleanupOnNodes(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "consumer", "a", "b")
	if err := cluster.workers["consumer"].Register(ownerProvider{}); err != nil {
		t.Fatal(err)
	}
	e := cluster.c.Events()
	a, b, consumer := cluster.workers["a"].Identity.ID, cluster.workers["b"].Identity.ID, cluster.workers["consumer"].Identity.ID
	shareID := EventShareID(consumer, "rule")
	move := func(e Events, source string) (EventSubscriptionReport, error) {
		return e.Subscribe(cluster.ctx, EventSubscribeRequest{Node: "consumer", Subscription: model.EventSubscription{ID: "rule", Source: source, Types: []string{"x"}, Action: model.EventAction{Capability: "test.owner"}}})
	}
	if _, err := move(e, "a"); err != nil {
		t.Fatal(err)
	}
	var winner EventSubscriptionReport
	var after []string
	raced := false
	slow := e
	slow.call = func(ctx context.Context, target, method string, params, result any) error {
		if raced {
			after = append(after, method)
		} else if method == model.EventsUnshare {
			raced = true
			var err error
			if winner, err = move(e, "a"); err != nil {
				t.Error("move back", err)
			}
		}
		return e.call(ctx, target, method, params, result)
	}
	_, err := move(slow, "b")
	if !raced {
		t.Fatal("the first process had nothing to clean up", err)
	}

	// The second process has everything it needs, and took back what it did not.
	if winner.State != EventRuleReplaced || winner.Incomplete() ||
		!slices.Equal(seen(winner.Shares), []EventShareReport{{Source: a, ID: shareID, State: EventShareRewritten}, {Source: b, ID: shareID, State: EventShareRemoved}}) {
		t.Fatal("winner", winner)
	}
	entry, _, entryErr := e.subscription(cluster.ctx, "consumer", "rule")
	if entryErr != nil || entry == nil || entry.Source != a || entry.Share != shareID || entry.Revision != winner.Subscription.Revision {
		t.Fatal("subscription", entry, entryErr)
	}
	for node, want := range map[string]int{"a": 1, "b": 0} {
		if shares, err := e.Shares(cluster.ctx, node); err != nil || len(shares) != want {
			t.Fatalf("shares on %s: %+v, want %d, %v", node, shares, want, err)
		}
	}

	// The first one stopped at the conflict. Its rule was stored, and it names
	// the share it did not remove.
	var failed *EventSubscriptionError
	var rpc *model.RPCError
	if !errors.As(err, &failed) || !errors.As(err, &rpc) || rpc.Code != model.EventShareConflict || rpc.Outcome != "unknown" || len(after) != 0 {
		t.Fatal("loser", err, after)
	}
	report := failed.Report
	if report.State != EventRuleReplaced || report.Observed != eventSeenAnswered || report.Subscription == nil || report.Subscription.Source != b || len(report.Shares) != 2 {
		t.Fatalf("loser's rule %+v", report)
	}
	created, left := report.Shares[0], report.Shares[1]
	if created.Source != b || created.ID != shareID || created.State != EventShareCreated || created.Observed != eventSeenPrepared {
		t.Fatalf("loser's share on b %+v", created)
	}
	if left.Source != a || left.ID != shareID || left.State != EventShareChanged || left.LastState != EventShareKept || left.Observed != eventSeenBefore ||
		!strings.Contains(left.Detail, "control event unshare "+a+" "+shareID) || !strings.Contains(err.Error(), left.Detail) {
		t.Fatalf("loser's share on a %+v", left)
	}

	// The rule works where it is now.
	cluster.emit(t, "a", "x", 1)
	waitFor(t, func() bool {
		entry, _, err := e.subscription(cluster.ctx, "consumer", "rule")
		return err == nil && entry != nil && entry.State.Fired == 1
	})
}

// The client relies on exactly these answers.
func TestEventSharePreconditionsOnNode(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "source", "consumer")
	requireShareRevisions(t, cluster, "source")
	e := cluster.c.Events()
	consumer := cluster.workers["consumer"].Identity.ID
	share := model.EventShare{ID: EventShareID(consumer, "rule"), Types: []string{"a"}, Readers: []string{consumer}, IfRevision: model.EventShareAbsent}
	conflict := func(err error) {
		t.Helper()
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != model.EventShareConflict || rpc.Outcome != model.OutcomeNotAccepted {
			t.Fatal("unmet precondition", err)
		}
	}
	first, err := e.setShare(cluster.ctx, "source", share)
	if err != nil || first.Revision == "" || first.IfRevision != "" {
		t.Fatal(first, err)
	}
	_, err = e.setShare(cluster.ctx, "source", share)
	conflict(err)
	share.Types, share.IfRevision = []string{"a", "b"}, first.Revision
	second, err := e.setShare(cluster.ctx, "source", share)
	if err != nil || second.Revision == "" || second.Revision == first.Revision {
		t.Fatal(second, err)
	}
	_, err = e.setShare(cluster.ctx, "source", share)
	conflict(err)
	_, err = e.unshare(cluster.ctx, "source", model.EventUnshareRequest{ID: share.ID, IfRevision: first.Revision})
	conflict(err)
	if shares, err := e.Shares(cluster.ctx, "source"); err != nil || len(shares) != 1 || shares[0].Revision != second.Revision || shares[0].IfRevision != "" || len(shares[0].Types) != 2 {
		t.Fatal("refused changes had an effect", shares, err)
	}
	for _, want := range []bool{true, false} { // An absent share is no conflict.
		if removed, err := e.unshare(cluster.ctx, "source", model.EventUnshareRequest{ID: share.ID, IfRevision: second.Revision}); err != nil || removed.Removed != want {
			t.Fatal(removed, err)
		}
	}
	share.IfRevision = second.Revision
	_, err = e.setShare(cluster.ctx, "source", share)
	conflict(err)
}

// Replacing, moving and refusing subscriptions against real shares.
func TestEventSubscriptionSharesOnNodes(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "source", "consumer", "other")
	requireEventMethods(t, cluster, "consumer", model.EventsSubscribe, model.EventsSubscriptions, model.EventsUnsubscribe)
	requireShareRevisions(t, cluster, "source")
	for _, name := range []string{"consumer", "other"} {
		if err := cluster.workers[name].Register(ownerProvider{}); err != nil {
			t.Fatal(err)
		}
	}
	requireSubscriptionRevisions(t, cluster, "consumer")
	e := cluster.c.Events()
	shares := func(node string) map[string][]string {
		t.Helper()
		listed, err := e.Shares(cluster.ctx, node)
		if err != nil {
			t.Fatal(err)
		}
		types := map[string][]string{}
		for _, share := range listed {
			types[share.ID] = share.Types
		}
		return types
	}
	rule := func(source string, types ...string) model.EventSubscription {
		return model.EventSubscription{ID: "rule", Source: source, Types: types, Action: model.EventAction{Capability: "test.owner"}}
	}
	subscribe := func(node string, s model.EventSubscription) EventSubscriptionReport {
		t.Helper()
		report, err := e.Subscribe(cluster.ctx, EventSubscribeRequest{Node: node, Subscription: s})
		if err != nil || report.Incomplete() {
			t.Fatal(report, err)
		}
		return report
	}
	consumer, other := cluster.workers["consumer"].Identity.ID, cluster.workers["other"].Identity.ID
	mine, theirs := EventShareID(consumer, "rule"), EventShareID(other, "rule")
	subscribe("consumer", rule("source", "a"))
	subscribe("other", rule("source", "b"))
	subscribe("consumer", rule("source", "c"))
	if got := shares("source"); len(got) != 2 || !slices.Equal(got[mine], []string{"c"}) || !slices.Equal(got[theirs], []string{"b"}) {
		t.Fatal("shares of two consumers", got)
	}
	// A refused replacement leaves what the former definition needs.
	bad := rule("source", "d")
	bad.Action.Capability = "no.such"
	if _, err := e.Subscribe(cluster.ctx, EventSubscribeRequest{Node: "consumer", Subscription: bad}); err == nil || !slices.Equal(shares("source")[mine], []string{"c"}) {
		t.Fatal("refused replacement", err, shares("source"))
	}
	if report := subscribe("consumer", rule("other", "a")); len(report.Shares) != 2 || len(shares("source")) != 1 || len(shares("other")) != 1 {
		t.Fatal("moved subscription", report, shares("source"), shares("other"))
	}
	// An operator who revokes a share wins over a cleanup in progress.
	raced := e
	raced.call = func(ctx context.Context, target, method string, params, result any) error {
		if method == model.EventsUnshare {
			if _, err := e.Unshare(ctx, "source", mine); err != nil {
				t.Error(err)
			}
		}
		return e.call(ctx, target, method, params, result)
	}
	if _, err := e.Unsubscribe(cluster.ctx, "consumer", "rule"); err != nil {
		t.Fatal(err)
	}
	_, err := raced.Subscribe(cluster.ctx, EventSubscribeRequest{Node: "consumer", Subscription: bad})
	var failed *EventSubscriptionError
	if !errors.As(err, &failed) || failed.Report.State != EventRuleRefused || failed.Report.Shares[0].State != EventShareAbsent || len(shares("source")) != 1 {
		t.Fatal("cleanup after a revocation", err, shares("source"))
	}
	// Without a managed share, unsubscribing leaves manual ones alone.
	if _, err := e.Share(cluster.ctx, "source", model.EventShare{ID: "manual", Types: []string{"a"}, Readers: []string{"consumer"}}); err != nil {
		t.Fatal(err)
	}
	if report, err := e.Subscribe(cluster.ctx, EventSubscribeRequest{Node: "consumer", Subscription: rule("source", "a"), NoShare: true}); err != nil || len(report.Shares) != 0 {
		t.Fatal(report, err)
	}
	if report, err := e.Unsubscribe(cluster.ctx, "consumer", "rule"); err != nil || len(report.Shares) != 0 || shares("source")["manual"] == nil {
		t.Fatal(report, err, shares("source"))
	}
}

// The whole path with real nodes: share, subscribe, emit, run, clean up. The
// share is a manual one, which the subscription leaves alone.
func TestEventSubscriptionRunsOnAnotherNode(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "source", "consumer")
	requireEventMethods(t, cluster, "consumer", model.EventsSubscribe, model.EventsSubscriptions, model.EventsUnsubscribe, model.EventsPause)
	e := cluster.c.Events()
	if err := cluster.workers["consumer"].Register(ownerProvider{}); err != nil {
		t.Fatal(err)
	}
	requireSubscriptionRevisions(t, cluster, "consumer")
	rule := model.EventSubscription{ID: "rule", Source: "source", Types: []string{"vpn.up"}, Match: map[string]any{"n": 2}, Action: model.EventAction{Capability: "test.owner"}}
	if _, err := e.Share(cluster.ctx, "source", model.EventShare{ID: "manual", Types: []string{"vpn.*"}, Readers: []string{"consumer"}}); err != nil {
		t.Fatal(err)
	}
	created, err := e.Subscribe(cluster.ctx, EventSubscribeRequest{Node: "consumer", Subscription: rule, NoShare: true})
	if err != nil {
		t.Fatal(err)
	}
	source := cluster.workers["source"].Identity.ID
	if created.Subscription.Source != source || created.Subscription.Owner == "" || len(created.Shares) != 0 {
		t.Fatal(created)
	}
	cluster.emit(t, "source", "vpn.up", 1)
	event := cluster.emit(t, "source", "vpn.up", 2)
	var entry model.EventSubscriptionEntry
	waitFor(t, func() bool {
		entries, err := e.Subscriptions(cluster.ctx, "consumer")
		if err != nil || len(entries) != 1 {
			t.Fatal(entries, err)
		}
		entry = entries[0]
		return entry.State.Fired == 1
	})
	var page model.EventReadResult
	if page, err = e.Read(cluster.ctx, "source", model.EventReadRequest{MaxAgeSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	if want := model.EventTaskID("rule", source, page.Epoch, event.Seq); entry.State.LastTaskID != want {
		t.Fatal("task", entry.State, want)
	}
	task, err := cluster.c.Wait(cluster.ctx, "consumer", entry.State.LastTaskID)
	if err != nil || task.State != "succeeded" || task.Owner != created.Subscription.Owner {
		t.Fatal(task, err)
	}

	// The node refuses an action it cannot run with a definite outcome.
	bad := rule
	bad.ID, bad.Action.Capability = "bad", "no.such"
	_, err = e.Subscribe(cluster.ctx, EventSubscribeRequest{Node: "consumer", Subscription: bad, NoShare: true})
	var rpc *model.RPCError
	if !errors.As(err, &rpc) || rpc.Outcome != model.OutcomeNotAccepted {
		t.Fatal("subscription without a provider", err)
	}

	if paused, err := e.Pause(cluster.ctx, "consumer", "rule", true); err != nil || paused != (EventPauseResult{ID: "rule", Disabled: true}) {
		t.Fatal(paused, err)
	}
	if entries, err := e.Subscriptions(cluster.ctx, "consumer"); err != nil || !entries[0].Disabled {
		t.Fatal("pause", entries, err)
	}
	if _, err := e.Pause(cluster.ctx, "consumer", "rule", false); err != nil {
		t.Fatal(err)
	}
	removed, err := e.Unsubscribe(cluster.ctx, "consumer", "rule")
	if err != nil || removed.State != EventRuleRemoved || len(removed.Shares) != 0 {
		t.Fatal(removed, err)
	}
	if shares, err := e.Shares(cluster.ctx, "source"); err != nil || len(shares) != 1 || shares[0].ID != "manual" {
		t.Fatal(shares, err)
	}
}

// A subscription on a System companion and a share there both need exact grants.
func TestEventSubscriptionOnInstructionOnlyNode(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "source")
	token := cluster.workers["source"].Config.Token
	system := cluster.start(t, node.Config{Name: "system", Gateway: cluster.gateway, Token: token, DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: true, InstructionOnly: true})
	if err := system.Register(ownerProvider{}); err != nil {
		t.Fatal(err)
	}
	e := cluster.c.Events()
	event := cluster.emit(t, "system", "vpn.up", 1)
	if page, err := e.Read(cluster.ctx, "system", model.EventReadRequest{MaxAgeSeconds: 60}); err != nil || len(page.Events) != 1 || page.Events[0].ID != event.ID {
		t.Fatal(page, err)
	}
	// The whole fleet excludes it. Naming it does not.
	start, err := cluster.c.EventsPoll(cluster.ctx, EventPollQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if positions, err := decodeEventPositions(start.Cursor); err != nil || len(positions.nodes) != 1 || positions.nodes[system.Identity.ID].Epoch != "" {
		t.Fatal(positions, err)
	}
	f := follow(t, cluster.ctx, cluster.c, EventFollowQuery{Nodes: []string{"system"}})
	f.next(EventsReady, 20*time.Second)
	f.event(cluster.emit(t, "system", "vpn.up", 2), promptly)

	requireEventMethods(t, cluster, "system", model.EventsSubscribe, model.EventsUnsubscribe)
	requireSubscriptionRevisions(t, cluster, "system")
	rule := model.EventSubscription{ID: "rule", Source: "source", Types: []string{"vpn.up"}, Action: model.EventAction{Capability: "test.owner"}}
	if _, err := e.Share(cluster.ctx, "source", model.EventShare{ID: "manual", Types: []string{"vpn.*"}, Readers: []string{"system"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Subscribe(cluster.ctx, EventSubscribeRequest{Node: "system", Subscription: rule, NoShare: true}); err != nil {
		t.Fatal(err)
	}
	cluster.emit(t, "source", "vpn.up", 3)
	waitFor(t, func() bool {
		entries, err := e.Subscriptions(cluster.ctx, "system")
		return err == nil && len(entries) == 1 && entries[0].State.Fired == 1
	})
	if removed, err := e.Unsubscribe(cluster.ctx, "system", "rule"); err != nil || removed.State != EventRuleRemoved || len(removed.Shares) != 0 {
		t.Fatal(removed, err)
	}
	// Managed shares work in both directions.
	requireShareRevisions(t, cluster, "system")
	if report, err := e.Subscribe(cluster.ctx, EventSubscribeRequest{Node: "system", Subscription: rule}); err != nil || report.Shares[0].State != EventShareCreated {
		t.Fatal(report, err)
	}
	if removed, err := e.Unsubscribe(cluster.ctx, "system", "rule"); err != nil || removed.Shares[0].State != EventShareRemoved {
		t.Fatal(removed, err)
	}
	rule.Source = "system"
	if err := cluster.workers["source"].Register(ownerProvider{}); err != nil {
		t.Fatal(err)
	}
	if report, err := e.Subscribe(cluster.ctx, EventSubscribeRequest{Node: "source", Subscription: rule}); err != nil || report.Shares[0].State != EventShareCreated {
		t.Fatal(report, err)
	}
	if removed, err := e.Unsubscribe(cluster.ctx, "source", "rule"); err != nil || removed.Shares[0].State != EventShareRemoved {
		t.Fatal(removed, err)
	}
}

func TestEventMonitorOnNode(t *testing.T) {
	t.Parallel()
	cluster := newEventCluster(t, true, "first")
	requireEventMethods(t, cluster, "first", model.MonitorsSet, model.MonitorsList, model.MonitorsRemove, model.MonitorsPause)
	e := cluster.c.Events()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	monitor := model.EventMonitor{ID: "probe", Type: "probe.changed", IntervalSeconds: 3600, Probe: model.EventAction{Capability: "exec.run", Args: model.JSON(map[string]any{"command": executable, "args": []string{"-test.run=^$"}})}}
	stored, err := e.SetMonitor(cluster.ctx, "first", monitor)
	if err != nil || stored.ID != "probe" || stored.Owner == "" || stored.State != model.EventStateExit {
		t.Fatal(stored, err)
	}
	if entries, err := e.Monitors(cluster.ctx, "first"); err != nil || len(entries) != 1 || entries[0].ID != "probe" {
		t.Fatal(entries, err)
	}
	if _, err := e.PauseMonitor(cluster.ctx, "first", "probe", true); err != nil {
		t.Fatal(err)
	}
	if entries, err := e.Monitors(cluster.ctx, "first"); err != nil || !entries[0].Disabled {
		t.Fatal(entries, err)
	}
	if removed, err := e.RemoveMonitor(cluster.ctx, "first", "probe"); err != nil || !removed.Removed {
		t.Fatal(removed, err)
	}
	if removed, err := e.RemoveMonitor(cluster.ctx, "first", "probe"); err != nil || removed.Removed {
		t.Fatal("repeated removal", removed, err)
	}
}

// The requests for standing rules, independent of what the node implements.
func TestEventRuleRequests(t *testing.T) {
	session, requests, c := compactAPI(t, map[string]string{
		model.MonitorsSet: `{"id":"m"}`, model.MonitorsList: `[]`, model.MonitorsRemove: `{"removed":true}`, model.MonitorsPause: `{}`, model.EventsPause: `{}`,
	})
	sent := func() string {
		request := <-requests
		return string(request["target"]) + string(request["method"]) + string(request["params"])
	}
	callText(t, session, "control_monitor_set", map[string]any{"node": "w", "monitor": map[string]any{"id": "m", "type": "a.b", "probe": map[string]any{"capability": "http.request", "args": map[string]any{"url": "http://127.0.0.1"}}}})
	if got := sent(); !strings.HasPrefix(got, `"w""monitors.set"`) || strings.Contains(got, "owner") || strings.Contains(got, "created") || !strings.Contains(got, `"probe":{"capability":"http.request","args":{"url":"http://127.0.0.1"}}`) {
		t.Fatal(got)
	}
	callText(t, session, "control_monitor_list", map[string]any{"node": "w"})
	callText(t, session, "control_monitor_remove", map[string]any{"node": "w", "id": "m"})
	if _, err := c.Events().PauseMonitor(t.Context(), "w", "m", true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Events().Pause(t.Context(), "w", "s", false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"w""monitors.list"{}`, `"w""monitors.remove"{"id":"m"}`, `"w""monitors.pause"{"id":"m","disabled":true}`, `"w""events.pause"{"id":"s","disabled":false}`} {
		if got := sent(); got != want {
			t.Errorf("sent %s, want %s", got, want)
		}
	}
	if _, err := c.Events().SetMonitor(t.Context(), "w", model.EventMonitor{Type: "a", Probe: model.EventAction{Capability: "exec.run", Args: json.RawMessage(`[]`)}}); err == nil || !eventRefused(err) {
		t.Fatal("invalid monitor", err)
	}
}
