package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
)

// Only what the gateway allowed is remembered: for ten seconds without asking
// again, and for an hour while it does not answer.
func TestStandingMemory(t *testing.T) {
	f := newConsumer(t)
	principal, outage := &standingPrincipal{KeyID: "key"}, errors.New("unreachable")
	memory, asked := &standingMemory{}, 0
	admit := func(machine string) error {
		_, err := f.standingAdmission(t.Context(), standingRule{"owner", principal, 1, t.Context(), nil, memory}, nil, machine)
		return err
	}
	answer := func(allowed bool, err error) {
		f.fleetVault.check = func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
			asked++
			return model.FleetVaultDecision{Allowed: allowed}, err
		}
	}
	want := func(when, code string, asks int) {
		t.Helper()
		asked = 0
		if err := admit("a"); rpcCode(err) != code || (err == nil) != (code == "") || asked != asks {
			t.Fatal(when, err, "asked", asked)
		}
	}
	// Support for checks is announced between a success without one and the next.
	enforced := false
	f.fleetVault.enforced = func() bool { return enforced }
	answer(false, outage)
	want("not enforced", "", 0)
	enforced = true
	want("a decision that nobody made", model.FleetVaultUnavailable, 1)
	answer(true, nil)
	want("allowed", "", 1)
	answer(false, nil)
	want("fresh", "", 0)
	memory.age(standingFresh, standingFresh)
	answer(false, outage)
	want("remembered", "", 1)
	// Neither a suspended machine nor a clock that was set back makes it younger.
	answer(true, nil)
	want("renewed", "", 1)
	memory.age(time.Second, standingFresh)
	want("fresh only by the monotonic clock", "", 1)
	memory.age(standingFresh, time.Second)
	want("fresh only by the wall clock", "", 1)
	// Malformed replies are like an outage. An answer that is no reply to the
	// question is neither that nor a denial.
	memory.age(standingFresh, standingFresh)
	answer(false, fmt.Errorf("%w: {}", transport.ErrFleetVaultReply))
	want("malformed reply", "", 1)
	answer(false, fmt.Errorf("404: %w", transport.ErrFleetVaultStatus))
	want("unexpected status", model.FleetVaultUnavailable, 1)
	answer(false, outage)
	want("the memory is unchanged", "", 1)
	memory.age(standingGrace, standingGrace)
	want("an hour later", model.FleetVaultUnavailable, 1)
	for _, denial := range []error{nil, fmt.Errorf("401: %w", transport.ErrGatewayCredential)} {
		answer(true, nil)
		want("allowed again", "", 1)
		memory.age(standingFresh, standingFresh)
		answer(false, denial)
		want("denied", model.FleetVaultDenied, 1)
		answer(false, outage)
		want("after a denial", model.FleetVaultUnavailable, 1)
	}
	// Refreshing a full memory forgets nothing, and another entry only the oldest.
	answer(true, nil)
	for i := range model.MaxEventSubscriptionSources {
		if err := admit(fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	memory.age(standingFresh, standingFresh)
	// A clock can be too coarse to tell which of these was the first.
	oldest := string(model.JSON([]string{"0"}))
	at := memory.allowed[oldest]
	memory.allowed[oldest] = standingAllowance{awake: at.awake.Add(-time.Second), wall: at.wall.Add(-time.Second)}
	if err := admit("7"); err != nil || len(memory.allowed) != model.MaxEventSubscriptionSources {
		t.Fatal("refreshed", len(memory.allowed), err)
	}
	if err := admit("more"); err != nil || len(memory.allowed) != model.MaxEventSubscriptionSources {
		t.Fatal("added", len(memory.allowed), err)
	}
	answer(false, outage)
	for machine, allowed := range map[string]bool{"0": false, "1": true, "7": true, "more": true} {
		if err := admit(machine); (err == nil) != allowed {
			t.Error(machine, err)
		}
	}

	now := time.Now()
	for _, tc := range []struct {
		awake, wall time.Duration
		holds       bool
	}{
		{0, 0, true},
		{59 * time.Minute, 59 * time.Minute, true},
		{time.Hour, time.Hour, false},
		{time.Minute, 2 * time.Hour, false}, // Suspended, or the clock was set ahead.
		{time.Minute, 30 * time.Minute, true},
		{2 * time.Hour, time.Minute, false},
		{time.Minute, -time.Minute, false},
		{100 * time.Millisecond, -100 * time.Millisecond, false}, // However little.
		{0, -time.Nanosecond, false},
		{50 * time.Minute, 5 * time.Minute, false}, // Set back, and still after the decision.
		{time.Minute, time.Minute - time.Second/2, true},
	} {
		if got := (standingAllowance{awake: now.Add(-tc.awake), wall: now.Round(0).Add(-tc.wall)}).within(standingGrace, now); got != tc.holds {
			t.Error(tc, got)
		}
	}
}

// lockFixture asks a gateway that takes its time, from one pull after another.
type lockFixture struct {
	*consumerFixture
	asked atomic.Int32
	ended atomic.Int32
}

func newLockFixture(t *testing.T, gateway func(ctx context.Context) (model.FleetVaultDecision, error)) *lockFixture {
	t.Helper()
	f := &lockFixture{consumerFixture: newConsumer(t)}
	f.subscribeLocked(t, eventSub("account", func(s *model.EventSubscription) { s.MaxPerHour = 1000 }))
	f.subscribe(t, f.Identity.ID, eventSub("local", func(s *model.EventSubscription) { s.MaxPerHour = 1000 }))
	f.pull(t)
	f.fleetVault.enforced = func() bool { return true }
	f.fleetVault.check = func(ctx context.Context, _ model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		f.asked.Add(1)
		defer f.ended.Add(1)
		return gateway(ctx)
	}
	return f
}

func (f *lockFixture) timedPull(t *testing.T, limit time.Duration) {
	t.Helper()
	began := time.Now()
	f.pull(t)
	if took := time.Since(began); took > limit {
		t.Fatal("pull took", took)
	}
}

func allowAfter(delay time.Duration) func(context.Context) (model.FleetVaultDecision, error) {
	return func(ctx context.Context) (model.FleetVaultDecision, error) {
		select {
		case <-time.After(delay):
			return model.FleetVaultDecision{Allowed: true}, nil
		case <-ctx.Done():
			return model.FleetVaultDecision{}, ctx.Err()
		}
	}
}

// A slow gateway delays a pull once for each rule and not for each event.
func TestSlowGatewayDelaysPullOnce(t *testing.T) {
	synctest.Test(t, testSlowGatewayDelaysPullOnce)
}

func testSlowGatewayDelaysPullOnce(t *testing.T) {
	f := newLockFixture(t, allowAfter(900*time.Millisecond))
	const events = 50
	for range events {
		f.emit(t, "vpn.down", "")
	}
	f.pull(t)
	for _, id := range []string{"account", "local"} {
		f.counts(t, id, fmt.Sprintf("fired=%d skipped=0 expired=0 failed=0 denied=0", events))
	}
	if f.asked.Load() != 1 {
		t.Fatal("asked", f.asked.Load())
	}
}

// An answer that comes after the pull stopped waiting refreshes the rule's memory.
// The next try uses it, without asking and whatever event it is for.
func TestLateAnswerRefreshesMemory(t *testing.T) {
	synctest.Test(t, testLateAnswerRefreshesMemory)
}

func testLateAnswerRefreshesMemory(t *testing.T) {
	f := newLockFixture(t, allowAfter(1500*time.Millisecond))
	f.emit(t, "vpn.down", "")
	f.emit(t, "vpn.up", "")
	f.timedPull(t, standingPatience+500*time.Millisecond)
	f.counts(t, "local", "fired=2 skipped=0 expired=0 failed=0 denied=0")
	f.counts(t, "account", "fired=0 skipped=0 expired=0 failed=0 denied=0")
	// Another pull does not wait again for the same request.
	f.timedPull(t, 300*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool { return f.ended.Load() == 1 })
	f.eventEngine.late.Wait()
	f.emit(t, "vpn.down", "")
	f.timedPull(t, time.Second)
	f.counts(t, "account", "fired=3 skipped=0 expired=0 failed=0 denied=0")
	if f.asked.Load() != 1 {
		t.Fatal("asked", f.asked.Load())
	}
	// Once it is not fresh any more the gateway is asked again. It is as slow as
	// before, and what it allowed counts for an hour.
	lock := &f.eventSubs.records["account"].lock
	lock.age(standingFresh, standingFresh)
	f.emit(t, "vpn.up", "")
	f.timedPull(t, standingPatience+500*time.Millisecond)
	f.counts(t, "account", "fired=4 skipped=0 expired=0 failed=0 denied=0")
	f.eventEngine.late.Wait()
	lock.age(standingGrace, standingGrace)
	f.emit(t, "vpn.up", "")
	f.timedPull(t, standingPatience+500*time.Millisecond)
	f.counts(t, "account", "fired=4 skipped=0 expired=0 failed=0 denied=0")
	if f.asked.Load() != 3 {
		t.Fatal("asked", f.asked.Load())
	}
	f.eventEngine.late.Wait()
}

// A request ends with the definition it is for, and its result is not stored, even
// if it allows the rule.
func TestLateAnswerForChangedDefinition(t *testing.T) {
	cancelled := make(chan struct{})
	f := newLockFixture(t, func(ctx context.Context) (model.FleetVaultDecision, error) {
		<-ctx.Done()
		close(cancelled)
		return model.FleetVaultDecision{Allowed: true}, nil
	})
	f.emit(t, "vpn.down", "")
	f.timedPull(t, standingPatience+500*time.Millisecond)
	rec := f.eventSubs.records["account"]
	if rec.lock.late == nil {
		t.Fatal("no request in flight")
	}
	f.subscribeLocked(t, eventSub("account", func(s *model.EventSubscription) { s.MaxPerHour = 9 }))
	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("request outlived its definition")
	}
	f.eventEngine.late.Wait()
	f.fleetVault.check = func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		return model.FleetVaultDecision{}, errors.New("unreachable")
	}
	f.pull(t)
	f.counts(t, "account", "fired=0 skipped=0 expired=0 failed=0 denied=0")
	if len(rec.lock.allowed) != 0 || rec.lock.late != nil {
		t.Fatal("stored", rec.lock.allowed)
	}
}

