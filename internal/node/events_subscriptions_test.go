package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

var eventTestSource = strings.Repeat("5", 64)

// consumerFixture is a node without peers that reads events from a real log
// standing in for another machine.
type consumerFixture struct {
	*Node
	log     *eventLog
	calls   atomic.Int32
	block   chan struct{}
	entered chan struct{}
	now     time.Time
	ahead   time.Duration // Of the source's clock.
}

func newConsumer(t *testing.T) *consumerFixture {
	t.Helper()
	f := &consumerFixture{block: make(chan struct{}), entered: make(chan struct{}, 512), now: time.Now()}
	f.log = openEventLog(filepath.Join(t.TempDir(), "log.jsonl"), eventTestSource)
	f.attach(t, localNode(t, nil))
	return f
}

func (f *consumerFixture) attach(t *testing.T, n *Node) {
	t.Helper()
	f.Node = n
	n.eventSubs.now = func() time.Time { return f.now }
	n.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		if source != eventTestSource {
			return model.EventReadResult{}, errors.New("offline")
		}
		f.log.now = func() time.Time { return f.now.Add(f.ahead) }
		return f.log.read(ctx, q, func() (eventAccess, error) { return eventAccess{types: []string{"*"}}, nil })
	}
	if err := n.Register(provider{cap: model.Capability{Name: "test.event", InputSchema: schema(nil)}, run: func(ctx context.Context, args json.RawMessage, _ Execution) (any, error) {
		f.calls.Add(1)
		var q struct{ Block bool }
		_ = json.Unmarshal(args, &q)
		f.entered <- struct{}{}
		if q.Block {
			select {
			case <-f.block:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		// An action is coordinated work without a grant: neither this node nor
		// another one accepts a call from it.
		if err := n.Call(ctx, "", "exec.run", map[string]any{"command": "x"}, nil); err == nil || !strings.Contains(err.Error(), "requires an instruction-bound delegation") {
			return nil, fmt.Errorf("action used ambient authority: %v", err)
		}
		return "done", nil
	}}); err != nil {
		t.Fatal(err)
	}
}

func (f *consumerFixture) restart(t *testing.T) {
	t.Helper()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f.attach(t, openLocalNode(t, f.Config))
}

func (f *consumerFixture) emit(t *testing.T, typ, data string) model.Event {
	t.Helper()
	f.log.now = func() time.Time { return f.now.Add(f.ahead) }
	f.log.mu.Lock()
	f.log.tokens = eventBurst
	f.log.mu.Unlock()
	event, _, err := f.log.emit(t.Context(), model.Event{Type: typ, Data: json.RawMessage(data), Origin: "api"})
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func eventSub(id string, change ...func(*model.EventSubscription)) model.EventSubscription {
	sub := model.EventSubscription{ID: id, Source: eventTestSource, Types: []string{"vpn.*"}, Action: model.EventAction{Capability: "test.event"}}
	for _, apply := range change {
		apply(&sub)
	}
	return sub
}

func (f *consumerFixture) subscribe(t *testing.T, owner string, sub model.EventSubscription) model.EventSubscription {
	t.Helper()
	stored, err := f.eventSubs.set(t.Context(), owner, nil, sub)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// age moves the decisions back, by the monotonic and by the wall clock.
func (m *standingMemory) age(awake, wall time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, at := range m.allowed {
		m.allowed[key] = standingAllowance{awake: at.awake.Add(-awake), wall: at.wall.Add(-wall)}
	}
}

// fillQueue leaves room for one task until the returned function is called.
func (f *consumerFixture) fillQueue() func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range maxUnfinishedTasks - 1 - len(f.cancels) {
		f.cancels[fmt.Sprint("filler-", i)] = func() {}
	}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		maps.DeleteFunc(f.cancels, func(id string, _ context.CancelFunc) bool { return strings.HasPrefix(id, "filler-") })
	}
}

func nextPage(s *eventSubscriptions) *eventPage {
	return s.page(eventTestSource, &pullProgress{}, false)
}

// pull also tries again what had to wait.
func (f *consumerFixture) pull(t *testing.T) {
	t.Helper()
	if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); err != nil {
		t.Fatal(err)
	}
}

func (f *consumerFixture) state(t *testing.T, id string) model.EventSubscriptionState {
	t.Helper()
	for _, entry := range f.eventSubs.list() {
		if entry.ID == id {
			return entry.State
		}
	}
	t.Fatal("no subscription", id)
	return model.EventSubscriptionState{}
}

func (f *consumerFixture) counts(t *testing.T, id, want string) {
	t.Helper()
	s := f.state(t, id)
	if got := fmt.Sprintf("fired=%d skipped=%d expired=%d failed=%d denied=%d", s.Fired, s.Skipped, s.Expired, s.Failed, s.Denied); got != want {
		t.Helper()
		t.Fatalf("%s: %s, want %s (%s)", id, got, want, s.LastError)
	}
}

func (f *consumerFixture) wait(t *testing.T, id string) model.Task {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	task, err := f.WaitTask(ctx, "", id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestEventSubscriptionOutcomes(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.emit(t, "vpn.down", "") // Before the subscriptions existed.
	f.now = f.now.Add(time.Second)
	owner := "owner"
	f.subscribe(t, owner, eventSub("plain"))
	f.subscribe(t, owner, eventSub("match", func(s *model.EventSubscription) {
		s.Match = map[string]any{"host": "a", "code": json.Number("7"), "ok": true}
	}))
	f.subscribe(t, owner, eventSub("cooldown", func(s *model.EventSubscription) { s.CooldownSeconds = 60 }))
	f.subscribe(t, owner, eventSub("hourly", func(s *model.EventSubscription) { s.MaxPerHour = 2 }))
	f.subscribe(t, owner, eventSub("brief", func(s *model.EventSubscription) { s.MaxAgeSeconds = 5 }))
	f.subscribe(t, owner, eventSub("paused", func(s *model.EventSubscription) { s.Disabled = true }))
	expires := f.now.Add(time.Second)
	f.subscribe(t, owner, eventSub("ending", func(s *model.EventSubscription) { s.Expires = &expires }))
	f.subscribe(t, owner, eventSub("elsewhere", func(s *model.EventSubscription) { s.Source = strings.Repeat("6", 64) }))
	f.subscribe(t, owner, eventSub("other", func(s *model.EventSubscription) { s.Types = []string{"disk.full"} }))

	f.emit(t, "vpn.down", `{"host":"a","code":7.0,"ok":true}`)
	f.emit(t, "vpn.up", `{"host":"b","code":7,"ok":true}`)
	f.emit(t, "host.up", "")
	f.now = f.now.Add(10 * time.Second)
	last := f.emit(t, "vpn.down", `{"host":"a","code":7,"ok":true}`)
	f.pull(t)
	f.counts(t, "plain", "fired=3 skipped=0 expired=1 failed=0 denied=0")
	f.counts(t, "match", "fired=2 skipped=0 expired=0 failed=0 denied=0")
	f.counts(t, "cooldown", "fired=1 skipped=2 expired=1 failed=0 denied=0")
	f.counts(t, "hourly", "fired=2 skipped=1 expired=1 failed=0 denied=0")
	f.counts(t, "brief", "fired=1 skipped=0 expired=3 failed=0 denied=0")
	for _, id := range []string{"paused", "ending", "elsewhere"} {
		f.counts(t, id, "fired=0 skipped=0 expired=0 failed=0 denied=0")
		if state := f.state(t, id); len(state.Cursors) != 0 {
			t.Fatal("inactive subscription moved", id, state.Cursors)
		}
	}
	epoch, _ := f.log.position()
	state := f.state(t, "plain")
	if state.LastTaskID != model.EventTaskID("plain", eventTestSource, epoch, last.Seq) || !state.LastEventAt.Equal(last.Time) || state.Cursors[eventTestSource] != epoch+":5" {
		t.Fatalf("%+v", state)
	}
	if state := f.state(t, "other"); state.Cursors[eventTestSource] != epoch+":5" || !state.LastEventAt.IsZero() {
		t.Fatalf("unmatched events did not advance: %+v", state)
	}
	task := f.wait(t, state.LastTaskID)
	if task.State != "succeeded" || task.Owner != owner || task.Spec.TimeoutSeconds != model.DefaultEventActionTimeoutSeconds || string(task.Spec.Args) != "{}" {
		t.Fatalf("%+v", task)
	}
	// Cooldown and budget end; nothing is read twice.
	f.now = f.now.Add(61 * time.Minute)
	f.emit(t, "vpn.down", "")
	f.pull(t)
	f.counts(t, "cooldown", "fired=2 skipped=2 expired=1 failed=0 denied=0")
	f.counts(t, "hourly", "fired=3 skipped=1 expired=1 failed=0 denied=0")
	f.counts(t, "plain", "fired=4 skipped=0 expired=1 failed=0 denied=0")
}

// No hour holds more tasks than the budget, wherever the hour starts, and a
// clock that moved back does not block a subscription.
func TestEventLimits(t *testing.T) {
	t.Parallel()
	sub := model.EventSubscription{MaxPerHour: 3, CooldownSeconds: 30}
	var state storedEventState
	fire := func(at time.Time) bool {
		if state.limited(sub, at) {
			return false
		}
		state.Firings = recentFirings(state.Firings, at)
		state.fired(at, true)
		return true
	}
	start := time.Unix(1_800_000_000, 0)
	var fired []time.Time
	for at := start; at.Before(start.Add(5 * time.Hour)); at = at.Add(7 * time.Second) {
		if fire(at) {
			fired = append(fired, at)
		}
	}
	if len(fired) < 12 {
		t.Fatal("budget did not recover", len(fired))
	}
	for i := range fired {
		if i >= sub.MaxPerHour && fired[i].Sub(fired[i-sub.MaxPerHour]) < time.Hour || i > 0 && fired[i].Sub(fired[i-1]) < 30*time.Second {
			t.Fatal("limit exceeded at", i, fired[i])
		}
	}
	// The first task after the clock moved back starts a new cooldown.
	back := start.Add(-100 * time.Hour)
	if !fire(back) || fire(back.Add(time.Second)) || !fire(back.Add(30*time.Second)) {
		t.Fatal("limits after the clock moved back", state.LastFired)
	}
}

func TestEventRedeliveryDoesNotRunTwice(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.CooldownSeconds = 1 }))
	f.pull(t) // Stores a position before the first event.
	stale, err := os.ReadFile(f.eventSubs.statePath)
	if err != nil {
		t.Fatal(err)
	}
	f.emit(t, "vpn.down", `{"n":1}`)
	f.emit(t, "vpn.down", `{"n":2}`)
	f.pull(t)
	f.counts(t, "vpn", "fired=1 skipped=1 expired=0 failed=0 denied=0")
	first := f.wait(t, f.state(t, "vpn").LastTaskID)
	// Replay takes the cooldown from the retained task's creation time.
	// Keep the fixture clock inside that cooldown regardless of setup time.
	f.now = first.Created

	restore := func() {
		t.Helper()
		if err := store.Bytes(f.eventSubs.statePath, stale, 0600); err != nil {
			t.Fatal(err)
		}
		f.restart(t)
	}
	// The node stopped after accepting the task and before saving its state.
	restore()
	f.pull(t)
	f.counts(t, "vpn", "fired=0 skipped=1 expired=0 failed=0 denied=0")
	if f.calls.Load() != 1 || f.state(t, "vpn").LastTaskID != first.ID {
		t.Fatal("event ran again", f.calls.Load())
	}
	// Retention replaced the task by a tombstone.
	if err := f.pruneTasks(t.Context(), time.Now().Add(10000*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if task := f.wait(t, first.ID); !task.Pruned {
		t.Fatal("task was not pruned")
	}
	restore()
	f.pull(t)
	f.counts(t, "vpn", "fired=0 skipped=1 expired=0 failed=0 denied=0")
	// Between the two reads the owner changed what the action does. The second
	// read is a failure of that event, and reading goes on.
	restore()
	f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.Action.Args = json.RawMessage(`{"changed":true}`) }))
	f.pull(t)
	f.counts(t, "vpn", "fired=1 skipped=0 expired=0 failed=1 denied=0")
	epoch, head := f.log.position()
	if state := f.state(t, "vpn"); state.Cursors[eventTestSource] != fmt.Sprintf("%s:%d", epoch, head) || !strings.Contains(state.LastError, "already used with a different") {
		t.Fatalf("%+v", state)
	}
	f.wait(t, f.state(t, "vpn").LastTaskID)
	if f.calls.Load() != 2 {
		t.Fatal("calls", f.calls.Load())
	}
}

