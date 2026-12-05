package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

// reclaimKind is a kind of record whose expired definitions stay listed until
// someone takes their place.
type reclaimKind struct {
	rename   *func(from, to string) error
	sync     *func(dir string) error
	set      func(ctx context.Context, owner, id, required string, expires *time.Time) error
	listed   func() []json.RawMessage
	reopened func() []json.RawMessage // What a restart would load.
	elapse   func(time.Duration)
	begin    func(id string) (end func()) // A step that the definition cannot take back.
	// commit begins such a step the way an event or a probe does, if it still may.
	commit func(id string) (end func(), err error)
}

func reclaimKinds(t *testing.T) map[string]*reclaimKind {
	self := strings.Repeat("f", 64)
	subDir, monitorDir := t.TempDir(), t.TempDir()
	subs, monitors := openEventSubscriptions(subDir, self), openEventMonitors(monitorDir, self)
	elapse := func(clock *func() time.Time) func(time.Duration) {
		now := time.Now().UTC()
		*clock = func() time.Time { return now }
		return func(d time.Duration) { now = now.Add(d) }
	}
	monitors.writeFile = func(string, any) error { return nil }
	subList := func(s *eventSubscriptions) (all []json.RawMessage) {
		for _, entry := range s.list() {
			all = append(all, model.JSON(entry.EventSubscription))
		}
		return all
	}
	monitorList := func(s *eventMonitors) (all []json.RawMessage) {
		for _, entry := range s.list() {
			all = append(all, model.JSON(entry.EventMonitor))
		}
		return all
	}
	return map[string]*reclaimKind{
		"subscription": {
			rename: &subs.rename, sync: &subs.sync, elapse: elapse(&subs.now),
			set: func(ctx context.Context, owner, id, required string, expires *time.Time) error {
				_, err := subs.set(ctx, owner, nil, eventSub(id, func(s *model.EventSubscription) { s.IfRevision, s.Expires = required, expires }))
				return err
			},
			listed:   func() []json.RawMessage { return subList(subs) },
			reopened: func() []json.RawMessage { return subList(openEventSubscriptions(subDir, self)) },
			begin: func(id string) func() {
				subs.mu.Lock()
				defer subs.mu.Unlock()
				return subs.commitLocked(id)
			},
			commit: func(id string) (func(), error) {
				rec := subs.records[id]
				return subs.accept(rec, rec.version, time.Now().Add(24*time.Hour), nil)()
			},
		},
		"monitor": {
			rename: &monitors.rename, sync: &monitors.sync, elapse: elapse(&monitors.now),
			set: func(ctx context.Context, owner, id, _ string, expires *time.Time) error {
				_, err := monitors.set(ctx, owner, nil, eventMonitorFor(id, func(m *model.EventMonitor) { m.Expires = expires }))
				return err
			},
			listed:   func() []json.RawMessage { return monitorList(monitors) },
			reopened: func() []json.RawMessage { return monitorList(openEventMonitors(monitorDir, self)) },
			begin: func(id string) func() {
				monitors.mu.Lock()
				defer monitors.mu.Unlock()
				return monitors.commitLocked(id)
			},
			commit: func(id string) (func(), error) {
				rec := monitors.records[id]
				return monitors.commit(t.Context(), &monitorProbe{storedEventMonitor: rec.storedEventMonitor, rec: rec, version: rec.version, ctx: t.Context()})
			},
		},
	}
}