// Stopping the engine ends a request in flight and waits for it.
func TestLateRequestEndsWithEngine(t *testing.T) {
	f := newLockFixture(t, func(ctx context.Context) (model.FleetVaultDecision, error) {
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		return model.FleetVaultDecision{}, ctx.Err()
	})
	f.emit(t, "vpn.down", "")
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { f.eventEngine.run(ctx, nil); close(stopped) }()
	f.eventEngine.schedule(eventTestSource, true, true)
	lock := &f.eventSubs.records["account"].lock
	wait, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	eventually(t, wait, func() bool { lock.mu.Lock(); defer lock.mu.Unlock(); return lock.late != nil })
	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("engine does not stop")
	}
	if f.asked.Load() != 1 || f.ended.Load() != 1 || lock.late != nil {
		t.Fatal("request outlived the engine", f.asked.Load(), f.ended.Load())
	}
}

// A rule has one request that outlives its pull, also if it follows every source.
// A denial ends what was allowed, and an older answer does not restore it.
func TestOneLateRequestForEachRule(t *testing.T) {
	f := newConsumer(t)
	f.fleetVault.enforced = func() bool { return true }
	var mu sync.Mutex
	answers := map[string]chan bool{}
	ended := map[string]error{}
	f.fleetVault.check = func(ctx context.Context, q model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		machine := q.MachineIDs[0]
		if machine == f.Identity.ID {
			machine = q.MachineIDs[1]
		}
		mu.Lock()
		answer := answers[machine]
		mu.Unlock()
		select {
		case allowed := <-answer:
			return model.FleetVaultDecision{Allowed: allowed}, nil
		case <-ctx.Done():
			mu.Lock()
			defer mu.Unlock()
			ended[machine] = ctx.Err()
			return model.FleetVaultDecision{}, ctx.Err()
		}
	}
	memory, late := &standingMemory{}, &sync.WaitGroup{}
	rule := standingRule{"owner", &standingPrincipal{KeyID: "key"}, 1, t.Context(), nil, memory}
	pull := func() *standingPull { return &standingPull{answers: map[*standingMemory]standingAnswer{}, late: late} }
	for _, machine := range []string{"a", "b", "c"} {
		answers[machine] = make(chan bool, 1)
	}
	for _, machine := range []string{"a", "b"} {
		if _, err := f.standingAdmission(t.Context(), rule, pull(), machine); rpcCode(err) != model.FleetVaultUnavailable {
			t.Fatal(machine, err)
		}
	}
	answers["c"] <- false
	if _, err := f.standingAdmission(t.Context(), rule, pull(), "c"); rpcCode(err) != model.FleetVaultDenied {
		t.Fatal(err)
	}
	answers["a"] <- true
	late.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(ended) != 1 || ended["b"] == nil || memory.late != nil || len(memory.allowed) != 0 {
		t.Fatal(ended, memory.allowed)
	}
}