// Everything a subscription did survives a restart.
func TestEventSubscriptionsSurviveRestart(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) {
		s.CooldownSeconds, s.Match = 3600, map[string]any{"n": 1}
		s.Action.Args = json.RawMessage(`{"b":1,"a":"<&>"}`)
	}))
	f.subscribe(t, "owner", eventSub("gone"))
	f.emit(t, "vpn.down", `{"n":1}`)
	f.pull(t)
	f.wait(t, f.state(t, "vpn").LastTaskID)
	if removed, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "gone"}); err != nil || !removed {
		t.Fatal(removed, err)
	}
	if _, err := f.eventSubs.pause(t.Context(), "vpn"); err != nil {
		t.Fatal(err)
	}
	before := model.JSON(f.eventSubs.list())
	f.restart(t)
	if after := model.JSON(f.eventSubs.list()); string(after) != string(before) {
		t.Fatalf("changed across restart\n%s\n%s", before, after)
	}
	if _, err := f.eventSubs.resume(t.Context(), "owner", "vpn"); err != nil {
		t.Fatal(err)
	}
	f.emit(t, "vpn.down", `{"n":1}`)
	f.pull(t)
	f.counts(t, "vpn", "fired=1 skipped=1 expired=0 failed=0 denied=0")
	// A later subscription with the same ID starts with nothing, even though the
	// state file still describes the removed one.
	if _, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "vpn"}); err != nil {
		t.Fatal(err)
	}
	f.subscribe(t, "other", eventSub("vpn"))
	f.restart(t)
	f.counts(t, "vpn", "fired=0 skipped=0 expired=0 failed=0 denied=0")
	if state := f.state(t, "vpn"); len(state.Cursors) != 0 || state.LastTaskID != "" {
		t.Fatalf("inherited state %+v", state)
	}
}

// Until a task can be accepted its event stays unread, and events before it
// keep the outcome they already have.
func TestEventAcceptanceRefusalKeepsCursor(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("a", func(s *model.EventSubscription) { s.MaxPerHour = 2 }))
	f.subscribe(t, "owner", eventSub("b"))
	f.pull(t)
	start := f.state(t, "a").Cursors[eventTestSource]
	old := f.emit(t, "vpn.down", "")
	refused := func(why, message string, waiting ...string) {
		t.Helper()
		_, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true)
		if err != nil && !errors.Is(err, errNotAcceptingWork) {
			t.Fatal(why, err)
		}
		for _, id := range []string{"a", "b"} {
			state := f.state(t, id)
			if waits := slices.Contains(waiting, id); waits != (state.Cursors[eventTestSource] == start) || waits != strings.Contains(state.LastError, "waits: "+message) || !waits && state.LastError != "" {
				t.Fatalf("%s: %+v", why, state)
			}
		}
	}
	if !f.pauseForUpdate() {
		t.Fatal("not idle")
	}
	refused("maintenance", "this node is not accepting work", "a", "b")
	f.resumeAfterUpdate()
	f.work.SetDisabled(true)
	refused("disabled", "this node is not accepting work", "a", "b")
	f.work.SetDisabled(false)
	// The queue fills after one of two subscriptions got its task.
	f.mu.Lock()
	for i := range 255 {
		f.cancels[fmt.Sprint("filler-", i)] = func() {}
	}
	f.mu.Unlock()
	f.subscribe(t, "owner", eventSub("a", func(s *model.EventSubscription) {
		s.MaxPerHour, s.Action.Args = 2, json.RawMessage(`{"block":true}`)
	}))
	refused("queue", "node task queue is full", "b")
	f.counts(t, "a", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	f.counts(t, "b", "fired=0 skipped=0 expired=0 failed=0 denied=0")
	refused("queue again", "node task queue is full", "b")
	f.counts(t, "a", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	f.mu.Lock()
	maps.DeleteFunc(f.cancels, func(id string, _ context.CancelFunc) bool { return strings.HasPrefix(id, "filler-") })
	f.mu.Unlock()
	f.pull(t)
	f.counts(t, "a", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	f.counts(t, "b", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	epoch, _ := f.log.position()
	for _, id := range []string{"a", "b"} {
		if state := f.state(t, id); state.Cursors[eventTestSource] != fmt.Sprintf("%s:%d", epoch, old.Seq) || state.LastError != "" {
			t.Fatalf("%+v", state)
		}
	}
	close(f.block)
	// A position that cannot be stored is not used either.
	write := f.eventSubs.writeFile
	f.eventSubs.writeFile = func(string, any) error { return errors.New("disk full") }
	f.emit(t, "vpn.down", "")
	for range 2 {
		if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Fatal(err)
		}
		f.counts(t, "b", "fired=2 skipped=0 expired=0 failed=0 denied=0")
		if message := f.state(t, "b").LastError; !strings.HasPrefix(message, "store event subscription state: disk full") {
			t.Fatal(message)
		}
	}
	if cursor := f.state(t, "b").Cursors[eventTestSource]; cursor != fmt.Sprintf("%s:%d", epoch, old.Seq) {
		t.Fatal("position moved without being stored", cursor)
	}
	f.eventSubs.writeFile = write
	f.pull(t)
	f.counts(t, "b", "fired=2 skipped=0 expired=0 failed=0 denied=0")
	// A refusal that repeating cannot cure is an outcome.
	f.taskDisk.mu.Lock()
	f.taskDisk.free, f.taskDisk.reading = func(string) (uint64, error) { return 1, nil }, diskReading{}
	f.taskDisk.mu.Unlock()
	f.emit(t, "vpn.down", "")
	f.pull(t)
	f.counts(t, "b", "fired=2 skipped=0 expired=0 failed=1 denied=0")
	if state := f.state(t, "b"); !strings.Contains(state.LastError, "low disk space") {
		t.Fatal(state.LastError)
	}
}

// Subscriptions to one source share reads without sharing positions, through
// several pages, a new log and lost events.
func TestEventSubscriptionPositions(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("a", func(s *model.EventSubscription) { s.MaxPerHour = 3600 }))
	f.emit(t, "vpn.down", "")
	f.pull(t)
	// A later subscription reads the same events only for itself.
	f.subscribe(t, "owner", eventSub("b", func(s *model.EventSubscription) { s.MaxPerHour = 1 }))
	f.now = f.now.Add(time.Millisecond)
	for range 150 {
		f.emit(t, "vpn.up", "")
	}
	f.pull(t)
	f.counts(t, "a", "fired=151 skipped=0 expired=0 failed=0 denied=0")
	if state := f.state(t, "b"); state.Fired != 1 || state.Skipped+state.Expired != 150 || state.Cursors[eventTestSource] != f.state(t, "a").Cursors[eventTestSource] {
		t.Fatalf("%+v", state)
	}
	// The source lost its log. Its numbering starts again in a new epoch.
	f.log = openEventLog(filepath.Join(t.TempDir(), "log.jsonl"), eventTestSource)
	f.emit(t, "vpn.down", "")
	f.pull(t)
	epoch, _ := f.log.position()
	if state := f.state(t, "a"); state.Fired != 152 || state.Cursors[eventTestSource] != epoch+":1" || !strings.Contains(state.LastError, "some may have been missed") {
		t.Fatalf("%+v", state)
	}
	// It went back to an older copy of the same log.
	f.emit(t, "vpn.down", "")
	f.emit(t, "vpn.down", "")
	f.pull(t)
	f.log.mu.Lock()
	f.log.head, f.log.events = 2, f.log.events[:2]
	f.log.mu.Unlock()
	f.pull(t)
	f.emit(t, "vpn.up", "") // Sequence 3 again, which names an existing task.
	f.emit(t, "vpn.up", "")
	f.pull(t)
	if state := f.state(t, "a"); state.Cursors[eventTestSource] != epoch+":4" || state.Fired != 155 {
		t.Fatalf("%+v", state)
	}
}

// A definition changed while a page is read may select events the page lacks.
func TestEventSubscriptionReplacedDuringRead(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.pull(t)
	read := f.eventEngine.read
	reads := 0
	f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		if reads++; reads == 1 {
			f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.Types = []string{"disk.*", "vpn.*"} }))
			f.emit(t, "disk.full", "")
		}
		return read(ctx, source, q)
	}
	f.pull(t)
	if f.counts(t, "vpn", "fired=1 skipped=0 expired=0 failed=0 denied=0"); reads != 2 {
		t.Fatal("reads", reads)
	}
}

