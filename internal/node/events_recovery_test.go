package node

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// A rule is tried once in each pull. The clock of a machine can stand still between
// two of them, so it cannot decide which one a rule was tried in.
func TestEachPullTriesWaitingRule(t *testing.T) {
	t.Parallel()
	f := newConsumer(t)
	f.subscribe(t, "owner", eventSub("vpn"))
	f.emit(t, "vpn.down", "")
	defer f.holdTasks(t)()
	f.pull(t)
	f.eventSubs.mu.Lock()
	tried := f.eventSubs.records["vpn"].state.Sources[eventTestSource].retry.pull
	f.eventSubs.mu.Unlock()
	if tried == nil {
		t.Fatal("test needs a rule that waits")
	}
	for name, tc := range map[string]struct {
		progress *pullProgress
		readers  int
	}{"same": {tried, 0}, "next": {&pullProgress{forced: true}, 1}} {
		if page := f.eventSubs.page(eventTestSource, tc.progress, true); len(page.readers) != tc.readers {
			t.Error(name, "pull has", len(page.readers), "readers")
		}
	}
}

func everySource(s *model.EventSubscription) { s.Source = model.EventSourceAny }

// afterCrash opens the files of a node that did not shut down.
func (f *consumerFixture) afterCrash(t *testing.T) *eventSubscriptions {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Dir(f.eventSubs.path))); err != nil {
		t.Fatal(err)
	}
	return openEventSubscriptions(dir, f.Identity.ID)
}

// Only a stored wait tells a rule for every source to read one again after a crash.
func TestWaitingEventSurvivesCrash(t *testing.T) {
	t.Parallel()
	for name, hold := range map[string]func(*testing.T, *consumerFixture) (resume func()){
		"leased":     func(t *testing.T, f *consumerFixture) func() { return f.holdTasks(t) },
		"queue full": func(_ *testing.T, f *consumerFixture) func() { return f.fillQueue() },
		"disabled while the source is read": func(_ *testing.T, f *consumerFixture) func() {
			read := f.eventEngine.read
			f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
				defer f.work.SetDisabled(true)
				return read(ctx, source, q)
			}
			return func() { f.eventEngine.read = read; f.work.SetDisabled(false) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newConsumer(t)
			f.subscribe(t, "owner", eventSub("all", everySource))
			f.emit(t, "vpn.down", "")
			resume := hold(t, f)
			if name == "queue full" {
				f.mu.Lock()
				f.cancels["filler-last"] = func() {}
				f.mu.Unlock()
			}
			writes, write := 0, f.eventSubs.writeFile
			f.eventSubs.writeFile = func(path string, value any) error { writes++; return write(path, value) }
			for i := range 3 {
				if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); err != nil && !errors.Is(err, errNotAcceptingWork) {
					t.Fatal(err)
				}
				// The first stores the source's name and the wait. Trying again has nothing new.
				if writes != 2 {
					t.Fatal("state writes after pull", i+1, writes)
				}
			}
			again := f.afterCrash(t)
			if got := again.waitingFor(""); !slices.Equal(got, []string{eventTestSource}) {
				t.Fatal("sources to read after a crash", got)
			}
			resume()
			f.eventSubs = again
			f.eventEngine.subs = again
			again.now = func() time.Time { return f.now }
			f.pull(t)
			f.counts(t, "all", "fired=1 skipped=0 expired=0 failed=0 denied=0")
			if got := f.afterCrash(t).waitingFor(""); got != nil {
				t.Fatal("still waits", got)
			}
		})
	}
	// What could not be stored then is stored with the next positions.
	t.Run("disk full", func(t *testing.T) {
		t.Parallel()
		f := newConsumer(t)
		f.subscribe(t, "owner", eventSub("all", everySource))
		f.pull(t)
		f.emit(t, "vpn.down", "")
		defer f.holdTasks(t)()
		write := f.eventSubs.writeFile
		f.eventSubs.writeFile = func(string, any) error { return errors.New("disk full") }
		if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); !errors.As(err, new(eventStateError)) {
			t.Fatal(err)
		}
		f.eventSubs.writeFile = write
		f.pull(t)
		if got := f.afterCrash(t).waitingFor(""); !slices.Equal(got, []string{eventTestSource}) {
			t.Fatal("sources to read after a crash", got)
		}
	})
}