// A pull that outlasts its answer does not act on it, and does not ask twice.
func TestPullOutlastsAnswer(t *testing.T) {
	f := newConsumer(t)
	f.fleetVault.enforced = func() bool { return true }
	asked, allowed := 0, true
	f.fleetVault.check = func(context.Context, model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		asked++
		return model.FleetVaultDecision{Allowed: allowed}, nil
	}
	memory := &standingMemory{}
	rule := standingRule{"owner", &standingPrincipal{KeyID: "key"}, 1, t.Context(), nil, memory}
	for _, allowed = range []bool{true, false} {
		asked = 0
		pull := &standingPull{answers: map[*standingMemory]standingAnswer{}, late: &sync.WaitGroup{}}
		for range 2 {
			if _, err := f.standingAdmission(t.Context(), rule, pull, "a"); (err == nil) != allowed || asked != 1 {
				t.Fatal(allowed, asked, err)
			}
		}
		memory.age(standingFresh, standingFresh)
		answer := pull.answers[memory]
		answer.at = standingAllowance{awake: answer.at.awake.Add(-standingFresh), wall: answer.at.wall.Add(-standingFresh)}
		pull.answers[memory] = answer
		if _, err := f.standingAdmission(t.Context(), rule, pull, "a"); !errors.Is(err, errAskAgain) || asked != 1 {
			t.Fatal("used an old answer", allowed, asked, err)
		}
	}
}

