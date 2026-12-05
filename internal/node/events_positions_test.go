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

// holdTasks makes every rule wait until the returned function is called.
func (f *consumerFixture) holdTasks(t *testing.T) (resume func()) {
	t.Helper()
	value, err := f.leaseMethod("owner", "leases.acquire", model.JSON(map[string]int{"ttlSeconds": 600}))
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := f.leaseMethod("owner", "leases.release", model.JSON(map[string]string{"id": value.(model.Lease).ID})); err != nil {
			t.Fatal(err)
		}
	}
}

// snapshot returns how to restore the log as it is now.
func (f *consumerFixture) snapshot(t *testing.T) (restore func()) {
	t.Helper()
	copied, err := os.ReadFile(f.log.path)
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		path := filepath.Join(t.TempDir(), "log.jsonl")
		if err := store.Bytes(path, copied, 0600); err != nil {
			t.Fatal(err)
		}
		f.log = openEventLog(path, eventTestSource)
		f.log.now = func() time.Time { return f.now.Add(f.ahead) }
	}
}

func (f *consumerFixture) waiting(id string) []uint64 {
	var waiting []uint64
	for _, o := range f.eventSubs.records[id].state.Sources[eventTestSource].Waiting {
		waiting = append(waiting, o.Seq)
	}
	return waiting
}

func (f *consumerFixture) at(t *testing.T, id string) string {
	t.Helper()
	_, seq, _ := strings.Cut(f.state(t, id).Cursors[eventTestSource], ":")
	return seq
}

// A restored log can have grown to exactly the event a rule waits with. The event
// that is there now is another one.
func TestRestoredLogReplacesWaitingEvent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		elapse  time.Duration
		expired int
	}{{"too old", 61 * time.Second, 1}, {"in time", time.Second, 0}} {
		for _, stillWaits := range []bool{false, true} {
			t.Run(fmt.Sprint(tc.name, " ", stillWaits), func(t *testing.T) {
				f := newConsumer(t)
				f.subscribe(t, "owner", eventSub("vpn", briefSub))
				f.pull(t)
				restore := f.snapshot(t)
				resume := f.holdTasks(t)
				f.emit(t, "vpn.down", "")
				f.pull(t)
				f.now = f.now.Add(tc.elapse)
				restore()
				if fresh := f.emit(t, "vpn.up", ""); fresh.Seq != 1 {
					t.Fatal(fresh)
				}
				if stillWaits {
					for range 2 {
						f.pull(t)
						f.counts(t, "vpn", fmt.Sprintf("fired=0 skipped=0 expired=%d failed=0 denied=0", tc.expired))
					}
					if waiting := f.waiting("vpn"); len(waiting) != 1 {
						t.Fatal(waiting)
					}
				}
				resume()
				for range 2 {
					f.pull(t)
					f.counts(t, "vpn", fmt.Sprintf("fired=1 skipped=0 expired=%d failed=0 denied=0", tc.expired))
				}
				if waiting := f.waiting("vpn"); len(waiting) != 0 || f.at(t, "vpn") != "1" {
					t.Fatal(waiting, f.at(t, "vpn"))
				}
			})
		}
	}
}

// The log can go back to an event that was decided. It is still the same one.
func TestRestoredLogKeepsDecisions(t *testing.T) {
	t.Parallel()
	t.Run("unfinished page", func(t *testing.T) {
		f := newConsumer(t)
		f.emit(t, "vpn.down", "") // Before the rule, and recent enough to be sent.
		restore := f.snapshot(t)
		f.now = f.now.Add(time.Second)
		f.subscribe(t, "owner", eventSub("vpn"))
		resume := f.holdTasks(t)
		f.emit(t, "vpn.up", "")
		f.pull(t)
		f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
		if waiting := f.waiting("vpn"); len(waiting) != 1 || waiting[0] != 2 {
			t.Fatal(waiting)
		}
		restore()
		for range 2 {
			f.pull(t)
			f.counts(t, "vpn", "fired=0 skipped=0 expired=1 failed=0 denied=0")
		}
		resume()
		f.emit(t, "vpn.up", "")
		f.pull(t)
		f.counts(t, "vpn", "fired=1 skipped=0 expired=1 failed=0 denied=0")
	})
	t.Run("finished pages", func(t *testing.T) {
		f := newConsumer(t)
		f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.CooldownSeconds = 3600 }))
		f.emit(t, "vpn.down", "")
		f.emit(t, "vpn.up", "")
		f.pull(t)
		f.emit(t, "vpn.up", "")
		restore := f.snapshot(t)
		f.pull(t)
		f.emit(t, "vpn.up", "")
		f.pull(t)
		f.counts(t, "vpn", "fired=1 skipped=3 expired=0 failed=0 denied=0")
		restore()
		f.pull(t)
		f.counts(t, "vpn", "fired=1 skipped=3 expired=0 failed=0 denied=0")
		f.emit(t, "vpn.up", "") // The number of one that was skipped.
		f.pull(t)
		f.counts(t, "vpn", "fired=1 skipped=4 expired=0 failed=0 denied=0")
	})
}