// Hold the cancellation callback while the task gets its slot. The subscription
// lifetime itself still ends as soon as the subscription is removed.
type delayedSubscriptionCancel struct {
	context.Context
	release <-chan struct{}
}

// Hide the underlying cancel context so context.AfterFunc uses our scheduler.
func (delayedSubscriptionCancel) Value(any) any { return nil }

func (c delayedSubscriptionCancel) AfterFunc(f func()) func() bool {
	return context.AfterFunc(c.Context, func() {
		<-c.release
		f()
	})
}

func TestUnsubscribeCancelsTasks(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.executionPool = newProviderPool(1)
	blocking := func(s *model.EventSubscription) { s.Action.Args = json.RawMessage(`{"block":true}`) }
	f.subscribe(t, "owner", eventSub("vpn", blocking))
	first := f.emit(t, "vpn.down", "")
	f.pull(t)
	<-f.entered // Only then is it certain which of them has to queue.
	f.subscribe(t, "owner", eventSub("vpn-2"))
	rec := f.eventSubs.records["vpn-2"]
	rec.lifetime = delayedSubscriptionCancel{rec.lifetime, t.Context().Done()}
	f.pull(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool { return *f.executionPool.snapshot().Queued == 1 })
	epoch, _ := f.log.position()
	running, queued := model.EventTaskID("vpn", eventTestSource, epoch, first.Seq), model.EventTaskID("vpn-2", eventTestSource, epoch, first.Seq)
	// Replacing and pausing do not affect accepted tasks.
	f.subscribe(t, "owner", eventSub("vpn"))
	if _, err := f.eventSubs.pause(t.Context(), "vpn"); err != nil {
		t.Fatal(err)
	}
	var result struct{ Removed bool }
	for _, id := range []string{"vpn-2", "vpn"} {
		f.mu.Lock()
		state := f.tasks[running].State
		f.mu.Unlock()
		if state != "running" {
			t.Fatal("removal cancelled another subscription's task", state)
		}
		local(t, t.Context(), f.Node, model.EventsUnsubscribe, map[string]string{"id": id}, &result)
		if !result.Removed {
			t.Fatal("not removed", id)
		}
	}
	for _, id := range []string{running, queued} {
		if task := f.wait(t, id); task.State != "cancelled" {
			t.Fatal(id, task.State, task.Error)
		}
	}
	if calls := f.calls.Load(); calls != 1 {
		t.Fatal("queued task ran after unsubscribe; provider calls:", calls)
	}
	local(t, t.Context(), f.Node, model.EventsUnsubscribe, map[string]string{"id": "vpn"}, &result)
	if result.Removed {
		t.Fatal("removal is not idempotent", result)
	}
}