// A denial about one source of a rule ends what another pull was allowed for its
// own source. That pull does not ask again, and does not go on either.
func TestDenialEndsAllowanceOfAnotherPull(t *testing.T) {
	f := newConsumer(t)
	other := strings.Repeat("6", 64)
	f.subscribeLocked(t, eventSub("all", func(s *model.EventSubscription) { s.Source = model.EventSourceAny }))
	f.pull(t)
	f.emit(t, "vpn.down", "")
	f.emit(t, "vpn.up", "")
	asked := 0
	f.fleetVault.enforced = func() bool { return true }
	f.fleetVault.check = func(_ context.Context, q model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		if slices.Contains(q.MachineIDs, other) {
			return model.FleetVaultDecision{}, nil
		}
		asked++
		return model.FleetVaultDecision{Allowed: true}, nil
	}
	rec := f.eventSubs.records["all"]
	rule := standingRule{rec.Owner, rec.Principal, rec.version, rec.admission, nil, &rec.lock}
	denied := false
	f.eventSubs.now = func() time.Time {
		// Between the two events.
		f.mu.Lock()
		first := len(f.tasks) == 1 && !denied
		denied = denied || first
		f.mu.Unlock()
		if first {
			if _, err := f.standingAdmission(t.Context(), rule, nil, other); rpcCode(err) != model.FleetVaultDenied {
				t.Error(err)
			}
		}
		return f.now
	}
	f.pull(t)
	f.counts(t, "all", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	if retry, _ := f.eventSubs.retry(eventTestSource); !denied || asked != 1 || retry.IsZero() || retry.After(time.Now()) {
		t.Fatal("denied", denied, "asked", asked, "retry", retry)
	}
	f.pull(t)
	if f.counts(t, "all", "fired=2 skipped=0 expired=0 failed=0 denied=0"); asked != 2 {
		t.Fatal("asked", asked)
	}
}

// A task can wait for a lease to be settled after its event was found to be due.
// What was true then has to be true when it is accepted.
func TestEventIsCheckedAfterWaitingForAcceptance(t *testing.T) {
	for name, tc := range map[string]struct {
		grace     bool // The gateway does not answer, and the memory admits the rule.
		meanwhile func(f *lockFixture, later func(time.Duration))
		want      string
		next      string // After another pull.
	}{
		"nothing": {meanwhile: func(*lockFixture, func(time.Duration)) {},
			want: "fired=1 skipped=0 expired=0 failed=0 denied=0", next: "fired=1 skipped=0 expired=0 failed=0 denied=0"},
		"too old": {meanwhile: func(_ *lockFixture, later func(time.Duration)) { later(61 * time.Second) },
			want: "fired=0 skipped=0 expired=1 failed=0 denied=0", next: "fired=0 skipped=0 expired=1 failed=0 denied=0"},
		"not fresh": {meanwhile: func(f *lockFixture, _ func(time.Duration)) {
			f.eventSubs.records["account"].lock.age(standingFresh, standingFresh)
		}, want: "fired=0 skipped=0 expired=0 failed=0 denied=0", next: "fired=1 skipped=0 expired=0 failed=0 denied=0"},
		"an hour old": {grace: true, meanwhile: func(f *lockFixture, _ func(time.Duration)) {
			f.eventSubs.records["account"].lock.age(standingGrace, standingGrace)
		}, want: "fired=0 skipped=0 expired=0 failed=0 denied=0", next: "fired=0 skipped=0 expired=0 failed=0 denied=0"},
	} {
		t.Run(name, func(t *testing.T) {
			var outage atomic.Bool
			f := newLockFixture(t, func(context.Context) (model.FleetVaultDecision, error) {
				if outage.Load() {
					return model.FleetVaultDecision{}, errors.New("unreachable")
				}
				return model.FleetVaultDecision{Allowed: true}, nil
			})
			if _, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "local"}); err != nil {
				t.Fatal(err)
			}
			f.subscribeLocked(t, eventSub("account", func(s *model.EventSubscription) { s.MaxAgeSeconds = 60 }))
			if tc.grace {
				rec := f.eventSubs.records["account"]
				if _, err := f.standingAdmission(t.Context(), standingRule{rec.Owner, rec.Principal, rec.version, rec.admission, nil, &rec.lock}, nil, eventTestSource); err != nil {
					t.Fatal(err)
				}
				rec.lock.age(standingFresh, standingFresh)
				outage.Store(true)
			}
			f.emit(t, "vpn.down", "")
			var mu sync.Mutex
			now := f.now
			f.eventSubs.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
			settled := make(chan struct{})
			f.mu.Lock()
			f.leasePending, f.leaseSettled = true, settled
			f.mu.Unlock()
			pulled := make(chan error, 1)
			go func() {
				_, err := f.eventEngine.pull(context.Background(), eventTestSource, eventLogState{}, true)
				pulled <- err
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			eventually(t, ctx, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.accepting) == 1 })
			tc.meanwhile(f, func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() })
			f.mu.Lock()
			f.leasePending = false
			close(settled)
			f.mu.Unlock()
			if err := <-pulled; err != nil {
				t.Fatal(err)
			}
			f.counts(t, "account", tc.want)
			f.pull(t)
			f.counts(t, "account", tc.next)
			waits := strings.Contains(f.state(t, "account").LastError, "waits: no fleet lock decision")
			if started := strings.HasPrefix(tc.next, "fired=1"); len(f.tasks) == 1 != started || waits != tc.grace {
				t.Fatal("tasks", len(f.tasks), f.state(t, "account").LastError)
			}
		})
	}
}