// shown makes the source send only some of its events, as if the others were not
// shared or not there yet.
func (f *consumerFixture) shown(visible func(seq uint64) bool) {
	read := f.eventEngine.read
	f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
		result, err := read(ctx, source, q)
		var events []model.Event
		for _, event := range result.Events {
			if visible(event.Seq) {
				events = append(events, event)
			}
		}
		result.Events = events
		return result, err
	}
}

// An earlier event can appear while a later one waits, when the source shares more.
func TestEarlierEventAppearsWhileWaiting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		last func(*testing.T, *consumerFixture, func())
		want string
	}{
		{"both expire", func(t *testing.T, f *consumerFixture, resume func()) { f.now = f.now.Add(61 * time.Second); resume() }, "fired=0 skipped=0 expired=2 failed=0 denied=0"},
		{"both expire before a later one", func(t *testing.T, f *consumerFixture, resume func()) {
			f.now = f.now.Add(61 * time.Second)
			f.emit(t, "vpn.up", "")
			resume()
		}, "fired=1 skipped=0 expired=2 failed=0 denied=0"},
		{"both run", func(_ *testing.T, _ *consumerFixture, resume func()) { resume() }, "fired=2 skipped=0 expired=0 failed=0 denied=0"},
		{"restart", func(t *testing.T, f *consumerFixture, resume func()) {
			f.now = f.now.Add(61 * time.Second)
			resume()
			f.restart(t)
		}, "fired=0 skipped=0 expired=2 failed=0 denied=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConsumer(t)
			f.subscribe(t, "owner", eventSub("vpn", briefSub))
			f.pull(t)
			var shared atomic.Bool
			f.shown(func(seq uint64) bool { return seq != 1 || shared.Load() })
			resume := f.holdTasks(t)
			f.emit(t, "vpn.down", "")
			f.emit(t, "vpn.up", "")
			f.pull(t)
			shared.Store(true)
			f.pull(t)
			if waiting := f.waiting("vpn"); fmt.Sprint(waiting) != "[1 2]" || !strings.Contains(f.state(t, "vpn").LastError, "(sequence 1) waits") {
				t.Fatal(waiting, f.state(t, "vpn").LastError)
			}
			tc.last(t, f, resume)
			for range 2 {
				f.pull(t)
				f.counts(t, "vpn", tc.want)
			}
		})
	}
}

// A source that shows ever earlier events makes a rule remember only so many. The
// oldest that it only accounts for ends then.
func TestWaitingEventsAreBounded(t *testing.T) {
	t.Parallel()
	const events = maxWaitingEvents + 3
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn", briefSub))
	f.pull(t)
	resume := f.holdTasks(t)
	var first atomic.Uint64
	f.shown(func(seq uint64) bool { return seq >= first.Load() })
	for range events {
		f.emit(t, "vpn.down", "")
	}
	for seq := uint64(events); seq > 0; seq-- {
		first.Store(seq)
		f.pull(t)
		if waiting := f.waiting("vpn"); len(waiting) != min(int(events-seq)+1, maxWaitingEvents) || waiting[0] != seq {
			t.Fatal(seq, waiting)
		}
	}
	f.now = f.now.Add(61 * time.Second)
	resume()
	f.pull(t)
	f.counts(t, "vpn", fmt.Sprintf("fired=0 skipped=0 expired=%d failed=0 denied=0", maxWaitingEvents))
	if f.at(t, "vpn") != fmt.Sprint(events) {
		t.Fatal(f.at(t, "vpn"))
	}
	// The oldest is dropped, but never the one at which the rule stops.
	var position eventSourceState
	o := func(seq uint64) eventOccurrence { return eventOccurrence{Epoch: "e", Seq: seq, ID: fmt.Sprint(seq)} }
	for seq := uint64(2); seq <= maxWaitingEvents+1; seq++ {
		if dropped := position.wait(o(seq)); dropped != nil {
			t.Fatal(dropped)
		}
	}
	for _, tc := range []struct{ next, dropped uint64 }{{1, 2}, {20, 1}, {2, 3}} {
		if dropped := position.wait(o(tc.next)); len(dropped) != 1 || dropped[0].Seq != tc.dropped || len(position.Waiting) != maxWaitingEvents {
			t.Fatal(tc, dropped, position.Waiting)
		}
	}
}

