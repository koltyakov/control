package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// stepKind is a kind of record with steps that a definition cannot take back.
type stepKind struct {
	begin   func(id string) (end func())
	rename  *func(from, to string) error
	now     *func() time.Time
	closing *func() <-chan struct{}
	writing chan struct{}
	sync    *func(dir string) error
	listed  func(id string) string // Its state, as a listing has it.
	removed func() bool            // What the last removal said.
	set     func(ctx context.Context, owner, id string, expires *time.Time) error
	changes map[string]func(ctx context.Context, id string) error
}

func stepKinds(t *testing.T) map[string]*stepKind {
	self := strings.Repeat("f", 64)
	subs, monitors := openEventSubscriptions(t.TempDir(), self), openEventMonitors(t.TempDir(), self)
	monitors.writeFile = func(string, any) error { return nil }
	set := func(ctx context.Context, owner, id string, expires *time.Time) error {
		_, err := subs.set(ctx, owner, nil, eventSub(id, func(s *model.EventSubscription) { s.Expires = expires }))
		return err
	}
	setMonitor := func(ctx context.Context, owner, id string, expires *time.Time) error {
		_, err := monitors.set(ctx, owner, nil, eventMonitorFor(id, func(m *model.EventMonitor) { m.Expires = expires }))
		return err
	}
	state := func(owner string, disabled bool, problem string) string {
		text := fmt.Sprintf("%s paused=%v", owner, disabled)
		if problem == removalPending {
			text += " removed"
		}
		return text
	}
	removed, removedMonitor := false, false
	var interval atomic.Int32 // An identical monitor is not stored again.
	return map[string]*stepKind{
		"subscription": {
			begin:  func(id string) func() { subs.mu.Lock(); defer subs.mu.Unlock(); return subs.commitLocked(id) },
			rename: &subs.rename, now: &subs.now, closing: &subs.closing, writing: subs.writing, sync: &subs.sync, set: set,
			removed: func() bool { return removed },
			listed: func(id string) string {
				for _, e := range subs.list() {
					if e.ID == id {
						return state(e.Owner, e.Disabled, e.State.LastError)
					}
				}
				return ""
			},
			changes: map[string]func(context.Context, string) error{
				"paused":  func(ctx context.Context, id string) error { _, err := subs.pause(ctx, id); return err },
				"resumed": func(ctx context.Context, id string) error { _, err := subs.resume(ctx, "first", id); return err },
				"removed": func(ctx context.Context, id string) (err error) {
					removed, err = subs.remove(ctx, model.EventUnsubscribeRequest{ID: id})
					return err
				},
				"removed if": func(ctx context.Context, id string) (err error) {
					removed, err = subs.remove(ctx, model.EventUnsubscribeRequest{ID: id, IfRevision: "r"})
					return err
				},
				"in effect": func(ctx context.Context, id string) error {
					_, err := subs.set(ctx, "first", nil, eventSub(id, func(s *model.EventSubscription) { s.MaxPerHour = 7 }))
					return err
				},
			},
		},
		"monitor": {
			begin: func(id string) func() {
				monitors.mu.Lock()
				defer monitors.mu.Unlock()
				return monitors.commitLocked(id)
			},
			rename: &monitors.rename, now: &monitors.now, closing: &monitors.closing, writing: monitors.writing, sync: &monitors.sync, set: setMonitor,
			removed: func() bool { return removedMonitor },
			listed: func(id string) string {
				for _, e := range monitors.list() {
					if e.ID == id {
						return state(e.Owner, e.Disabled, e.Status.LastError)
					}
				}
				return ""
			},
			changes: map[string]func(context.Context, string) error{
				"paused":  func(ctx context.Context, id string) error { _, err := monitors.pause(ctx, id); return err },
				"resumed": func(ctx context.Context, id string) error { _, err := monitors.resume(ctx, "first", id); return err },
				"removed": func(ctx context.Context, id string) (err error) {
					removedMonitor, err = monitors.remove(ctx, id)
					return err
				},
				"in effect": func(ctx context.Context, id string) error {
					_, err := monitors.set(ctx, "first", nil, eventMonitorFor(id, func(m *model.EventMonitor) { m.IntervalSeconds = int(interval.Add(1)) + 70 }))
					return err
				},
			},
		},
	}
}