// Whatever a write of the positions was for, no action starts from when it failed
// until one succeeds. That holds for other sources, too.
func TestFailedStateWriteHoldsBackActions(t *testing.T) {
	t.Parallel()
	other := strings.Repeat("6", 64)
	for name, fail := range map[string]func(*testing.T, *consumerFixture){
		"new source": func(t *testing.T, f *consumerFixture) {
			if _, err := f.eventEngine.pull(t.Context(), other, eventLogState{}, true); !errors.As(err, new(eventStateError)) {
				t.Fatal(err)
			}
		},
		"removed rule": func(t *testing.T, f *consumerFixture) {
			if _, err := f.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "gone"}); rpcCode(err) != model.EventStorageFailed {
				t.Fatal(err)
			}
		},
		// Another pull can store its own between a failed write and the note of what
		// it was for.
		"noted late": func(_ *testing.T, f *consumerFixture) {
			s := f.eventSubs
			s.mu.Lock()
			defer s.mu.Unlock()
			s.unstored = append(s.unstored, eventCheckpoint{page: &eventPage{source: other}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newConsumer(t)
			read := f.eventEngine.read
			f.eventEngine.read = func(ctx context.Context, source string, q model.EventReadRequest) (model.EventReadResult, error) {
				result, err := read(ctx, eventTestSource, q)
				for i := range result.Events {
					result.Events[i].Source = source
				}
				return result, err
			}
			f.subscribe(t, "owner", eventSub("all", everySource))
			f.subscribe(t, "owner", eventSub("gone"))
			f.pull(t) // This source has a stored position.
			f.emit(t, "vpn.down", "")
			write := f.eventSubs.writeFile
			f.eventSubs.writeFile = func(string, any) error { return errors.New("disk full") }
			fail(t, f)
			for range 2 {
				if _, err := f.eventEngine.pull(t.Context(), eventTestSource, eventLogState{}, true); !errors.As(err, new(eventStateError)) {
					t.Fatal(err)
				}
				if len(f.tasks) != 0 {
					t.Fatal("started", len(f.tasks), "tasks after positions could not be stored")
				}
			}
			f.eventSubs.writeFile = write
			f.pull(t)
			f.counts(t, "all", "fired=1 skipped=0 expired=0 failed=0 denied=0")
		})
	}
}

// Once disabling a machine has returned, none of its monitors records an event. A
// change that was observed by then is recorded when the machine is enabled again.
func TestDisabledMachineRecordsNoMonitorEvent(t *testing.T) {
	t.Parallel()
	set := func(t *testing.T, f *monitorFixture, disabled bool) {
		t.Helper()
		if err := f.applyMachineState(model.MachineState{Disabled: disabled, Revision: f.currentMachineState().Revision + 1}); err != nil {
			t.Error(err)
		}
	}
	t.Run("while the probe runs", func(t *testing.T) {
		t.Parallel()
		f := newMonitorFixture(t)
		answers := make(chan func(http.ResponseWriter), 1)
		answered := make(chan struct{}, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			(<-answers)(w)
			answered <- struct{}{}
		}))
		// Disabling the machine ends the request, which does not wait for its handler.
		tick := func(answer func(http.ResponseWriter)) model.EventMonitorState {
			t.Helper()
			answers <- answer
			status := f.tick(t, "web")
			<-answered
			return status
		}
		unavailable := func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }
		defer server.Close()
		f.monitor(t, f.Identity.ID, model.EventMonitor{ID: "web", Type: "web.changed", Probe: model.EventAction{Capability: "http.request", Args: model.JSON(map[string]string{"url": server.URL}), TimeoutSeconds: 10}})
		if got := tick(func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }); got.State != "ok" {
			t.Fatalf("%+v", got)
		}
		if got := tick(func(w http.ResponseWriter) { set(t, f, true); unavailable(w) }); got.State != "ok" || got.Emitted != 0 || f.changes(t) != "" {
			t.Fatalf("%+v %q", got, f.changes(t))
		}
		set(t, f, false)
		if got := tick(unavailable); got.State != "fail" || f.changes(t) != "ok>fail" {
			t.Fatalf("%+v %q", got, f.changes(t))
		}
	})
	t.Run("before the event is written", func(t *testing.T) {
		t.Parallel()
		f := newMonitorFixture(t)
		f.monitor(t, f.Identity.ID, eventMonitorFor("m"))
		f.read(t, "m", "a")
		var admitted context.Context
		f.monitorRuns.probe = func(ctx context.Context, _ *monitorProbe) monitorReading {
			admitted = ctx
			return monitorReading{state: "b"}
		}
		write, disabled := f.eventMonitors.writeFile, make(chan struct{})
		f.eventMonitors.writeFile = func(path string, value any) error {
			// The change is being stored. Disabling waits for the probe meanwhile.
			f.eventMonitors.writeFile = write
			go func() { defer close(disabled); set(t, f, true) }()
			<-admitted.Done()
			return write(path, value)
		}
		if got := f.tick(t, "m"); got.State != "a" || got.Emitted != 0 || f.changes(t) != "" {
			t.Fatalf("%+v %q", got, f.changes(t))
		}
		<-disabled
		if f.eventMonitors.records["m"].state.Pending == nil {
			t.Fatal("the change was lost")
		}
		set(t, f, false)
		if got := f.read(t, "m", "b"); got.State != "b" || f.changes(t) != "a>b" {
			t.Fatalf("%+v %q", got, f.changes(t))
		}
	})
}

