package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/model"
)

// within fails the test if a request does not return soon.
func within(t *testing.T, what string, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal(what, "still waits")
		return nil
	}
}

func waits(t *testing.T, what string, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatal(what, "did not wait", err)
	case <-time.After(100 * time.Millisecond):
	}
}

// stepWaits signals when a change begins to wait for a step of an earlier definition.
// The change is in effect and stored by then, however long that took.
func stepWaits(closing *func() <-chan struct{}) <-chan struct{} {
	ended, waiting := *closing, make(chan struct{}, 16)
	*closing = func() <-chan struct{} { waiting <- struct{}{}; return ended() }
	return waiting
}

func waitsForStep(t *testing.T, what string, waiting <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-waiting:
	case err := <-done:
		t.Fatal(what, "did not wait", err)
	case <-time.After(20 * time.Second):
		t.Fatal(what, "neither waits nor returns")
	}
}

// overtake makes a change that gives up its wait for a step, and nothing before it.
func overtake(t *testing.T, what string, waiting <-chan struct{}, change func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- change(ctx) }()
	waitsForStep(t, what, waiting, done)
	cancel()
	if err := within(t, what, done); rpcCode(err) != model.EventStepPending {
		t.Fatal(what, err)
	}
}

// takeover has a second owner wait for a hanging step of an expired record, and
// returns how to end the step.
func takeover(t *testing.T, kind *stepKind, id string) (done chan error, end func()) {
	t.Helper()
	expires := time.Now().Add(time.Hour).UTC()
	if err := kind.set(t.Context(), "first", "rule", &expires); err != nil {
		t.Fatal(err)
	}
	*kind.now = func() time.Time { return expires.Add(time.Hour) }
	end = kind.begin("rule")
	done = make(chan error, 1)
	go func() { done <- kind.set(t.Context(), "second", id, nil) }()
	waits(t, "the takeover", done)
	return done, end
}

// A takeover that waits for a step of what it takes the place of holds up no pause
// or removal of something else.
func TestTakeoverDoesNotHoldWithdrawal(t *testing.T) {
	t.Parallel()
	for name := range stepKinds(t) {
		for effect, want := range map[string]string{"paused": "first paused=true", "removed": ""} {
			t.Run(name+" "+effect, func(t *testing.T) {
				kind := stepKinds(t)[name]
				if err := kind.set(t.Context(), "first", "other", nil); err != nil {
					t.Fatal(err)
				}
				taken, end := takeover(t, kind, "rule")
				done := make(chan error, 1)
				go func() { done <- kind.changes[effect](t.Context(), "other") }()
				if err := within(t, effect, done); err != nil || kind.listed("other") != want {
					t.Fatal(err, kind.listed("other"))
				}
				waits(t, "the takeover", taken)
				end()
				if err := within(t, "the takeover", taken); err != nil || kind.listed("rule") != "second paused=false" || kind.listed("other") != want {
					t.Fatal(err, kind.listed("rule"), kind.listed("other"))
				}
			})
		}
	}
}