// A step of an earlier definition that hangs holds up a change no longer than its
// request or the node. The change is in effect by then, and the answer says both.
func TestHangingStepDoesNotHoldChange(t *testing.T) {
	t.Parallel()
	for name := range stepKinds(t) {
		for effect, want := range map[string]string{"paused": "first paused=true", "removed": "", "in effect": "first paused=false"} {
			for _, stopping := range []bool{false, true} {
				for _, unstored := range []bool{false, true} {
					if unstored && effect == "in effect" {
						continue // It would not be.
					}
					t.Run(fmt.Sprint(name, " ", effect, " stopping=", stopping, " unstored=", unstored), func(t *testing.T) {
						kind := stepKinds(t)[name]
						if err := kind.set(t.Context(), "first", "rule", nil); err != nil {
							t.Fatal(err)
						}
						closed := make(chan struct{})
						*kind.closing = func() <-chan struct{} { return closed }
						waiting := stepWaits(kind.closing)
						var full atomic.Bool
						rename := *kind.rename
						*kind.rename = func(from, to string) error {
							if full.Load() {
								return errors.New("disk full")
							}
							return rename(from, to)
						}
						full.Store(unstored)
						end := kind.begin("rule")
						defer end()
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						done := make(chan error, 1)
						go func() { done <- kind.changes[effect](ctx, "rule") }()
						waitsForStep(t, effect, waiting, done) // Its write has ended by then.
						full.Store(false)
						// Nobody else waits for it.
						other, stop := context.WithTimeout(t.Context(), 5*time.Second)
						defer stop()
						if err := kind.set(other, "second", "other", nil); err != nil {
							t.Fatal("another change", err)
						}
						if stopping {
							close(closed)
						} else {
							cancel()
						}
						var err error
						select {
						case err = <-done:
						case <-time.After(5 * time.Second):
							t.Fatal("still waits")
						}
						code := model.EventStepPending
						if unstored {
							code = model.EventStorageFailed
						}
						var rpc *model.RPCError
						if !errors.As(err, &rpc) || rpc.Code != code || rpc.Outcome != "unknown" || !strings.Contains(rpc.Message, "\"rule\" is "+effect) || !strings.Contains(rpc.Message, "has not settled") {
							t.Fatal(err)
						}
						// What the answer says is so.
						if got := kind.listed("rule"); got != want {
							t.Fatal(got, "want", want)
						}
					})
				}
			}
		}
	}
}

