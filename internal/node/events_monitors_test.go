package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

// monitorFixture is a node without peers whose probes run only when a test asks.
type monitorFixture struct {
	*Node
	now      time.Time
	readings []monitorReading // Taken in order when set; otherwise probes are real.
}

func newMonitorFixture(t *testing.T) *monitorFixture {
	t.Helper()
	f := &monitorFixture{now: time.Now()}
	f.attach(localNode(t, nil))
	t.Cleanup(f.idle)
	return f
}

// idle waits for the writer of the state file.
func (f *monitorFixture) idle() {
	s := f.eventMonitors
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.write != nil {
		w := s.write
		s.mu.Unlock()
		<-w.done
		s.mu.Lock()
	}
}

func (f *monitorFixture) attach(n *Node) {
	f.Node = n
	n.eventMonitors.now = func() time.Time { return f.now }
	probe := n.monitorRuns.probe
	n.monitorRuns.probe = func(ctx context.Context, p *monitorProbe) monitorReading {
		if len(f.readings) == 0 {
			return probe(ctx, p)
		}
		reading := f.readings[0]
		f.readings = f.readings[1:]
		return reading
	}
}

// restart stops the node without the final save of a clean shutdown.
func (f *monitorFixture) restart(t *testing.T) {
	t.Helper()
	f.idle()
	// Fixture cleanup must not flush this crashed instance over its successor.
	f.eventMonitors.mu.Lock()
	f.eventMonitors.closed = true
	f.eventMonitors.mu.Unlock()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f.attach(openLocalNode(t, f.Config))
}

// tick runs one probe now.
func (f *monitorFixture) tick(t *testing.T, id string) model.EventMonitorState {
	t.Helper()
	f.begin(t, id)()
	f.idle()
	return f.status(t, id)
}

func (f *monitorFixture) begin(t *testing.T, id string) func() {
	t.Helper()
	s := f.eventMonitors
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.records[id]
	if rec == nil || s.probing[id] != nil {
		t.Fatal("no idle monitor", id)
	}
	p := f.monitorRuns.beginLocked(f.ctx, rec, time.Now())
	return func() { f.monitorRuns.tick(p) }
}

// read feeds known states, or an unknown reading for "?".
func (f *monitorFixture) read(t *testing.T, id string, states ...string) model.EventMonitorState {
	t.Helper()
	for i, state := range states {
		reading := monitorReading{state: state}
		if state == "?" {
			reading = unknownReading(errors.New("could not run"))
		} else {
			reading.detail = &i
		}
		f.now = f.now.Add(time.Minute)
		f.readings = []monitorReading{reading}
		f.tick(t, id)
	}
	return f.status(t, id)
}

func (f *monitorFixture) status(t *testing.T, id string) model.EventMonitorState {
	t.Helper()
	return monitorStatus(t, f.Node, id)
}

func monitorStatus(t *testing.T, n *Node, id string) model.EventMonitorState {
	t.Helper()
	for _, entry := range n.eventMonitors.list() {
		if entry.ID == id {
			return entry.Status
		}
	}
	t.Fatal("no monitor", id)
	return model.EventMonitorState{}
}

func (f *monitorFixture) monitor(t *testing.T, owner string, m model.EventMonitor) model.EventMonitor {
	t.Helper()
	stored, err := f.eventMonitors.set(t.Context(), owner, nil, m)
	if err != nil {
		t.Fatal(err)
	}
	f.idle()
	return stored
}

// changes lists the emitted transitions in order.
func (f *monitorFixture) changes(t *testing.T) string {
	t.Helper()
	var changes []string
	for _, event := range retainedEvents(t, f.Node) {
		var data monitorChange
		if err := json.Unmarshal(event.Data, &data); err != nil {
			t.Fatal(err)
		}
		changes = append(changes, data.From+">"+data.To)
	}
	return strings.Join(changes, " ")
}

func retainedEvents(t *testing.T, n *Node) []model.Event {
	t.Helper()
	var result model.EventReadResult
	local(t, t.Context(), n, model.EventsRead, fromStart(n), &result)
	return result.Events
}

func eventMonitorFor(id string, change ...func(*model.EventMonitor)) model.EventMonitor {
	m := model.EventMonitor{ID: id, Type: "vpn.state", State: model.EventStateStdout, Probe: model.EventAction{Capability: "exec.run", Args: json.RawMessage(`{"command":"x"}`)}}
	for _, apply := range change {
		apply(&m)
	}
	return m
}

func TestMonitorEmitsStateChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, from, to string
		stable         int
		readings, want string
	}{
		{name: "baseline", readings: "a a a"},
		{name: "change once", readings: "a b b b", want: "a>b"},
		{name: "back and forth", readings: "a b a b", want: "a>b b>a a>b"},
		{name: "unknown", readings: "? a ? ? a b ? b", want: "a>b"},
		{name: "stable", stable: 3, readings: "a b b a b b c c c c a a a", want: "a>c c>a"},
		{name: "unknown interrupts", stable: 2, readings: "a b ? b"},
		{name: "unknown starts over", stable: 2, readings: "a b ? b ? b b", want: "a>b"},
		{name: "from", from: "b", readings: "a b c b a", want: "b>c b>a"},
		{name: "to", to: "b", readings: "a b c b a", want: "a>b c>b"},
		{name: "both", from: "a", to: "b", readings: "a c b a b", want: "a>b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMonitorFixture(t)
			f.monitor(t, "owner", eventMonitorFor("m", func(m *model.EventMonitor) { m.From, m.To, m.StableCount = tc.from, tc.to, tc.stable }))
			readings := strings.Fields(tc.readings)
			status := f.read(t, "m", readings...)
			if got := f.changes(t); got != tc.want {
				t.Fatalf("events %q, want %q", got, tc.want)
			}
			if status.Probes != uint64(len(readings)) || status.ProbeErrors != uint64(strings.Count(tc.readings, "?")) || status.Emitted != uint64(len(strings.Fields(tc.want))) || !status.LastProbeAt.Equal(f.now) || status.LastError != "" {
				t.Fatalf("%+v", status)
			}
		})
	}
}