func TestEventSubscriptionOwnershipAndLimits(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	s := f.eventSubs
	ctx := t.Context()
	created := f.subscribe(t, "owner", eventSub("vpn"))
	if created.Owner != "owner" || !created.Created.Equal(f.now) || created.MaxAgeSeconds != model.DefaultEventMaxAgeSeconds {
		t.Fatalf("%+v", created)
	}
	f.emit(t, "vpn.down", "")
	f.pull(t)
	cursors := model.JSON(f.state(t, "vpn").Cursors)
	f.now = f.now.Add(time.Minute)
	again := f.subscribe(t, "owner", eventSub("vpn"))
	if again.Revision == created.Revision {
		t.Fatal("repeated definition has the same revision", again)
	}
	if again.Revision = created.Revision; !model.SameJSON(model.JSON(created), model.JSON(again)) {
		t.Fatal("repeated definition changed", again)
	}
	replaced := f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.Types = []string{"disk.*"} }))
	if !replaced.Created.Equal(created.Created) || string(model.JSON(f.state(t, "vpn").Cursors)) != string(cursors) || f.state(t, "vpn").Fired != 1 {
		t.Fatal("replacement lost its state", replaced)
	}
	// Events of another source from before it was named stay out.
	if moved := f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.Source = model.EventSourceAny })); !moved.Created.Equal(f.now) {
		t.Fatal("new source kept the old creation time", moved)
	}
	for name, err := range map[string]error{
		"replace":   func() error { _, err := s.set(ctx, "other", nil, eventSub("vpn")); return err }(),
		"same case": func() error { _, err := s.set(ctx, "owner", nil, eventSub("VPN")); return err }(),
		"past":      func() error { _, err := s.set(ctx, "owner", nil, eventSub("x", expiring(f.now))); return err }(),
		"resume":    func() error { _, _ = s.pause(t.Context(), "vpn"); _, err := s.resume(ctx, "other", "vpn"); return err }(),
		"absent":    func() error { _, err := s.resume(ctx, "owner", "absent"); return err }(),
		"pause":     func() error { _, err := s.pause(t.Context(), "absent"); return err }(),
	} {
		want := map[string]string{"replace": "event_subscription_owned", "same case": "event_subscription_conflict", "past": "", "resume": "event_subscription_owned", "absent": "event_subscription_not_found", "pause": "event_subscription_not_found"}[name]
		if err == nil || rpcCode(err) != want {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, owner := range []string{"owner", f.Identity.ID} {
		if sub, err := s.resume(ctx, owner, "vpn"); err != nil || sub.Disabled {
			t.Fatal(owner, sub, err)
		}
		if sub, err := s.pause(t.Context(), "vpn"); err != nil || !sub.Disabled {
			t.Fatal(sub, err)
		}
	}
	// A failed write neither enables nor loses a pause.
	rename := s.rename
	s.rename = func(string, string) error { return errors.New("disk full") }
	if _, err := s.resume(ctx, "owner", "vpn"); rpcCode(err) != model.EventStorageFailed || !s.list()[0].Disabled {
		t.Fatal("resumed before it was durable", err)
	}
	s.rename = rename
	if _, err := s.pause(t.Context(), "vpn"); err != nil {
		t.Fatal(err)
	}
	expires := f.now.Add(time.Minute)
	for i := range model.MaxEventSubscriptions - 1 {
		sub := eventSub(fmt.Sprint("n-", i))
		if i == 0 {
			sub.Expires = &expires
		}
		f.subscribe(t, "owner", sub)
	}
	if _, err := s.set(ctx, "owner", nil, eventSub("extra")); rpcCode(err) != "event_subscription_limit" {
		t.Fatal(err)
	}
	// An expired subscription is listed until its place or its ID is needed.
	f.now = expires
	if len(s.list()) != model.MaxEventSubscriptions {
		t.Fatal("expired subscription vanished")
	}
	f.subscribe(t, "other", eventSub("N-0"))
	if _, err := s.set(ctx, "owner", nil, eventSub("extra")); rpcCode(err) != "event_subscription_limit" {
		t.Fatal(err)
	}
	if removed, err := s.remove(t.Context(), model.EventUnsubscribeRequest{ID: "N-0"}); err != nil || !removed {
		t.Fatal(removed, err)
	}
	large := json.RawMessage(`{"x":"` + strings.Repeat("<", model.MaxEventActionArgsBytes-100) + `"}`)
	var err error
	for i := 0; err == nil && i < model.MaxEventSubscriptions-1; i++ {
		_, err = s.set(ctx, "owner", nil, eventSub(fmt.Sprint("n-", i), func(s *model.EventSubscription) { s.Action.Args = large }))
	}
	if rpcCode(err) != "event_subscription_limit" {
		t.Fatal("definitions are not bounded together", err)
	}
	if again := openEventSubscriptions(filepath.Dir(s.path), s.self); string(model.JSON(again.definitionsLocked())) != string(model.JSON(s.definitionsLocked())) {
		t.Fatal("file does not hold the definitions in effect")
	}
}

func expiring(at time.Time) func(*model.EventSubscription) {
	return func(s *model.EventSubscription) { s.Expires = &at }
}

func TestUnreadableEventSubscriptions(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.emit(t, "vpn.down", "")
	f.pull(t)
	f.wait(t, f.state(t, "vpn").LastTaskID)
	valid, err := os.ReadFile(f.eventSubs.path)
	if err != nil {
		t.Fatal(err)
	}
	// Without its state a subscription reads recent events again, and existing
	// tasks are not repeated.
	state, err := os.ReadFile(f.eventSubs.statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{`{"vpn":{"sources":{"x":{}}}}`, strings.Replace(string(state), `"instance"`, `"cursors":{"x":"y"},"instance"`, 1)} {
		if err := store.Bytes(f.eventSubs.statePath, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		f.restart(t)
		if len(f.state(t, "vpn").Cursors) != 0 {
			t.Fatal("loaded damaged state", content)
		}
		f.pull(t)
		f.counts(t, "vpn", "fired=0 skipped=0 expired=0 failed=0 denied=0")
		if f.calls.Load() != 1 {
			t.Fatal("event ran again")
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "subscriptions.json")
	for name, content := range map[string]string{
		"env":        strings.Replace(string(valid), `"capability":"test.event"`, `"capability":"exec.run","args":{"command":"x","env":{"A=B":"c"}}`, 1),
		"syntax":     "{",
		"null":       "null",
		"empty":      "",
		"unknown":    strings.Replace(string(valid), `"owner"`, `"extra":1,"owner"`, 1),
		"unowned":    strings.Replace(string(valid), `"owner":"owner"`, `"owner":""`, 1),
		"capability": strings.Replace(string(valid), "test.event", "peers.call", 1),
		"delivery":   strings.Replace(string(valid), `"capability":"test.event"`, `"capability":"exec.run","args":{"command":"x","stdin":"y"}`, 1),
		"twice":      "[" + strings.Trim(string(valid), "[]") + "," + strings.Trim(string(valid), "[]") + "]",
	} {
		if err := store.Bytes(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if s := openEventSubscriptions(dir, f.Identity.ID); len(s.list()) != 0 {
			t.Error("loaded damaged definitions:", name)
		}
		if kept, err := os.ReadFile(path + ".corrupt"); err != nil || string(kept) != content {
			t.Error("damaged definitions were not kept:", name, err)
		}
	}
}

func TestEventSourcesAreBounded(t *testing.T) {
	t.Parallel()
	var state storedEventState
	start := time.Now()
	for i := range model.MaxEventSubscriptionSources + 10 {
		state.put(fmt.Sprintf("%064d", i), eventSourceState{Used: start.Add(time.Duration(i))}, nil)
		state.put(fmt.Sprintf("%064d", 0), eventSourceState{Used: start.Add(time.Duration(i))}, nil)
	}
	if _, ok := state.Sources[fmt.Sprintf("%064d", 0)]; !ok || len(state.Sources) != model.MaxEventSubscriptionSources {
		t.Fatal("least recently used source was not the one evicted", len(state.Sources))
	}
	// A source that is being read stays, so that what its pull still writes does
	// not bring back an evicted one.
	oldest := fmt.Sprintf("%064d", 11)
	for id, position := range state.Sources {
		if position.Used.Before(state.Sources[oldest].Used) {
			oldest = id
		}
	}
	state.put("new", eventSourceState{Used: start.Add(time.Hour)}, map[string]bool{oldest: true})
	if _, ok := state.Sources[oldest]; !ok || len(state.Sources) != model.MaxEventSubscriptionSources {
		t.Fatal("evicted a source that is being read", len(state.Sources))
	}
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("all", func(s *model.EventSubscription) { s.Source = model.EventSourceAny }))
	// A rule that keeps changing the source it names adds no more than hints do.
	for i := range 2 * maxHintedSources {
		source := fmt.Sprintf("b%063d", i)
		f.eventEngine.enabled(f.subscribe(t, "owner", eventSub("moving", func(s *model.EventSubscription) { s.Source = source })))
		if len(f.eventEngine.sources) > maxHintedSources+1 || f.eventEngine.sources[source] == nil {
			t.Fatal("sources named once stay scheduled", len(f.eventEngine.sources))
		}
	}
	if _, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "moving"}); err != nil {
		t.Fatal(err)
	}
	clear(f.eventEngine.sources)
	hint := model.EventHint{Epoch: "e", Seq: 1}
	for i := range 2 * maxHintedSources {
		f.eventEngine.hint(fmt.Sprintf("%064d", i), hint)
	}
	f.eventEngine.hint(f.Identity.ID, hint)
	f.subscribe(t, "owner", eventSub("named"))
	delete(f.eventEngine.sources, eventTestSource) // As after its first read.
	f.eventEngine.hint(eventTestSource, model.EventHint{Epoch: "e", Seq: 1, Types: []string{"disk.full"}})
	if len(f.eventEngine.sources) != maxHintedSources || f.eventEngine.sources[f.Identity.ID] != nil {
		t.Fatal("scheduled sources", len(f.eventEngine.sources))
	}
	f.eventEngine.hint(eventTestSource, model.EventHint{Epoch: "e", Seq: 1, Types: []string{"disk.full", "vpn.up"}})
	if f.eventEngine.sources[eventTestSource] == nil {
		t.Fatal("hints for other sources displaced a named one")
	}
	// Names that no subscription uses any more do not pile up.
	if _, err := f.eventSubs.pause(t.Context(), "all"); err != nil {
		t.Fatal(err)
	}
	for i := range 100 {
		source := fmt.Sprintf("a%063d", i)
		f.eventEngine.enabled(f.subscribe(t, "owner", eventSub("named", func(s *model.EventSubscription) { s.Source = source })))
		if len(f.eventEngine.sources) > 2 || f.eventEngine.sources[source] == nil {
			t.Fatal("obsolete sources stay scheduled", len(f.eventEngine.sources))
		}
	}
}

func TestCheckEventPage(t *testing.T) {
	t.Parallel()
	event := func(seq uint64) model.Event {
		return model.Event{Seq: seq, ID: fmt.Sprint(seq), Type: "a", Time: time.Now(), Source: eventTestSource, Origin: "api"}
	}
	valid := model.EventReadResult{Events: []model.Event{event(3), event(5)}, Cursor: "e:6", Epoch: "e", Head: 6, Now: time.Now()}
	q := model.EventReadRequest{Cursor: "e:2"}
	if _, restarted, err := checkEventPage(eventTestSource, q, valid); err != nil || restarted {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*model.EventReadResult){
		"cursor":   func(r *model.EventReadResult) { r.Cursor = "x" },
		"epoch":    func(r *model.EventReadResult) { r.Epoch = "f" },
		"head":     func(r *model.EventReadResult) { r.Head = 5 },
		"short":    func(r *model.EventReadResult) { r.Head = 7 },
		"more":     func(r *model.EventReadResult) { r.HasMore = true },
		"stuck":    func(r *model.EventReadResult) { r.Events, r.HasMore, r.Head = nil, true, 7 },
		"silent":   func(r *model.EventReadResult) { r.Events, r.Cursor, r.Epoch, r.Head = nil, "f:1", "f", 1 },
		"rewound":  func(r *model.EventReadResult) { r.Events, r.Cursor, r.Head = nil, "e:1", 1 },
		"back":     func(r *model.EventReadResult) { r.Events, r.Cursor, r.HasMore = []model.Event{event(1)}, "e:1", true },
		"consumed": func(r *model.EventReadResult) { r.Events = []model.Event{event(2)} },
		// Losing old events never moves a position back.
		"truncated": func(r *model.EventReadResult) {
			r.Events, r.Truncated, r.HasMore, r.Head = []model.Event{event(1), event(2)}, true, true, 7
		},
		"order":  func(r *model.EventReadResult) { r.Events = []model.Event{event(5), event(3)} },
		"beyond": func(r *model.EventReadResult) { r.Events = []model.Event{event(7)} },
		"many":   func(r *model.EventReadResult) { r.Events = make([]model.Event, model.DefaultEventReadLimit+1) },
		"source": func(r *model.EventReadResult) { r.Events = []model.Event{event(3)}; r.Events[0].Source = "other" },
		"type":   func(r *model.EventReadResult) { r.Events = []model.Event{event(3)}; r.Events[0].Type = "A\n" },
		"year": func(r *model.EventReadResult) {
			r.Events = []model.Event{event(3)}
			r.Events[0].Time = time.Date(9999, 12, 31, 23, 0, 0, 0, time.FixedZone("", -3600))
		},
	} {
		result := valid
		change(&result)
		if _, _, err := checkEventPage(eventTestSource, q, result); err == nil {
			t.Error("accepted", name)
		}
	}
	// Nothing about times holds up a source.
	for _, now := range []time.Time{{}, time.Now().AddDate(-50, 0, 0), time.Now().AddDate(50, 0, 0)} {
		result := valid
		result.Now = now
		if _, _, err := checkEventPage(eventTestSource, q, result); err != nil {
			t.Error("source's clock", now, err)
		}
	}
	// A log that started over is the only way back, and is reported.
	for name, result := range map[string]model.EventReadResult{
		"new epoch":  {Events: []model.Event{event(1)}, Cursor: "f:1", Epoch: "f", Head: 1, Truncated: true},
		"older copy": {Events: []model.Event{event(1)}, Cursor: "e:1", Epoch: "e", Head: 1, Truncated: true},
	} {
		if _, restarted, err := checkEventPage(eventTestSource, q, result); err != nil || !restarted {
			t.Error(name, restarted, err)
		}
	}
}

// An answer is bounded before anything is allocated from it.
func TestDecodeEventPage(t *testing.T) {
	t.Parallel()
	page := func(events string) []byte {
		return []byte(`{"events":[` + events + `],"cursor":"e:1","head":1,"epoch":"e","hasMore":true,"later":1}`)
	}
	result, err := decodeEventPage(page(`{"seq":1},{"seq":2}`), 2)
	if err != nil || seqs(result.Events) != "1 2" || result.Cursor != "e:1" || !result.HasMore || result.Head != 1 {
		t.Fatal(result, err)
	}
	if result, err := decodeEventPage(page(strings.Repeat(`{},`, 300_000)+`{}`), 64); err == nil || len(result.Events) != 64 {
		t.Fatal("decoded more events than requested", len(result.Events), err)
	}
	for name, data := range map[string][]byte{
		"large": append(page(""), make([]byte, maxEventPageBytes)...), "syntax": []byte(`{`), "object": []byte(`{"events":{}}`), "missing": []byte(`{}`), "event": page(`1`), "torn": page(`{},`),
	} {
		if _, err := decodeEventPage(data, 64); err == nil {
			t.Error("decoded", name)
		}
	}
	// The largest page a source sends fits.
	l := fastEventLog(t)
	for i := range 100 {
		logEvent(t, l, "a", "", map[string]any{"i": i, "s": strings.Repeat("<", 2500)})
	}
	if data := model.JSON(readLog(t, l, fromStart(&Node{events: l}))); len(data) < maxEventPageBytes*3/4 {
		t.Fatal("test page is not large", len(data))
	} else if _, err := decodeEventPage(data, 64); err != nil {
		t.Fatal(err)
	}
}

// The scheduler reads each source once at a time and four sources at once,
// backs off from failures, and ends with everything it started.
func TestEventScheduler(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("all", func(s *model.EventSubscription) { s.Source = model.EventSourceAny }))
	synctest.Test(t, func(t *testing.T) {
		subs := &eventSubscriptions{now: time.Now, records: f.eventSubs.records}
		e := newEventEngine(&Node{Identity: f.Identity, work: f.work, eventSubs: subs, events: f.events})
		type answer struct {
			result model.EventReadResult
			err    error
		}
		var running, most, reads atomic.Int32
		answers := make(chan answer)
		e.read = func(ctx context.Context, source string, _ model.EventReadRequest) (model.EventReadResult, error) {
			reads.Add(1)
			most.Store(max(most.Load(), running.Add(1)))
			defer running.Add(-1)
			select {
			case a := <-answers:
				return a.result, a.err
			case <-ctx.Done():
				return model.EventReadResult{}, ctx.Err()
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() { e.run(ctx, nil); close(stopped) }()
		hint := model.EventHint{Epoch: "e", Seq: 1}
		for range 3 {
			for i := range 6 {
				e.hint(fmt.Sprintf("%064d", i), hint)
			}
		}
		synctest.Wait()
		if reads.Load() != eventPulls || running.Load() != eventPulls {
			t.Fatal("concurrent reads", reads.Load())
		}
		failed := answer{err: errors.New("unreachable")}
		for range 6 {
			answers <- failed
		}
		synctest.Wait()
		if reads.Load() != 6 || running.Load() != 0 {
			t.Fatal("failed source read again at once", reads.Load())
		}
		// Hints do not shorten a backoff. Keep one source; let it recover.
		one := fmt.Sprintf("%064d", 0)
		e.mu.Lock()
		for id := range e.sources {
			if id != one {
				delete(e.sources, id)
			}
		}
		e.mu.Unlock()
		count := reads.Load()
		for _, delay := range []time.Duration{5, 10, 20, 40, 80, 160, 300, 300} {
			e.hint(one, hint)
			time.Sleep(delay*time.Second - time.Millisecond)
			synctest.Wait()
			if reads.Load() != count {
				t.Fatal("read before its backoff ended", delay)
			}
			time.Sleep(time.Millisecond)
			answers <- failed
			synctest.Wait()
			if count++; reads.Load() != count {
				t.Fatal("reads", reads.Load(), count)
			}
		}
		// A change that may cure the failure reads at once. Not being shared
		// ends the retries of a source that no subscription names.
		e.schedule(one, true, true)
		answers <- answer{err: eventRefused(model.EventsNotShared, "events are not shared with this node")}
		synctest.Wait()
		count = reads.Load()
		time.Sleep(eventRetryMax + time.Second)
		synctest.Wait()
		e.mu.Lock()
		left := len(e.sources)
		e.mu.Unlock()
		if reads.Load() != count || left != 0 {
			t.Fatal("source without a share is still read", reads.Load()-count, left)
		}
		// Without admission nothing is read. It starts when admission returns.
		f.work.SetDisabled(true)
		e.hint(one, hint)
		time.Sleep(time.Minute)
		synctest.Wait()
		if reads.Load() != count {
			t.Fatal("read while disabled")
		}
		f.work.SetDisabled(false)
		time.Sleep(eventRetryMin)
		synctest.Wait()
		if running.Load() != 1 {
			t.Fatal("not read after enabling")
		}
		cancel()
		<-stopped
		if running.Load() != 0 || most.Load() != eventPulls {
			t.Fatal("reads outlived the engine", running.Load(), most.Load())
		}
	})
}

// lockCheck makes every action wait for a fleet lock decision, which check can
// use to change something while an event is being decided.
func (f *consumerFixture) lockCheck(check func()) {
	f.fleetVault.enforced = func() bool { return true }
	f.fleetVault.check = func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		check()
		return model.FleetVaultDecision{Allowed: true}, nil
	}
}

func (f *consumerFixture) subscribeLocked(t *testing.T, sub model.EventSubscription) {
	t.Helper()
	if _, err := f.eventSubs.set(t.Context(), "owner", &standingPrincipal{KeyID: "key"}, sub); err != nil {
		t.Fatal(err)
	}
}

// A definition replaced while one of its events is decided neither runs its new
// action for a page of the old types nor moves past events the new types select.
func TestEventSubscriptionReplacedDuringPage(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribeLocked(t, eventSub("vpn"))
	f.pull(t)
	for _, typ := range []string{"vpn.down", "disk.full", "vpn.up"} {
		f.emit(t, typ, "")
	}
	checks := 0
	f.lockCheck(func() {
		if checks++; checks == 1 {
			f.subscribeLocked(t, eventSub("vpn", func(s *model.EventSubscription) {
				s.Types, s.Action.Args = []string{"disk.*"}, json.RawMessage(`{"new":true}`)
			}))
		}
	})
	// The same pull reads again for the new definition, even without a hint.
	f.pull(t)
	f.counts(t, "vpn", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	epoch, _ := f.log.position()
	state := f.state(t, "vpn")
	if state.LastTaskID != model.EventTaskID("vpn", eventTestSource, epoch, 2) || len(f.tasks) != 1 {
		t.Fatalf("%+v", state)
	}
	if task := f.wait(t, state.LastTaskID); string(task.Spec.Args) != `{"new":true}` {
		t.Fatal(string(task.Spec.Args))
	}
	// The same between the last event of a page and its commit.
	f.emit(t, "disk.ok", "")
	page := nextPage(f.eventSubs)
	result, err := f.eventEngine.read(t.Context(), eventTestSource, page.request)
	if err != nil {
		t.Fatal(err)
	}
	end, _, err := checkEventPage(eventTestSource, page.request, result)
	if err != nil || !f.eventSubs.begin(page, result, end) {
		t.Fatal(err)
	}
	before := f.state(t, "vpn").Cursors[eventTestSource]
	f.subscribeLocked(t, eventSub("vpn", func(s *model.EventSubscription) { s.Types = []string{"*"} }))
	if err := f.eventSubs.commit(t.Context(), page, end, "name"); err != nil || f.state(t, "vpn").Cursors[eventTestSource] != before {
		t.Fatal("commit for a replaced definition", err)
	}
}

// Once a pause, replacement or removal is acknowledged, no task of the earlier
// definition is accepted, even if its submission was already waiting. Tasks
// accepted before a pause or replacement continue; removal cancels them.
func TestEventSubscriptionChangeEndsPendingAdmission(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(f *consumerFixture) error{
		"pause": func(f *consumerFixture) error { _, err := f.eventSubs.pause(t.Context(), "vpn"); return err },
		"replace": func(f *consumerFixture) error {
			_, err := f.eventSubs.set(context.Background(), "owner", nil, eventSub("vpn", func(s *model.EventSubscription) { s.MaxPerHour = 1 }))
			return err
		},
		"remove": func(f *consumerFixture) error {
			_, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "vpn"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newConsumer(t)
			f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.Action.Args = json.RawMessage(`{"block":true}`) }))
			f.emit(t, "vpn.down", "")
			f.pull(t)
			<-f.entered
			accepted := f.state(t, "vpn").LastTaskID
			// Acceptance waits for a lease write.
			settled := make(chan struct{})
			f.mu.Lock()
			f.leasePending, f.leaseSettled = true, settled
			f.mu.Unlock()
			f.emit(t, "vpn.up", "")
			pulled := make(chan error, 1)
			go func() {
				_, err := f.eventEngine.pull(context.Background(), eventTestSource, eventLogState{}, true)
				pulled <- err
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			eventually(t, ctx, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.accepting) == 1 })
			if err := change(f); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.leasePending = false
			close(settled)
			f.mu.Unlock()
			err := <-pulled
			if len(f.tasks) != 1 {
				t.Fatal("task accepted after the change", len(f.tasks), err)
			}
			want := "succeeded"
			if name == "remove" {
				// Keep the provider blocked so only cancellation can finish it.
				want = "cancelled"
			} else {
				close(f.block)
			}
			if task := f.wait(t, accepted); task.State != want {
				t.Fatal("accepted task", task.State)
			}
		})
	}
}