// Others can change what a takeover depends on while it waits. It decides anew.
func TestTakeoverDecidesAnewAfterWaiting(t *testing.T) {
	t.Parallel()
	for name := range stepKinds(t) {
		limit := map[string]int{"subscription": model.MaxEventSubscriptions, "monitor": model.MaxEventMonitors}[name]
		for _, tc := range []struct {
			name string
			id   string // Of the takeover.
			do   func(kind *stepKind) error
			code string
			rule string // Afterwards.
		}{
			{"renewed", "rule", func(kind *stepKind) error { return kind.set(t.Context(), "first", "rule", nil) }, "event_" + name + "_owned", "first paused=false"},
			{"renewed at the limit", "more", func(kind *stepKind) error { return kind.set(t.Context(), "first", "rule", nil) }, "event_" + name + "_limit", "first paused=false"},
			{"removed", "rule", func(kind *stepKind) error { return kind.changes["removed"](t.Context(), "rule") }, "", "second paused=false"},
			{"nothing", "rule", func(*stepKind) error { return nil }, "", "second paused=false"},
		} {
			t.Run(name+" "+tc.name, func(t *testing.T) {
				kind := stepKinds(t)[name]
				if tc.id == "more" {
					for i := range limit - 1 {
						if err := kind.set(t.Context(), "first", fmt.Sprint("rule-", i), nil); err != nil {
							t.Fatal(err)
						}
					}
				}
				waiting := stepWaits(kind.closing)
				taken, end := takeover(t, kind, tc.id)
				waitsForStep(t, "the takeover", waiting, taken)
				done := make(chan error, 1)
				go func() { done <- tc.do(kind) }()
				if tc.name != "nothing" { // Its answer waits for the step as well.
					waitsForStep(t, tc.name, waiting, done)
				}
				end()
				// The takeover can come first then, and the answer says so.
				if err := within(t, tc.name, done); err != nil && (tc.name != "removed" || rpcCode(err) != model.EventSuperseded) {
					t.Fatal(err)
				}
				if err := within(t, "the takeover", taken); rpcCode(err) != tc.code || (err == nil) != (tc.code == "") {
					t.Fatal(err)
				}
				if got := kind.listed("rule"); got != tc.rule || (kind.listed("more") != "") {
					t.Fatal(got, kind.listed("more"))
				}
			})
		}
	}
	t.Run("precondition", func(t *testing.T) {
		s := openEventSubscriptions(t.TempDir(), strings.Repeat("f", 64))
		now := time.Now().UTC()
		s.now = func() time.Time { return now }
		first, err := s.set(t.Context(), "first", nil, eventSub("rule", expiring(now.Add(time.Hour))))
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(2 * time.Hour)
		s.mu.Lock()
		end := s.commitLocked("rule")
		s.mu.Unlock()
		taken, renewed := make(chan error, 1), make(chan error, 1)
		go func() {
			_, err := s.set(t.Context(), "second", nil, eventSub("rule", func(s *model.EventSubscription) { s.IfRevision = first.Revision }))
			taken <- err
		}()
		waits(t, "the takeover", taken)
		later := now.Add(time.Hour)
		go func() { _, err := s.set(t.Context(), "first", nil, eventSub("rule", expiring(later))); renewed <- err }()
		waits(t, "the renewal", renewed)
		end()
		if err := within(t, "the renewal", renewed); err != nil {
			t.Fatal(err)
		}
		if err := within(t, "the takeover", taken); rpcCode(err) != model.EventSubscriptionChanged {
			t.Fatal(err)
		}
	})
}

// A pause or removal takes effect at once. If its request or the node ends while
// another change is being stored, the answer says that, and nothing undoes it.
func TestWithdrawalGivesUpTheWriter(t *testing.T) {
	t.Parallel()
	for name := range stepKinds(t) {
		for effect, want := range map[string]string{"paused": "first paused=true", "removed": ""} {
			for _, written := range []string{"other", "rule"} { // What is being stored.
				for _, stopping := range []bool{false, true} {
					t.Run(fmt.Sprint(name, " ", effect, " during ", written, " stopping=", stopping), func(t *testing.T) {
						kind := stepKinds(t)[name]
						if err := kind.set(t.Context(), "first", "rule", nil); err != nil {
							t.Fatal(err)
						}
						closed := make(chan struct{})
						*kind.closing = func() <-chan struct{} { return closed }
						var hold atomic.Bool
						rename, entered, release := *kind.rename, make(chan struct{}), make(chan struct{})
						*kind.rename = func(from, to string) error {
							if hold.CompareAndSwap(true, false) {
								close(entered)
								<-release
							}
							return rename(from, to)
						}
						hold.Store(true)
						set, done := make(chan error, 1), make(chan error, 1)
						go func() { set <- kind.changes["in effect"](t.Context(), written) }()
						<-entered
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						go func() { done <- kind.changes[effect](ctx, "rule") }()
						waits(t, effect, done)
						if stopping {
							close(closed)
						} else {
							cancel()
						}
						var rpc *model.RPCError
						if err := within(t, effect, done); !errors.As(err, &rpc) || rpc.Code != model.EventStorageFailed || rpc.Outcome != "unknown" ||
							!strings.Contains(rpc.Message, "in effect until this node restarts; it is not known whether it was stored; read the current record first, and repeat the request only if that is still the one to change, with its revision in ifRevision") {
							t.Fatal(err)
						}
						close(release)
						code := ""
						if written == "rule" { // Its change does not hold any more.
							code = map[string]string{"paused": model.EventSuperseded, "removed": "event_" + name + "_not_found"}[effect]
						}
						if err := within(t, "the other change", set); rpcCode(err) != code || (err == nil) != (code == "") {
							t.Fatal(err)
						}
						state := func() string { return strings.TrimSuffix(kind.listed("rule"), " removed") }
						if effect == "removed" {
							// It stays listed, as what it is, until its removal is stored.
							if !strings.HasSuffix(kind.listed("rule"), " removed") {
								t.Fatal(kind.listed("rule"))
							}
						} else if state() != want {
							t.Fatal(state())
						}
						if err := kind.changes[effect](t.Context(), "rule"); err != nil || kind.listed("rule") != want {
							t.Fatal("repeated", err, kind.listed("rule"))
						}
					})
				}
			}
		}
	}
}