// An expired record stays as it is until what takes its place is published.
func TestFailedTakeoverKeepsExpiredRecord(t *testing.T) {
	t.Parallel()
	same := func(a, b []json.RawMessage) bool {
		return slices.EqualFunc(a, b, func(a, b json.RawMessage) bool { return string(a) == string(b) })
	}
	for name, kind := range reclaimKinds(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			expires := time.Now().UTC().Add(time.Hour)
			if err := kind.set(ctx, "first", "rule", "", &expires); err != nil {
				t.Fatal(err)
			}
			kind.elapse(2 * time.Hour)
			before := kind.listed()
			kept := func(when string) {
				t.Helper()
				if listed, stored := kind.listed(), kind.reopened(); !same(listed, before) || !same(stored, before) {
					t.Fatalf("%s: listed %s stored %s, before %s", when, listed, stored, before)
				}
			}
			kept("expiry")
			if name == "subscription" {
				for _, required := range []string{"other", model.EventShareAbsent} {
					if err := kind.set(ctx, "second", "rule", required, nil); rpcCode(err) != model.EventSubscriptionChanged {
						t.Fatal(err)
					}
					kept("precondition")
				}
			}
			rename := *kind.rename
			_, grant, revoke := grantNode(t)
			granted, s := grant()
			// Not before the takeover waits for a step of the expired record.
			end := kind.begin("rule")
			done := make(chan error, 1)
			go func() { done <- kind.set(context.WithoutCancel(granted), "second", "rule", "", nil) }()
			select {
			case err := <-done:
				t.Fatal("did not wait", err)
			case <-time.After(50 * time.Millisecond):
			}
			kept("waiting")
			revoke(s)
			end()
			if err := <-done; rpcCode(err) != model.EventNotAuthorized {
				t.Fatal(err)
			}
			kept("revoked grant")
			cancelled, cancel := context.WithCancel(ctx)
			end = kind.begin("rule")
			go func() { done <- kind.set(cancelled, "second", "rule", "", nil) }()
			time.Sleep(50 * time.Millisecond)
			cancel()
			end()
			if err := <-done; rpcCode(err) != "cancelled" {
				t.Fatal(err)
			}
			kept("cancelled request")
			*kind.rename = func(string, string) error { return errors.New("disk full") }
			if err := kind.set(ctx, "second", "rule", "", nil); rpcCode(err) != model.EventStorageFailed {
				t.Fatal(err)
			}
			kept("failed write")
			*kind.rename = rename
			// A later save of something else does not make anything of that durable.
			if err := kind.set(ctx, "second", "unrelated", "", nil); err != nil {
				t.Fatal(err)
			}
			contains := func(all []json.RawMessage, text string) bool {
				return slices.ContainsFunc(all, func(entry json.RawMessage) bool { return string(entry) == text })
			}
			if listed, stored := kind.listed(), kind.reopened(); len(listed) != 2 || !same(listed, stored) || !contains(listed, string(before[0])) {
				t.Fatalf("unrelated save: listed %s stored %s", listed, stored)
			}
			// The takeover is still possible, waits, and happens once.
			published := 0
			*kind.rename = func(from, to string) error { published++; return rename(from, to) }
			end = kind.begin("rule")
			go func() { done <- kind.set(ctx, "second", "rule", "", nil) }()
			select {
			case err := <-done:
				t.Fatal("did not wait", err)
			case <-time.After(50 * time.Millisecond):
			}
			end()
			if err := <-done; err != nil || published != 1 {
				t.Fatal(published, err)
			}
			listed := kind.listed()
			if !same(listed, kind.reopened()) || len(listed) != 2 || contains(listed, string(before[0])) || strings.Contains(fmt.Sprintf("%s", listed), `"first"`) {
				t.Fatalf("after the takeover: %s", listed)
			}
		})
	}
}

// The place of an expired record can be taken by another ID when there is no other.
func TestFailedWriteAtLimitKeepsExpiredRecord(t *testing.T) {
	t.Parallel()
	for name, kind := range reclaimKinds(t) {
		t.Run(name, func(t *testing.T) {
			limit := map[string]int{"subscription": model.MaxEventSubscriptions, "monitor": model.MaxEventMonitors}[name]
			expires := time.Now().UTC().Add(time.Hour)
			for i := range limit {
				var until *time.Time
				if i == 0 {
					until = &expires
				}
				if err := kind.set(t.Context(), "first", fmt.Sprint("rule-", i), "", until); err != nil {
					t.Fatal(err)
				}
			}
			kind.elapse(2 * time.Hour)
			rename := *kind.rename
			*kind.rename = func(string, string) error { return errors.New("disk full") }
			if err := kind.set(t.Context(), "second", "more", "", nil); rpcCode(err) != model.EventStorageFailed || len(kind.listed()) != limit || len(kind.reopened()) != limit {
				t.Fatal(len(kind.listed()), len(kind.reopened()), err)
			}
			*kind.rename = rename
			if err := kind.set(t.Context(), "second", "more", "", nil); err != nil || len(kind.listed()) != limit || len(kind.reopened()) != limit {
				t.Fatal(len(kind.listed()), len(kind.reopened()), err)
			}
			if all := fmt.Sprintf("%s", kind.reopened()); strings.Contains(all, `"rule-0"`) || !strings.Contains(all, `"more"`) {
				t.Fatal(all)
			}
		})
	}
}

