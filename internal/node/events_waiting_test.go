package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

// waitingFixture is a node that follows its own log with a running engine, for a
// rule that needs the gateway and one of the local API that does not.
type waitingFixture struct {
	*consumerFixture
	ctx      context.Context
	reads    atomic.Int32
	asked    atomic.Int32
	decision atomic.Pointer[func() (model.FleetVaultDecision, error)]
}

func newWaitingFixture(t *testing.T) *waitingFixture {
	t.Helper()
	f := &waitingFixture{consumerFixture: newConsumer(t)}
	var cancel context.CancelFunc
	f.ctx, cancel = context.WithTimeout(t.Context(), 3*time.Minute)
	f.eventSubs.now = time.Now
	f.decide(model.FleetVaultDecision{}, errors.New("connection refused"))
	f.fleetVault.enforced = func() bool { return true }
	f.fleetVault.check = func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		f.asked.Add(1)
		return (*f.decision.Load())()
	}
	f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		f.reads.Add(1)
		return f.eventEngine.readSource(ctx, source, q)
	}
	own := func(s *model.EventSubscription) { s.Source, s.MaxPerHour = f.Identity.ID, 1000 }
	f.subscribeLocked(t, eventSub("account", own))
	f.subscribe(t, f.Identity.ID, eventSub("local", own))
	stopped := make(chan struct{})
	go func() { f.eventEngine.run(f.ctx, nil); close(stopped) }()
	t.Cleanup(func() { cancel(); <-stopped })
	return f
}

func (f *waitingFixture) decide(decision model.FleetVaultDecision, err error) {
	answer := func() (model.FleetVaultDecision, error) { return decision, err }
	f.decision.Store(&answer)
}

func (f *waitingFixture) emit(t *testing.T, count int) {
	t.Helper()
	for range count {
		f.events.mu.Lock()
		f.events.tokens = eventBurst
		f.events.mu.Unlock()
		local(t, f.ctx, f.Node, model.EventsEmit, model.EventEmitRequest{Type: "vpn.down"}, nil)
	}
}

// fires waits until a rule has had count tasks, and fails when limit passes
// without another one. How fast a machine stores many tasks does not matter.
func (f *waitingFixture) fires(t *testing.T, id string, count uint64, limit time.Duration) {
	t.Helper()
	last, progressed := f.state(t, id).Fired, time.Now()
	eventually(t, f.ctx, func() bool {
		fired := f.state(t, id).Fired
		if took := time.Since(progressed); (fired < count || fired != last) && took > limit {
			t.Fatal(id, "fired", fired, "of", count, "and the next only after", took)
		}
		if fired != last {
			last, progressed = fired, time.Now()
		}
		return fired >= count
	})
	f.counts(t, id, fmt.Sprintf("fired=%d skipped=0 expired=0 failed=0 denied=0", count))
}

// A rule that has to wait for a decision delays no other rule of its source, now
// or later, and asks again only when its own time has come.
func TestWaitingRuleDelaysNoOther(t *testing.T) {
	f := newWaitingFixture(t)
	f.emit(t, 1)
	f.fires(t, "local", 1, 2*time.Second)
	eventually(t, f.ctx, func() bool {
		return strings.Contains(f.state(t, "account").LastError, "waits: no fleet lock decision: connection refused")
	})
	for i := range 5 {
		f.emit(t, 1)
		f.fires(t, "local", uint64(i+2), 2*time.Second)
	}
	if state := f.state(t, "local"); f.asked.Load() != 1 || state.LastError != "" {
		t.Fatal("hints for another rule had the waiting one try again", f.asked.Load(), state)
	}
	// It tries again by itself. Nothing else happens to the source by then.
	f.decide(model.FleetVaultDecision{Allowed: true}, nil)
	f.fires(t, "account", 6, 7*time.Second)
	if state := f.state(t, "account"); state.LastError != "" {
		t.Fatal(state.LastError)
	}
}