// The same for a monitor that waits for a provider slot.
func TestMonitorIsCheckedAfterWaitingForSlot(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(*fakeFleetVault)
		age    time.Duration
		runs   bool
		reason string
	}{
		"still fresh":  {answer: func(v *fakeFleetVault) { v.denyStable = true }, runs: true},
		"renewed":      {answer: func(*fakeFleetVault) {}, age: standingFresh, runs: true},
		"remembered":   {answer: func(v *fakeFleetVault) { v.fail = errors.New("unreachable") }, age: standingFresh, runs: true},
		"denied":       {answer: func(v *fakeFleetVault) { v.denyStable = true }, age: standingFresh, reason: "fleet vault policy"},
		"not answered": {answer: func(v *fakeFleetVault) { v.fail = errors.New("unreachable") }, age: standingGrace, reason: "no fleet lock decision"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMonitorFixture(t)
			vault := &fakeFleetVault{key: "key-1", owner: "owner-1", enforced: true, allowances: [][]string{{f.Identity.ID}}}
			vault.install(f.Node)
			script := newProbeScript(t, "mark")
			if _, err := f.eventMonitors.set(t.Context(), "owner", &standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"}, script.monitor(t, "m", model.EventStateExit)); err != nil {
				t.Fatal(err)
			}
			f.idle()
			var releases []func()
			for range cap(f.executionPool.slots) {
				release, err := acquireProviderSlot(t.Context(), f.executionPool)
				if err != nil {
					t.Fatal(err)
				}
				releases = append(releases, release)
			}
			tick, done := f.begin(t, "m"), make(chan struct{})
			go func() { tick(); close(done) }()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			eventually(t, ctx, func() bool { return *f.executionPool.snapshot().Queued == 1 })
			vault.set(tc.answer)
			f.eventMonitors.records["m"].lock.age(tc.age, tc.age)
			for _, release := range releases {
				release()
			}
			<-done
			f.idle()
			status := f.status(t, "m")
			if script.started() != tc.runs || (status.State == model.EventStateOK) != tc.runs || !strings.Contains(status.LastError, tc.reason) || (status.LastError == "") != tc.runs {
				t.Fatalf("%+v", status)
			}
		})
	}
}