// The clock can be set back while the record that takes an expired one's place is
// written. The expired one is then in effect once more until that is published, and
// what it begins has settled when the request returns.
func TestTakeoverWaitsForStepBegunDuringWrite(t *testing.T) {
	t.Parallel()
	for name, kind := range reclaimKinds(t) {
		t.Run(name, func(t *testing.T) {
			expires := time.Now().UTC().Add(time.Hour)
			if err := kind.set(t.Context(), "first", "expired", "", &expires); err != nil {
				t.Fatal(err)
			}
			for i := range map[string]int{"subscription": model.MaxEventSubscriptions, "monitor": model.MaxEventMonitors}[name] - 1 {
				if err := kind.set(t.Context(), "first", fmt.Sprint("rule-", i), "", nil); err != nil {
					t.Fatal(err)
				}
			}
			kind.elapse(2 * time.Hour)
			rename, begun := *kind.rename, make(chan func(), 1)
			*kind.rename = func(from, to string) error {
				kind.elapse(-2 * time.Hour)
				end, err := kind.commit("expired")
				if err != nil {
					t.Error(err)
				}
				begun <- end
				return rename(from, to)
			}
			done := make(chan error, 1)
			go func() { done <- kind.set(t.Context(), "second", "more", "", nil) }()
			end := <-begun
			select {
			case err := <-done:
				t.Error("returned before the step of the expired record settled", err)
				end()
				return
			case <-time.After(200 * time.Millisecond):
			}
			end()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if all := fmt.Sprintf("%s", kind.listed()); strings.Contains(all, `"expired"`) || !strings.Contains(all, `"more"`) {
				t.Fatal(all)
			}
		})
	}
}

// A takeover waits for what it replaced, also if that may not survive a crash. When
// nothing was replaced, there is nothing to wait for.
func TestFailedTakeoverDoesNotWaitForStep(t *testing.T) {
	t.Parallel()
	failure := errors.New("disk full")
	for _, tc := range []struct {
		name    string
		rename  func(original func(from, to string) error, from, to string) error
		sync    error
		waits   bool
		outcome string
	}{
		{"before the rename", func(func(from, to string) error, string, string) error { return failure }, nil, false, model.OutcomeNotAccepted},
		{"unknown", func(_ func(from, to string) error, _, to string) error {
			return errors.Join(failure, os.Remove(to), os.Mkdir(to, 0700))
		}, nil, false, "unknown"},
		{"directory sync", func(original func(from, to string) error, from, to string) error { return original(from, to) }, failure, true, "unknown"},
	} {
		for name, kind := range reclaimKinds(t) {
			for _, id := range []string{"more", "expired"} { // Another ID at the limit, and the same.
				if id == "expired" {
					kind = reclaimKinds(t)[name]
				}
				t.Run(fmt.Sprint(tc.name, " ", name, " ", id), func(t *testing.T) {
					expires := time.Now().UTC().Add(time.Hour)
					if err := kind.set(t.Context(), "first", "expired", "", &expires); err != nil {
						t.Fatal(err)
					}
					if id == "more" {
						for i := range map[string]int{"subscription": model.MaxEventSubscriptions, "monitor": model.MaxEventMonitors}[name] - 1 {
							if err := kind.set(t.Context(), "first", fmt.Sprint("rule-", i), "", nil); err != nil {
								t.Fatal(err)
							}
						}
					}
					kind.elapse(2 * time.Hour)
					original, begun := *kind.rename, make(chan func(), 1)
					*kind.rename = func(from, to string) error {
						kind.elapse(-2 * time.Hour)
						end, err := kind.commit("expired")
						if err != nil {
							t.Error(err)
						}
						begun <- end
						return tc.rename(original, from, to)
					}
					if tc.sync != nil {
						*kind.sync = func(string) error { return tc.sync }
					}
					done := make(chan error, 1)
					go func() { done <- kind.set(t.Context(), "second", id, "", nil) }()
					end := <-begun
					limit := 10 * time.Second
					if tc.waits {
						limit = 200 * time.Millisecond
					}
					var err error
					returned := false
					select {
					case err = <-done:
						returned = true
					case <-time.After(limit):
					}
					end()
					if returned == tc.waits {
						t.Error("returned before the step settled:", returned)
					}
					if !returned {
						err = <-done
					}
					var rpc *model.RPCError
					if !errors.As(err, &rpc) || rpc.Code != model.EventStorageFailed || rpc.Outcome != tc.outcome || !errors.Is(err, failure) {
						t.Error(err)
					}
				})
			}
		}
	}
}