// More events than one read returns lie between a waiting rule and the others.
// When its decision arrives it runs all of them in order.
func TestWaitingRuleFarBehind(t *testing.T) {
	t.Parallel()
	f := newWaitingFixture(t)
	f.emit(t, 1)
	eventually(t, f.ctx, func() bool { return f.state(t, "account").LastError != "" })
	const behind = model.DefaultEventReadLimit + 3
	f.emit(t, behind)
	f.fires(t, "local", behind+1, 10*time.Second)
	f.emit(t, 1)
	f.fires(t, "local", behind+2, 2*time.Second)
	if state := f.state(t, "account"); state.Fired != 0 || state.Cursors[f.Identity.ID] != "" && !strings.HasSuffix(state.Cursors[f.Identity.ID], ":0") {
		t.Fatalf("%+v", state)
	}
	f.decide(model.FleetVaultDecision{Allowed: true}, nil)
	f.eventEngine.reconcile(true) // As when the gateway is back.
	f.fires(t, "account", behind+2, 10*time.Second)
	epoch, _ := f.events.position()
	f.mu.Lock()
	defer f.mu.Unlock()
	var last time.Time
	for seq := range uint64(behind + 2) {
		task := f.tasks[model.EventTaskID("account", f.Identity.ID, epoch, seq+1)]
		if task == nil || task.Created.Before(last) {
			t.Fatal("event ran out of order or not at all", seq+1)
		}
		last = task.Created
	}
	if len(f.tasks) != 2*(behind+2) {
		t.Fatal("tasks", len(f.tasks))
	}
}

// A gateway that neither answers nor refuses holds up only the rule that asks. Its
// answer is used when that rule tries again.
func TestWaitingRuleAndHangingGateway(t *testing.T) {
	f := newWaitingFixture(t)
	answered := make(chan struct{})
	hang := func() (model.FleetVaultDecision, error) {
		<-answered
		return model.FleetVaultDecision{Allowed: true}, nil
	}
	f.decision.Store(&hang)
	for i := range 4 {
		f.emit(t, 1)
		f.fires(t, "local", uint64(i+1), standingPatience+2*time.Second)
	}
	eventually(t, f.ctx, func() bool {
		return strings.Contains(f.state(t, "account").LastError, "the gateway has not answered yet")
	})
	if f.asked.Load() != 1 {
		t.Fatal("asked again without an answer", f.asked.Load())
	}
	close(answered)
	f.fires(t, "account", 4, eventRetryMin+2*time.Second)
	if f.asked.Load() != 1 {
		t.Fatal("asked again for a fresh decision", f.asked.Load())
	}
}

// What this node refuses to every rule keeps events waiting as long as it lasts,
// without reading the source all the time.
func TestRulesContinueAfterLease(t *testing.T) {
	t.Parallel()
	f := newWaitingFixture(t)
	f.decide(model.FleetVaultDecision{Allowed: true}, nil)
	value, err := f.leaseMethod("owner", "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 600}))
	if err != nil {
		t.Fatal(err)
	}
	f.emit(t, 1)
	for _, id := range []string{"account", "local"} {
		eventually(t, f.ctx, func() bool { return strings.HasSuffix(f.state(t, id).LastError, "waits: this node is leased") })
	}
	reads := f.reads.Load()
	time.Sleep(eventRetryMin + time.Second)
	if f.reads.Load() != reads {
		t.Fatal("read during the lease", f.reads.Load()-reads)
	}
	if _, err := f.leaseMethod("owner", "leases.release", model.JSON(map[string]string{"id": value.(model.Lease).ID})); err != nil {
		t.Fatal(err)
	}
	f.fires(t, "account", 1, eventRetryMin+2*time.Second)
	f.fires(t, "local", 1, eventRetryMin+2*time.Second)
}

// The backoff is the rule's own. It ends with the wait or with the definition.
func TestWaitingRuleBackoff(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribeLocked(t, eventSub("vpn"))
	f.pull(t)
	f.lockCheck(func() {})
	check, outage := f.fleetVault.check, func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		return model.FleetVaultDecision{}, errors.New("connection refused")
	}
	f.fleetVault.check = outage
	f.emit(t, "vpn.down", "")
	// The rule stamps its retry with the clock during the pull, and the store at
	// the end of the pull can take long on a busy machine. So the delay is
	// measured from just before the pull: it may exceed want by at most the
	// time that the pull and finish took.
	delay := func(fresh bool, want time.Duration) {
		t.Helper()
		start := time.Now()
		result, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, fresh)
		e, s := f.eventEngine, &eventSource{running: true}
		e.sources[eventTestSource] = s
		e.pulling++
		e.finish(t.Context(), eventTestSource, result, err)
		if s.failures != 0 || e.sources[eventTestSource] != s {
			t.Fatal("a waiting rule counts as a failure of its source", s.failures)
		}
		if got, took := s.due.Sub(start), time.Since(start); got < want || got > want+took {
			t.Fatal("retry after", got, "want", want, "within", took)
		}
	}
	for _, want := range []time.Duration{5, 10, 20, 40, 80, 160, 300, 300} {
		delay(true, want*time.Second)
		if page := nextPage(f.eventSubs); len(page.readers) != 0 {
			t.Fatal("tried again before its time")
		}
	}
	f.subscribeLocked(t, eventSub("vpn", func(s *model.EventSubscription) { s.MaxPerHour = 7 }))
	delay(false, 5*time.Second) // The backoff of an earlier definition does not count.
	f.fleetVault.check = check
	f.pull(t)
	if retry, _ := f.eventSubs.retry(eventTestSource); !retry.IsZero() || f.state(t, "vpn").Fired != 1 || len(f.eventSubs.waitingFor("")) != 0 {
		t.Fatal("still waits", retry)
	}
}