// Waiting for a step of an expired record before its place is taken ends as well.
// Nothing has changed then.
func TestHangingStepDoesNotHoldTakeover(t *testing.T) {
	t.Parallel()
	for name := range stepKinds(t) {
		for _, stopping := range []bool{false, true} {
			t.Run(fmt.Sprint(name, " stopping=", stopping), func(t *testing.T) {
				kind := stepKinds(t)[name]
				expires := time.Now().Add(time.Hour).UTC()
				if err := kind.set(t.Context(), "first", "rule", &expires); err != nil {
					t.Fatal(err)
				}
				*kind.now = func() time.Time { return expires.Add(time.Hour) }
				closed := make(chan struct{})
				*kind.closing = func() <-chan struct{} { return closed }
				end := kind.begin("rule")
				defer end()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- kind.set(ctx, "second", "rule", nil) }()
				select {
				case err := <-done:
					t.Fatal("did not wait", err)
				case <-time.After(100 * time.Millisecond):
				}
				want := "cancelled"
				if stopping {
					want = "node_closing"
					close(closed)
				} else {
					cancel()
				}
				select {
				case err := <-done:
					var rpc *model.RPCError
					if !errors.As(err, &rpc) || rpc.Code != want || rpc.Outcome != model.OutcomeNotAccepted {
						t.Fatal(err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("still waits")
				}
				if got := kind.listed("rule"); got != "first paused=false" {
					t.Fatal(got)
				}
			})
		}
	}
}

// A node that stops while a change waits for a step ends that wait, and waits for
// nothing else that this added.
func TestNodeStopsWhileChangeWaitsForStep(t *testing.T) {
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.eventSubs.mu.Lock()
	end := f.eventSubs.commitLocked("vpn")
	f.eventSubs.mu.Unlock()
	defer end()
	waiting := stepWaits(&f.eventSubs.closing)
	done := make(chan error, 1)
	go func() { _, err := f.eventSubs.pause(context.Background(), "vpn"); done <- err }()
	waitsForStep(t, "the pause", waiting, done) // It is stored by then.
	began := time.Now()
	if err := f.Close(); err != nil || time.Since(began) > 5*time.Second {
		t.Fatal(time.Since(began), err)
	}
	if err := <-done; rpcCode(err) != model.EventStepPending {
		t.Fatal(err)
	}
	// Of all that, the pause is stored.
	if sub := openEventSubscriptions(filepath.Dir(f.eventSubs.path), f.Identity.ID).records["vpn"]; sub == nil || !sub.Disabled {
		t.Fatal(sub)
	}
}

func lockedMonitor(t *testing.T) (*monitorFixture, *fakeFleetVault) {
	t.Helper()
	f := newMonitorFixture(t)
	vault := &fakeFleetVault{key: "key-1", owner: "owner-1", enforced: true, allowances: [][]string{{f.Identity.ID}}}
	vault.install(f.Node)
	if _, err := f.eventMonitors.set(t.Context(), "owner", &standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"}, eventMonitorFor("m")); err != nil {
		t.Fatal(err)
	}
	f.idle()
	f.read(t, "m", "a")
	return f, vault
}

// A change is given up for the emission rate only if it could be announced at all.
func TestRateLimitDoesNotEndChangeWithoutPermission(t *testing.T) {
	t.Parallel()
	f, vault := lockedMonitor(t)
	lapse := true
	f.events.now = func() time.Time { // Called first with the log's writer held.
		if lapse {
			f.eventMonitors.records["m"].lock.age(standingFresh, standingFresh)
		}
		return time.Now()
	}
	limit := func() {
		f.events.mu.Lock()
		defer f.events.mu.Unlock()
		f.events.tokens, f.events.refilled = 0, time.Now().Add(time.Hour)
	}
	for range 2 {
		limit()
		status := f.read(t, "m", "b")
		if status.State != "a" || f.eventMonitors.records["m"].state.Pending == nil || !strings.Contains(status.LastError, "has to be renewed") || f.changes(t) != "" {
			t.Fatalf("%+v %q", status, f.changes(t))
		}
	}
	vault.set(func(v *fakeFleetVault) { v.denyStable = true })
	lapse = false
	limit()
	if status := f.read(t, "m", "b"); status.State != "a" || f.eventMonitors.records["m"].state.Pending == nil {
		t.Fatalf("%+v", status)
	}
	// With permission, being refused for the rate is final and stays on record.
	vault.set(func(v *fakeFleetVault) { v.denyStable = false })
	if status := f.read(t, "m", "b"); status.State != "b" || status.Emitted != 0 || f.eventMonitors.records["m"].state.Pending != nil || !strings.Contains(status.LastError, "too quickly") || f.changes(t) != "" {
		t.Fatalf("%+v %q", status, f.changes(t))
	}
	f.events.mu.Lock()
	f.events.tokens = eventBurst
	f.events.mu.Unlock()
	if f.read(t, "m", "c"); f.changes(t) != "b>c" {
		t.Fatal(f.changes(t))
	}
}

// Asking the fleet lock again before a change is announced can take long. It gives
// way to a lease, to maintenance and to a stop like a probe, and the change stays.
func TestAnnouncementRenewalGivesWay(t *testing.T) {
	for name, interrupt := range map[string]func(*testing.T, *monitorFixture) (resume func()){
		"lease": func(t *testing.T, f *monitorFixture) func() {
			value, err := f.leaseMethod("owner", "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 600}))
			if err != nil {
				t.Fatal(err)
			}
			return func() {
				if _, err := f.leaseMethod("owner", "leases.release", model.JSON(map[string]string{"id": value.(model.Lease).ID})); err != nil {
					t.Fatal(err)
				}
			}
		},
		"maintenance": func(t *testing.T, f *monitorFixture) func() {
			if !f.pauseForUpdate() {
				t.Fatal("not reserved")
			}
			return f.resumeAfterUpdate
		},
		"stop": func(t *testing.T, f *monitorFixture) func() {
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := lockedMonitor(t)
			check, entered, armed := f.fleetVault.check, make(chan struct{}), atomic.Bool{}
			f.fleetVault.check = func(ctx context.Context, q model.FleetVaultCheck) (model.FleetVaultDecision, error) {
				if !armed.Load() {
					return check(ctx, q)
				}
				close(entered)
				<-ctx.Done()
				return model.FleetVaultDecision{}, ctx.Err()
			}
			write := f.eventMonitors.writeFile
			f.eventMonitors.writeFile = func(path string, value any) error {
				if armed.Load() {
					f.eventMonitors.records["m"].lock.age(standingGrace, standingGrace)
				}
				return write(path, value)
			}
			probe := f.monitorRuns.probe
			f.monitorRuns.probe = func(ctx context.Context, p *monitorProbe) monitorReading { armed.Store(true); return probe(ctx, p) }
			f.readings = []monitorReading{{state: "b"}}
			tick, done := f.begin(t, "m"), make(chan struct{})
			go func() { tick(); close(done) }()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("not asked before the announcement")
			}
			began := time.Now()
			resume := interrupt(t, f)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("did not give way")
			}
			if took := time.Since(began); took > probeStopTimeout {
				t.Fatal("took", took)
			}
			f.idle()
			status := f.status(t, "m")
			if status.State != "a" || status.Emitted != 0 || f.eventMonitors.records["m"].state.Pending == nil {
				t.Fatalf("%+v", status)
			}
			if resume == nil {
				return // TestMonitorChangeSurvivesCrash has what follows.
			}
			resume()
			armed.Store(false)
			f.monitorRuns.probe = probe
			if f.read(t, "m", "b"); f.changes(t) != "a>b" {
				t.Fatal(f.status(t, "m"), f.changes(t))
			}
		})
	}
}