// Only what an earlier definition had begun is waited for, and not what the new one
// begins while the answer is still being prepared.
func TestChangeDoesNotWaitForItsOwnStep(t *testing.T) {
	t.Parallel()
	for name := range stepKinds(t) {
		kind := stepKinds(t)[name]
		if err := kind.set(t.Context(), "first", "rule", nil); err != nil {
			t.Fatal(err)
		}
		var end func()
		*kind.sync = func(dir string) error {
			end = kind.begin("rule")
			return syncDirectory(dir)
		}
		done := make(chan error, 1)
		go func() { done <- kind.changes["in effect"](t.Context(), "rule") }()
		if err := within(t, name, done); err != nil {
			t.Fatal(name, err)
		}
		end()
	}
}

// A rule that took effect reads its sources, whatever the answer waits for.
func TestRuleIsFollowedWhileItsAnswerWaits(t *testing.T) {
	t.Parallel()
	for _, resumed := range []bool{false, true} {
		f := newConsumer(t)
		self := f.Identity.ID
		all := func(s *model.EventSubscription) { s.Source = model.EventSourceAny }
		f.subscribe(t, self, eventSub("all", all))
		f.emit(t, "vpn.down", "")
		free := f.holdTasks(t)
		f.pull(t)
		free()
		if resumed {
			local(t, t.Context(), f.Node, model.EventsPause, map[string]any{"id": "all", "disabled": true}, nil)
		}
		f.eventSubs.mu.Lock()
		end := f.eventSubs.commitLocked("all")
		f.eventSubs.mu.Unlock()
		scheduled := func() bool {
			f.eventEngine.mu.Lock()
			defer f.eventEngine.mu.Unlock()
			s := f.eventEngine.sources[eventTestSource]
			return s != nil && s.forced
		}
		f.eventEngine.mu.Lock()
		clear(f.eventEngine.sources)
		f.eventEngine.mu.Unlock()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			if resumed {
				done <- f.Call(ctx, "", model.EventsPause, map[string]any{"id": "all", "disabled": false}, nil)
			} else {
				done <- f.Call(ctx, "", model.EventsSubscribe, eventSub("all", all, func(s *model.EventSubscription) { s.MaxPerHour = 7 }), nil)
			}
		}()
		limit, stop := context.WithTimeout(t.Context(), 5*time.Second)
		eventually(t, limit, scheduled)
		stop()
		waits(t, "the answer", done)
		cancel()
		if err := within(t, "the answer", done); rpcCode(err) != model.EventStepPending || !scheduled() {
			t.Fatal(resumed, err, scheduled())
		}
		end()
		f.pull(t)
		f.counts(t, "all", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	}
}