// A rule that catches up from far behind takes turns with those at the end of the
// log, within the bounds of one pull.
func TestCatchingUpRuleTakesTurns(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.log.appendFile = func(string, []byte) error { return nil }
	f.subscribeLocked(t, eventSub("behind", func(s *model.EventSubscription) { s.MaxPerHour = 1 }))
	f.subscribe(t, f.Identity.ID, eventSub("ahead", func(s *model.EventSubscription) { s.Types = []string{"disk.*"} }))
	f.pull(t)
	f.lockCheck(func() {})
	check := f.fleetVault.check
	f.fleetVault.check = func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		return model.FleetVaultDecision{}, errors.New("connection refused")
	}
	const events = 12 * model.DefaultEventReadLimit
	for range events {
		f.emit(t, "vpn.down", "")
	}
	for range 4 { // The rule ahead passes everything; the other one stays.
		if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, false); err != nil {
			t.Fatal(err)
		}
	}
	epoch, head := f.log.position()
	end := func() string { return fmt.Sprintf("%s:%d", epoch, head) }
	if f.state(t, "ahead").Cursors[eventTestSource] != end() || f.state(t, "behind").Cursors[eventTestSource] == end() {
		t.Fatal(f.state(t, "ahead"), f.state(t, "behind"))
	}
	f.fleetVault.check = check
	reads, read := 0, f.eventEngine.read
	f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		reads++
		return read(ctx, source, q)
	}
	rounds := uint64(0)
	for more := true; more; {
		rounds++
		reads = 0
		f.emit(t, "disk.full", "")
		_, head = f.log.position()
		result, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, rounds == 1)
		if err != nil || reads > eventPullPages {
			t.Fatal(reads, err)
		}
		if state := f.state(t, "ahead"); state.Fired != rounds || state.Cursors[eventTestSource] != end() {
			t.Fatalf("held up in round %d: %+v", rounds, state)
		}
		if more = result.more; rounds > 4 {
			t.Fatal("does not catch up")
		}
	}
	f.counts(t, "behind", fmt.Sprintf("fired=1 skipped=%d expired=0 failed=0 denied=0", events-1))
	if f.state(t, "behind").Cursors[eventTestSource] != end() || rounds < 2 {
		t.Fatal("rounds", rounds)
	}
}

// Rules at two positions find out about one restart of the source's log, which
// must not look like two.
func TestLogRestartWithWaitingRule(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribeLocked(t, eventSub("account"))
	f.subscribe(t, f.Identity.ID, eventSub("local"))
	f.emit(t, "vpn.down", "")
	f.pull(t)
	f.lockCheck(func() {})
	check := f.fleetVault.check
	f.fleetVault.check = func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		return model.FleetVaultDecision{}, errors.New("connection refused")
	}
	f.emit(t, "vpn.down", "")
	f.pull(t)
	f.log = openEventLog(filepath.Join(t.TempDir(), "log.jsonl"), eventTestSource)
	f.emit(t, "vpn.up", "")
	f.fleetVault.check = check
	f.pull(t)
	epoch, _ := f.log.position()
	for _, id := range []string{"account", "local"} {
		if state := f.state(t, id); state.Cursors[eventTestSource] != epoch+":1" || !strings.Contains(state.LastError, "some may have been missed") {
			t.Fatalf("%s %+v", id, state)
		}
	}
}