func TestMonitorEventContents(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	start := f.now
	f.monitor(t, "owner", eventMonitorFor("m", func(m *model.EventMonitor) { m.StableCount, m.Title = 2, "Office VPN" }))
	if status := f.read(t, "m", "a", "a", "b"); status.State != "a" || !status.Since.Equal(start.Add(time.Minute)) {
		t.Fatalf("%+v", status)
	}
	status := f.read(t, "m", "b")
	events := retainedEvents(t, f.Node)
	if len(events) != 1 || events[0].Type != "vpn.state" || events[0].Origin != "monitor:m" || events[0].Source != f.Identity.ID || events[0].Hops != 0 {
		t.Fatalf("%+v", events)
	}
	want := model.JSON(map[string]any{"monitor": "m", "title": "Office VPN", "from": "a", "to": "b", "since": start.Add(time.Minute).UTC().Round(0), "detail": 0})
	if !model.SameJSON(events[0].Data, want) {
		t.Fatalf("%s, want %s", events[0].Data, want)
	}
	// The new state began when it was first seen, not when it was confirmed.
	if status.State != "b" || !status.Since.Equal(start.Add(3*time.Minute)) {
		t.Fatalf("%+v", status)
	}
}

// An observed state and a half-confirmed change survive a stop without warning,
// and a change during the downtime is found by the first probe after it.
func TestMonitorSurvivesRestart(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	f.monitor(t, "owner", eventMonitorFor("m", func(m *model.EventMonitor) { m.StableCount = 3 }))
	f.monitor(t, "owner", eventMonitorFor("down"))
	f.read(t, "down", "a")
	before := f.read(t, "m", "a", "b", "b")
	f.restart(t)
	if after := f.status(t, "m"); string(model.JSON(after)) != string(model.JSON(before)) {
		t.Fatalf("changed across restart\n%+v\n%+v", before, after)
	}
	if f.read(t, "m", "b"); f.changes(t) != "a>b" {
		t.Fatal("candidate count was lost", f.changes(t))
	}
	if f.read(t, "down", "c"); f.changes(t) != "a>b a>c" {
		t.Fatal("change while stopped was missed", f.changes(t))
	}
	f.restart(t)
	if status := f.read(t, "down", "c"); status.Emitted != 1 || f.changes(t) != "a>b a>c" {
		t.Fatalf("repeated %+v %s", status, f.changes(t))
	}
}

// crash lets the node stop at a chosen point of announcing a change: the state
// file keeps what it held there.
func (f *monitorFixture) crash(t *testing.T, lost func() bool) {
	t.Helper()
	write := f.eventMonitors.writeFile
	f.eventMonitors.writeFile = func(path string, value any) error {
		if lost() {
			return errors.New("the node has stopped")
		}
		return write(path, value)
	}
}

// Wherever the node stops while it announces a change, that change is announced
// once, as it was observed, and what happened since is the next one.
func TestMonitorChangeSurvivesCrash(t *testing.T) {
	t.Parallel()
	code := func(state string, detail int) monitorReading { return monitorReading{state: state, detail: &detail} }
	for _, stored := range []bool{true, false} {
		for name, tc := range map[string]struct {
			next monitorReading
			want string
		}{
			"same":          {code("fail", 503), "ok>fail:503"},
			"other detail":  {code("fail", 502), "ok>fail:503"},
			"recovered":     {code("ok", 200), "ok>fail:503 fail>ok:200"},
			"cannot tell":   {unknownReading(errors.New("x")), "ok>fail:503"},
			"another state": {code("gone", 404), "ok>fail:503 fail>gone:404"},
		} {
			t.Run(fmt.Sprintf("%s/stored=%v", name, stored), func(t *testing.T) {
				f := newMonitorFixture(t)
				f.monitor(t, "owner", eventMonitorFor("m"))
				tick := func(reading monitorReading) model.EventMonitorState {
					f.now = f.now.Add(time.Minute)
					f.readings = []monitorReading{reading}
					return f.tick(t, "m")
				}
				tick(code("ok", 200))
				began := f.now.Add(time.Minute)
				if stored {
					f.crash(t, func() bool { _, head := f.eventPosition(); return head != 0 })
				} else {
					f.events.appendFile = func(string, []byte) error { return errors.New("the node has stopped") }
				}
				tick(code("fail", 503))
				first := retainedEvents(t, f.Node)
				if len(first) == 1 != stored {
					t.Fatal(first)
				}
				f.restart(t)
				status := tick(tc.next)
				var got []string
				events := retainedEvents(t, f.Node)
				for _, event := range events {
					var data monitorChange
					if err := json.Unmarshal(event.Data, &data); err != nil {
						t.Fatal(err)
					}
					got = append(got, fmt.Sprintf("%s>%s:%d", data.From, data.To, *data.Detail))
				}
				if strings.Join(got, " ") != tc.want || status.Emitted != uint64(len(got)) || f.eventMonitors.records["m"].state.Pending != nil {
					t.Fatalf("%s %+v", got, status)
				}
				if stored && events[0].ID != first[0].ID {
					t.Fatal("another event took its place")
				}
				if status.State == "fail" && !status.Since.Equal(began) {
					t.Fatal("new state began at", status.Since, began)
				}
			})
		}
	}
}