// The last check of a rule is the one that orders acceptance against a change or
// the end of the rule. A refusal leaves nothing for a restart to recover.
func TestEventRuleIsCheckedAtAcceptance(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	expires := f.now.Add(time.Hour).UTC()
	f.subscribeLocked(t, eventSub("vpn", expiring(expires)))
	f.emit(t, "vpn.down", "")
	f.pull(t)
	accepted := f.state(t, "vpn").LastTaskID
	f.emit(t, "vpn.up", "")
	f.lockCheck(func() { f.now = expires })
	f.pull(t)
	// Expiry is no lifetime for a task that was accepted in time. While it runs, it
	// writes temporary files of its own.
	if task := f.wait(t, accepted); task.State != "succeeded" {
		t.Fatal(task.State)
	}
	if _, err := os.Stat(f.taskPath(accepted)); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(f.taskPath(accepted)), "*.json"))
	rest, restErr := filepath.Glob(filepath.Join(filepath.Dir(f.taskPath(accepted)), store.TempPrefix+"*"))
	if err := errors.Join(err, restErr); err != nil || len(f.tasks) != 1 || len(files) != 1 || len(rest) != 0 {
		t.Fatal("task accepted after its rule expired", len(f.tasks), files, err)
	}
	f.counts(t, "vpn", "fired=1 skipped=0 expired=0 failed=0 denied=0")

	// A change waits for an acceptance that was decided before it, and decides
	// every later one.
	for name, change := range map[string]func() error{
		"pause": func() error { _, err := f.eventSubs.pause(t.Context(), "next"); return err },
		"remove": func() error {
			_, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "next"})
			return err
		},
		"conditional removal": func() error {
			_, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "next", IfRevision: f.eventSubs.records["next"].Revision})
			return err
		},
		"replace": func() error {
			_, err := f.eventSubs.set(t.Context(), "owner", nil, eventSub("next", func(s *model.EventSubscription) { s.MaxPerHour = 7 }))
			return err
		},
	} {
		f.subscribe(t, "owner", eventSub("next"))
		rec := f.eventSubs.records["next"]
		accept := f.eventSubs.accept(rec, rec.version, f.now.Add(24*time.Hour), nil)
		settled, err := accept()
		if err != nil {
			t.Fatal(name, err)
		}
		done := make(chan error, 1)
		go func() { done <- change() }()
		select {
		case <-done:
			t.Fatal(name, "returned while a task was being accepted")
		case <-time.After(50 * time.Millisecond):
		}
		settled()
		if err := <-done; err != nil {
			t.Fatal(name, err)
		}
		if _, err := accept(); !errors.Is(err, errRuleEnded) {
			t.Fatal(name, err)
		}
	}
}