// What a removal says does not depend on whether something else was written since a
// pending removal expired.
func TestExpiredPendingRemovalIsNotRemovedAgain(t *testing.T) {
	t.Parallel()
	for _, interposed := range []bool{false, true} {
		s := openEventShares(filepath.Join(t.TempDir(), "shares.json"))
		now := time.Now().UTC()
		s.now = func() time.Time { return now }
		expires := now.Add(time.Hour)
		share := func(id string, expires *time.Time) {
			t.Helper()
			if _, err := s.set(t.Context(), "owner", nil, model.EventShare{ID: id, Readers: []string{strings.Repeat("a", 64)}, Types: []string{"vpn.*"}, Expires: expires}); err != nil {
				t.Fatal(err)
			}
		}
		share("share", &expires)
		rename := s.rename
		s.rename = func(string, string) error { return errors.New("disk full") }
		unshare := func() (bool, error) { return s.remove(t.Context(), model.EventUnshareRequest{ID: "share"}) }
		for range 2 { // It stays pending, and is removed each time.
			if removed, err := unshare(); !removed || err == nil {
				t.Fatal(removed, err)
			}
		}
		s.rename = rename
		now = now.Add(2 * time.Hour)
		if interposed {
			share("other", nil)
		}
		if removed, err := unshare(); removed || err != nil {
			t.Fatal("interposed", interposed, removed, err)
		}
		if data, err := os.ReadFile(s.path); err != nil || strings.Contains(string(data), `"share"`) {
			t.Fatal(string(data), err)
		}
	}
}