// A log that was restored to an older copy can still have the position at which a
// read begins. That read is not for a rule that was further.
func TestRestoredLogWithRulesAtTwoPositions(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribeLocked(t, eventSub("behind", func(s *model.EventSubscription) { s.MaxPerHour = 1 }))
	f.subscribe(t, f.Identity.ID, eventSub("ahead", func(s *model.EventSubscription) { s.Types = []string{"none"} }))
	emit := func(typ string, count int) {
		for range count {
			f.emit(t, typ, "")
		}
	}
	emit("disk.full", 3)
	emit("vpn.down", 2)
	f.pull(t)
	f.lockCheck(func() {})
	check := f.fleetVault.check
	f.fleetVault.check = func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		return model.FleetVaultDecision{}, errors.New("connection refused")
	}
	f.subscribeLocked(t, eventSub("behind"))
	emit("vpn.down", 5)
	copied, err := os.ReadFile(f.log.path)
	if err != nil {
		t.Fatal(err)
	}
	emit("vpn.down", 5)
	f.pull(t)
	epoch, _ := f.log.position()
	if f.state(t, "ahead").Cursors[eventTestSource] != epoch+":15" || f.state(t, "behind").Cursors[eventTestSource] != epoch+":5" {
		t.Fatal(f.state(t, "ahead"), f.state(t, "behind"))
	}
	restored := filepath.Join(t.TempDir(), "log.jsonl")
	if err := store.Bytes(restored, copied, 0600); err != nil {
		t.Fatal(err)
	}
	f.log = openEventLog(restored, eventTestSource)
	// What is at the beginning of the log is for the rule ahead.
	f.subscribe(t, f.Identity.ID, eventSub("ahead", func(s *model.EventSubscription) { s.Types = []string{"disk.*"} }))
	f.fleetVault.check = check
	s := f.eventSubs
	progress := &pullProgress{forced: true, pages: 1, lock: standingPull{answers: map[*standingMemory]standingAnswer{}, late: &f.eventEngine.late}}
	s.mu.Lock()
	behind := s.records["behind"].state.Sources[eventTestSource]
	behind.Used = time.Time{}
	s.records["behind"].state.Sources[eventTestSource] = behind
	s.mu.Unlock()
	page := s.page(eventTestSource, progress, false)
	if page.request.Cursor != epoch+":5" || len(page.readers) != 2 {
		t.Fatal("test needs both rules in one read", page.request.Cursor, len(page.readers))
	}
	answer, err := f.eventEngine.read(t.Context(), eventTestSource, page.request)
	if err != nil {
		t.Fatal(err)
	}
	page.received, page.sourceNow = f.now, answer.Now
	end, again, err := checkEventPage(eventTestSource, page.request, answer)
	if err != nil || again || len(s.restored(page, answer)) != 1 || !s.begin(page, answer, end) {
		t.Fatal(again, err)
	}
	if err := f.eventEngine.process(t.Context(), page, answer, end); err != nil {
		t.Fatal(err)
	}
	if f.state(t, "behind").Cursors[eventTestSource] != epoch+":10" || f.state(t, "ahead").Cursors[eventTestSource] != "" {
		t.Fatal("advanced by a read for another position", f.state(t, "ahead"))
	}
	f.pull(t)
	state := f.state(t, "ahead")
	if state.Fired != 3 || state.Cursors[eventTestSource] != epoch+":10" || !strings.Contains(state.LastError, "some may have been missed") {
		t.Fatalf("did not start over %+v", state)
	}
}

// An event that waited until it was too old counts as expired, once, although its
// source does not send it any more.
func TestWaitingEventExpiresOnce(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.MaxAgeSeconds = 60 }))
	f.pull(t)
	value, err := f.leaseMethod("owner", "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 600}))
	if err != nil {
		t.Fatal(err)
	}
	f.emit(t, "vpn.down", "")
	f.pull(t)
	f.now = f.now.Add(61 * time.Second)
	if _, err := f.leaseMethod("owner", "leases.release", model.JSON(map[string]string{"id": value.(model.Lease).ID})); err != nil {
		t.Fatal(err)
	}
	// Positions that cannot be stored at first do not count it twice.
	write := f.eventSubs.writeFile
	f.eventSubs.writeFile = func(string, any) error { return errors.New("disk full") }
	for range 2 {
		if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); err == nil {
			t.Fatal("test needs a failed write")
		}
	}
	f.eventSubs.writeFile = write
	for range 2 {
		f.pull(t)
		f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
	}
	epoch, _ := f.log.position()
	if state := f.state(t, "vpn"); state.Cursors[eventTestSource] != epoch+":1" || state.LastError != "" {
		t.Fatalf("%+v", state)
	}
	// An event that is decided in time, or that is in the next page, is not affected.
	f.emit(t, "vpn.up", "")
	f.pull(t)
	f.counts(t, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
}