// A step of a record that is gone says nothing about a request for its ID.
func TestAbsentRecordHasNothingToWaitFor(t *testing.T) {
	t.Parallel()
	for name := range stepKinds(t) {
		t.Run(name, func(t *testing.T) {
			kind := stepKinds(t)[name]
			if err := kind.set(t.Context(), "first", "rule", nil); err != nil {
				t.Fatal(err)
			}
			end := kind.begin("rule")
			defer end()
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- kind.changes["removed"](ctx, "rule") }()
			waits(t, "the removal", done)
			cancel()
			if err := within(t, "the removal", done); rpcCode(err) != model.EventStepPending {
				t.Fatal(err)
			}
			kind.writing <- struct{}{} // Nor does it have to be written.
			defer func() { <-kind.writing }()
			for _, change := range []string{"paused", "resumed", "removed", "removed if"} {
				request := kind.changes[change]
				if request == nil {
					continue // Monitors have no preconditions.
				}
				done := make(chan error, 1)
				go func() { done <- request(t.Context(), "rule") }()
				err := within(t, change, done)
				if want := "event_" + name + "_not_found"; strings.HasPrefix(change, "removed") && err != nil || !strings.HasPrefix(change, "removed") && rpcCode(err) != want {
					t.Fatal(change, err)
				}
			}
			if kind.removed() {
				t.Fatal("an absent record was reported as removed")
			}
		})
	}
}

// An answer confirms a change only if it still holds when the wait for an earlier
// step ends, whether the step settled or the request did not wait for that.
func TestOvertakenChangeIsNotConfirmed(t *testing.T) {
	t.Parallel()
	const missing, superseded = "not_found", "superseded"
	for name := range stepKinds(t) {
		for _, tc := range []struct {
			change string
			then   []string
			code   string // Of an answer that does not confirm the change.
			text   string
		}{
			{"in effect", nil, "", "is in effect"},
			{"in effect", []string{"removed"}, missing, "removed since and is not in effect"},
			{"in effect", []string{"paused"}, superseded, "paused since"},
			{"in effect", []string{"in effect"}, superseded, "changed again since"},
			{"in effect", []string{"removed", "in effect"}, superseded, "removed and created again since"},
			{"resumed", nil, "", "is in effect"},
			{"resumed", []string{"removed"}, missing, "removed since and is not in effect"},
			{"resumed", []string{"paused"}, superseded, "paused since"},
			{"resumed", []string{"paused", "resumed"}, "", "is in effect"},
			{"resumed", []string{"removed", "in effect"}, superseded, "removed and created again since"},
			{"paused", nil, "", "is paused"},
			{"paused", []string{"removed"}, missing, "removed since and is not in effect"},
			{"paused", []string{"resumed"}, superseded, "resumed or replaced since and is not paused"},
			{"paused", []string{"in effect"}, superseded, "resumed or replaced since and is not paused"},
			{"paused", []string{"resumed", "paused"}, "", "is paused"},
			{"paused", []string{"removed", "in effect"}, superseded, "removed and created again since"},
			{"removed", nil, "", "is removed"},
			{"removed", []string{"in effect"}, superseded, "created again since"},
			{"removed", []string{"in effect", "removed"}, "", "is removed"},
		} {
			for _, settles := range []bool{true, false} {
				t.Run(fmt.Sprint(name, " ", tc.change, " then ", tc.then, " settles=", settles), func(t *testing.T) {
					t.Parallel()
					kind := stepKinds(t)[name]
					waiting := stepWaits(kind.closing)
					if err := kind.set(t.Context(), "first", "rule", nil); err != nil {
						t.Fatal(err)
					}
					if tc.change == "resumed" {
						if err := kind.changes["paused"](t.Context(), "rule"); err != nil {
							t.Fatal(err)
						}
					}
					end := sync.OnceFunc(kind.begin("rule"))
					defer end()
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					done := make(chan error, 1)
					go func() { done <- kind.changes[tc.change](ctx, "rule") }()
					waitsForStep(t, tc.change, waiting, done)
					for _, change := range tc.then {
						if tc.change == "removed" && change == "in effect" {
							// However long it takes to become that, as on a slow disk.
							kind.writing <- struct{}{}
							time.AfterFunc(150*time.Millisecond, func() { <-kind.writing })
						}
						overtake(t, change, waiting, func(ctx context.Context) error { return kind.changes[change](ctx, "rule") })
					}
					if settles {
						end()
					} else {
						cancel()
					}
					err := within(t, tc.change, done)
					if settles && tc.code == "" {
						if err != nil {
							t.Fatal(err)
						}
						return
					}
					code := map[string]string{"": model.EventStepPending, missing: "event_" + name + "_not_found", superseded: model.EventSuperseded}[tc.code]
					var rpc *model.RPCError
					if !errors.As(err, &rpc) || rpc.Code != code || rpc.Outcome != "unknown" || !strings.Contains(rpc.Message, tc.text) || strings.Contains(rpc.Message, "has not settled") == settles {
						t.Fatal(err)
					}
				})
			}
		}
	}
}