// Checks can become required while a task waits. The rule then needs a decision
// that nobody has made, except if it belongs to the local API.
func TestEnforcementBeginsWhileTaskWaits(t *testing.T) {
	f := newLockFixture(t, func(context.Context) (model.FleetVaultDecision, error) {
		return model.FleetVaultDecision{Allowed: true}, nil
	})
	var enforced atomic.Bool
	f.fleetVault.enforced = enforced.Load
	f.emit(t, "vpn.down", "")
	settled := make(chan struct{})
	f.mu.Lock()
	f.leasePending, f.leaseSettled = true, settled
	f.mu.Unlock()
	pulled := make(chan error, 1)
	go func() {
		_, err := f.eventEngine.pull(context.Background(), eventTestSource, eventLogState{}, true)
		pulled <- err
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.accepting) == 1 })
	enforced.Store(true)
	f.mu.Lock()
	f.leasePending = false
	close(settled)
	f.mu.Unlock()
	if err := <-pulled; err != nil {
		t.Fatal(err)
	}
	f.counts(t, "account", "fired=0 skipped=0 expired=0 failed=0 denied=0")
	f.counts(t, "local", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	if f.asked.Load() != 0 {
		t.Fatal("asked during the acceptance")
	}
	f.pull(t)
	if f.counts(t, "account", "fired=1 skipped=0 expired=0 failed=0 denied=0"); f.asked.Load() != 1 {
		t.Fatal("asked", f.asked.Load())
	}
}

// The same while a probe waits for a provider slot.
func TestEnforcementBeginsWhileProbeWaits(t *testing.T) {
	for _, denied := range []bool{false, true} {
		f := newMonitorFixture(t)
		vault := &fakeFleetVault{key: "key-1", owner: "owner-1", denyStable: denied, allowances: [][]string{{f.Identity.ID}}}
		vault.install(f.Node)
		script := newProbeScript(t, "mark")
		if _, err := f.eventMonitors.set(t.Context(), "owner", &standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"}, script.monitor(t, "m", model.EventStateExit)); err != nil {
			t.Fatal(err)
		}
		f.idle()
		var releases []func()
		for range cap(f.executionPool.slots) {
			release, err := acquireProviderSlot(t.Context(), f.executionPool)
			if err != nil {
				t.Fatal(err)
			}
			releases = append(releases, release)
		}
		tick, done := f.begin(t, "m"), make(chan struct{})
		go func() { tick(); close(done) }()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		eventually(t, ctx, func() bool { return *f.executionPool.snapshot().Queued == 1 })
		vault.set(func(v *fakeFleetVault) { v.enforced = true })
		for _, release := range releases {
			release()
		}
		<-done
		f.idle()
		if status := f.status(t, "m"); len(vault.take()) != 1 || script.started() == denied || (status.State == "") != denied {
			t.Fatalf("denied %v: %+v", denied, status)
		}
	}
}