// A source can show other events, or another log, with every read. A rule that had
// to ask again once waits then, however the event is called.
func TestChangingSourceDoesNotRenewRetries(t *testing.T) {
	t.Parallel()
	for _, epochs := range []int{1, 2} {
		t.Run(fmt.Sprint("epochs ", epochs), func(t *testing.T) {
			f := newConsumer(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			other := strings.Repeat("6", 64)
			f.subscribeLocked(t, eventSub("all", func(s *model.EventSubscription) { s.Source = model.EventSourceAny }))
			var asked, reads atomic.Int32
			f.fleetVault.enforced = func() bool { return true }
			f.fleetVault.check = func(_ context.Context, q model.FleetVaultCheck) (model.FleetVaultDecision, error) {
				if slices.Contains(q.MachineIDs, other) {
					return model.FleetVaultDecision{}, nil
				}
				asked.Add(1)
				return model.FleetVaultDecision{Allowed: true}, nil
			}
			rec := f.eventSubs.records["all"]
			rule := standingRule{rec.Owner, rec.Principal, rec.version, rec.admission, nil, &rec.lock}
			f.eventSubs.now = func() time.Time {
				// As denials about another source, whenever the rule was allowed.
				rec.lock.mu.Lock()
				allowed := len(rec.lock.allowed) != 0
				rec.lock.mu.Unlock()
				if allowed {
					if _, err := f.standingAdmission(ctx, rule, nil, other); err == nil {
						t.Error("not denied")
					}
				}
				return time.Now()
			}
			f.eventEngine.read = func(_ context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
				n := int(reads.Add(1))
				epoch, seq := fmt.Sprint("e", n%epochs), uint64(1+n%7)
				event := model.Event{Seq: seq, ID: fmt.Sprint("id-", seq), Type: "vpn.down", Time: time.Now(), Source: source, Origin: "api"}
				return model.EventReadResult{Epoch: epoch, Head: 7, Cursor: epoch + ":7", Events: []model.Event{event}, Now: time.Now(), Truncated: true}, nil
			}
			stopped := make(chan struct{})
			go func() { f.eventEngine.run(ctx, nil); close(stopped) }()
			defer func() { cancel(); <-stopped }()
			f.eventEngine.hint(eventTestSource, model.EventHint{Epoch: "e0", Seq: 7})
			eventually(t, ctx, func() bool { return asked.Load() == 2 })
			time.Sleep(2 * time.Second)
			if asked.Load() != 2 || f.at(t, "all") != "" {
				t.Fatal("asked", asked.Load(), "reads", reads.Load(), f.at(t, "all"))
			}
			// The next attempts have the rule's growing delay.
			f.eventSubs.mu.Lock()
			retry := rec.state.Sources[eventTestSource].retry
			f.eventSubs.mu.Unlock()
			if !retry.renewed || retry.failures != 1 || retry.due.Sub(retry.since) != eventRetryMin {
				t.Fatalf("%+v", retry)
			}
		})
	}
}

// Nobody is asked while a rule's turn lasts: another source of the rule goes on.
func TestNoDecisionIsAskedDuringTurn(t *testing.T) {
	f := newConsumer(t)
	other := strings.Repeat("6", 64)
	otherLog := openEventLog(filepath.Join(t.TempDir(), "log.jsonl"), other)
	otherLog.now = func() time.Time { return f.now }
	read := f.eventEngine.read
	f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		if source == other {
			return otherLog.read(ctx, q, everyEvent)
		}
		return read(ctx, source, q)
	}
	f.subscribeLocked(t, eventSub("all", func(s *model.EventSubscription) { s.Source = model.EventSourceAny }))
	var enforced atomic.Bool
	asked, answer := make(chan struct{}), make(chan struct{})
	f.fleetVault.enforced = enforced.Load
	f.fleetVault.check = func(ctx context.Context, q model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		if slices.Contains(q.MachineIDs, eventTestSource) {
			close(asked)
			select {
			case <-answer:
			case <-ctx.Done():
				return model.FleetVaultDecision{}, ctx.Err()
			}
		}
		return model.FleetVaultDecision{Allowed: true}, nil
	}
	f.emit(t, "vpn.down", "")
	if _, _, err := otherLog.emit(t.Context(), model.Event{Type: "vpn.down", Origin: "api"}); err != nil {
		t.Fatal(err)
	}
	rec := f.eventSubs.records["all"]
	rec.firing <- struct{}{}
	pull := func(source string) chan error {
		done := make(chan error, 1)
		go func() {
			_, err := f.eventEngine.pull(context.Background(), source, eventLogState{}, true)
			done <- err
		}()
		return done
	}
	first := pull(eventTestSource)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// It was admitted without enforcement and waits for the turn.
	eventually(t, ctx, func() bool {
		f.eventSubs.mu.Lock()
		defer f.eventSubs.mu.Unlock()
		return !rec.state.LastEventAt.IsZero()
	})
	time.Sleep(50 * time.Millisecond)
	enforced.Store(true)
	<-rec.firing
	<-asked
	select {
	case err := <-pull(other):
		if err != nil {
			t.Fatal(err)
		}
	case <-first:
		t.Fatal("waited for the other source's decision")
	case <-time.After(5 * time.Second):
		t.Fatal("hangs")
	}
	f.counts(t, "all", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	close(answer)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	f.counts(t, "all", "fired=2 skipped=0 expired=0 failed=0 denied=0")
}

// A request that outlives its pull ends with the rule, also when that expires.
func TestLateRequestEndsWhenRuleExpires(t *testing.T) {
	f := newConsumer(t)
	f.eventSubs.now = time.Now
	expires := time.Now().Add(1500 * time.Millisecond).UTC()
	f.subscribeLocked(t, eventSub("vpn", expiring(expires)))
	f.fleetVault.enforced = func() bool { return true }
	ended := make(chan time.Time, 1)
	f.fleetVault.check = func(ctx context.Context, _ model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		<-ctx.Done()
		ended <- time.Now()
		return model.FleetVaultDecision{}, ctx.Err()
	}
	f.emit(t, "vpn.down", "")
	f.pull(t)
	if late := time.Since(expires); late > 0 || len(ended) != 0 {
		t.Fatal("test needs a pull that ends first", late)
	}
	select {
	case at := <-ended:
		if at.Before(expires.Add(-50 * time.Millisecond)) {
			t.Fatal("ended before the rule", expires.Sub(at))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("goes on without the rule")
	}
	f.eventEngine.late.Wait()
}

// After positions could not be stored, no other event is begun for any source, also
// by a pull that had read its page before.
func TestFailedCheckpointStopsOtherPulls(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	other := strings.Repeat("6", 64)
	otherLog := openEventLog(filepath.Join(t.TempDir(), "log.jsonl"), other)
	otherLog.now = func() time.Time { return f.now }
	f.subscribe(t, "owner", eventSub("all", func(s *model.EventSubscription) { s.Source, s.MaxPerHour = model.EventSourceAny, 100 }))
	read, entered, failed := f.eventEngine.read, make(chan struct{}, 8), make(chan struct{})
	var held atomic.Bool
	f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		if source != other {
			return read(ctx, source, q)
		}
		result, err := otherLog.read(ctx, q, everyEvent)
		if held.Load() {
			entered <- struct{}{}
			<-failed
		}
		return result, err
	}
	emitOther := func() {
		t.Helper()
		if _, _, err := otherLog.emit(t.Context(), model.Event{Type: "vpn.down", Origin: "api"}); err != nil {
			t.Fatal(err)
		}
	}
	pullOther := func() error {
		_, err := f.eventEngine.pull(context.Background(), other, eventLogState{}, true)
		return err
	}
	f.pull(t)
	if err := pullOther(); err != nil {
		t.Fatal(err)
	}
	held.Store(true)
	for range 3 {
		emitOther()
	}
	done := make(chan error, 1)
	go func() { done <- pullOther() }()
	<-entered
	write := f.eventSubs.writeFile
	f.eventSubs.writeFile = func(string, any) error { return errors.New("disk full") }
	f.emit(t, "vpn.down", "")
	if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); !errors.As(err, new(eventStateError)) {
		t.Fatal(err)
	}
	close(failed)
	if err := <-done; !errors.As(err, new(eventStateError)) {
		t.Fatal(err)
	}
	f.counts(t, "all", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	f.eventSubs.writeFile = write
	if err := pullOther(); err != nil {
		t.Fatal(err)
	}
	f.pull(t)
	f.counts(t, "all", "fired=4 skipped=0 expired=0 failed=0 denied=0")
}

// Replacing definitions while a pull waits for decisions does not make it wait for
// longer.
func TestReplacedDefinitionsShareOnePatience(t *testing.T) {
	f := newConsumer(t)
	f.fleetVault.enforced = func() bool { return true }
	f.fleetVault.check = func(ctx context.Context, _ model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		<-ctx.Done()
		return model.FleetVaultDecision{}, ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	late := &sync.WaitGroup{}
	defer late.Wait()
	defer cancel()
	pull := &standingPull{answers: map[*standingMemory]standingAnswer{}, late: late}
	memory, began := &standingMemory{}, time.Now()
	ask := func(memory *standingMemory, version uint64) {
		t.Helper()
		if _, err := f.standingAdmission(ctx, standingRule{"owner", &standingPrincipal{KeyID: "key"}, version, ctx, nil, memory}, pull, "a"); rpcCode(err) != model.FleetVaultUnavailable {
			t.Fatal(err)
		}
	}
	for version := range uint64(6) {
		ask(memory, version+1)
	}
	if took := time.Since(began); took < standingPatience || took > 2*standingPatience {
		t.Fatal("waited", took)
	}
	// Nor do rules that were created meanwhile.
	pull.waited = maxStandingPatience
	began = time.Now()
	ask(&standingMemory{}, 7)
	if took := time.Since(began); took > standingPatience/2 {
		t.Fatal("waited", took)
	}
}