// The real client takes none of these answers for a confirmation.
func TestClientDoesNotConfirmOvertakenChange(t *testing.T) {
	t.Parallel()
	for _, settles := range []bool{true, false} {
		f := newConsumer(t)
		hold, entered := make(chan struct{}), make(chan struct{}, 1)
		var held atomic.Bool
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var call APICall
			if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
				t.Error(err)
			}
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			if held.Load() && slices.Contains([]string{model.EventsPause, model.EventsUnsubscribe, model.MonitorsPause, model.MonitorsRemove}, call.Method) {
				entered <- struct{}{}
				if !settles { // The node gives up while the client still listens.
					go func() { <-hold; cancel() }()
				}
			}
			var result json.RawMessage
			response := model.Response{}
			if call.Method == "node.describe" { // Needs a gateway.
				result = model.JSON(model.Node{ID: f.Identity.ID, Name: "self"})
			} else if err := f.Call(ctx, "", call.Method, call.Params, &result); err != nil {
				response = model.ErrorResponse(err)
			}
			if response.Error == "" {
				response.Result = result
			}
			_ = json.NewEncoder(w).Encode(response)
		}))
		defer api.Close()
		events, self := client.Client{URL: api.URL, Token: f.Config.Token}.Events(), f.Identity.ID
		for _, monitor := range []bool{false, true} {
			waiting := stepWaits(&f.eventSubs.closing)
			if monitor {
				waiting = stepWaits(&f.eventMonitors.closing)
			}
			set := func() {
				t.Helper()
				var err error
				if monitor {
					_, err = f.eventMonitors.set(t.Context(), self, nil, eventMonitorFor("rule"))
				} else {
					_, err = f.eventSubs.set(t.Context(), self, nil, eventSub("rule"))
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			for change, request := range map[string]func() error{
				"pause": func() error {
					if monitor {
						_, err := events.PauseMonitor(t.Context(), "", "rule", true)
						return err
					}
					_, err := events.Pause(t.Context(), "", "rule", true)
					return err
				},
				"remove": func() error {
					if monitor {
						_, err := events.RemoveMonitor(t.Context(), "", "rule")
						return err
					}
					report, err := events.Unsubscribe(t.Context(), "", "rule")
					if report.State != client.EventRuleUnknown {
						t.Error(report)
					}
					return err
				},
			} {
				set()
				begin := func() func() {
					if monitor {
						f.eventMonitors.mu.Lock()
						defer f.eventMonitors.mu.Unlock()
						return f.eventMonitors.commitLocked("rule")
					}
					f.eventSubs.mu.Lock()
					defer f.eventSubs.mu.Unlock()
					return f.eventSubs.commitLocked("rule")
				}
				end := begin()
				hold = make(chan struct{})
				held.Store(true)
				done := make(chan error, 1)
				go func() { done <- request() }()
				<-entered
				held.Store(false)
				waitsForStep(t, change, waiting, done)
				overtake(t, "putting it back into effect", waiting, func(ctx context.Context) (err error) {
					if monitor {
						_, err = f.eventMonitors.set(ctx, self, nil, eventMonitorFor("rule", func(m *model.EventMonitor) { m.IntervalSeconds = 77 }))
					} else {
						_, err = f.eventSubs.set(ctx, self, nil, eventSub("rule"))
					}
					return err
				})
				if settles {
					end()
				} else {
					close(hold)
				}
				if err := within(t, change, done); rpcCode(err) != model.EventSuperseded {
					t.Fatal(monitor, change, err)
				}
				if !settles {
					end()
				}
			}
		}
	}
}