// Announcing a change can wait for the state file and for the event log. What was
// allowed before has to hold when the event is added.
func TestMonitorAnnouncementNeedsCurrentAllowance(t *testing.T) {
	newFixture := func(t *testing.T) (*monitorFixture, *fakeFleetVault) {
		f := newMonitorFixture(t)
		vault := &fakeFleetVault{key: "key-1", owner: "owner-1", enforced: true, allowances: [][]string{{f.Identity.ID}}}
		vault.install(f.Node)
		if _, err := f.eventMonitors.set(t.Context(), "owner", &standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"}, eventMonitorFor("m")); err != nil {
			t.Fatal(err)
		}
		f.idle()
		f.read(t, "m", "a")
		vault.take()
		return f, vault
	}
	pending := func(t *testing.T, f *monitorFixture, message string) {
		t.Helper()
		if status := f.status(t, "m"); status.State != "a" || f.eventMonitors.records["m"].state.Pending == nil || f.changes(t) != "" || !strings.Contains(status.LastError, message) {
			t.Fatalf("%+v %q", status, f.changes(t))
		}
	}
	t.Run("event log", func(t *testing.T) {
		f, vault := newFixture(t)
		armed := true
		f.events.now = func() time.Time { // Called first with the log's writer held.
			if armed {
				armed = false
				f.eventMonitors.records["m"].lock.age(standingFresh, standingFresh)
			}
			return time.Now()
		}
		f.read(t, "m", "b")
		if pending(t, f, "has to be renewed"); armed || len(vault.take()) != 0 {
			t.Fatal("asked with the log's writer held")
		}
		vault.set(func(v *fakeFleetVault) { v.denyStable = true })
		f.read(t, "m", "b")
		pending(t, f, "fleet vault policy")
		vault.set(func(v *fakeFleetVault) { v.denyStable = false })
		if status := f.read(t, "m", "b"); status.State != "b" || status.LastError != "" || f.changes(t) != "a>b" {
			t.Fatalf("%+v %s", status, f.changes(t))
		}
	})
	for _, denied := range []bool{true, false} {
		t.Run(fmt.Sprint("state file, denied ", denied), func(t *testing.T) {
			f, vault := newFixture(t)
			write := f.eventMonitors.writeFile
			f.eventMonitors.writeFile = func(path string, value any) error {
				f.eventMonitors.records["m"].lock.age(standingFresh, standingFresh)
				return write(path, value)
			}
			vault.set(func(v *fakeFleetVault) { v.denyStable = denied })
			f.read(t, "m", "b")
			if len(vault.take()) != 1 {
				t.Fatal("not asked again")
			}
			if denied {
				pending(t, f, "fleet vault policy")
			} else if f.changes(t) != "a>b" {
				t.Fatal(f.status(t, "m"), f.changes(t))
			}
		})
	}
}

// Denials about other sources can end what one event was allowed again and again.
// It is tried again at once only the first time.
func TestRepeatedInvalidationBacksOff(t *testing.T) {
	f := newConsumer(t)
	other := strings.Repeat("6", 64)
	f.subscribeLocked(t, eventSub("all", func(s *model.EventSubscription) { s.Source = model.EventSourceAny }))
	f.pull(t)
	f.fleetVault.enforced = func() bool { return true }
	f.fleetVault.check = func(_ context.Context, q model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		return model.FleetVaultDecision{Allowed: !slices.Contains(q.MachineIDs, other)}, nil
	}
	rec := f.eventSubs.records["all"]
	rule := standingRule{rec.Owner, rec.Principal, rec.version, rec.admission, nil, &rec.lock}
	invalidate := true
	f.eventSubs.now = func() time.Time {
		// Whenever the pull goes on after it was allowed.
		rec.lock.mu.Lock()
		allowed := len(rec.lock.allowed) != 0
		rec.lock.mu.Unlock()
		if allowed && invalidate {
			if _, err := f.standingAdmission(t.Context(), rule, nil, other); rpcCode(err) != model.FleetVaultDenied {
				t.Error(err)
			}
		}
		return f.now
	}
	expect := func(delays ...time.Duration) {
		t.Helper()
		for i, want := range delays {
			f.pull(t)
			retry, _ := f.eventSubs.retry(eventTestSource)
			if got := max(0, time.Until(retry)).Round(time.Second); retry.IsZero() || got != want*time.Second {
				t.Fatal("attempt", i, "retry after", got, "want", want)
			}
		}
	}
	f.emit(t, "vpn.down", "")
	expect(0, 5, 10, 20)
	invalidate = false
	f.pull(t)
	f.counts(t, "all", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	// Another event has an immediate retry of its own.
	rec.lock.age(standingFresh, standingFresh)
	invalidate = true
	f.emit(t, "vpn.up", "")
	expect(0, 5)
}