// Only as many expired subscriptions make way as a new one needs places.
func TestSubscriptionTakesOnlyThePlaceItNeeds(t *testing.T) {
	t.Parallel()
	s := openEventSubscriptions(t.TempDir(), strings.Repeat("f", 64))
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	expires := now.Add(time.Hour)
	set := func(owner, id string, change ...func(*model.EventSubscription)) {
		t.Helper()
		if _, err := s.set(t.Context(), owner, nil, eventSub(id, change...)); err != nil {
			t.Fatal(id, err)
		}
	}
	for i := range model.MaxEventSubscriptions {
		if i < 4 {
			set("first", fmt.Sprint("old-", i), expiring(expires))
		} else {
			set("first", fmt.Sprint("live-", i), func(*model.EventSubscription) {})
		}
	}
	now = now.Add(2 * time.Hour)
	expired := func(want int) {
		t.Helper()
		got := 0
		for _, entry := range s.list() {
			if entry.Expired(now) {
				got++
			}
		}
		if got != want || len(s.list()) != model.MaxEventSubscriptions {
			t.Fatal("expired", got, "want", want, "of", len(s.list()))
		}
	}
	set("first", "live-4", func(sub *model.EventSubscription) { sub.MaxPerHour = 7 })
	expired(4)
	set("second", "old-0")
	expired(3)
	set("second", "OLD-1")
	expired(2)
	set("second", "new")
	expired(1)
	set("second", "newer")
	expired(0)
	if _, err := s.set(t.Context(), "second", nil, eventSub("none")); rpcCode(err) != "event_subscription_limit" {
		t.Fatal(err)
	}
}