// Announcing a change that is left over needs the same admission as a probe.
func TestMonitorPendingChangeNeedsAdmission(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	vault := &fakeFleetVault{key: "key-1", owner: "owner-1", enforced: true, allowances: [][]string{{f.Identity.ID}}}
	vault.install(f.Node)
	if _, err := f.eventMonitors.set(t.Context(), "owner", &standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"}, eventMonitorFor("m")); err != nil {
		t.Fatal(err)
	}
	f.idle()
	f.read(t, "m", "a")
	appendFile := f.events.appendFile
	f.events.appendFile = func(string, []byte) error { return errors.New("disk full") }
	f.read(t, "m", "b")
	f.events.appendFile = appendFile
	refused := func(message string) {
		t.Helper()
		if status := f.read(t, "m", "b"); status.State != "a" || !strings.Contains(status.LastError, message) || f.changes(t) != "" || f.eventMonitors.records["m"].state.Pending == nil {
			t.Fatalf("%s: %+v %s", message, status, f.changes(t))
		}
	}
	if !f.pauseForUpdate() {
		t.Fatal("not idle")
	}
	refused("not accepting work")
	f.resumeAfterUpdate()
	f.lease = &model.Lease{ID: "lease", Owner: "other", Expires: time.Now().Add(time.Hour)}
	refused("node is leased")
	f.lease = nil
	f.eventMonitors.records["m"].lock.age(standingFresh, standingFresh)
	vault.set(func(v *fakeFleetVault) { v.denyStable = true })
	refused("fleet vault policy")
	vault.set(func(v *fakeFleetVault) { v.denyStable, v.fail = false, errors.New("unreachable") })
	refused("unreachable")
	vault.set(func(v *fakeFleetVault) { v.fail = nil })
	if status := f.read(t, "m", "b"); status.State != "b" || f.changes(t) != "a>b" {
		t.Fatalf("%+v %s", status, f.changes(t))
	}
	// One that waits for the log when a lease is acquired gives way as well.
	f.events.writing <- struct{}{}
	f.readings = []monitorReading{{state: "c"}}
	tick, done := f.begin(t, "m"), make(chan struct{})
	go func() { tick(); close(done) }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	eventually(t, ctx, func() bool {
		f.eventMonitors.mu.Lock()
		defer f.eventMonitors.mu.Unlock()
		return f.eventMonitors.records["m"].state.Pending != nil
	})
	var lease model.Lease
	local(t, ctx, f.Node, "leases.acquire", map[string]any{}, &lease)
	<-f.events.writing
	<-done
	f.idle()
	if status := f.read(t, "m", "c"); status.State != "b" || !strings.Contains(status.LastError, "node is leased") || f.changes(t) != "a>b" {
		t.Fatalf("announced during a lease %+v %s", status, f.changes(t))
	}
	local(t, ctx, f.Node, "leases.release", map[string]any{"id": lease.ID}, nil)
	if status := f.read(t, "m", "c"); status.State != "c" || f.changes(t) != "a>b b>c" {
		t.Fatalf("%+v %s", status, f.changes(t))
	}
}

// Equal changes are different events, also after the state had to be discarded
// and even if the clock repeats itself.
func TestMonitorChangesHaveTheirOwnEvents(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	f.monitor(t, "owner", eventMonitorFor("m"))
	start := f.now
	repeat := func(states ...string) {
		t.Helper()
		f.now = start
		f.read(t, "m", states...)
	}
	repeat("a", "b")
	repeat("a")
	repeat("b")
	if f.changes(t) != "a>b b>a a>b" {
		t.Fatal(f.changes(t))
	}
	if err := os.Remove(f.eventMonitors.statePath); err != nil {
		t.Fatal(err)
	}
	f.restart(t)
	if repeat("a", "b"); f.changes(t) != "a>b b>a a>b a>b" {
		t.Fatal(f.changes(t))
	}
}

// A change that a replaced definition announced differently is settled by the
// log, and otherwise left for the present definition to observe.
func TestMonitorReplacedWithPendingChange(t *testing.T) {
	t.Parallel()
	for _, stored := range []bool{true, false} {
		f := newMonitorFixture(t)
		f.monitor(t, "owner", eventMonitorFor("m"))
		f.read(t, "m", "a")
		if stored {
			f.crash(t, func() bool { _, head := f.eventPosition(); return head != 0 })
		} else {
			f.events.appendFile = func(string, []byte) error { return errors.New("disk full") }
		}
		f.read(t, "m", "b")
		f.restart(t)
		f.monitor(t, "owner", eventMonitorFor("m", func(m *model.EventMonitor) { m.Type = "vpn.other" }))
		status := f.read(t, "m", "b")
		events := retainedEvents(t, f.Node)
		want := "vpn.other"
		if stored {
			want = "vpn.state"
		}
		if len(events) != 1 || events[0].Type != want || status.State != "b" || status.Emitted != 1 || status.LastError != "" {
			t.Fatalf("stored=%v %+v %+v", stored, events, status)
		}
	}
}