// An ID that the file cannot have needs no write, whatever else is being stored.
func TestRemovalOfUnknownIDDoesNotWaitForOtherWrites(t *testing.T) {
	t.Parallel()
	shares := openEventShares(filepath.Join(t.TempDir(), "shares.json"))
	type target struct {
		sync   *func(string) error
		rename *func(from, to string) error
		set    func(id string) error
		remove func(id string) (bool, error)
	}
	targets := map[string]target{"share": {&shares.sync, &shares.rename, func(id string) error {
		_, err := shares.set(t.Context(), "owner", nil, model.EventShare{ID: id, Types: []string{"x"}, Fleet: true})
		return err
	}, func(id string) (bool, error) { return shares.remove(t.Context(), model.EventUnshareRequest{ID: id}) }}}
	for name, kind := range stepKinds(t) {
		targets[name] = target{kind.sync, kind.rename, func(id string) error { return kind.set(t.Context(), "first", id, nil) }, func(id string) (bool, error) {
			err := kind.changes["removed"](t.Context(), id)
			return kind.removed(), err
		}}
	}
	for name, kind := range targets {
		t.Run(name, func(t *testing.T) {
			if err := kind.set("gone"); err != nil {
				t.Fatal(err)
			}
			original := *kind.sync
			for _, storing := range []func() error{func() error { return kind.set("other") }, func() error { _, err := kind.remove("other"); return err }} {
				entered, release := make(chan struct{}), make(chan struct{})
				*kind.sync = func(dir string) error { close(entered); <-release; return original(dir) }
				done := make(chan error, 1)
				go func() { done <- storing() }()
				<-entered
				absent := make(chan error, 1)
				go func() {
					removed, err := kind.remove("never")
					if removed {
						err = errors.New("removed what never existed")
					}
					absent <- err
				}()
				if err := within(t, "the removal", absent); err != nil {
					t.Fatal(err)
				}
				close(release)
				if err := within(t, "the other change", done); err != nil {
					t.Fatal(err)
				}
				*kind.sync = original
			}
			// One whose removal may not survive a crash is written again.
			*kind.sync = func(string) error { return errors.New("not durable") }
			if removed, err := kind.remove("gone"); !removed && name == "share" || rpcCode(err) != model.EventStorageFailed {
				t.Fatal(removed, err)
			}
			synced := 0
			*kind.sync = func(dir string) error { synced++; return original(dir) }
			for range 2 {
				if removed, err := kind.remove("gone"); removed || err != nil || synced != 1 {
					t.Fatal(removed, err, synced)
				}
			}
		})
	}
}

// A rule's sources are read once it is in effect, also while that is not durable yet.
func TestRuleIsFollowedBeforeItIsDurable(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	entered, release := make(chan struct{}), make(chan struct{})
	f.eventSubs.sync = func(dir string) error { close(entered); <-release; return syncDirectory(dir) }
	done := make(chan error, 1)
	go func() { _, err := f.eventSubs.set(t.Context(), "owner", nil, eventSub("vpn")); done <- err }()
	<-entered
	f.eventEngine.mu.Lock()
	scheduled := f.eventEngine.sources[eventTestSource] != nil
	f.eventEngine.mu.Unlock()
	close(release)
	if err := within(t, "the rule", done); err != nil || !scheduled {
		t.Fatal(scheduled, err)
	}
}

