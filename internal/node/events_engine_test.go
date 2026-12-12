package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

func subscriptionState(t *testing.T, n *Node, id string) model.EventSubscriptionState {
	t.Helper()
	for _, entry := range n.eventSubs.list() {
		if entry.ID == id {
			return entry.State
		}
	}
	t.Fatal("no subscription", id)
	return model.EventSubscriptionState{}
}

// An event on one worker runs the authorized command on another: announced by a
// hint, admitted by a share, delivered on stdin and in the environment.
func TestEventRunsSubscribedAction(t *testing.T) {
	t.Parallel()
	for _, relay := range []bool{true, false} {
		t.Run(map[bool]string{true: "relay", false: "webrtc"}[relay], func(t *testing.T) {
			t.Parallel()
			client, source, consumer := cluster(t, relay, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			call(t, client, "worker", model.EventsShare, model.EventShare{ID: "vpn", Types: []string{"vpn.*"}, Readers: []string{consumer.Identity.ID}}, nil)
			var sub model.EventSubscription
			call(t, client, "consumer", model.EventsSubscribe, map[string]any{"id": "restart-vpn", "source": source.Identity.ID, "types": []string{"vpn.*", "secret.*"},
				"action": map[string]any{"capability": "exec.run", "args": eventExecArgs(t)}}, &sub)
			owner := testOrchestrator(t, client).owner.ID
			if sub.Owner != owner {
				t.Fatalf("%+v", sub)
			}
			// The first read stores a position. Later ones follow hints, long
			// before the next reconciliation.
			eventually(t, ctx, func() bool { return len(subscriptionState(t, consumer, sub.ID).Cursors) == 1 })
			call(t, client, "worker", model.EventsEmit, map[string]any{"type": "secret.rotated"}, nil)
			var event model.Event
			call(t, client, "worker", model.EventsEmit, map[string]any{"type": "vpn.down", "id": "vpn-1", "data": map[string]any{"site": "$(reboot)"}, "hops": 2}, &event)
			eventually(t, ctx, func() bool { return subscriptionState(t, consumer, sub.ID).Fired == 1 })
			epoch, _ := source.eventPosition()
			id := model.EventTaskID(sub.ID, source.Identity.ID, epoch, event.Seq)
			// The subscription's owner owns the task and no other client does.
			task, err := testWaitTask(t, client, ctx, "consumer", id)
			if err != nil || task.State != "succeeded" || task.Owner != owner {
				t.Fatal(task.State, task.Error, task.Owner, err)
			}
			if err := testCall(t, source, ctx, "consumer", "tasks.get", map[string]string{"id": id}, nil); err == nil || !strings.Contains(err.Error(), "belongs to another caller") {
				t.Fatal("another owner read the task", err)
			}
			output, envelope := eventOutput(t, task.Result)
			if string(envelope.Data) != `{"site":"$(reboot)"}` || envelope.Seq != event.Seq || envelope.Hops != 3 || envelope.Source != (eventEnvelopeSource{ID: source.Identity.ID, Name: "worker"}) {
				t.Fatalf("%+v", envelope)
			}
			if output.Env[model.EventHopsEnv] != "3" || output.Env[eventIDEnv] != "vpn-1" || output.Env[eventSourceNameEnv] != "worker" || output.Env[eventSubscriptionEnv] != sub.ID {
				t.Fatalf("%+v", output.Env)
			}
			// Removing the share ends delivery, with the reason on record.
			call(t, client, "worker", model.EventsUnshare, map[string]string{"id": "vpn"}, nil)
			call(t, client, "worker", model.EventsEmit, map[string]any{"type": "vpn.down"}, nil)
			eventually(t, ctx, func() bool {
				return strings.Contains(subscriptionState(t, consumer, sub.ID).LastError, "events are not shared with this node")
			})
			consumer.eventEngine.mu.Lock()
			s := consumer.eventEngine.sources[source.Identity.ID]
			backoff := time.Until(s.due)
			consumer.eventEngine.mu.Unlock()
			if backoff < eventRetryMax-time.Minute || subscriptionState(t, consumer, sub.ID).Fired != 1 {
				t.Fatal("backoff", backoff)
			}
		})
	}
}

// A subscription to any source learns of it from a hint alone, and a webhook
// receives the event as its body.
func TestEventHintsReachAnySourceSubscription(t *testing.T) {
	t.Parallel()
	type received struct {
		method, contentType string
		envelope            eventEnvelope
	}
	requests := make(chan received, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got := received{method: r.Method, contentType: r.Header.Get("Content-Type")}
		if err := json.Unmarshal(body, &got.envelope); err != nil {
			t.Error(err, string(body))
		}
		requests <- got
	}))
	defer server.Close()
	client, source, consumer := cluster(t, true, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	call(t, client, "consumer", model.EventsSubscribe, map[string]any{"id": "all", "source": "*", "types": []string{"*"}, "match": map[string]any{"page": true},
		"action": map[string]any{"capability": "http.request", "args": map[string]any{"url": server.URL}}}, nil)
	call(t, client, "worker", model.EventsShare, model.EventShare{ID: "all", Types: []string{"*"}, Fleet: true}, nil)
	call(t, client, "worker", model.EventsEmit, map[string]any{"type": "disk.full", "data": map[string]any{"page": false}}, nil)
	call(t, client, "worker", model.EventsEmit, map[string]any{"type": "disk.full", "data": map[string]any{"page": true}}, nil)
	select {
	case got := <-requests:
		if got.method != http.MethodPost || got.contentType != "application/json" || got.envelope.Type != "disk.full" || got.envelope.Seq != 2 || got.envelope.Source.ID != source.Identity.ID {
			t.Fatalf("%+v", got)
		}
	case <-ctx.Done():
		t.Fatal("no request", subscriptionState(t, consumer, "all"))
	}
	// A node follows its own events only when a subscription names it. It reads
	// its own log, so nothing has to be shared with it.
	call(t, client, "consumer", model.EventsEmit, map[string]any{"type": "disk.full", "data": map[string]any{"page": true}}, nil)
	call(t, client, "consumer", model.EventsSubscribe, map[string]any{"id": "self", "source": consumer.Identity.ID, "types": []string{"disk.*"},
		"action": map[string]any{"capability": "http.request", "args": map[string]any{"url": server.URL}}}, nil)
	eventually(t, ctx, func() bool { return len(subscriptionState(t, consumer, "self").Cursors) == 1 })
	call(t, client, "consumer", model.EventsEmit, map[string]any{"type": "vpn.down"}, nil)
	call(t, client, "consumer", model.EventsEmit, map[string]any{"type": "disk.ok"}, nil)
	select {
	case got := <-requests:
		if got.envelope.Type != "disk.ok" || got.envelope.Source != (eventEnvelopeSource{ID: consumer.Identity.ID, Name: "consumer"}) || got.envelope.Subscription != "self" {
			t.Fatalf("%+v", got)
		}
	case <-ctx.Done():
		t.Fatal("no request", subscriptionState(t, consumer, "self"))
	}
	// A task can send its webhook before the engine counts the firing.
	// Each cursor advances only after the engine accounts for the page.
	for id, node := range map[string]*Node{"all": source, "self": consumer} {
		epoch, head := node.eventPosition()
		want := model.EventCursor{Epoch: epoch, Seq: head}.String()
		eventually(t, ctx, func() bool {
			return subscriptionState(t, consumer, id).Cursors[node.Identity.ID] == want
		})
	}
	if state := subscriptionState(t, consumer, "self"); state.Fired != 1 || state.Expired != 1 || len(consumer.eventShares.list()) != 0 {
		t.Fatalf("%+v", state)
	}
	if state := subscriptionState(t, consumer, "all"); state.Cursors[consumer.Identity.ID] != "" || state.Fired != 1 {
		t.Fatalf("%+v", state)
	}
}