// A change found just before its monitor ends is not announced afterwards.
func TestMonitorDoesNotAnnounceAfterItsEnd(t *testing.T) {
	t.Parallel()
	t.Run("expired while waiting for the log", func(t *testing.T) {
		f := newMonitorFixture(t)
		f.eventMonitors.now = time.Now
		expires := time.Now().Add(500 * time.Millisecond)
		f.monitor(t, "owner", eventMonitorFor("m", func(m *model.EventMonitor) { m.Expires = &expires }))
		f.read(t, "m", "a")
		f.events.writing <- struct{}{}
		f.readings = []monitorReading{{state: "b"}}
		f.tick(t, "m") // Ends with the deadline, not with the writer.
		if time.Now().Before(expires) {
			t.Fatal("did not wait")
		}
		<-f.events.writing
		if status := f.status(t, "m"); status.State != "a" || status.Emitted != 0 || f.changes(t) != "" {
			t.Fatalf("%+v %s", status, f.changes(t))
		}
	})
	for name, end := range map[string]func(*monitorFixture){
		"expired": func(f *monitorFixture) { f.now = f.now.Add(time.Hour) },
		"paused":  func(f *monitorFixture) { _, _ = f.eventMonitors.pause(t.Context(), "m") },
		"removed": func(f *monitorFixture) { _, _ = f.eventMonitors.remove(t.Context(), "m") },
		"replaced": func(f *monitorFixture) {
			_, _ = f.eventMonitors.set(context.Background(), "owner", nil, eventMonitorFor("m"))
		},
	} {
		t.Run(name+" before the write", func(t *testing.T) {
			f := newMonitorFixture(t)
			expires := f.now.Add(time.Hour)
			f.monitor(t, "owner", eventMonitorFor("m", func(m *model.EventMonitor) { m.Expires = &expires }))
			f.read(t, "m", "a")
			// The log rewrites itself after it has accepted the event and before
			// it appends it.
			f.events.dirty = true
			write := f.events.writeFile
			f.events.writeFile = func(path string, data []byte, mode os.FileMode) error { end(f); return write(path, data, mode) }
			f.readings = []monitorReading{{state: "b"}}
			f.begin(t, "m")()
			if f.changes(t) != "" {
				t.Fatal("announced", f.changes(t))
			}
			if name == "replaced" {
				// The present definition announces it.
				if status := f.read(t, "m", "b"); status.State != "b" || f.changes(t) != "a>b" {
					t.Fatalf("%+v %s", status, f.changes(t))
				}
			}
		})
	}
}

func TestMonitorEmissionFailures(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	f.monitor(t, "owner", eventMonitorFor("m"))
	f.read(t, "m", "a")
	f.events.mu.Lock()
	f.events.tokens, f.events.refilled = 0, f.events.now().Add(time.Hour)
	f.events.mu.Unlock()
	// Over the rate limit the change is lost, and stays on record.
	if status := f.read(t, "m", "b", "b"); status.State != "b" || status.Emitted != 0 || !strings.Contains(status.LastError, "too quickly") || status.ProbeErrors != 0 {
		t.Fatalf("%+v", status)
	}
	f.events.mu.Lock()
	f.events.tokens = eventBurst
	f.events.mu.Unlock()
	// A log that cannot be written keeps the change. It comes before any other
	// reading.
	appendFile := f.events.appendFile
	writeFile := f.events.writeFile
	f.events.appendFile = func(string, []byte) error { return errors.New("disk full") }
	f.events.writeFile = func(string, []byte, os.FileMode) error { return errors.New("disk full") }
	if status := f.read(t, "m", "c"); status.State != "b" || status.Emitted != 0 || !strings.Contains(status.LastError, "disk full") {
		t.Fatalf("%+v", status)
	}
	f.events.appendFile, f.events.writeFile = appendFile, writeFile
	if status := f.read(t, "m", "c"); status.State != "c" || status.Emitted != 1 || status.LastError != "" || f.changes(t) != "b>c" {
		t.Fatalf("%+v %s", status, f.changes(t))
	}
	// A stopping node leaves the change for its next run.
	f.readings = []monitorReading{{state: "d"}}
	tick := f.begin(t, "m")
	probe := f.monitorRuns.probe
	f.monitorRuns.probe = func(ctx context.Context, p *monitorProbe) monitorReading {
		defer f.cancel()
		return probe(ctx, p)
	}
	tick()
	if status := f.status(t, "m"); status.State != "c" || status.Emitted != 1 {
		t.Fatalf("%+v", status)
	}
	f.restart(t)
	if f.read(t, "m", "d"); f.changes(t) != "b>c c>d" {
		t.Fatal(f.changes(t))
	}
}

func TestLocalNodeCleanupFlushesMonitorCounters(t *testing.T) {
	data := t.TempDir()
	var statePath string
	t.Run("local node", func(t *testing.T) {
		f := &monitorFixture{now: time.Now()}
		f.attach(localNode(t, func(cfg *Config) { cfg.DataDir = data }))
		statePath = f.eventMonitors.statePath
		f.monitor(t, "owner", eventMonitorFor("m"))
		f.read(t, "m", "up", "up") // The second probe only changes counters.
	})
	states, err := readMonitorStates(statePath)
	if err != nil || states["m"].Probes != 2 {
		t.Fatalf("monitor state after fixture cleanup: probes=%d, err=%v", states["m"].Probes, err)
	}
}