// The state file holds what is known about unfinished pages within its limit, and
// one without that still loads.
func TestEventStateFileLimits(t *testing.T) {
	t.Parallel()
	long := func(prefix string, i int) string { return fmt.Sprintf("%s%0*d", prefix, 64-len(prefix), i) }
	states, now := map[string]storedEventState{}, time.Now()
	for i := range model.MaxEventSubscriptions {
		state := storedEventState{Instance: long("i", i), LastFired: now, Sources: map[string]eventSourceState{}}
		state.LastError, state.LastTaskID = strings.Repeat("<", maxEventErrorBytes), strings.Repeat("t", 128)
		for minute := range 121 {
			state.Firings = append(state.Firings, eventFirings{now.Unix()/60 + int64(minute), 1000})
		}
		for j := range model.MaxEventSubscriptionSources {
			epoch := long("e", j)
			position := eventSourceState{Cursor: epoch + ":18446744073709550000", Passed: epoch + ":18446744073709551615", Name: strings.Repeat("<", maxSourceNameBytes), Rule: long("r", i), Since: now, Used: now}
			for k := range maxDecidedEvents {
				position.Decided = append(position.Decided, eventDecision{eventOccurrence{Epoch: epoch, Seq: 18446744073709551000 + uint64(k), ID: long("d", k), Time: now}, position.Rule, eventOutcomes})
			}
			for k := range maxWaitingEvents {
				position.Waiting = append(position.Waiting, eventOccurrence{Epoch: epoch, Seq: 18446744073709551400 + uint64(k), ID: long("w", k), Time: now, Happened: now})
			}
			state.Sources[fmt.Sprintf("%064d", j)] = position
		}
		states[long("s", i)[16:]] = state
	}
	boundOccurrences(states, maxStoredOccurrences)
	path := filepath.Join(t.TempDir(), "state.json")
	if err := store.Write(path, states); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := readEventStates(path)
	if err != nil || len(loaded) != model.MaxEventSubscriptions {
		t.Fatal(info.Size(), len(loaded), err)
	}
	kept := 0
	for _, state := range loaded {
		for _, position := range state.Sources {
			if len(position.Waiting) == 0 || len(position.Decided) == 0 && position.Passed == "" {
				t.Fatalf("%+v", position)
			}
			kept += len(position.Waiting) + len(position.Decided)
		}
	}
	t.Log("bytes", info.Size(), "occurrences", kept)
	if kept > maxStoredOccurrences {
		t.Fatal(kept)
	}

	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.emit(t, "vpn.down", "")
	f.pull(t)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// As written before events were remembered.
	rec, epoch := f.eventSubs.records["vpn"], f.log.epoch
	old := fmt.Sprintf(`{"vpn":{"fired":7,"skipped":1,"expired":2,"failed":0,"denied":0,"instance":%q,"sources":{%q:{"cursor":"%s:1","name":"n","since":"2026-01-02T03:04:05Z","used":"2026-01-02T03:04:05Z"}}}}`, rec.Instance, eventTestSource, epoch)
	if err := os.WriteFile(f.eventSubs.statePath, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	f.attach(t, openLocalNode(t, f.Config))
	f.emit(t, "vpn.up", "")
	f.pull(t)
	f.counts(t, "vpn", "fired=8 skipped=1 expired=2 failed=0 denied=0")
	for _, damage := range []string{
		`"waiting":[{"epoch":"e","seq":0,"id":"x","time":"2026-01-02T03:04:05Z","happened":"2026-01-02T03:04:05Z"}]`,
		`"waiting":[{"epoch":"e","seq":1,"id":"","time":"2026-01-02T03:04:05Z","happened":"2026-01-02T03:04:05Z"}]`,
		`"decided":[{"epoch":"e","seq":1,"id":"x","time":"2026-01-02T03:04:05Z","rule":"r","counted":64}]`,
		`"decided":[{"epoch":"e","seq":1,"id":"x","time":"2026-01-02T03:04:05Z","rule":"r","counted":1,"more":1}]`,
		`"waiting":[` + strings.Repeat(`{"epoch":"e","seq":1,"id":"x","time":"2026-01-02T03:04:05Z","happened":"2026-01-02T03:04:05Z"},`, maxWaitingEvents) + `{"epoch":"e","seq":1,"id":"x","time":"2026-01-02T03:04:05Z","happened":"2026-01-02T03:04:05Z"}]`,
		`"passed":"e"`,
	} {
		if err := os.WriteFile(path, []byte(strings.Replace(old, `"name":"n"`, damage, 1)), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readEventStates(path); err == nil {
			t.Error("accepted", damage)
		}
	}
}

// A wait without its time would end at once, and a decision without an outcome would
// hide its event. Only these are dropped, and their events are decided again.
func TestIncompleteEventStateIsDropped(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.CooldownSeconds = 3600 }))
	f.subscribe(t, "owner", eventSub("other"))
	for range 3 {
		f.emit(t, "vpn.down", "")
	}
	f.pull(t)
	f.counts(t, "other", "fired=3 skipped=0 expired=0 failed=0 denied=0")
	f.counts(t, "vpn", "fired=1 skipped=2 expired=0 failed=0 denied=0")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	states, err := readEventStates(f.eventSubs.statePath)
	if err != nil {
		t.Fatal(err)
	}
	// As if the rule had counted the first event, and the file was damaged then.
	state, epoch := states["vpn"], f.log.epoch
	position := state.Sources[eventTestSource]
	rule := f.eventSubs.records["vpn"].Revision
	result, err := f.log.read(t.Context(), model.EventReadRequest{Cursor: epoch + ":0"}, everyEvent)
	if err != nil {
		t.Fatal(err)
	}
	at := func(i int) eventOccurrence { return occurrenceOf(epoch, result.Events[i]) }
	position.Cursor, position.Rule = epoch+":0", rule
	position.Decided = []eventDecision{{at(0), rule, eventActed}, {at(1), rule, 0}}
	position.Waiting = []eventOccurrence{at(2)}
	state.Sources[eventTestSource], state.Skipped = position, 0
	states["vpn"] = state
	if err := store.Write(f.eventSubs.statePath, states); err != nil {
		t.Fatal(err)
	}
	// One more wait has times that cannot be read.
	for _, times := range []string{`"time":"then","happened":"2026-01-02T03:04:05Z"`, `"time":"2026-01-02T03:04:05Z","happened":7`, `"time":null,"happened":"2026-01-02T03:04:05Z"`} {
		data, err := os.ReadFile(f.eventSubs.statePath)
		if err != nil {
			t.Fatal(err)
		}
		damaged := strings.Replace(string(data), `"waiting":[`, `"waiting":[{"epoch":"e","seq":9,"id":"x",`+times+`},`, 1)
		if damaged == string(data) {
			t.Fatal("test needs a stored wait")
		}
		if err := os.WriteFile(f.eventSubs.statePath, []byte(damaged), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.attach(t, openLocalNode(t, f.Config))
	loaded := f.eventSubs.records["vpn"].state.Sources[eventTestSource]
	if len(loaded.Decided) != 1 || loaded.Decided[0].Seq != 1 || len(loaded.Waiting) != 0 || loaded.Cursor != epoch+":0" {
		t.Fatalf("%+v", loaded)
	}
	f.eventEngine.reconcile(false)
	f.counts(t, "vpn", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	f.pull(t)
	f.counts(t, "vpn", "fired=1 skipped=2 expired=0 failed=0 denied=0")
	f.counts(t, "other", "fired=3 skipped=0 expired=0 failed=0 denied=0")
}

// A source with an event that waits keeps its place. Without another one, a new
// source stays out until a wait ends.
func TestWaitingSourceIsNotEvicted(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("all", briefSub, func(s *model.EventSubscription) { s.Source = model.EventSourceAny }))
	f.emit(t, "vpn.down", "")
	resume := f.holdTasks(t)
	f.pull(t)
	rec := f.eventSubs.records["all"]
	for i := range model.MaxEventSubscriptionSources + 10 {
		rec.state.put(fmt.Sprintf("a%063d", i), eventSourceState{Cursor: "e:1", Used: f.now.Add(2 * time.Hour)}, nil)
	}
	if _, kept := rec.state.Sources[eventTestSource]; !kept || len(rec.state.Sources) != model.MaxEventSubscriptionSources {
		t.Fatal("evicted the source with a waiting event", len(rec.state.Sources))
	}
	for source, position := range rec.state.Sources {
		if source != eventTestSource {
			position.Rule, position.Waiting = rec.Revision, []eventOccurrence{{Epoch: "e", Seq: 2, ID: "x", Time: f.now, Happened: f.now}}
			rec.state.Sources[source] = position
		}
	}
	f.eventEngine.mu.Lock()
	clear(f.eventEngine.sources)
	f.eventEngine.mu.Unlock()
	fresh, hint := strings.Repeat("7", 64), model.EventHint{Epoch: "e", Seq: 1}
	if f.eventEngine.hint(fresh, hint); f.eventEngine.sources[fresh] != nil {
		t.Fatal("a source without a place is read")
	}
	if _, err := f.eventEngine.pull(t.Context(), fresh, eventLogState{}, true); err != nil {
		t.Fatal("read it", err)
	}
	// One wait ends, and the source has a place at its next hint.
	resume()
	f.pull(t)
	f.counts(t, "all", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	if f.eventEngine.hint(fresh, hint); f.eventEngine.sources[fresh] == nil {
		t.Fatal("not read at its next hint")
	}
	// Sources that have gone end their waits when the events are too old.
	before := len(f.eventSubs.waitingFor(""))
	f.eventEngine.reconcile(false)
	if len(f.eventSubs.waitingFor("")) != before || before != model.MaxEventSubscriptionSources-1 {
		t.Fatal(before)
	}
	f.now = f.now.Add(61 * time.Second)
	for range 2 {
		f.eventEngine.reconcile(false)
		f.counts(t, "all", fmt.Sprintf("fired=1 skipped=0 expired=%d failed=0 denied=0", before))
	}
	if len(f.eventSubs.waitingFor("")) != 0 {
		t.Fatal("still wait")
	}
}

// A rule for every source goes on with its unfinished events after it was paused or
// replaced, without another hint.
func TestRuleForEverySourceGoesOnWithWaits(t *testing.T) {
	t.Parallel()
	for _, replaced := range []bool{false, true} {
		f := newConsumer(t)
		all := func(s *model.EventSubscription) { s.Source = model.EventSourceAny }
		f.subscribe(t, "owner", eventSub("all", all))
		f.emit(t, "vpn.down", "")
		resume := f.holdTasks(t)
		f.pull(t)
		resume()
		var sub model.EventSubscription
		var err error
		if replaced {
			sub = f.subscribe(t, "owner", eventSub("all", all, func(s *model.EventSubscription) { s.MaxPerHour = 7 }))
		} else {
			if _, err = f.eventSubs.pause(t.Context(), "all"); err == nil {
				sub, err = f.eventSubs.resume(t.Context(), "owner", "all")
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		f.eventEngine.enabled(sub)
		if s := f.eventEngine.sources[eventTestSource]; s == nil || !s.forced {
			t.Fatal(replaced, "not scheduled", s)
		}
		f.pull(t)
		f.counts(t, "all", "fired=1 skipped=0 expired=0 failed=0 denied=0")
	}
}

// Counts that were shown stay when a rule is replaced, and the same outcome of the
// same event is counted once. The new definition still decides for itself.
func TestReplacedRuleKeepsCounts(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.MaxPerHour, s.Types = 1, []string{"*"} }))
	for range 3 {
		f.emit(t, "vpn.down", "")
	}
	write := f.eventSubs.writeFile
	writes := 0
	f.eventSubs.writeFile = func(path string, value any) error {
		if writes++; writes > 1 { // The first one begins the position.
			return errors.New("disk full")
		}
		return write(path, value)
	}
	if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); err == nil {
		t.Fatal("test needs an unfinished page")
	}
	f.counts(t, "vpn", "fired=1 skipped=2 expired=0 failed=0 denied=0")
	f.eventSubs.writeFile = write
	replace := func(budget int, shown string) {
		t.Helper()
		f.subscribe(t, "owner", eventSub("vpn", func(s *model.EventSubscription) { s.MaxPerHour, s.Types = budget, []string{"*"} }))
		f.counts(t, "vpn", shown)
	}
	replace(2, "fired=1 skipped=2 expired=0 failed=0 denied=0")
	f.wait(t, f.state(t, "vpn").LastTaskID)
	// The terminal record can be visible before the task releases admission.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.cancels) == 0 && len(f.accepting) == 0
	})
	resume := f.holdTasks(t)
	f.pull(t) // The second event would run now, and waits.
	f.counts(t, "vpn", "fired=1 skipped=2 expired=0 failed=0 denied=0")
	replace(2, "fired=1 skipped=2 expired=0 failed=0 denied=0")
	f.restart(t)
	replace(2, "fired=1 skipped=2 expired=0 failed=0 denied=0")
	resume()
	f.pull(t)
	f.counts(t, "vpn", "fired=2 skipped=2 expired=0 failed=0 denied=0")
	if f.at(t, "vpn") != "3" {
		t.Fatal(f.at(t, "vpn"))
	}
}