// What an expired rule did, and what an expired monitor observed, survives a failed
// takeover, the next write of everything else and a restart.
func TestFailedTakeoverKeepsState(t *testing.T) {
	t.Parallel()
	fail := func(rename *func(from, to string) error, takeOver func() error) {
		t.Helper()
		original := *rename
		*rename = func(string, string) error { return errors.New("disk full") }
		defer func() { *rename = original }()
		if err := takeOver(); rpcCode(err) != model.EventStorageFailed {
			t.Fatal(err)
		}
	}
	t.Run("subscription", func(t *testing.T) {
		f := newConsumer(t)
		expires := f.now.Add(time.Hour).UTC()
		f.subscribe(t, "owner", eventSub("rule", expiring(expires), func(s *model.EventSubscription) { s.MaxPerHour = 1 }))
		f.emit(t, "vpn.down", "")
		f.emit(t, "vpn.up", "")
		f.pull(t)
		f.wait(t, f.state(t, "rule").LastTaskID)
		entry := func() string {
			for _, entry := range f.eventSubs.list() {
				if entry.ID == "rule" {
					return string(model.JSON(entry)) + string(model.JSON(f.eventSubs.records["rule"].state.Firings))
				}
			}
			return "missing"
		}
		state := f.state(t, "rule")
		epoch, _ := f.log.position()
		if state.Fired != 1 || state.Skipped != 1 || state.Cursors[eventTestSource] != epoch+":2" || state.LastTaskID == "" {
			t.Fatalf("%+v", state)
		}
		before := entry()
		f.now = expires
		fail(&f.eventSubs.rename, func() error { _, err := f.eventSubs.set(t.Context(), "other", nil, eventSub("rule")); return err })
		// Both files are written again: the definitions, and with a page the states.
		f.subscribe(t, "other", eventSub("unrelated"))
		f.emit(t, "vpn.down", "")
		f.pull(t)
		f.counts(t, "unrelated", "fired=1 skipped=0 expired=0 failed=0 denied=0")
		for _, when := range []string{"listed", "reopened"} {
			if after := entry(); after != before {
				t.Fatalf("%s: %s\nbefore %s", when, after, before)
			}
			f.restart(t)
		}
	})
	t.Run("monitor", func(t *testing.T) {
		f := newMonitorFixture(t)
		expires := f.now.Add(time.Hour).UTC()
		f.monitor(t, "owner", eventMonitorFor("rule", func(m *model.EventMonitor) { m.Expires, m.StableCount = &expires, 2 }))
		f.read(t, "rule", "a", "b", "b", "?", "c")
		stored := func() string {
			rec := f.eventMonitors.records["rule"]
			if rec == nil {
				return "missing"
			}
			return string(model.JSON(rec.storedEventMonitor)) + string(model.JSON(rec.state))
		}
		state := f.eventMonitors.records["rule"].state
		if state.State != "b" || state.Emitted != 1 || state.Probes != 5 || state.ProbeErrors != 1 || state.Candidate != "c" || state.Occurrence != 1 {
			t.Fatalf("%+v", state)
		}
		before := stored()
		f.now = expires
		fail(&f.eventMonitors.rename, func() error {
			_, err := f.eventMonitors.set(t.Context(), "other", nil, eventMonitorFor("rule"))
			return err
		})
		f.monitor(t, "other", eventMonitorFor("unrelated"))
		f.read(t, "unrelated", "x")
		if err := f.eventMonitors.save(t.Context(), true); err != nil {
			t.Fatal(err)
		}
		for _, when := range []string{"in memory", "reopened"} {
			if stored() != before {
				t.Fatalf("%s: %s\nbefore %s", when, stored(), before)
			}
			f.restart(t)
		}
	})
}