// Counters alone do not cause a write for every probe.
func TestMonitorStateWrites(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	f.monitor(t, "owner", eventMonitorFor("m"))
	writes := 0
	fail := false
	f.eventMonitors.writeFile = func(path string, value any) error {
		if path != f.eventMonitors.statePath {
			t.Error("definitions were written")
		}
		writes++
		if fail {
			return errors.New("disk full")
		}
		return store.Write(path, value)
	}
	expect := func(want int, states ...string) {
		t.Helper()
		if f.read(t, "m", states...); writes != want {
			t.Fatal(states, "writes", writes, "want", want)
		}
	}
	expect(1, "a", "a", "a")
	expect(2, "?", "?", "?")
	expect(3, "a", "a")
	// A change is stored before its event and once more when that is settled.
	expect(5, "b", "b")
	// Without the first write there is no event, and nothing is probed past it.
	fail = true
	probes := f.status(t, "m").Probes
	if status := f.read(t, "m", "c", "a", "a"); status.State != "b" || status.Probes != probes+1 || !strings.Contains(status.LastError, "disk full") || f.changes(t) != "a>b" {
		t.Fatalf("%+v %s", status, f.changes(t))
	}
	fail = false
	if status := f.read(t, "m", "a"); status.State != "a" || status.LastError != "" || status.Emitted != 3 || f.changes(t) != "a>b b>c c>a" {
		t.Fatalf("%+v %s", status, f.changes(t))
	}
	f.read(t, "m", "a")
	writes = 0
	for range 2 {
		if err := f.eventMonitors.save(t.Context(), true); err != nil || writes != 1 {
			t.Fatal("writes", writes, err)
		}
	}
	if again := openEventMonitors(filepath.Dir(f.eventMonitors.path), f.Identity.ID); string(model.JSON(again.list())) != string(model.JSON(f.eventMonitors.list())) {
		t.Fatal("file does not hold the observed state")
	}
}