// An expired ID can be taken by another owner, and its place by another ID. Both
// wait for a task that the old rule is still having accepted.
func TestReclaimedSubscriptionWaitsForAcceptance(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"vpn", "VPN"} {
		f := newConsumer(t)
		expires := f.now.Add(time.Hour).UTC()
		f.subscribe(t, "owner", eventSub("vpn", expiring(expires)))
		rec := f.eventSubs.records["vpn"]
		end, err := f.eventSubs.accept(rec, rec.version, f.now.Add(24*time.Hour), nil)()
		if err != nil {
			t.Fatal(err)
		}
		f.now = expires
		done := make(chan error, 1)
		go func() { _, err := f.eventSubs.set(t.Context(), "other", nil, eventSub(id)); done <- err }()
		select {
		case err := <-done:
			t.Fatal(id, "returned while a task of the expired rule was being accepted", err)
		case <-time.After(100 * time.Millisecond):
		}
		end()
		if err := <-done; err != nil || f.eventSubs.records[id].Owner != "other" || len(f.eventSubs.committing) != 0 {
			t.Fatal(id, err)
		}
	}
}

// The whole acceptance, as it happens for an event.
func TestReclaimedSubscriptionHasNoLaterTask(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	expires := f.now.Add(time.Hour).UTC()
	f.subscribe(t, "owner", eventSub("vpn", expiring(expires)))
	f.emit(t, "vpn.down", "")
	s := f.eventSubs
	var mu sync.Mutex
	now := f.now
	s.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	rec := s.records["vpn"]
	decide := s.accept(rec, rec.version, f.now.Add(24*time.Hour), nil)
	entered, release := make(chan struct{}), make(chan struct{})
	accept := func() (func(), error) {
		end, err := decide()
		close(entered)
		<-release
		return end, err
	}
	accepted := make(chan error, 1)
	go func() {
		_, _, err := f.startStandingTask(t.Context(), "owner", nil, rec.admission, rec.lifetime, accept, model.TaskSpec{ID: "late", Capability: "test.event"})
		accepted <- err
	}()
	<-entered
	mu.Lock()
	now = expires
	mu.Unlock()
	tasks := make(chan int, 1)
	go func() {
		if _, err := s.set(t.Context(), "other", nil, eventSub("vpn")); err != nil {
			t.Error(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		tasks <- len(f.tasks)
	}()
	select {
	case <-tasks:
		t.Fatal("replaced during the acceptance")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if count := <-tasks; count != 1 {
		t.Error("a task of the expired rule appeared later", count)
	}
	if err := <-accepted; err != nil {
		t.Error(err)
	}
	f.wait(t, "late")
}

// What an earlier definition decided about an unfinished page does not hold for
// its replacement, except that an event with a task has run.
func TestEventReplacementDecidesUnfinishedPage(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	defer close(f.block)
	f.subscribeLocked(t, eventSub("vpn", func(s *model.EventSubscription) { s.Action.Args = json.RawMessage(`{"block":true}`) }))
	f.pull(t)
	for _, typ := range []string{"vpn.down", "disk.full", "vpn.up"} {
		f.emit(t, typ, "")
	}
	f.lockCheck(func() {})
	empty := f.fillQueue()
	f.pull(t)
	empty()
	if state := f.state(t, "vpn"); state.Fired != 1 || !strings.Contains(state.LastError, "queue is full") {
		t.Fatalf("%+v", state)
	}
	f.subscribeLocked(t, eventSub("vpn", func(s *model.EventSubscription) {
		s.Types, s.Action.Args = []string{"*"}, json.RawMessage(`{"new":true}`)
	}))
	// A denial that arrives for a replaced definition says nothing about the new
	// one.
	checks := 0
	f.fleetVault.check = func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		if checks++; checks != 1 {
			return model.FleetVaultDecision{Allowed: true}, nil
		}
		f.subscribeLocked(t, eventSub("vpn", func(s *model.EventSubscription) { s.Types = []string{"disk.*", "vpn.up"} }))
		return model.FleetVaultDecision{}, nil
	}
	f.pull(t)
	f.counts(t, "vpn", "fired=3 skipped=0 expired=0 failed=0 denied=0")
	epoch, head := f.log.position()
	if state := f.state(t, "vpn"); len(f.tasks) != 3 || state.LastError != "" || state.Cursors[eventTestSource] != fmt.Sprintf("%s:%d", epoch, head) {
		t.Fatalf("%d %+v", len(f.tasks), state)
	}
}

// An event read again after its position was evicted is not counted again. One
// that a crash kept from being counted still is.
func TestEventReadAgainIsCountedOnce(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	all := func(s *model.EventSubscription) { s.Source, s.MaxPerHour = model.EventSourceAny, 10 }
	f.subscribe(t, "owner", eventSub("all", all))
	f.pull(t)
	stale, err := os.ReadFile(f.eventSubs.statePath)
	if err != nil {
		t.Fatal(err)
	}
	f.emit(t, "vpn.down", "")
	f.emit(t, "vpn.up", "")
	f.pull(t)
	charged := func() (count int) {
		state := f.eventSubs.records["all"].state
		for _, firings := range state.Firings {
			count += firings.Count
		}
		return count
	}
	for _, crash := range []bool{false, true} {
		f.now = time.Now().Add(time.Second)
		s := f.eventSubs
		s.mu.Lock()
		rec := s.records["all"]
		for i := range model.MaxEventSubscriptionSources {
			rec.state.put(fmt.Sprintf("%064d", i), eventSourceState{Cursor: "e:1", Used: f.now}, nil)
		}
		_, kept := rec.state.Sources[eventTestSource]
		s.mu.Unlock()
		if kept {
			t.Fatal("test needs an evicted position")
		}
		if crash {
			// It stops after the position was begun again and before the page ends.
			page := nextPage(s)
			if err := s.name(t.Context(), page, "name"); err != nil {
				t.Fatal(err)
			}
			f.restart(t)
		}
		last := f.state(t, "all").LastTaskID
		f.pull(t)
		if state := f.state(t, "all"); charged() != 2 || state.Fired != 2 || len(f.tasks) != 2 || state.LastTaskID != last {
			t.Fatal("crash", crash, "counted", charged(), state)
		}
	}
	if err := store.Bytes(f.eventSubs.statePath, stale, 0600); err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	f.pull(t)
	if charged() != 2 || f.state(t, "all").Fired != 0 {
		t.Fatal("firings lost in a crash", charged(), f.state(t, "all"))
	}
}

// Without an answer from the gateway a rule goes on under its last decision for
// an hour. Otherwise its events wait, and other rules do not wait for them.
func TestEventsWhileGatewayIsUnreachable(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribeLocked(t, eventSub("vpn", func(s *model.EventSubscription) { s.MaxAgeSeconds = 600 }))
	f.subscribe(t, f.Identity.ID, eventSub("local", func(s *model.EventSubscription) { s.MaxAgeSeconds = 7200 }))
	f.pull(t)
	decision, failure := model.FleetVaultDecision{Allowed: true}, error(nil)
	f.fleetVault.enforced = func() bool { return true }
	f.fleetVault.check = func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		return decision, failure
	}
	epoch, _ := f.log.position()
	round := func(when, want string, waits bool) {
		t.Helper()
		_, head := f.log.position()
		before := f.state(t, "vpn").Cursors[eventTestSource]
		f.pull(t)
		end := fmt.Sprintf("%s:%d", epoch, head)
		if got := f.state(t, "local").Cursors[eventTestSource]; got != end {
			t.Fatal(when, "another rule waited", got, end)
		}
		if waits {
			end = before
		}
		if got := f.state(t, "vpn").Cursors[eventTestSource]; got != end {
			t.Fatal(when, got, end)
		}
		// Why a rule waits is its own matter, and is said as it is.
		message := f.state(t, "vpn").LastError
		if waits != strings.Contains(message, "waits: no fleet lock decision: gateway unreachable") || strings.Contains(message, "read events from") || f.state(t, "local").LastError != "" {
			t.Fatal(when, message, f.state(t, "local").LastError)
		}
		f.counts(t, "vpn", want)
	}
	unreachable := errors.New("gateway unreachable")
	failure = unreachable
	f.emit(t, "vpn.down", "")
	round("never allowed", "fired=0 skipped=0 expired=0 failed=0 denied=0", true)
	failure = nil
	round("allowed", "fired=1 skipped=0 expired=0 failed=0 denied=0", false)
	failure = unreachable
	f.emit(t, "vpn.up", "")
	round("remembered", "fired=2 skipped=0 expired=0 failed=0 denied=0", false)
	// Age counts from the decision, not from the last use.
	lock := &f.eventSubs.records["vpn"].lock
	lock.age(standingFresh, standingFresh)
	f.emit(t, "vpn.up", "")
	round("remembered longer", "fired=3 skipped=0 expired=0 failed=0 denied=0", false)
	lock.age(0, 2*standingGrace) // Suspended.
	f.emit(t, "vpn.down", "")
	round("an hour later", "fired=3 skipped=0 expired=0 failed=0 denied=0", true)
	f.now = f.now.Add(20 * time.Minute)
	round("past its age", "fired=3 skipped=0 expired=1 failed=0 denied=0", false)
	// A new definition needs a decision of its own.
	failure = nil
	f.emit(t, "vpn.up", "")
	round("allowed again", "fired=4 skipped=0 expired=1 failed=0 denied=0", false)
	f.subscribeLocked(t, eventSub("vpn", func(s *model.EventSubscription) { s.MaxPerHour = 9 }))
	failure = unreachable
	f.emit(t, "vpn.down", "")
	round("replaced", "fired=4 skipped=0 expired=1 failed=0 denied=0", true)
	failure = nil
	round("replacement allowed", "fired=5 skipped=0 expired=1 failed=0 denied=0", false)
	// A denial is learned with the next question and ends what was remembered.
	lock.age(standingFresh, standingFresh)
	decision.Allowed = false
	f.emit(t, "vpn.up", "")
	round("denied", "fired=5 skipped=0 expired=1 failed=0 denied=1", false)
	failure = unreachable
	f.emit(t, "vpn.down", "")
	round("after a denial", "fired=5 skipped=0 expired=1 failed=0 denied=1", true)
}

func TestEventSubscriptionRevisions(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("old"))
	// A file from before revisions existed.
	data, err := os.ReadFile(f.eventSubs.path)
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	if err := json.Unmarshal(data, &records); err != nil || records[0]["revision"] == nil {
		t.Fatal(string(data), err)
	}
	delete(records[0], "revision")
	if err := store.Write(f.eventSubs.path, records); err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	old := f.eventSubs.list()[0].Revision
	f.restart(t)
	if old == "" || f.eventSubs.list()[0].Revision != old {
		t.Fatal("older subscription has no lasting revision")
	}
	s := f.eventSubs
	set := func(id, required string, perHour int, principal *standingPrincipal) (model.EventSubscription, error) {
		return s.set(t.Context(), "owner", principal, eventSub(id, func(sub *model.EventSubscription) {
			sub.IfRevision, sub.Revision, sub.MaxPerHour = required, "chosen", perHour
		}))
	}
	remove := func(id, required string) (bool, error) {
		return s.remove(t.Context(), model.EventUnsubscribeRequest{ID: id, IfRevision: required})
	}
	changed := func(err error) {
		t.Helper()
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != model.EventSubscriptionChanged || rpc.Outcome != model.OutcomeNotAccepted {
			t.Fatal(err)
		}
	}
	_, err = set("s", old, 1, nil)
	changed(err)
	first, err := set("s", model.EventShareAbsent, 1, nil)
	if err != nil || first.IfRevision != "" || first.Revision == "" || first.Revision == "chosen" {
		t.Fatal(first, err)
	}
	again, err := set("s", first.Revision, 1, nil)
	if err != nil || again.Revision == first.Revision {
		t.Fatal("identical write kept its revision", again, err)
	}
	_, err = remove("s", first.Revision)
	changed(err)
	first = again
	_, err = set("s", model.EventShareAbsent, 1, nil)
	changed(err)
	second, err := set("s", "", 2, nil)
	if err != nil || second.Revision == first.Revision {
		t.Fatal(second, err)
	}
	_, err = set("s", first.Revision, 3, nil)
	changed(err)
	_, err = remove("s", first.Revision)
	changed(err)
	if paused, err := s.pause(t.Context(), "s"); err != nil || paused.Revision != second.Revision {
		t.Fatal("pausing changed the revision", paused, err)
	}
	if resumed, err := s.resume(t.Context(), "owner", "s"); err != nil || resumed.Revision != second.Revision {
		t.Fatal("resuming changed the revision", resumed, err)
	}
	third, err := set("s", second.Revision, 2, &standingPrincipal{KeyID: "key"})
	if err != nil || third.Revision == second.Revision {
		t.Fatal("another principal has to be a change", third, err)
	}
	if data, err := os.ReadFile(s.path); err != nil || strings.Contains(string(data), "ifRevision") || !strings.Contains(string(data), third.Revision) {
		t.Fatal(string(data), err)
	}
	// A replacement that is being written decides a conditional removal.
	rename := s.rename
	entered, release := make(chan struct{}), make(chan struct{})
	s.rename = func(from, to string) error { entered <- struct{}{}; <-release; return rename(from, to) }
	replaced, removal := make(chan error, 1), make(chan error, 1)
	go func() { _, err := set("s", third.Revision, 4, nil); replaced <- err }()
	<-entered
	go func() { _, err := remove("s", third.Revision); removal <- err }()
	time.Sleep(50 * time.Millisecond)
	if len(s.list()) != 2 {
		t.Fatal("undecided removal took effect")
	}
	close(release)
	if err := <-replaced; err != nil {
		t.Fatal(err)
	}
	changed(<-removal)
	s.rename = rename
	if removed, err := remove("s", s.list()[1].Revision); err != nil || !removed {
		t.Fatal(removed, err)
	}
	if removed, err := remove("s", third.Revision); err != nil || removed {
		t.Fatal("absent subscription", removed, err)
	}
}