// The entry of the events directory is durable before anything in it is acknowledged.
func TestEventDirectoryIsDurableFirst(t *testing.T) {
	t.Parallel()
	for name, write := range map[string]func(t *testing.T, dir string, use func(**eventDirectory)) func() error{
		"log": func(t *testing.T, dir string, use func(**eventDirectory)) func() error {
			l := openEventLog(filepath.Join(dir, "log.jsonl"), eventTestSource)
			use(&l.directory)
			return func() error {
				_, _, err := l.emit(t.Context(), model.Event{Type: "a", Origin: "api"})
				return err
			}
		},
		"share": func(t *testing.T, dir string, use func(**eventDirectory)) func() error {
			s := openEventShares(filepath.Join(dir, "shares.json"))
			use(&s.directory)
			return func() error {
				_, err := s.set(t.Context(), "owner", nil, model.EventShare{ID: "a", Types: []string{"a"}, Fleet: true})
				return err
			}
		},
		"subscription": func(t *testing.T, dir string, use func(**eventDirectory)) func() error {
			s := openEventSubscriptions(dir, eventTestSource)
			use(&s.directory)
			return func() error { _, err := s.set(t.Context(), "owner", nil, eventSub("a")); return err }
		},
		"positions": func(t *testing.T, dir string, use func(**eventDirectory)) func() error {
			s := openEventSubscriptions(dir, eventTestSource)
			use(&s.directory)
			return func() error { return s.saveStates(t.Context(), keepStates) }
		},
		"monitor": func(t *testing.T, dir string, use func(**eventDirectory)) func() error {
			s := openEventMonitors(dir, eventTestSource)
			t.Cleanup(s.close)
			use(&s.directory)
			return func() error { _, err := s.set(t.Context(), "owner", nil, eventMonitorFor("a")); return err }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data := t.TempDir()
			dir := filepath.Join(data, "events")
			var synced []string
			fault := errors.New("not durable")
			store := write(t, dir, func(d **eventDirectory) {
				if err := os.RemoveAll(dir); err != nil { // Opening a log creates one.
					t.Fatal(err)
				}
				*d = &eventDirectory{path: dir, sync: func(parent string) error {
					files, err := os.ReadDir(dir)
					if err != nil || len(files) != 0 {
						t.Error("written before the directory was durable", files, err)
					}
					synced = append(synced, parent)
					return fault
				}}
			})
			for range 2 {
				if err := store(); err == nil || !strings.Contains(err.Error(), fault.Error()) {
					t.Fatal("acknowledged without a durable directory", err)
				}
			}
			fault = nil
			for range 2 {
				if err := store(); err != nil {
					t.Fatal(err)
				}
			}
			if want := []string{data, data, data}; !slices.Equal(synced, want) {
				t.Fatal("synced", synced, "want", want)
			}
		})
	}
}