func TestMonitorOwnershipAndReplacement(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	s := f.eventMonitors
	ctx := t.Context()
	created := f.monitor(t, "owner", eventMonitorFor("m", func(m *model.EventMonitor) { m.Owner = "forged" }))
	if created.Owner != "owner" || !created.Created.Equal(f.now) || created.IntervalSeconds != 60 || created.Probe.TimeoutSeconds != 30 || created.StableCount != 1 {
		t.Fatalf("%+v", created)
	}
	f.read(t, "m", "a")
	version := s.records["m"].version
	if again := f.monitor(t, "owner", eventMonitorFor("m")); !model.SameJSON(model.JSON(created), model.JSON(again)) || s.records["m"].version != version {
		t.Fatal("identical definition changed", again)
	}
	// How often and what it announces can change without a new baseline.
	if replaced := f.monitor(t, "owner", eventMonitorFor("m", func(m *model.EventMonitor) { m.Type, m.IntervalSeconds, m.Probe.TimeoutSeconds = "vpn.other", 10, 5 })); !replaced.Created.Equal(created.Created) || f.status(t, "m").State != "a" {
		t.Fatal("replacement lost its state", replaced)
	}
	f.read(t, "m", "b")
	if events := retainedEvents(t, f.Node); len(events) != 1 || events[0].Type != "vpn.other" {
		t.Fatalf("%+v", events)
	}
	// States of another probe, or derived in another way, are not comparable.
	for _, change := range []func(*model.EventMonitor){
		func(m *model.EventMonitor) { m.Probe.Args = json.RawMessage(`{"command":"y"}`) },
		func(m *model.EventMonitor) { m.State = model.EventStateExit },
		func(m *model.EventMonitor) {
			m.State, m.Probe = "", model.EventAction{Capability: "http.request", Args: json.RawMessage(`{"url":"http://x"}`)}
		},
	} {
		if f.monitor(t, "owner", eventMonitorFor("m", change)); f.status(t, "m") != (model.EventMonitorState{}) {
			t.Fatalf("%+v", f.status(t, "m"))
		}
		f.restart(t)
		s = f.eventMonitors
		if f.status(t, "m") != (model.EventMonitorState{}) {
			t.Fatal("old state came back")
		}
		f.read(t, "m", "ok", "fail")
	}
	if len(retainedEvents(t, f.Node)) != 4 {
		t.Fatal(f.changes(t))
	}
	for name, err := range map[string]error{
		"event_monitor_owned":     func() error { _, err := s.set(ctx, "other", nil, eventMonitorFor("m")); return err }(),
		"event_monitor_not_found": func() error { _, err := s.resume(ctx, "owner", "absent"); return err }(),
	} {
		if rpcCode(err) != name {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Anyone authorized can pause; the owner or the local API resumes. A change
	// during the pause is announced afterwards.
	state := f.status(t, "m").State
	for _, owner := range []string{"owner", f.Identity.ID} {
		if m, err := s.pause(t.Context(), "m"); err != nil || !m.Disabled {
			t.Fatal(m, err)
		}
		if _, err := s.resume(ctx, "other", "m"); rpcCode(err) != "event_monitor_owned" {
			t.Fatal(err)
		}
		if again := openEventMonitors(filepath.Dir(s.path), s.self); !again.records["m"].Disabled || again.records["m"].state.State != state {
			t.Fatal("pause is not durable")
		}
		if m, err := s.resume(ctx, owner, "m"); err != nil || m.Disabled {
			t.Fatal(m, err)
		}
	}
	if f.read(t, "m", "ok"); !strings.HasSuffix(f.changes(t), state+">ok") {
		t.Fatal(f.changes(t))
	}
	// Removal drops the state, and repeating it is harmless.
	for _, want := range []bool{true, false} {
		if removed, err := s.remove(t.Context(), "m"); err != nil || removed != want {
			t.Fatal(removed, err)
		}
	}
	f.monitor(t, "other", eventMonitorFor("m"))
	f.restart(t)
	if f.status(t, "m") != (model.EventMonitorState{}) {
		t.Fatal("inherited state")
	}
}

func TestMonitorLimits(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	s := f.eventMonitors
	set := func(change ...func(*model.EventMonitor)) error {
		_, err := s.set(t.Context(), "owner", nil, eventMonitorFor("x", change...))
		return err
	}
	for name, change := range map[string]func(*model.EventMonitor){
		"short interval":    func(m *model.EventMonitor) { m.IntervalSeconds = 9 },
		"long interval":     func(m *model.EventMonitor) { m.IntervalSeconds = 86401 },
		"long timeout":      func(m *model.EventMonitor) { m.IntervalSeconds, m.Probe.TimeoutSeconds = 3600, 301 },
		"timeout over":      func(m *model.EventMonitor) { m.IntervalSeconds, m.Probe.TimeoutSeconds = 10, 11 },
		"negative timeout":  func(m *model.EventMonitor) { m.Probe.TimeoutSeconds = -1 },
		"stable":            func(m *model.EventMonitor) { m.StableCount = 11 },
		"id":                func(m *model.EventMonitor) { m.ID = strings.Repeat("a", 49) },
		"reserved type":     func(m *model.EventMonitor) { m.Type = "control.x" },
		"capability":        func(m *model.EventMonitor) { m.Probe.Capability, m.State = "files.read", "" },
		"mode":              func(m *model.EventMonitor) { m.State = model.EventStateStatus },
		"no command":        func(m *model.EventMonitor) { m.Probe.Args = nil },
		"malformed command": func(m *model.EventMonitor) { m.Probe.Args = json.RawMessage(`{"command":1}`) },
		"no url": func(m *model.EventMonitor) {
			m.State, m.Probe = "", model.EventAction{Capability: "http.request", Args: json.RawMessage(`{"command":"x"}`)}
		},
		"never observed": func(m *model.EventMonitor) { m.State, m.To = model.EventStateExit, "down" },
		"expired":        func(m *model.EventMonitor) { m.Expires = &f.now },
		"unwritable expiry": func(m *model.EventMonitor) {
			late := time.Date(9999, 12, 31, 23, 59, 59, 0, time.FixedZone("", -3600))
			m.Expires = &late
		},
		"port": func(m *model.EventMonitor) {
			m.State, m.Probe = "", model.EventAction{Capability: "http.request", Args: json.RawMessage(`{"url":"http://x:65536/"}`)}
		},
	} {
		if set(change) == nil {
			t.Error("accepted", name)
		}
	}
	if len(s.list()) != 0 {
		t.Fatal("stored refused monitor", s.list())
	}
	expires := f.now.Add(time.Minute)
	for i := range model.MaxEventMonitors {
		m := eventMonitorFor(fmt.Sprint("n-", i))
		if i == 0 {
			m.Expires = &expires
		}
		f.monitor(t, "owner", m)
	}
	if err := set(); rpcCode(err) != "event_monitor_limit" {
		t.Fatal(err)
	}
	f.now = expires
	if len(s.list()) != model.MaxEventMonitors {
		t.Fatal("expired monitor vanished")
	}
	if _, err := s.resume(t.Context(), "owner", "n-0"); err == nil {
		t.Fatal("resumed an expired monitor")
	}
	// Its place is taken only when another monitor needs it.
	f.monitor(t, "owner", eventMonitorFor("n-1", func(m *model.EventMonitor) { m.StableCount = 2 }))
	if s.records["n-0"] == nil {
		t.Fatal("expired monitor was dropped by a replacement")
	}
	if err := set(); err != nil || s.records["n-0"] != nil {
		t.Fatal(err)
	}
	large := json.RawMessage(`{"command":"` + strings.Repeat("<", model.MaxEventActionArgsBytes-100) + `"}`)
	var err error
	for i := 1; err == nil && i < model.MaxEventMonitors; i++ {
		_, err = s.set(t.Context(), "owner", nil, eventMonitorFor(fmt.Sprint("n-", i), func(m *model.EventMonitor) { m.Probe.Args = large }))
	}
	if rpcCode(err) != "event_monitor_limit" {
		t.Fatal("definitions are not bounded together", err)
	}
	if again := openEventMonitors(filepath.Dir(s.path), s.self); string(model.JSON(again.definitionsLocked())) != string(model.JSON(s.definitionsLocked())) {
		t.Fatal("file does not hold the definitions in effect")
	}
}

// Whoever changes a monitor while its event is being appended waits for that.
// What is in the log afterwards stays so.
func TestMonitorChangeWaitsForAppend(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*eventMonitors) error{
		"pause":  func(s *eventMonitors) error { _, err := s.pause(t.Context(), "m"); return err },
		"remove": func(s *eventMonitors) error { _, err := s.remove(t.Context(), "m"); return err },
		"replace": func(s *eventMonitors) error {
			_, err := s.set(context.Background(), "owner", nil, eventMonitorFor("m", func(m *model.EventMonitor) { m.Type = "vpn.other" }))
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMonitorFixture(t)
			f.monitor(t, "owner", eventMonitorFor("m"))
			f.read(t, "m", "a")
			appendFile := f.events.appendFile
			entered, release := make(chan struct{}), make(chan struct{})
			f.events.appendFile = func(path string, data []byte) error { close(entered); <-release; return appendFile(path, data) }
			f.readings = []monitorReading{{state: "b"}}
			tick, ticked, changed := f.begin(t, "m"), make(chan struct{}), make(chan error, 1)
			go func() { tick(); close(ticked) }()
			<-entered
			go func() { changed <- change(f.eventMonitors) }()
			select {
			case err := <-changed:
				t.Fatal("returned during the append", err)
			case <-time.After(200 * time.Millisecond):
			}
			close(release)
			if err := <-changed; err != nil || f.changes(t) != "a>b" {
				t.Fatal(f.changes(t), err)
			}
			<-ticked
			f.idle()
			if name != "remove" {
				if status := f.status(t, "m"); status.State != "b" || status.Emitted != 1 {
					t.Fatalf("stored event was not settled %+v", status)
				}
			}
		})
	}
}

