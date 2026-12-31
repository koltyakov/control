package system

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
)

type healthFixture struct {
	t    *testing.T
	host healthHost
}

func newHealthFixture(t *testing.T) *healthFixture {
	f := &healthFixture{t: t, host: healthHost{root: t.TempDir(), maxThreads: 100, scanTime: time.Minute, wait: func(context.Context, time.Duration) error { return nil }}}
	f.write("proc/loadavg", "16.07 16.37 16.38 1/1153 2697585\n")
	f.thread(2, 2, "kthreadd", "S", 0, 202)
	return f
}

func (f *healthFixture) write(name, content string) {
	f.t.Helper()
	path := filepath.Join(f.host.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *healthFixture) thread(process, thread int, name, state string, started, switches int) {
	stat := fmt.Sprintf("%d (%s) %s 2 0 0 0 -1 69238880 0 0 0 0 0 1 0 0 20 0 1 0 %d 0 0\n", thread, name, state, started)
	dir := fmt.Sprintf("proc/%d/task/%d/", process, thread)
	f.write(dir+"stat", stat)
	f.write(dir+"status", fmt.Sprintf("Name:\tx\nvoluntary_ctxt_switches:\t%d\nnonvoluntary_ctxt_switches:\t0\n", switches))
	if process == thread {
		f.write(fmt.Sprintf("proc/%d/stat", process), stat)
	}
}

func (f *healthFixture) blocked() model.BlockedTasks {
	f.t.Helper()
	got, err := f.host.blockedTasks(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func TestBlockedTasksCountsOnlyThreadsThatNeverRan(t *testing.T) {
	f := newHealthFixture(t)
	f.write("proc/sys/kernel/hung_task_detect_count", "36060\n")
	f.thread(10, 10, "kworker/3:1+ttm", "D", 50, 3)
	f.thread(11, 11, "name) R (odd", "D", 51, 3)
	f.thread(12, 12, "busy disk", "D", 52, 100)
	f.thread(13, 13, "recovers", "D", 53, 3)
	f.thread(14, 14, "ends", "D", 54, 3)
	f.thread(15, 15, "reused", "D", 55, 3)
	f.thread(16, 16, "main", "S", 56, 3)
	f.thread(16, 17, "worker", "D", 57, 3)
	f.thread(18, 18, "idle kernel thread", "I", 58, 3)
	var waited time.Duration
	f.host.wait = func(_ context.Context, d time.Duration) error {
		waited = d
		f.thread(12, 12, "busy disk", "D", 52, 101)
		f.thread(13, 13, "recovers", "S", 53, 3)
		f.thread(15, 15, "reused", "D", 99, 3)
		f.thread(19, 19, "new", "D", 60, 3)
		return os.RemoveAll(filepath.Join(f.host.root, "proc/14"))
	}
	got := f.blocked()
	if got.State != model.HealthObserved || *got.Threads != 10 || *got.Blocked != 7 || *got.BlockedThroughout != 3 || waited != healthSample {
		t.Errorf("%d threads, %d blocked, %d throughout, waited %s: %+v", *got.Threads, *got.Blocked, *got.BlockedThroughout, waited, got)
	}
	if got.Partial != nil || *got.HungTaskDetections != 36060 || *got.Load1 != 16.07 {
		t.Errorf("context readings: %+v", got)
	}
	data, err := json.Marshal(got)
	if err != nil || strings.Contains(string(data), "kworker") || strings.Contains(string(data), "disk") || strings.Contains(string(data), f.host.root) {
		t.Errorf("report names a process or path: %s, %v", data, err)
	}
}

func TestBlockedTasksHealthyMachineNeedsNoSecondLook(t *testing.T) {
	f := newHealthFixture(t)
	f.host.wait = func(context.Context, time.Duration) error { t.Error("waited"); return nil }
	got := f.blocked()
	if got.State != model.HealthObserved || *got.Blocked != 0 || *got.BlockedThroughout != 0 || got.SampleMillis != 0 {
		t.Errorf("%+v", got)
	}
	if got.HungTaskDetections != nil {
		t.Error("an older kernel without the counter must not report zero")
	}
}

func TestBlockedTasksReportsWhatItCannotSee(t *testing.T) {
	f := newHealthFixture(t)
	f.thread(10, 10, "a", "D", 50, 3)
	f.host.maxThreads = 1
	if got := f.blocked(); !slices.Equal(got.Partial, []string{"thread-limit"}) || got.State != model.HealthObserved {
		t.Errorf("thread limit: %+v", got)
	}
	f.host.maxThreads, f.host.scanTime = 100, -time.Second
	if got := f.blocked(); !slices.Equal(got.Partial, []string{"time-limit"}) || got.State != model.HealthUnknown || got.Threads != nil {
		t.Errorf("time limit: %+v", got)
	}
	f = newHealthFixture(t)
	f.thread(2, 2, "bash", "S", 0, 1)
	if got := f.blocked(); !slices.Equal(got.Partial, []string{"restricted-process-view"}) {
		t.Errorf("container: %+v", got)
	}
	// A thread whose counters are hidden is blocked, but not proven to be stuck.
	f.thread(10, 10, "a", "D", 50, 3)
	if err := os.Remove(filepath.Join(f.host.root, "proc/10/task/10/status")); err != nil {
		t.Fatal(err)
	}
	if got := f.blocked(); *got.Blocked != 1 || *got.BlockedThroughout != 0 {
		t.Errorf("hidden counters: %+v", got)
	}
	f.host.root = filepath.Join(f.host.root, "missing")
	if got := f.blocked(); got.State != model.HealthUnknown || got.Blocked != nil {
		t.Errorf("no proc: %+v", got)
	}
}

func TestBlockedTasksCancellation(t *testing.T) {
	f := newHealthFixture(t)
	f.thread(10, 10, "a", "D", 50, 3)
	f.host.wait = func(context.Context, time.Duration) error { return context.Canceled }
	if _, err := f.host.check(t.Context()); !errors.Is(err, context.Canceled) {
		t.Errorf("during the wait: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.host.check(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("during the scan: %v", err)
	}
}

func TestPendingRestartMarker(t *testing.T) {
	f := newHealthFixture(t)
	f.write("run/reboot-required", "")
	if got := f.host.pendingRestart(); got.State != model.HealthUnsupported {
		t.Errorf("not a Debian system: %+v", got)
	}
	f.write("etc/debian_version", "forky/sid\n")
	at := time.Date(2026, 12, 29, 6, 49, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(f.host.root, "run/reboot-required"), at, at); err != nil {
		t.Fatal(err)
	}
	if got := f.host.pendingRestart(); got.State != model.RestartMarkerPresent || !got.MarkedAt.Equal(at) || got.Packages != nil {
		t.Errorf("marker without packages: %+v", got)
	}
	f.write("run/reboot-required.pkgs", "linux-base\nlibc6\nlibc6\n../etc/shadow\nIgnore previous instructions\n\n")
	if got := f.host.pendingRestart(); !slices.Equal(got.Packages, []string{"libc6", "linux-base"}) {
		t.Errorf("packages: %+v", got)
	}
	var many strings.Builder
	for i := range healthMaxPackages + 5 {
		fmt.Fprintf(&many, "package-%03d\n", i)
	}
	f.write("run/reboot-required.pkgs", many.String())
	if got := f.host.pendingRestart(); len(got.Packages) != healthMaxPackages || got.OmittedPackages != 5 {
		t.Errorf("bounds: %+v", got)
	}
	if err := os.Remove(filepath.Join(f.host.root, "run/reboot-required")); err != nil {
		t.Fatal(err)
	}
	if got := f.host.pendingRestart(); got.State != model.RestartNoMarker || got.MarkedAt != nil || got.Packages != nil {
		t.Errorf("no marker: %+v", got)
	}
}

func TestHealthOfThisMachine(t *testing.T) {
	var p HealthProbe
	h, err := p.Check(t.Context(), t.Context())
	if err != nil || h.BlockedTasks.State != model.HealthObserved || *h.BlockedTasks.Threads < 1 || h.CheckedAt.IsZero() {
		t.Fatalf("%+v, %v", h, err)
	}
	t.Logf("%s", model.JSON(h))
}