// A pause during a write holds for what that write publishes, whose answer says so. A
// pause says if the subscription is gone before it is stored.
func TestPauseDuringOtherChanges(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	s := f.eventSubs
	stored := f.subscribe(t, "owner", eventSub("vpn"))
	rename := s.rename
	entered, release := make(chan struct{}), make(chan struct{})
	s.rename = func(from, to string) error { entered <- struct{}{}; <-release; return rename(from, to) }
	set, paused := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := s.set(t.Context(), "owner", nil, eventSub("vpn", func(sub *model.EventSubscription) { sub.MaxPerHour = 1 }))
		set <- err
	}()
	<-entered
	go func() { _, err := s.pause(t.Context(), "vpn"); paused <- err }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool { return halting(&s.standingSet)("vpn") })
	release <- struct{}{}
	if err := <-set; rpcCode(err) != model.EventSuperseded {
		t.Fatal(err)
	}
	<-entered // The pause is not stored yet.
	if page := nextPage(s); len(page.readers) != 0 {
		t.Fatal("paused subscription was briefly active")
	}
	release <- struct{}{}
	if err := <-paused; err != nil {
		t.Fatal(err)
	}
	s.rename = rename
	for _, entry := range []model.EventSubscription{s.list()[0].EventSubscription, openEventSubscriptions(filepath.Dir(s.path), s.self).list()[0].EventSubscription} {
		if !entry.Disabled || entry.MaxPerHour != 1 || entry.Revision == stored.Revision {
			t.Fatal(entry)
		}
	}

	if _, err := s.resume(t.Context(), "owner", "vpn"); err != nil {
		t.Fatal(err)
	}
	s.writing <- struct{}{}
	removed := make(chan error, 1)
	go func() { _, err := s.pause(t.Context(), "vpn"); paused <- err }()
	eventually(t, ctx, func() bool { return halting(&s.standingSet)("vpn") })
	go func() { _, err := s.remove(t.Context(), model.EventUnsubscribeRequest{ID: "vpn"}); removed <- err }()
	eventually(t, ctx, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.records["vpn"] == nil })
	<-s.writing
	var gone *model.RPCError
	if err := <-paused; !errors.As(err, &gone) || gone.Code != "event_subscription_not_found" || gone.Outcome != "unknown" {
		t.Fatal(err)
	}
	if err := <-removed; err != nil {
		t.Fatal(err)
	}
	if _, err := s.pause(t.Context(), "vpn"); rpcCode(err) != "event_subscription_not_found" {
		t.Fatal(err)
	}
}

// Saving one source's page also saves what another source's unfinished one did, so
// that a restart counts and charges nothing twice.
func TestEventStateIsSavedPerPage(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	other := strings.Repeat("6", 64)
	otherLog := openEventLog(filepath.Join(t.TempDir(), "log.jsonl"), other)
	otherLog.now = func() time.Time { return f.now }
	reading := func() {
		read := f.eventEngine.read
		f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
			if source == other {
				return otherLog.read(ctx, q, everyEvent)
			}
			return read(ctx, source, q)
		}
	}
	reading()
	f.subscribe(t, "owner", eventSub("all", func(s *model.EventSubscription) {
		s.Source, s.MaxPerHour, s.Action.Args = model.EventSourceAny, 4, json.RawMessage(`{"block":true}`)
	}))
	f.pull(t)
	f.emit(t, "vpn.down", "")
	f.emit(t, "vpn.up", "")
	// The first event fires. The second meets a full queue.
	empty := f.fillQueue()
	f.pull(t)
	empty()
	f.counts(t, "all", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	if _, _, err := otherLog.emit(t.Context(), model.Event{Type: "vpn.down", Origin: "api"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.eventEngine.pull(t.Context(), other, eventLogState{}, true); err != nil {
		t.Fatal(err)
	}
	f.counts(t, "all", "fired=2 skipped=0 expired=0 failed=0 denied=0")
	stored, err := readEventStates(f.eventSubs.statePath)
	if state := stored["all"]; err != nil || state.Fired != 2 || len(state.Sources[other].Decided) != 0 || len(state.Sources[eventTestSource].Decided) != 1 || len(state.Sources[eventTestSource].Waiting) != 1 {
		t.Fatalf("%+v %v", state, err)
	}
	close(f.block)
	f.restart(t)
	reading()
	f.pull(t)
	// Two firings before the restart and one after it, each counted once.
	state := f.eventSubs.records["all"].state
	charged := 0
	for _, firings := range state.Firings {
		charged += firings.Count
	}
	if charged != 3 || f.state(t, "all").Fired != 3 {
		t.Fatal("budget after a restart", charged, f.state(t, "all"))
	}
}

// A reservation made while a page is read keeps its position, whatever the page
// contains.
func TestEventPageWaitsForAdmission(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.pull(t)
	start := f.state(t, "vpn").Cursors[eventTestSource]
	f.emit(t, "disk.full", "")
	read := f.eventEngine.read
	f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		defer f.pauseForUpdate()
		return read(ctx, source, q)
	}
	if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); !errors.As(err, new(temporaryRefusal)) || f.state(t, "vpn").Cursors[eventTestSource] != start {
		t.Fatal("moved during a reservation", err)
	}
	f.resumeAfterUpdate()
	f.eventEngine.read = read
	if f.pull(t); f.state(t, "vpn").Cursors[eventTestSource] == start {
		t.Fatal("did not move afterwards")
	}
}