// While positions cannot be stored nothing else is read, so that what exists only
// in memory stays as it is.
func TestUnstoredPositionsHoldBackEvents(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.MaxPerHour = 1000 }))
	f.pull(t)
	write, read, reads := f.eventSubs.writeFile, f.eventEngine.read, 0
	f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		reads++
		return read(ctx, source, q)
	}
	f.eventSubs.writeFile = func(string, any) error { return errors.New("disk full") }
	f.emit(t, "vpn.down", "")
	for i := range 20 {
		if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); !errors.As(err, new(eventStateError)) {
			t.Fatal(err)
		}
		f.emit(t, "vpn.up", "")
		if i == 10 {
			// Another definition has nothing to store, and changes nothing about that.
			f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.MaxPerHour = 999 }))
		}
	}
	decided := f.eventSubs.records["vpn"].state.Sources[eventTestSource].Decided
	if reads != 1 || len(f.tasks) != 1 || len(decided) != 1 || len(f.eventSubs.unstored) != 1 {
		t.Fatal("went on", reads, len(f.tasks), len(decided), len(f.eventSubs.unstored))
	}
	f.eventSubs.writeFile = write
	f.pull(t)
	f.counts(t, "vpn", "fired=21 skipped=0 expired=0 failed=0 denied=0")
	if len(f.tasks) != 21 || len(f.eventSubs.unstored) != 0 || f.state(t, "vpn").LastError != "" {
		t.Fatal(len(f.tasks), f.state(t, "vpn"))
	}
	stored, err := readEventStates(f.eventSubs.statePath)
	if err != nil || stored["vpn"].Fired != 21 {
		t.Fatal(stored, err)
	}
}

// What refused a task decides whether it is tried again, not how long that took.
func TestLateStorageErrorIsFinal(t *testing.T) {
	f := newConsumer(t)
	if err := os.MkdirAll(filepath.Join(f.taskPath("late"), "in the way"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	accept := func() (func(), error) { <-ctx.Done(); return func() {}, nil }
	_, accepted, err := f.startStandingTask(ctx, "owner", nil, t.Context(), t.Context(), accept, model.TaskSpec{ID: "late", Capability: "test.event"})
	if err == nil || accepted || errors.As(err, new(temporaryRefusal)) {
		t.Fatal("storage error", err)
	}
	// Having waited in vain for a lease to be settled is another matter.
	f.mu.Lock()
	f.leasePending, f.leaseSettled = true, make(chan struct{})
	f.mu.Unlock()
	short, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if _, _, err := f.startStandingTask(short, "owner", nil, t.Context(), t.Context(), accept, model.TaskSpec{ID: "other", Capability: "test.event"}); !errors.As(err, new(temporaryRefusal)) {
		t.Fatal("not accepted in time", err)
	}
	f.mu.Lock()
	f.leasePending = false
	f.mu.Unlock()
}

// Another owner takes over an expired rule the way a client does: with the
// revision that the listing shows.
func TestReclaimExpiredSubscriptionByRevision(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	expires := f.now.Add(time.Hour).UTC()
	first := f.subscribe(t, "owner", eventSub("vpn", expiring(expires)))
	subscribe := func(revision string) error {
		f.eventEngine.mu.Lock()
		clear(f.eventEngine.sources)
		f.eventEngine.mu.Unlock()
		return f.Call(t.Context(), "", model.EventsSubscribe, eventSub("vpn", func(s *model.EventSubscription) { s.IfRevision = revision }), nil)
	}
	if err := subscribe(first.Revision); rpcCode(err) != "event_subscription_owned" {
		t.Fatal("rule in effect", err)
	}
	f.now = expires
	var listed []model.EventSubscriptionEntry
	local(t, t.Context(), f.Node, model.EventsSubscriptions, map[string]any{}, &listed)
	if len(listed) != 1 || listed[0].Revision != first.Revision {
		t.Fatal(listed)
	}
	for _, revision := range []string{model.EventShareAbsent, "other"} {
		if err := subscribe(revision); rpcCode(err) != model.EventSubscriptionChanged {
			t.Fatal(revision, err)
		}
	}
	if err := subscribe(listed[0].Revision); err != nil {
		t.Fatal(err)
	}
	if rec := f.eventSubs.records["vpn"]; rec.Owner != f.Identity.ID || rec.Revision == first.Revision {
		t.Fatal(rec.EventSubscription)
	}
	// A removal that is not stored is listed, and can be followed in the same way.
	sync := f.eventSubs.rename
	f.eventSubs.rename = func(string, string) error { return errors.New("disk full") }
	if _, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "vpn"}); err == nil {
		t.Fatal("test needs a failed removal")
	}
	f.eventSubs.rename = sync
	if err := subscribe(f.eventSubs.list()[0].Revision); err != nil {
		t.Fatal(err)
	}
}