// Nor is a change confirmed that may not survive a crash and was overtaken while that
// turned out.
func TestUnsyncedAnswerTellsTheState(t *testing.T) {
	t.Parallel()
	for name := range stepKinds(t) {
		for then, code := range map[string]string{"removed": "event_" + name + "_not_found", "paused": model.EventSuperseded} {
			kind := stepKinds(t)[name]
			if err := kind.set(t.Context(), "first", "rule", nil); err != nil {
				t.Fatal(err)
			}
			sync, second, armed := *kind.sync, make(chan error, 1), true
			*kind.sync = func(dir string) error {
				if !armed {
					return sync(dir)
				}
				armed = false // Holding the writer.
				go func() { second <- kind.changes[then](t.Context(), "rule") }()
				waits(t, then, second)
				return errors.New("not durable")
			}
			err := kind.changes["in effect"](t.Context(), "rule")
			if rpcCode(err) != code || !strings.Contains(err.Error(), then+" since") || strings.Contains(err.Error(), "is in effect") {
				t.Fatal(name, then, err)
			}
			if err := within(t, then, second); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A node can answer that a rule took effect, and the rule can be removed before the
// client reads it back. Until that is stored the rule stays listed, but the client
// does not take it for the one it sent.
func TestClientDoesNotConfirmRemovedRecord(t *testing.T) {
	t.Parallel()
	for _, change := range []struct {
		name     string
		disabled bool
		expires  *time.Time
	}{{name: "plain"}, {name: "paused", disabled: true}, {name: "expiring", expires: new(time.Now().Add(time.Hour).UTC())}} {
		t.Run(change.name, func(t *testing.T) {
			f := newConsumer(t)
			// This fixture never starts the scheduler that normally joins the state writer.
			t.Cleanup(f.eventMonitors.close)
			self := f.Identity.ID
			subRename, monitorRename := f.eventSubs.rename, f.eventMonitors.rename
			full := func(string, string) error { return errors.New("disk full") }
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var call APICall
				if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
					t.Error(err)
				}
				var result json.RawMessage
				err := f.Call(r.Context(), "", call.Method, call.Params, &result)
				switch call.Method {
				case "node.describe": // These need a gateway.
					result, err = model.JSON(model.Node{ID: self, Name: "self"}), nil
				case "nodes.list":
					result, err = model.JSON([]model.Node{{ID: self, Name: "self"}}), nil
				case model.EventsSubscribe, model.MonitorsSet:
					if err != nil {
						t.Error(err)
					}
					f.eventSubs.rename, f.eventMonitors.rename = full, full
					if call.Method == model.EventsSubscribe {
						_, err = f.eventSubs.remove(r.Context(), model.EventUnsubscribeRequest{ID: "rule"})
					} else {
						_, err = f.eventMonitors.remove(r.Context(), "rule")
					}
					if rpcCode(err) != model.EventStorageFailed {
						t.Error(err)
					}
					err = &model.RPCError{Code: model.EventStepPending, Outcome: "unknown", Message: "it is in effect"}
				}
				response := model.Response{Result: result}
				if err != nil {
					response = model.ErrorResponse(err)
				}
				_ = json.NewEncoder(w).Encode(response)
			}))
			defer api.Close()
			events := client.Client{URL: api.URL, Token: f.Config.Token}.Events()
			sub := eventSub("rule", func(s *model.EventSubscription) {
				s.Source, s.Disabled, s.Expires = self, change.disabled, change.expires
			})
			report, err := events.Subscribe(t.Context(), client.EventSubscribeRequest{Subscription: sub, NoShare: true})
			if rpcCode(err) != model.EventSubscriptionChanged || report.State != client.EventRuleChanged {
				t.Fatalf("%+v %v", report, err)
			}
			// What is listed can still be used to repeat the removal.
			entry := f.eventSubs.list()[0]
			if entry.State.LastError != removalPending || !entry.Expired(time.Now()) || entry.Validate() != nil {
				t.Fatalf("%+v", entry)
			}
			f.eventSubs.rename = subRename
			if removed, err := events.Unsubscribe(t.Context(), "", "rule"); err != nil || removed.State != client.EventRuleRemoved || len(f.eventSubs.list()) != 0 {
				t.Fatalf("%+v %v", removed, err)
			}
			f.eventMonitors.rename = monitorRename
			m := eventMonitorFor("rule", func(m *model.EventMonitor) { m.Disabled, m.Expires = change.disabled, change.expires })
			if stored, err := events.SetMonitor(t.Context(), "", m); err == nil || !strings.Contains(err.Error(), "changed or removed since") {
				t.Fatalf("%+v %v", stored, err)
			}
			if entry := f.eventMonitors.list()[0]; entry.Status.LastError != removalPending || !entry.Expired(time.Now()) {
				t.Fatalf("%+v", entry)
			}
		})
	}
}