// Every subscription that may have lost events says so.
func TestEventTruncationIsRecordedForAll(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("slow"))
	f.pull(t)
	f.emit(t, "vpn.down", "")
	if _, err := f.eventSubs.pause(t.Context(), "slow"); err != nil {
		t.Fatal(err)
	}
	f.subscribe(t, "owner", eventSub("fast"))
	f.pull(t)
	if _, err := f.eventSubs.resume(t.Context(), "owner", "slow"); err != nil {
		t.Fatal(err)
	}
	f.emit(t, "vpn.down", "")
	f.emit(t, "vpn.up", "")
	f.log.mu.Lock()
	f.log.events = f.log.events[2:] // Both missed the second event.
	f.log.mu.Unlock()
	f.pull(t)
	for _, id := range []string{"slow", "fast"} {
		if state := f.state(t, id); !strings.Contains(state.LastError, "some may have been missed") {
			t.Fatal(id, state.LastError)
		}
	}
}

// A source cannot keep a pull running by going back again and again.
func TestEventSourceCannotRestartForever(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.pull(t)
	e := f.eventEngine
	reads, fail := 0, 0
	e.read = func(context.Context, string, model.EventReadRequest) (model.EventReadResult, error) {
		if reads++; reads == fail {
			return model.EventReadResult{}, errors.New("unreachable")
		}
		epoch := identity.NewID()
		event := model.Event{Seq: 1, ID: "x", Type: "a", Time: f.now, Source: eventTestSource, Origin: "api"}
		return model.EventReadResult{Events: []model.Event{event}, Cursor: epoch + ":1", Epoch: epoch, Head: 9, Truncated: true, HasMore: true}, nil
	}
	source := &eventSource{}
	e.sources[eventTestSource] = source
	// round is one scheduled pull. It returns the number of reads and the delay
	// until the next.
	round := func() (int, time.Duration, error) {
		reads = 0
		source.running = true
		e.pulling++
		result, err := e.pull(t.Context(), eventTestSource, source.restarted, false)
		e.finish(t.Context(), eventTestSource, result, err)
		return reads, time.Until(source.due).Round(time.Second), err
	}
	if reads, delay, err := round(); !errors.Is(err, errEventLogRestarted) || reads != 2 || delay != 5*time.Second {
		t.Fatal(reads, delay, err)
	}
	// Having paid for it, a source may start over once more, so that one with two
	// real restarts recovers. The restart counts across an unrelated failure.
	fail = 2
	if reads, delay, err := round(); err == nil || errors.Is(err, errEventLogRestarted) || reads != 2 || delay != 10*time.Second || source.restarted.epoch == "" {
		t.Fatal(reads, delay, err)
	}
	fail = 0
	if reads, delay, err := round(); !errors.Is(err, errEventLogRestarted) || reads != 1 || delay != 20*time.Second || source.restarted.epoch != "" {
		t.Fatal(reads, delay, err)
	}
	// A restart this node could not follow has not been used up.
	f.work.SetDisabled(true)
	if _, _, err := round(); !errors.As(err, new(temporaryRefusal)) || source.restarted.epoch != "" {
		t.Fatal(err)
	}
}

// Nothing about a removed subscription stays on disk.
func TestUnsubscribeDropsState(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.subscribe(t, "owner", eventSub("kept"))
	f.pull(t)
	write := f.eventSubs.writeFile
	f.eventSubs.writeFile = func(string, any) error { return errors.New("disk full") }
	if removed, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "vpn"}); !removed || rpcCode(err) != model.EventStorageFailed {
		t.Fatal(removed, err)
	}
	f.eventSubs.writeFile = write
	if _, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "vpn"}); err != nil {
		t.Fatal(err)
	}
	if states, err := readEventStates(f.eventSubs.statePath); err != nil || len(states) != 1 || len(states["kept"].Sources) != 1 {
		t.Fatal(states, err)
	}
}

// Text that decodes to a time outside RFC 3339 in UTC must not stop the node.
func TestEventTimeOutsideUTCYears(t *testing.T) {
	t.Parallel()
	var event model.Event
	if err := json.Unmarshal([]byte(`{"seq":1,"id":"x","type":"a","time":"9999-12-31T23:59:59-01:00","source":"`+eventTestSource+`","origin":"api"}`), &event); err != nil {
		t.Fatal(err)
	}
	sub := eventSub("x", func(s *model.EventSubscription) {
		s.Action = model.EventAction{Capability: "exec.run", Args: json.RawMessage(`{"command":"x"}`)}
	})
	if _, err := eventTaskSpec(sub, "", "e", event); err == nil || event.Validate() == nil {
		t.Fatal("accepted", event.Time)
	}
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.eventEngine.read = func(context.Context, string, model.EventReadRequest) (model.EventReadResult, error) {
		return model.EventReadResult{Events: []model.Event{event}, Cursor: "e:1", Epoch: "e", Head: 1}, nil
	}
	if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); err == nil || !strings.Contains(err.Error(), "invalid event time") {
		t.Fatal(err)
	}
}

// The age of an event is measured by its source's clock, whatever it shows.
func TestEventAgeIgnoresClockDifference(t *testing.T) {
	t.Parallel()
	for _, ahead := range []time.Duration{0, 30 * 24 * time.Hour, -30 * 24 * time.Hour, 200 * 365 * 24 * time.Hour} {
		t.Run(ahead.String(), func(t *testing.T) {
			f := newConsumer(t)
			f.ahead = ahead
			f.emit(t, "vpn.down", "") // Before the subscription.
			f.now = f.now.Add(time.Second)
			f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.MaxAgeSeconds = 60 }))
			f.subscribe(t, "owner", eventSub("long", func(s *model.EventSubscription) { s.MaxAgeSeconds = 600 }))
			f.emit(t, "vpn.down", "")
			f.now = f.now.Add(61 * time.Second)
			f.emit(t, "vpn.up", "")
			f.now = f.now.Add(59 * time.Second)
			f.pull(t)
			f.counts(t, "vpn", "fired=1 skipped=0 expired=2 failed=0 denied=0")
			f.counts(t, "long", "fired=2 skipped=0 expired=1 failed=0 denied=0")
		})
	}
	// Without the source's clock, or with one that makes no sense, its event
	// times are taken as they are.
	for name, now := range map[string]time.Time{"absent": {}, "unencodable": time.Date(9999, 12, 31, 23, 0, 0, 0, time.FixedZone("", -3600))} {
		for _, ahead := range []time.Duration{0, -time.Hour} {
			f := newConsumer(t)
			f.ahead = ahead
			read := f.eventEngine.read
			f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
				result, err := read(ctx, source, q)
				result.Now = now
				return result, err
			}
			f.subscribe(t, "owner", eventSub("vpn"))
			f.emit(t, "vpn.down", "")
			f.pull(t)
			want := "fired=1 skipped=0 expired=0 failed=0 denied=0"
			if ahead != 0 {
				want = "fired=0 skipped=0 expired=1 failed=0 denied=0"
			}
			if f.counts(t, "vpn", want); t.Failed() {
				t.Fatal(name)
			}
		}
	}
	// A source whose clock was wrong and set back keeps events from its future.
	// Their age is unknown, so they do nothing, and those after them run.
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.ahead = 30 * 24 * time.Hour
	f.emit(t, "vpn.down", "")
	f.ahead = 0
	f.emit(t, "vpn.up", "")
	f.ahead = -eventClockTolerance / 2
	f.pull(t)
	f.counts(t, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
	epoch, _ := f.log.position()
	if state := f.state(t, "vpn"); state.Cursors[eventTestSource] != epoch+":2" || state.LastTaskID != model.EventTaskID("vpn", eventTestSource, epoch, 2) {
		t.Fatalf("%+v", state)
	}
	// The source reports its clock when it answers, and older ones nothing.
	l := testEventLog(t)
	l.now = func() time.Time { return time.Date(2040, 1, 2, 3, 4, 5, 6, time.FixedZone("", 3600)) }
	data := model.JSON(readLog(t, l, model.EventReadRequest{}))
	if result, err := decodeEventPage(data, 1); err != nil || !result.Now.Equal(l.now()) || !strings.Contains(string(data), `"now":"2040-01-02T02:04:05.000000006Z"`) {
		t.Fatal(string(data), err)
	}
	if data := model.JSON(model.EventReadResult{}); strings.Contains(string(data), "now") {
		t.Fatal(string(data))
	}
}

// Events wait for the end of a lease, whoever holds it, and expire if it lasts
// too long. The lease's own work is not affected.
func TestEventsWaitForLease(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.subscribe(t, "owner", eventSub("brief", func(s *model.EventSubscription) { s.MaxAgeSeconds = 60 }))
	f.pull(t)
	start := f.state(t, "vpn").Cursors[eventTestSource]
	value, err := f.leaseMethod("owner", "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 600}))
	if err != nil {
		t.Fatal(err)
	}
	lease := value.(model.Lease)
	f.emit(t, "vpn.down", "")
	leased := func() {
		t.Helper()
		f.pull(t)
		if state := f.state(t, "vpn"); state.Cursors[eventTestSource] != start || !strings.HasSuffix(state.LastError, "waits: this node is leased") {
			t.Fatalf("%+v", state)
		}
		if active, _ := f.work.State(); active != 0 || len(f.accepting) != 0 {
			t.Fatal("a refused action holds admission", active)
		}
	}
	leased()
	f.now = f.now.Add(61 * time.Second)
	leased()
	f.counts(t, "vpn", "fired=0 skipped=0 expired=0 failed=0 denied=0")
	f.counts(t, "brief", "fired=0 skipped=0 expired=1 failed=0 denied=0")
	if _, err := f.startTaskContext(t.Context(), "owner", model.TaskSpec{ID: "leased", Capability: "test.event", LeaseID: lease.ID}); err != nil {
		t.Fatal("work of the lease", err)
	}
	f.wait(t, "leased")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool { active, _ := f.work.State(); return active == 0 })
	leased()
	// A waiting event does not keep the lease from being released.
	if _, err := f.leaseMethod("owner", "leases.release", model.JSON(map[string]string{"id": lease.ID})); err != nil {
		t.Fatal(err)
	}
	f.pull(t)
	f.counts(t, "vpn", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	f.counts(t, "brief", "fired=0 skipped=0 expired=1 failed=0 denied=0")
}