// No timer reads the sources of a rule for every source. One that announces less
// than was read is read once to see whether its log was restored.
func TestLowHintConfirmsRestoredLog(t *testing.T) {
	f := newConsumer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f.eventSubs.now = time.Now
	f.subscribe(t, "owner", eventSub("all", func(s *model.EventSubscription) { s.Source = model.EventSourceAny }))
	f.emit(t, "vpn.down", "")
	restore := f.snapshot(t)
	f.emit(t, "vpn.up", "")
	f.emit(t, "vpn.up", "")
	f.pull(t)
	epoch := f.log.epoch
	restore()
	f.log.now = time.Now
	var reads atomic.Int32
	f.eventEngine.read = func(ctx context.Context, _ string, q model.EventReadRequest) (model.EventReadResult, error) {
		reads.Add(1)
		return f.log.read(ctx, q, everyEvent)
	}
	stopped := make(chan struct{})
	go func() { f.eventEngine.run(ctx, nil); close(stopped) }()
	defer func() { cancel(); <-stopped }()
	// Nothing else tells that the log has another second event.
	f.emit(t, "vpn.down", "")
	f.eventEngine.hint(eventTestSource, model.EventHint{Epoch: epoch, Seq: 2})
	eventually(t, ctx, func() bool { return f.at(t, "all") == "2" })
	// One read found the log shorter, and the second nothing more.
	if n := reads.Load(); n > 2 {
		t.Fatal("reads", n)
	}
	// Hints that are only wrong cause one read for each backoff period.
	idle := func() bool {
		f.eventEngine.mu.Lock()
		defer f.eventEngine.mu.Unlock()
		return f.eventEngine.sources[eventTestSource] == nil
	}
	eventually(t, ctx, idle)
	f.eventEngine.mu.Lock()
	clear(f.eventEngine.confirms)
	f.eventEngine.mu.Unlock()
	reads.Store(0)
	began := time.Now()
	for time.Since(began) < 2*time.Second {
		f.eventEngine.hint(eventTestSource, model.EventHint{Epoch: epoch, Seq: 1})
		time.Sleep(time.Millisecond)
	}
	f.eventEngine.mu.Lock()
	source, confirm := *f.eventEngine.sources[eventTestSource], f.eventEngine.confirms[eventTestSource]
	f.eventEngine.mu.Unlock()
	if reads.Load() != 1 || f.at(t, "all") != "2" || source.due.Before(began.Add(eventRetryMin)) || confirm.reads != 2 {
		t.Fatal("reads", reads.Load(), f.at(t, "all"), source.due.Sub(began), confirm.reads)
	}
	// What is announced for the first time is still read at once.
	f.emit(t, "vpn.up", "")
	f.eventEngine.hint(eventTestSource, model.EventHint{Epoch: epoch, Seq: 3})
	eventually(t, ctx, func() bool { return f.at(t, "all") == "3" })
}