// waitThenExpire leaves a rule waiting with an event that is then too old, and
// returns how to end what it waits for.
func waitThenExpire(t *testing.T, f *consumerFixture) (resume func()) {
	t.Helper()
	value, err := f.leaseMethod("owner", "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 600}))
	if err != nil {
		t.Fatal(err)
	}
	f.emit(t, "vpn.down", "")
	f.pull(t)
	if state := f.state(t, "vpn"); !strings.Contains(state.LastError, "waits: this node is leased") {
		t.Fatalf("%+v", state)
	}
	f.now = f.now.Add(61 * time.Second)
	return func() {
		t.Helper()
		if _, err := f.leaseMethod("owner", "leases.release", model.JSON(map[string]string{"id": value.(model.Lease).ID})); err != nil {
			t.Fatal(err)
		}
	}
}

func briefSub(s *model.EventSubscription) { s.MaxAgeSeconds = 60 }

// The source does not send an event any more that became too old while its rule
// waited, but it sends later ones. The event still counts as expired, once.
func TestWaitingEventExpiresBeforeLaterOnes(t *testing.T) {
	t.Parallel()
	end := func(f *consumerFixture) string {
		epoch, head := f.log.position()
		return fmt.Sprintf("%s:%d", epoch, head)
	}
	check := func(t *testing.T, f *consumerFixture, id, counts string) {
		t.Helper()
		f.counts(t, id, counts)
		if got := f.state(t, id).Cursors[eventTestSource]; got != end(f) {
			t.Fatal(id, "position", got, "want", end(f))
		}
	}
	t.Run("fires", func(t *testing.T) {
		f := newConsumer(t)
		f.subscribe(t, "owner", eventSub("vpn", briefSub))
		resume := waitThenExpire(t, f)
		resume()
		f.emit(t, "vpn.up", "")
		for range 2 {
			f.pull(t)
			check(t, f, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
		}
	})
	t.Run("not selected", func(t *testing.T) {
		f := newConsumer(t)
		f.subscribe(t, "owner", eventSub("vpn", briefSub))
		resume := waitThenExpire(t, f)
		resume()
		f.subscribe(t, "owner", eventSub("all", briefSub, func(s *model.EventSubscription) { s.Types = []string{"*"} }))
		for range 3 {
			f.emit(t, "disk.full", "")
		}
		f.pull(t)
		check(t, f, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
	})
	t.Run("waits as well", func(t *testing.T) {
		f := newConsumer(t)
		f.subscribe(t, "owner", eventSub("vpn", briefSub))
		resume := waitThenExpire(t, f)
		f.emit(t, "vpn.up", "")
		for range 2 {
			f.pull(t)
			f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
			if state := f.state(t, "vpn"); !strings.Contains(state.LastError, "(sequence 2) waits") {
				t.Fatalf("%+v", state)
			}
		}
		// The second one expires in the same way.
		f.now = f.now.Add(61 * time.Second)
		resume()
		f.emit(t, "vpn.down", "")
		f.pull(t)
		check(t, f, "vpn", "fired=1 skipped=0 expired=2 failed=0 denied=0")
	})
	t.Run("still sent", func(t *testing.T) {
		// Another rule reads older events, so the page has the expired one, too.
		f := newConsumer(t)
		f.subscribe(t, "owner", eventSub("vpn", briefSub))
		f.subscribe(t, "owner", eventSub("long", func(s *model.EventSubscription) { s.MaxAgeSeconds = 3600 }))
		resume := waitThenExpire(t, f)
		f.emit(t, "vpn.up", "")
		f.pull(t)
		f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
		resume()
		f.pull(t)
		check(t, f, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
		check(t, f, "long", "fired=2 skipped=0 expired=0 failed=0 denied=0")
	})
	t.Run("sent again", func(t *testing.T) {
		// The page that went past the event did not have it. The next one does, for
		// a rule that looks further back by then.
		f := newConsumer(t)
		f.subscribe(t, "owner", eventSub("vpn", briefSub))
		other := func(maxAge int) {
			f.subscribe(t, "owner", eventSub("other", func(s *model.EventSubscription) { s.Types, s.MaxAgeSeconds = []string{"none"}, maxAge }))
		}
		other(60)
		f.pull(t)
		resume := waitThenExpire(t, f)
		f.emit(t, "vpn.up", "")
		f.pull(t)
		f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
		other(3600)
		resume()
		f.pull(t)
		check(t, f, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
	})
	t.Run("failed checkpoint", func(t *testing.T) {
		f := newConsumer(t)
		f.subscribe(t, "owner", eventSub("vpn", briefSub))
		resume := waitThenExpire(t, f)
		resume()
		f.emit(t, "vpn.up", "")
		write := f.eventSubs.writeFile
		f.eventSubs.writeFile = func(string, any) error { return errors.New("disk full") }
		for range 2 {
			if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); err == nil {
				t.Fatal("test needs a failed write")
			}
		}
		f.eventSubs.writeFile = write
		f.pull(t)
		check(t, f, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
	})
	t.Run("replaced", func(t *testing.T) {
		// The replacement decides for itself. What was counted stays, and the same
		// outcome is not counted again.
		for maxAge, want := range map[int]string{60: "fired=1 skipped=0 expired=1 failed=0 denied=0", 600: "fired=2 skipped=0 expired=1 failed=0 denied=0"} {
			f := newConsumer(t)
			f.subscribe(t, "owner", eventSub("vpn", briefSub))
			resume := waitThenExpire(t, f)
			f.emit(t, "vpn.up", "")
			f.pull(t) // Counted for the first definition, whose page is not finished.
			f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
			f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.MaxAgeSeconds = maxAge }))
			f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
			resume()
			f.pull(t)
			check(t, f, "vpn", want)
		}
	})
	t.Run("restart", func(t *testing.T) {
		for _, counted := range []bool{false, true} {
			f := newConsumer(t)
			f.subscribe(t, "owner", eventSub("vpn", briefSub))
			resume := waitThenExpire(t, f)
			if counted {
				f.emit(t, "vpn.up", "")
				f.pull(t) // The first is counted, and the second waits.
				f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
			}
			resume()
			f.restart(t)
			if !counted {
				f.emit(t, "vpn.up", "")
			}
			for range 2 {
				f.pull(t)
				check(t, f, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
			}
		}
	})
	t.Run("another log", func(t *testing.T) {
		f := newConsumer(t)
		f.subscribe(t, "owner", eventSub("vpn", briefSub))
		// The pages of the new log begin with events for this rule only.
		f.subscribe(t, "owner", eventSub("all", briefSub, func(s *model.EventSubscription) { s.Types = []string{"*"} }))
		resume := waitThenExpire(t, f)
		resume()
		f.log = openEventLog(filepath.Join(t.TempDir(), "log.jsonl"), eventTestSource)
		for range 3 {
			f.emit(t, "disk.full", "")
		}
		f.emit(t, "vpn.up", "")
		f.pull(t)
		check(t, f, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
		check(t, f, "all", "fired=4 skipped=0 expired=1 failed=0 denied=0")
	})
}

// A wait belongs to one rule and one source.
func TestWaitingEventExpiresForItsRuleAndSource(t *testing.T) {
	t.Parallel()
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
	pullOther := func() {
		t.Helper()
		if _, _, err := otherLog.emit(t.Context(), model.Event{Type: "vpn.down", Origin: "api"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.eventEngine.pull(t.Context(), other, eventLogState{}, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.eventSubs.set(t.Context(), "owner", &standingPrincipal{KeyID: "key"}, eventSub("vpn", briefSub, func(s *model.EventSubscription) { s.Source = model.EventSourceAny })); err != nil {
		t.Fatal(err)
	}
	f.subscribe(t, f.Identity.ID, eventSub("local", briefSub))
	f.fleetVault.enforced = func() bool { return true }
	down := true
	f.fleetVault.check = func(_ context.Context, q model.FleetVaultCheck) (model.FleetVaultDecision, error) {
		if down && slices.Contains(q.MachineIDs, eventTestSource) {
			return model.FleetVaultDecision{}, errors.New("unreachable")
		}
		return model.FleetVaultDecision{Allowed: true}, nil
	}
	f.emit(t, "vpn.down", "")
	f.pull(t)
	pullOther()
	f.counts(t, "vpn", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	f.counts(t, "local", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	f.now = f.now.Add(61 * time.Second)
	pullOther()
	f.counts(t, "vpn", "fired=2 skipped=0 expired=0 failed=0 denied=0")
	down = false
	f.emit(t, "vpn.up", "")
	for range 2 {
		f.pull(t)
		f.counts(t, "vpn", "fired=3 skipped=0 expired=1 failed=0 denied=0")
		f.counts(t, "local", "fired=2 skipped=0 expired=0 failed=0 denied=0")
	}
}

// A page that is also for a rule with more events can end before the event that
// another rule waits with. That wait, and what was decided before it, stay.
func TestPageEndsBeforeWaitingEvent(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn", briefSub))
	ahead := func(types string) {
		f.subscribe(t, "owner", eventSub("ahead", func(s *model.EventSubscription) { s.Types, s.MaxPerHour = []string{types}, 1 }))
	}
	ahead("none")
	f.pull(t)
	for range model.DefaultEventReadLimit + 5 {
		f.emit(t, "disk.full", "")
	}
	f.emit(t, "vpn.down", "")
	f.now = f.now.Add(61 * time.Second)
	value, err := f.leaseMethod("owner", "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 600}))
	if err != nil {
		t.Fatal(err)
	}
	f.emit(t, "vpn.up", "")
	f.pull(t)
	f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
	if _, err := f.leaseMethod("owner", "leases.release", model.JSON(map[string]string{"id": value.(model.Lease).ID})); err != nil {
		t.Fatal(err)
	}
	// Now the other rule selects everything, and shares the next read.
	ahead("*")
	read, ends := f.eventEngine.read, []string{}
	f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		result, err := read(ctx, source, q)
		ends = append(ends, result.Cursor)
		return result, err
	}
	f.pull(t)
	epoch, _ := f.log.position()
	if !slices.Contains(ends, fmt.Sprintf("%s:%d", epoch, model.DefaultEventReadLimit)) {
		t.Fatal("test needs a page that ends before the waiting event", ends)
	}
	f.counts(t, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
}

// The same when the event becomes too old between the two pages, so that the second
// does not have it.
func TestWaitingEventExpiresBetweenPages(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn", briefSub))
	f.subscribe(t, "owner", eventSub("ahead", briefSub, func(s *model.EventSubscription) { s.Types = []string{"none"} }))
	f.pull(t)
	for range model.DefaultEventReadLimit + 5 {
		f.emit(t, "disk.full", "")
	}
	value, err := f.leaseMethod("owner", "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 600}))
	if err != nil {
		t.Fatal(err)
	}
	f.emit(t, "vpn.down", "")
	f.pull(t)
	if _, err := f.leaseMethod("owner", "leases.release", model.JSON(map[string]string{"id": value.(model.Lease).ID})); err != nil {
		t.Fatal(err)
	}
	f.subscribe(t, "owner", eventSub("ahead", briefSub, func(s *model.EventSubscription) { s.Types, s.MaxPerHour = []string{"*"}, 1 }))
	read, reads := f.eventEngine.read, 0
	f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		// The first read is for the rule ahead alone.
		if reads++; reads == 3 {
			f.now = f.now.Add(61 * time.Second)
		}
		return read(ctx, source, q)
	}
	f.pull(t)
	f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
	epoch, head := f.log.position()
	if state := f.state(t, "vpn"); reads < 3 || state.Cursors[eventTestSource] != fmt.Sprintf("%s:%d", epoch, head) {
		t.Fatal(reads, state)
	}
}

// A restored log can end before an event that a rule waits with. The rule does not
// wait for it any longer, and looks at what gets its number.
func TestRestoredLogWithoutWaitingEvent(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn", briefSub))
	f.pull(t)
	copied, err := os.ReadFile(f.log.path)
	if err != nil {
		t.Fatal(err)
	}
	resume := waitThenExpire(t, f)
	resume()
	restored := filepath.Join(t.TempDir(), "log.jsonl")
	if err := store.Bytes(restored, copied, 0600); err != nil {
		t.Fatal(err)
	}
	f.log = openEventLog(restored, eventTestSource)
	f.pull(t)
	f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
	if retry, _ := f.eventSubs.retry(eventTestSource); !retry.IsZero() {
		t.Fatal("still waits", retry)
	}
	f.emit(t, "vpn.up", "")
	f.pull(t)
	f.counts(t, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
}

// The log can have got new events since it was restored, before the rule reads it
// again. They have the numbers of events that were decided or waited before.
func TestRestoredLogWithFreshEvents(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		elapse  time.Duration
		expired int
	}{{"too old", 61 * time.Second, 1}, {"in time", time.Second, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConsumer(t)
			f.subscribe(t, "owner", eventSub("vpn", briefSub))
			f.pull(t)
			empty, err := os.ReadFile(f.log.path)
			if err != nil {
				t.Fatal(err)
			}
			epoch, _ := f.log.position()
			f.emit(t, "disk.full", "") // Not selected.
			value, err := f.leaseMethod("owner", "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 600}))
			if err != nil {
				t.Fatal(err)
			}
			f.emit(t, "vpn.down", "")
			f.pull(t)
			if position := f.eventSubs.records["vpn"].state.Sources[eventTestSource]; position.Cursor != epoch+":0" || len(position.Waiting) != 1 || position.Waiting[0].Seq != 2 {
				t.Fatalf("%+v", position)
			}
			f.now = f.now.Add(tc.elapse)
			restored := filepath.Join(t.TempDir(), "log.jsonl")
			if err := store.Bytes(restored, empty, 0600); err != nil {
				t.Fatal(err)
			}
			f.log = openEventLog(restored, eventTestSource)
			if fresh := f.emit(t, "vpn.up", ""); fresh.Seq != 1 {
				t.Fatal(fresh)
			}
			if _, err := f.leaseMethod("owner", "leases.release", model.JSON(map[string]string{"id": value.(model.Lease).ID})); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				f.pull(t)
				f.counts(t, "vpn", fmt.Sprintf("fired=1 skipped=0 expired=%d failed=0 denied=0", tc.expired))
				if state := f.state(t, "vpn"); state.Cursors[eventTestSource] != epoch+":1" || state.LastTaskID != model.EventTaskID("vpn", eventTestSource, epoch, 1) || len(f.tasks) != 1 {
					t.Fatalf("%+v", state)
				}
			}
			if retry, _ := f.eventSubs.retry(eventTestSource); !retry.IsZero() {
				t.Fatal("still waits", retry)
			}
		})
	}
}