// An expired ID can be taken by another owner, who waits for an event that the
// old monitor is still adding.
func TestReclaimedMonitorWaitsForAppend(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	s := f.eventMonitors
	var mu sync.Mutex
	now := f.now
	s.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	expires := now.Add(time.Hour).UTC()
	f.monitor(t, "owner", eventMonitorFor("m", func(m *model.EventMonitor) { m.Expires = &expires }))
	f.readings = []monitorReading{{state: "a"}}
	f.tick(t, "m")
	appendFile := f.events.appendFile
	entered, release := make(chan struct{}), make(chan struct{})
	f.events.appendFile = func(path string, data []byte) error { close(entered); <-release; return appendFile(path, data) }
	f.readings = []monitorReading{{state: "b"}}
	tick, ticked := f.begin(t, "m"), make(chan struct{})
	go func() { tick(); close(ticked) }()
	<-entered
	mu.Lock()
	now = expires
	mu.Unlock()
	claimed := make(chan uint64, 1)
	go func() {
		if _, err := s.set(context.Background(), "other", nil, eventMonitorFor("m")); err != nil {
			t.Error(err)
		}
		_, head := f.events.position()
		claimed <- head
	}()
	select {
	case <-claimed:
		t.Fatal("claimed during the append")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if head := <-claimed; head != 1 {
		t.Fatal("event of the expired monitor appeared later", head)
	}
	<-ticked
	f.idle()
	if status := f.status(t, "m"); status.State != "" || status.Emitted != 0 || len(s.committing) != 0 {
		t.Fatalf("%+v", status)
	}
}

// A pause says if the monitor is gone by the time it answers, and a replacement being
// written does not undo it.
func TestMonitorPauseDuringOtherChanges(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	s := f.eventMonitors
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f.monitor(t, "owner", eventMonitorFor("m"))
	halted := func() bool { return halting(&s.standingSet)("m") }
	pause := func() <-chan error {
		done := make(chan error, 1)
		go func() {
			m, err := s.pause(t.Context(), "m")
			if err == nil && (m.ID != "m" || !m.Disabled) {
				err = fmt.Errorf("%+v", m)
			}
			done <- err
		}()
		eventually(t, ctx, halted)
		return done
	}
	s.writing <- struct{}{}
	paused := pause()
	s.mu.Lock()
	s.dropLocked(s.records["m"]) // As a removal that got the writer first.
	s.mu.Unlock()
	s.unlock()
	var gone *model.RPCError
	if err := <-paused; !errors.As(err, &gone) || gone.Code != "event_monitor_not_found" || gone.Outcome != "unknown" {
		t.Fatal(err)
	}
	if _, err := s.pause(t.Context(), "m"); rpcCode(err) != "event_monitor_not_found" {
		t.Fatal(err)
	}

	f.monitor(t, "owner", eventMonitorFor("m"))
	rename := s.rename
	entered, release := make(chan struct{}, 2), make(chan struct{})
	s.rename = func(from, to string) error { entered <- struct{}{}; <-release; return rename(from, to) }
	replaced := make(chan error, 1)
	go func() {
		_, err := s.set(ctx, "owner", nil, eventMonitorFor("m", func(m *model.EventMonitor) { m.IntervalSeconds = 10 }))
		replaced <- err
	}()
	<-entered
	paused = pause()
	release <- struct{}{}
	if err := <-replaced; rpcCode(err) != model.EventSuperseded {
		t.Fatal(err)
	}
	<-entered // The pause is not stored yet.
	s.mu.Lock()
	current := s.records["m"].EventMonitor
	s.mu.Unlock()
	if !current.Disabled || current.IntervalSeconds != 10 {
		t.Fatalf("replacement undid the pause: %+v", current)
	}
	release <- struct{}{}
	if err := <-paused; err != nil {
		t.Fatal(err)
	}
	if again := openEventMonitors(filepath.Dir(s.path), s.self); !again.records["m"].Disabled || again.records["m"].IntervalSeconds != 10 {
		t.Fatal("pause is not stored")
	}
}

var createdField = regexp.MustCompile(`"created":"[^"]*"`)

// A restored state that its monitor cannot have observed is discarded, so the
// next reading is a baseline and not a change.
func TestDamagedMonitorState(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	web := model.EventMonitor{ID: "web", Type: "web.state", Probe: model.EventAction{Capability: "http.request", Args: json.RawMessage(`{"url":"http://x"}`)}, StableCount: 3}
	f.monitor(t, "owner", web)
	f.monitor(t, "owner", eventMonitorFor("other"))
	f.read(t, "other", "a", "b")
	f.read(t, "web", "ok", "fail", "fail")
	valid := f.eventMonitors.records["web"].state
	instance, since := valid.Instance, valid.Since
	pending := func(change func(*pendingMonitorChange)) func(*storedMonitorState) {
		return func(s *storedMonitorState) {
			s.forget()
			s.Occurrence, s.Pending = 1, &pendingMonitorChange{Type: "web.state", Since: since, Change: monitorChange{Monitor: "web", From: "ok", To: "fail", Since: since}}
			change(s.Pending)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*storedMonitorState)
		kept   bool
	}{
		{name: "unchanged", change: func(*storedMonitorState) {}, kept: true},
		{name: "pending", change: pending(func(*pendingMonitorChange) {}), kept: true},
		{name: "no baseline", change: func(s *storedMonitorState) { s.Baseline = "" }},
		{name: "no since", change: func(s *storedMonitorState) { s.Since = time.Time{} }},
		{name: "late since", change: func(s *storedMonitorState) {
			s.Since = time.Date(9999, 12, 31, 23, 59, 59, 0, time.FixedZone("", -3600))
		}},
		{name: "late probe", change: func(s *storedMonitorState) {
			s.LastProbeAt = time.Date(9999, 12, 31, 23, 59, 59, 0, time.FixedZone("", -3600))
		}},
		{name: "foreign state", change: func(s *storedMonitorState) { s.State = "up" }},
		{name: "foreign candidate", change: func(s *storedMonitorState) { s.Candidate = "down" }},
		{name: "no state", change: func(s *storedMonitorState) { s.State = "" }},
		{name: "since without state", change: func(s *storedMonitorState) { s.State = ""; s.forget() }},
		{name: "candidate is state", change: func(s *storedMonitorState) { s.Candidate = "ok" }},
		{name: "candidate without since", change: func(s *storedMonitorState) { s.CandidateSince = time.Time{} }},
		{name: "candidate without count", change: func(s *storedMonitorState) { s.Count = 0 }},
		{name: "count", change: func(s *storedMonitorState) { s.Count = 11 }},
		{name: "count without candidate", change: func(s *storedMonitorState) { s.Candidate = "" }},
		{name: "long error", change: func(s *storedMonitorState) { s.LastError = strings.Repeat("x", maxEventErrorBytes+1) }},
		{name: "pending and candidate", change: func(s *storedMonitorState) {
			kept := *s
			pending(func(*pendingMonitorChange) {})(s)
			s.Candidate, s.CandidateSince, s.Count = kept.Candidate, kept.CandidateSince, kept.Count
		}},
		{name: "pending without number", change: func(s *storedMonitorState) { pending(func(*pendingMonitorChange) {})(s); s.Occurrence = 0 }},
		{name: "pending type", change: pending(func(p *pendingMonitorChange) { p.Type = "control.x" })},
		{name: "pending monitor", change: pending(func(p *pendingMonitorChange) { p.Change.Monitor = "other" })},
		{name: "pending from", change: pending(func(p *pendingMonitorChange) { p.Change.From = "fail" })},
		{name: "pending to", change: pending(func(p *pendingMonitorChange) { p.Change.To = "down" })},
		{name: "pending nowhere", change: pending(func(p *pendingMonitorChange) { p.Change.To = "ok" })},
		{name: "pending since", change: pending(func(p *pendingMonitorChange) { p.Since = time.Time{} })},
		{name: "pending old since", change: pending(func(p *pendingMonitorChange) { p.Change.Since = since.Add(1) })},
	} {
		state := valid
		tc.change(&state)
		states := map[string]any{"other": f.eventMonitors.records["other"].state, "web": state}
		data, err := json.Marshal(states)
		if err != nil { // The time cannot be written the usual way.
			state.Since, state.LastProbeAt = since, since
			field := map[string]string{"late since": "since", "late probe": "lastProbeAt"}[tc.name]
			states["web"] = state
			data = regexp.MustCompile(`"`+field+`":"[^"]*"`).ReplaceAll(model.JSON(states), []byte(`"`+field+`":"9999-12-31T23:59:59-01:00"`))
		}
		if err := store.Bytes(f.eventMonitors.statePath, data, 0600); err != nil {
			t.Fatal(err)
		}
		again := openEventMonitors(filepath.Dir(f.eventMonitors.path), f.Identity.ID)
		got := again.records["web"].state
		if kept := got.State != ""; kept != tc.kept || got.Instance != instance || !kept && (got.Baseline == "" || got.Baseline == valid.Baseline) {
			t.Errorf("%s: %+v", tc.name, got)
		}
		if tc.name != "late since" && tc.name != "late probe" && again.records["other"].state.State != "b" {
			t.Error(tc.name, "discarded another monitor's state")
		}
	}
}

func TestUnreadableEventMonitors(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	f.monitor(t, "owner", eventMonitorFor("m"))
	f.read(t, "m", "a")
	valid, err := os.ReadFile(f.eventMonitors.path)
	if err != nil {
		t.Fatal(err)
	}
	// Without its state a monitor starts from a new baseline.
	for _, content := range []string{"{", "null", "", `{"m":{"unknown":1}}`} {
		if err := store.Bytes(f.eventMonitors.statePath, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		f.restart(t)
		if f.status(t, "m") != (model.EventMonitorState{}) {
			t.Error("loaded damaged state:", content)
		}
		if kept, err := os.ReadFile(f.eventMonitors.statePath + ".corrupt"); err != nil || string(kept) != content {
			t.Error("damaged state was not kept:", content, err)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "monitors.json")
	for name, content := range map[string]string{
		"syntax":     "{",
		"null":       "null",
		"empty":      "",
		"unknown":    strings.Replace(string(valid), `"owner"`, `"extra":1,"owner"`, 1),
		"unowned":    strings.Replace(string(valid), `"owner":"owner"`, `"owner":""`, 1),
		"capability": strings.Replace(string(valid), "exec.run", "peers.call", 1),
		"expiry":     strings.Replace(string(valid), `"owner":"owner"`, `"owner":"owner","expires":"9999-12-31T23:59:59-01:00"`, 1),
		"created":    string(createdField.ReplaceAll(valid, []byte(`"created":"9999-12-31T23:59:59-01:00"`))),
		"command":    strings.Replace(string(valid), `"command":"x"`, `"command":""`, 1),
		"twice":      "[" + strings.Trim(string(valid), "[]") + "," + strings.Trim(string(valid), "[]") + "]",
	} {
		if err := store.Bytes(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if s := openEventMonitors(dir, f.Identity.ID); len(s.list()) != 0 {
			t.Error("loaded damaged definitions:", name)
		}
		if kept, err := os.ReadFile(path + ".corrupt"); err != nil || string(kept) != content {
			t.Error("damaged definitions were not kept:", name, err)
		}
	}
}