// Only an account client, its exact grant or the local API creates a
// subscription, with the authority a task of the same capability needs.
func TestEventSubscriptionAuthority(t *testing.T) {
	t.Parallel()
	client, worker, other := cluster(t, true, func(i int, cfg *Config) {
		if i == 1 {
			cfg.Allow = map[string][]string{"source": {"*"}, "consumer": {"events.*", "access.grant", "files.read"}}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	sub := eventSub("vpn", func(s *model.EventSubscription) {
		s.Source = client.Identity.ID
		s.Action = model.EventAction{Capability: "exec.run", Args: model.JSON(eventExecArgs(t))}
	})
	if err := testCall(t, other, ctx, "worker", model.EventsSubscribe, sub, nil); err == nil || !strings.Contains(err.Error(), "not authorized for exec.run") {
		t.Fatal("subscription bypassed allow for its action", err)
	}
	grant := model.Delegation{Subject: "source", Method: model.EventsSubscribe, Params: model.JSON(sub)}
	if err := testCall(t, other, ctx, "worker", "access.grant", grant, nil); err == nil || !strings.Contains(err.Error(), "not authorized for exec.run") {
		t.Fatal("grant bypassed allow for the action", err)
	}
	for _, method := range []string{model.EventsSubscribe, model.EventsSubscriptions, model.EventsUnsubscribe, model.EventsPause} {
		if err := client.Call(ctx, "worker", method, sub, nil); err == nil || err.Error() != workerRefusal {
			t.Error("worker called", method, err)
		}
	}
	call(t, client, "worker", "access.grant", grant, &grant)
	delegated := model.WithDelegations(ctx, []model.Delegation{grant})
	changed := sub
	changed.Action.TimeoutSeconds = 5
	if err := client.Call(delegated, "worker", model.EventsSubscribe, changed, nil); err == nil {
		t.Fatal("grant covered another subscription")
	}
	var stored model.EventSubscription
	if err := client.Call(delegated, "worker", model.EventsSubscribe, sub, &stored); err != nil || stored.Owner != testOrchestrator(t, client).owner.ID {
		t.Fatal(stored, err)
	}
	// Another authorized client may list, pause and remove, but not replace or
	// resume.
	read := sub
	read.Action = model.EventAction{Capability: "files.read", Args: json.RawMessage(`{"path":"x"}`)}
	if err := testCall(t, other, ctx, "worker", model.EventsSubscribe, read, nil); rpcCode(err) != "event_subscription_owned" {
		t.Fatal(err)
	}
	call(t, other, "worker", model.EventsPause, map[string]any{"id": "vpn", "disabled": true}, &stored)
	if err := testCall(t, other, ctx, "worker", model.EventsPause, map[string]any{"id": "vpn", "disabled": false}, nil); !stored.Disabled || rpcCode(err) != "event_subscription_owned" {
		t.Fatal(stored, err)
	}
	call(t, client, "worker", model.EventsPause, map[string]any{"id": "vpn", "disabled": false}, nil)
	var entries []model.EventSubscriptionEntry
	call(t, other, "worker", model.EventsSubscriptions, map[string]any{}, &entries)
	if len(entries) != 1 || entries[0].ID != "vpn" || entries[0].Disabled {
		t.Fatalf("%+v", entries)
	}
	var removed struct{ Removed bool }
	if !worker.pauseForUpdate() {
		t.Fatal("not idle")
	}
	call(t, other, "worker", model.EventsUnsubscribe, map[string]any{"id": "vpn"}, &removed)
	worker.resumeAfterUpdate()
	if !removed.Removed || len(worker.eventSubs.list()) != 0 {
		t.Fatal("not removed during maintenance")
	}
}

// A reconnect replaces the hints that were lost while disconnected, without
// waiting for the next reconciliation.
func TestEventsReconcileAfterReconnect(t *testing.T) {
	t.Parallel()
	f := newLifetimeFixture(t, true, false, nil)
	consumer, source := f.first, f.second
	local(t, f.ctx, source, model.EventsShare, model.EventShare{ID: "all", Types: []string{"*"}, Fleet: true}, nil)
	for _, id := range []string{"named", "any"} {
		sub := eventSub(id, func(s *model.EventSubscription) {
			s.Source, s.Action.Capability = source.Identity.ID, "test.lifetime"
			if id == "any" {
				s.Source = model.EventSourceAny
			}
		})
		if err := f.client.Call(f.ctx, "first", model.EventsSubscribe, sub, nil); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, f.ctx, func() bool { return len(subscriptionState(t, consumer, "named").Cursors) == 1 })
	// Lose the hint for this event.
	source.setEventAnnouncer(nil)
	local(t, f.ctx, source, model.EventsEmit, model.EventEmitRequest{Type: "vpn.down"}, nil)
	source.setEventAnnouncer(source.Peer.AnnounceEvents)
	time.Sleep(500 * time.Millisecond)
	if fired := subscriptionState(t, consumer, "named").Fired; fired != 0 {
		t.Fatal("event arrived without a hint")
	}
	if f.gateway.drop() == 0 {
		t.Fatal("no connection to drop")
	}
	eventually(t, f.ctx, func() bool { return subscriptionState(t, consumer, "named").Fired == 1 })
	// The node that only follows hints gets the source's own announcement, when
	// it was connected in time for it, or the next event's.
	local(t, f.ctx, source, model.EventsEmit, model.EventEmitRequest{Type: "vpn.up"}, nil)
	eventually(t, f.ctx, func() bool {
		return subscriptionState(t, consumer, "any").Fired == 2 && subscriptionState(t, consumer, "named").Fired == 2
	})
}

// Reading events is not work: it does not delay maintenance, and a reservation
// leaves the event unread until the node accepts tasks again.
func TestEventReadsDoNotBlockMaintenance(t *testing.T) {
	t.Parallel()
	f := newLifetimeFixture(t, true, false, nil)
	consumer, source := f.first, f.second
	local(t, f.ctx, source, model.EventsShare, model.EventShare{ID: "all", Types: []string{"*"}, Fleet: true}, nil)
	entered, release := make(chan struct{}, 8), make(chan struct{})
	read := consumer.eventEngine.read
	consumer.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return read(ctx, source, q)
	}
	sub := eventSub("vpn", func(s *model.EventSubscription) { s.Source, s.Action.Capability = source.Identity.ID, "test.lifetime" })
	if err := f.client.Call(f.ctx, "first", model.EventsSubscribe, sub, nil); err != nil {
		t.Fatal(err)
	}
	<-entered
	eventually(t, f.ctx, consumer.pauseForUpdate)
	if active := consumer.activitySnapshot(model.ActivityQuery{}).Active; len(active) != 0 {
		t.Fatal("read tracked as activity", active)
	}
	local(t, f.ctx, source, model.EventsEmit, model.EventEmitRequest{Type: "vpn.down"}, nil)
	close(release)
	eventually(t, f.ctx, func() bool { return subscriptionState(t, consumer, "vpn").LastError != "" })
	if state := subscriptionState(t, consumer, "vpn"); state.Fired != 0 || len(state.Cursors) != 0 {
		t.Fatalf("%+v", state)
	}
	consumer.resumeAfterUpdate()
	eventually(t, f.ctx, func() bool { return subscriptionState(t, consumer, "vpn").Fired == 1 })
}

// The fleet lock is asked again for every action, with the principal that
// created the subscription, for this node and the source together.
func TestEventActionsHonourFleetLock(t *testing.T) {
	t.Parallel()
	f := newFleetVaultFixture(t, true)
	consumer, source := f.first, f.second
	if _, err := source.eventShares.set(f.ctx, "owner", &standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"}, model.EventShare{ID: "all", Types: []string{"*"}, Fleet: true}); err != nil {
		t.Fatal(err)
	}
	sub := func(id string, change ...func(*model.EventSubscription)) model.EventSubscription {
		return eventSub(id, append(change, func(s *model.EventSubscription) {
			s.Source = source.Identity.ID
			if s.Action.Capability == "test.event" {
				s.Action.Capability = "test.vault"
			}
		})...)
	}
	subscribe := func(sub model.EventSubscription) error {
		return f.client.Call(f.ctx, "first", model.EventsSubscribe, sub, nil)
	}
	if err := subscribe(sub("unlocked")); err != nil {
		t.Fatal(err)
	}
	f.allow([]*Node{f.first}, []*Node{f.first, f.third})
	if err := subscribe(sub("locked")); rpcCode(err) != model.FleetVaultDenied {
		t.Fatal("subscription combined allowances", err)
	}
	f.allow([]*Node{f.first, f.second})
	if err := subscribe(sub("locked")); err != nil {
		t.Fatal(err)
	}
	local(t, f.ctx, consumer, model.EventsSubscribe, sub("local"), nil)
	// Only the local API leaves both this node as the owner and no principal.
	for _, tc := range []struct {
		owner     string
		principal *standingPrincipal
	}{{"owner", nil}, {source.Identity.ID, nil}, {consumer.Identity.ID, &standingPrincipal{KeyID: "other"}}} {
		if _, err := consumer.standingAdmission(f.ctx, standingRule{tc.owner, tc.principal, 0, f.ctx, nil, &standingMemory{}}, nil); err == nil {
			t.Error("exempt from the fleet lock", tc)
		}
	}
	fire := func(id string, want func(model.EventSubscriptionState) bool) {
		t.Helper()
		local(t, f.ctx, source, model.EventsEmit, model.EventEmitRequest{Type: "vpn.down"}, nil)
		eventually(t, f.ctx, func() bool { return want(subscriptionState(t, consumer, id)) })
	}
	f.vault.take()
	fire("locked", func(s model.EventSubscriptionState) bool { return s.Fired == 1 })
	asked := 0
	for _, q := range f.vault.take() {
		if q.receiver == consumer.Identity.ID && q.KeyID == "key-1" && q.OwnerID == "owner-1" && strings.Join(q.MachineIDs, " ") == strings.Join(sortedIDs(consumer, source), " ") {
			asked++
		}
	}
	if asked != 1 {
		t.Fatal("decisions for one action", asked)
	}
	eventually(t, f.ctx, func() bool { return subscriptionState(t, consumer, "unlocked").Denied == 1 })
	if state := subscriptionState(t, consumer, "unlocked"); state.Fired != 0 || !strings.Contains(state.LastError, "its owner must create it again") {
		t.Fatalf("%+v", state)
	}
	// The local API acts on its own node, which the lock does not cover.
	eventually(t, f.ctx, func() bool { return subscriptionState(t, consumer, "local").Fired == 1 })
	// Creating the same definition again records the principal.
	if err := subscribe(sub("unlocked")); err != nil {
		t.Fatal(err)
	}
	fire("unlocked", func(s model.EventSubscriptionState) bool { return s.Fired == 1 && s.Denied == 1 })
	// The lock is asked for the action as well, not only for reading.
	if _, err := consumer.eventSubs.set(f.ctx, "owner", &standingPrincipal{KeyID: "other-key", OwnerID: "owner-1"}, sub("foreign")); err != nil {
		t.Fatal(err)
	}
	fire("foreign", func(s model.EventSubscriptionState) bool { return s.Denied == 1 && s.Fired == 0 })
	// Without a lock a rule needs no principal.
	f.vault.set(func(v *fakeFleetVault) { v.unlocked = true })
	if _, err := consumer.standingAdmission(f.ctx, standingRule{"owner", nil, 0, f.ctx, nil, &standingMemory{}}, nil, source.Identity.ID); err != nil {
		t.Fatal(err)
	}
	f.vault.set(func(v *fakeFleetVault) { v.unlocked = false })
	eventually(t, f.ctx, func() bool { consumer.mu.Lock(); defer consumer.mu.Unlock(); return len(consumer.cancels) == 0 })
	calls := f.calls.Load()
	if err := consumer.Close(); err != nil {
		t.Fatal(err)
	}
	if again := openEventSubscriptions(consumer.Config.DataDir+"/events", consumer.Identity.ID); *again.records["locked"].Principal != (standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"}) || again.records["local"].Principal != nil {
		t.Fatal("principal was not stored")
	}
	if f.calls.Load() != calls || !errors.Is(consumer.ctx.Err(), context.Canceled) {
		t.Fatal("denied action ran")
	}
}
