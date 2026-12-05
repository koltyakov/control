package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/secrets"
	"github.com/koltyakov/control/internal/workgate"
)

// TestMonitorProbeProcess is the command monitor tests probe with. The named
// file says what it does, so a test can change the outcome between probes.
func TestMonitorProbeProcess(t *testing.T) {
	t.Parallel()
	path := os.Getenv("CONTROL_TEST_MONITOR_PROBE")
	if path == "" {
		return
	}
	script, err := os.ReadFile(path)
	if err != nil {
		os.Exit(99)
	}
	mode, text, _ := strings.Cut(string(script), " ")
	fmt.Print(strings.ReplaceAll(text, "PASSWORD", os.Getenv("CONTROL_TEST_PASSWORD")))
	switch mode {
	case "fail":
		os.Exit(7)
	case "kill":
		self, _ := os.FindProcess(os.Getpid())
		_ = self.Kill()
		time.Sleep(time.Minute)
	case "mark":
		_ = os.WriteFile(path+".started", nil, 0600)
	case "sleep":
		_ = os.WriteFile(path+".started", nil, 0600)
		time.Sleep(time.Minute)
	}
	os.Exit(0)
}

type probeScript string

func newProbeScript(t *testing.T, content string) probeScript {
	t.Helper()
	script := probeScript(filepath.Join(t.TempDir(), "probe"))
	script.set(t, content)
	return script
}

func (s probeScript) set(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(string(s), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func (s probeScript) started() bool { _, err := os.Stat(string(s) + ".started"); return err == nil }

func (s probeScript) args(t *testing.T) map[string]any {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"command": path, "args": []string{"-test.run=^TestMonitorProbeProcess$"}, "env": map[string]string{"CONTROL_TEST_MONITOR_PROBE": string(s)}}
}

func (s probeScript) monitor(t *testing.T, id, mode string) model.EventMonitor {
	t.Helper()
	return eventMonitorFor(id, func(m *model.EventMonitor) {
		m.State, m.Probe = mode, model.EventAction{Capability: "exec.run", Args: model.JSON(s.args(t))}
	})
}

func detail(reading monitorReading) int {
	if reading.detail == nil {
		return -1
	}
	return *reading.detail
}

// probeOnce returns what one real probe of a definition finds.
func (f *monitorFixture) probeOnce(t *testing.T, m model.EventMonitor) monitorReading {
	t.Helper()
	m = m.Normalize()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m.Owner = f.Identity.ID
	reading := f.monitorRuns.runProbe(ctx, &monitorProbe{storedEventMonitor: storedEventMonitor{EventMonitor: m}, ctx: ctx})
	if (reading.state == "") != (reading.err != nil) {
		t.Fatalf("inconsistent reading %+v", reading)
	}
	if f.activeInvocations != 0 || len(f.activities) != 0 || len(f.recentActivities) != 0 || f.executionPool.inUse+f.operationsPool.inUse != 0 {
		t.Fatal("probe left something behind")
	}
	return reading
}

func TestMonitorCommandReadings(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	setTestSecret(t, f.Node, "domain.admin.password", "private-token")
	for _, tc := range []struct {
		script, mode, state string
		detail              int
		secret              bool
	}{
		{script: "ok", mode: model.EventStateExit, state: "ok"},
		{script: "ok \xff\x00", mode: model.EventStateExit, state: "ok"},
		{script: "fail up", mode: model.EventStateExit, state: "fail", detail: 7},
		{script: "ok   up 3 \r\ndown", mode: model.EventStateStdout, state: "up 3"},
		{script: "ok " + strings.Repeat("x", 128), mode: model.EventStateStdout, state: strings.Repeat("x", 128)},
		{script: "fail up", mode: model.EventStateStdout, state: "fail", detail: 7},
		{script: "ok", mode: model.EventStateStdout},
		{script: "ok \nup", mode: model.EventStateStdout},
		{script: "ok héllo", mode: model.EventStateStdout},
		{script: "ok a\x07b", mode: model.EventStateStdout},
		{script: "ok " + strings.Repeat("x", 129), mode: model.EventStateStdout},
		// Masked output is all a secret-bearing probe may reveal. Withheld output
		// does not hide an exit status.
		{script: "ok user PASSWORD", mode: model.EventStateStdout, state: "user [REDACTED]", secret: true},
		{script: "ok \xffPASSWORD", mode: model.EventStateStdout, secret: true},
		{script: "ok \xffPASSWORD", mode: model.EventStateExit, state: "ok", secret: true},
		{script: "fail \xffPASSWORD", mode: model.EventStateExit, state: "fail", detail: 7, secret: true},
	} {
		script := newProbeScript(t, tc.script)
		m := script.monitor(t, "m", tc.mode)
		if tc.secret {
			args := script.args(t)
			args["envSecrets"] = map[string]string{"CONTROL_TEST_PASSWORD": "domain.admin.password"}
			m.Probe.Args = model.JSON(args)
		}
		reading := f.probeOnce(t, m)
		if reading.state != tc.state || tc.state != "" && detail(reading) != tc.detail {
			t.Errorf("%s of %.40q: %q, detail %d, %v", tc.mode, tc.script, reading.state, detail(reading), reading.err)
		}
		if reading.err != nil && strings.Contains(reading.err.Error(), "private-token") {
			t.Error("error reveals a secret", reading.err)
		}
	}
}

// None of these say anything about what the probe looks at.
func TestMonitorCommandDidNotRun(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	setTestSecret(t, f.Node, "domain.admin.password", "private-token")
	script := newProbeScript(t, "ok up")
	with := func(change func(map[string]any)) model.EventMonitor {
		m := script.monitor(t, "m", model.EventStateExit)
		args := script.args(t)
		change(args)
		m.Probe.Args = model.JSON(args)
		return m
	}
	cases := map[string]model.EventMonitor{
		"missing program":   with(func(a map[string]any) { a["command"] = filepath.Join(t.TempDir(), "absent") }),
		"program not found": with(func(a map[string]any) { a["command"] = "control-test-absent-program" }),
		"not a program":     with(func(a map[string]any) { a["command"] = t.TempDir() }),
		"missing directory": with(func(a map[string]any) { a["dir"] = filepath.Join(t.TempDir(), "absent") }),
		"missing secret":    with(func(a map[string]any) { a["stdinSecret"] = "absent" }),
		"both stdin":        with(func(a map[string]any) { a["stdin"], a["stdinSecret"] = "x", "domain.admin.password" }),
	}
	slow := newProbeScript(t, "sleep up\n").monitor(t, "m", model.EventStateExit)
	slow.Probe.TimeoutSeconds = 1
	cases["timeout"] = slow
	if runtime.GOOS != "windows" { // There a killed process has an exit status.
		cases["killed"] = newProbeScript(t, "kill").monitor(t, "m", model.EventStateExit)
	}
	for name, m := range cases {
		if reading := f.probeOnce(t, m); reading.state != "" {
			t.Errorf("%s: %+v", name, reading)
		}
	}
}

func TestMonitorHTTPReadings(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	setTestSecret(t, f.Node, "api.token", "private-token")
	setTestSecret(t, f.Node, "line.token", "private\ntoken")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/large":
			_, _ = w.Write(make([]byte, 3<<20))
		case "/broken":
			w.Header().Set("Content-Length", "10")
			_, _ = w.Write([]byte("x"))
		case "/away":
			http.Redirect(w, r, "ftp://x/", http.StatusFound)
		case "/hang":
			<-r.Context().Done()
		case "/stall":
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		default:
			var status int
			_, _ = fmt.Sscanf(r.URL.Path, "/%d", &status)
			w.WriteHeader(status)
		}
	}))
	defer server.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, tc := range []struct {
		name, url, state string
		detail           int
		args             map[string]any
		unsent           bool
	}{
		{name: "ok", url: server.URL + "/204", state: "ok", detail: 204},
		{name: "not modified", url: server.URL + "/304", state: "ok", detail: 304},
		{name: "missing", url: server.URL + "/404", state: "fail", detail: 404},
		{name: "error", url: server.URL + "/503", state: "fail", detail: 503},
		{name: "large body", url: server.URL + "/large", state: "ok", detail: 200},
		{name: "broken body", url: server.URL + "/broken", state: "fail", detail: 200},
		{name: "bad redirect", url: server.URL + "/away", state: "fail", detail: -1},
		{name: "refused", url: closed.URL, state: "fail", detail: -1},
		{name: "timeout", url: server.URL + "/hang", state: "fail", detail: -1},
		{name: "stalled body", url: server.URL + "/stall", state: "fail", detail: 200},
		// The provider masks this error into plain text.
		{name: "masked error", url: closed.URL + "/private-token", state: "fail", detail: -1},
		{name: "secret", url: server.URL + "/401", state: "fail", detail: 401, args: map[string]any{"headerSecrets": map[string]any{"Authorization": map[string]string{"secret": "api.token"}}}},
		{name: "missing secret", url: server.URL + "/200", unsent: true, args: map[string]any{"headerSecrets": map[string]any{"Authorization": map[string]string{"secret": "absent"}}}},
		{name: "invalid secret", url: server.URL + "/200", unsent: true, args: map[string]any{"headerSecrets": map[string]any{"Authorization": map[string]string{"secret": "line.token"}}}},
		{name: "invalid header", url: server.URL + "/200", unsent: true, args: map[string]any{"headers": map[string]string{"X": "a\nb"}}},
		{name: "invalid method", url: server.URL + "/200", unsent: true, args: map[string]any{"method": "A B"}},
		{name: "invalid encoding", url: server.URL + "/200", unsent: true, args: map[string]any{"encoding": "x"}},
		{name: "port range", url: "http://127.0.0.1:65536/", unsent: true},
		{name: "port zero", url: "http://127.0.0.1:0/", unsent: true},
		{name: "port digits", url: "http://127.0.0.1:99999999999999999999/", unsent: true},
		{name: "no host", url: "http:///x", unsent: true},
		{name: "scheme", url: "ftp://x/", unsent: true},
		{name: "invalid url", url: "http://x\x7f/", unsent: true},
	} {
		args := map[string]any{"url": tc.url}
		for name, value := range tc.args {
			args[name] = value
		}
		sent := requests.Load()
		reading := f.probeOnce(t, model.EventMonitor{ID: "m", Type: "web.state", Probe: model.EventAction{Capability: "http.request", Args: model.JSON(args), TimeoutSeconds: 1}})
		if reading.state != tc.state || tc.state != "" && detail(reading) != tc.detail {
			t.Errorf("%s: %q, detail %d, %v", tc.name, reading.state, detail(reading), reading.err)
		}
		if tc.unsent && requests.Load() != sent {
			t.Error("sent", tc.name)
		}
	}
}

// Whatever keeps this node from running a probe leaves the state alone.
func TestMonitorUnknownReadingsKeepState(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	setTestSecret(t, f.Node, "domain.admin.password", "private-token")
	script := newProbeScript(t, "ok up")
	m := script.monitor(t, "m", model.EventStateStdout)
	args := script.args(t)
	args["envSecrets"] = map[string]string{"CONTROL_TEST_PASSWORD": "domain.admin.password"}
	m.Probe.Args, m.Probe.TimeoutSeconds = model.JSON(args), 20
	f.monitor(t, f.Identity.ID, m)
	before := f.tick(t, "m")
	if before.State != "up" || before.Probes != 1 {
		t.Fatalf("%+v", before)
	}
	script.set(t, "ok down")
	errorsSeen := uint64(0)
	unknown := func(why, message string) {
		t.Helper()
		errorsSeen++
		status := f.tick(t, "m")
		if status.State != "up" || !status.Since.Equal(before.Since) || status.ProbeErrors != errorsSeen || status.Probes != errorsSeen+1 || !strings.Contains(status.LastError, message) {
			t.Fatalf("%s: %+v", why, status)
		}
	}
	// The monitor's owner holding the lease does not help: this is a synchronous
	// call, which has no lease ID.
	for _, owner := range []string{"other", f.Identity.ID} {
		f.mu.Lock()
		f.lease = &model.Lease{ID: "lease", Owner: owner, Expires: time.Now().Add(time.Hour)}
		f.mu.Unlock()
		unknown("lease", "node is leased")
	}
	f.mu.Lock()
	f.lease = nil
	f.mu.Unlock()
	if !f.pauseForUpdate() {
		t.Fatal("not idle")
	}
	unknown("maintenance", "not accepting work")
	f.resumeAfterUpdate()
	f.work.SetDisabled(true)
	unknown("disabled", "not accepting work")
	f.work.SetDisabled(false)
	secretFile := func(policy *secrets.Policy) {
		t.Helper()
		s := secrets.Store{Dir: filepath.Join(f.Config.DataDir, "secrets"), WorkDir: f.Config.WorkDir}
		if err := s.SetWithPolicy(t.Context(), "domain.admin.password", "private-token", policy); err != nil {
			t.Fatal(err)
		}
	}
	desktopOnly, err := secrets.NewPolicy([]string{"desktop"}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	secretFile(desktopOnly)
	unknown("secret policy", "domain.admin.password")
	secretFile(nil)
	// Every provider slot is busy for as long as the probe may take.
	s := f.eventMonitors
	s.mu.Lock()
	s.records["m"].Probe.TimeoutSeconds = 1
	s.mu.Unlock()
	var releases []func()
	for range cap(f.executionPool.slots) {
		release, err := acquireProviderSlot(t.Context(), f.executionPool)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	unknown("busy", "did not start")
	for _, release := range releases {
		release()
	}
	s.mu.Lock()
	s.records["m"].Probe.TimeoutSeconds = 20
	s.mu.Unlock()
	if f.changes(t) != "" {
		t.Fatal("emitted", f.changes(t))
	}
	if status := f.tick(t, "m"); status.State != "down" || status.Emitted != 1 || status.LastError != "" || f.changes(t) != "up>down" {
		t.Fatalf("%+v %s", status, f.changes(t))
	}
	// A probe in progress is visible, and that is all of it that is kept.
	script.set(t, "sleep ")
	tick := f.begin(t, "m")
	done := make(chan struct{})
	go func() { tick(); close(done) }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	eventually(t, ctx, script.started)
	if active := f.activitySnapshot(model.ActivityQuery{}).Active; len(active) != 1 || active[0].Kind != "monitor" || active[0].Operation != "exec.run" || active[0].Phase != "executing" || active[0].Owner != f.Identity.ID || active[0].TaskID != "" {
		t.Fatalf("%+v", active)
	}
	// The gateway holds maintenance back from a machine that reports work.
	if health := f.healthSnapshot(); health.ActiveCount != 0 || *health.Work != (model.WorkCounts{}) || !health.LastActive.IsZero() {
		t.Fatalf("%+v %+v", health, health.Work)
	}
	local(t, ctx, f.Node, model.MonitorsRemove, map[string]string{"id": "m"}, nil)
	<-done
	for _, recent := range f.activitySnapshot(model.ActivityQuery{Recent: 64}).Recent {
		if recent.Kind == "monitor" || recent.Operation == "exec.run" {
			t.Fatalf("probe displaced other history: %+v", recent)
		}
	}
	if len(f.tasks) != 0 || f.changes(t) != "up>down" {
		t.Fatal("probe left a record")
	}
}

// stuckProbe starts a probe that waits for a provider slot or has started its
// command. leave frees the slot.
func (f *monitorFixture) stuckProbe(t *testing.T, ctx context.Context, waiting bool) (done <-chan struct{}, leave func()) {
	t.Helper()
	script := newProbeScript(t, "sleep ")
	m := script.monitor(t, "m", model.EventStateExit)
	f.monitor(t, f.Identity.ID, m)
	leave = func() {}
	if waiting {
		var releases []func()
		for range cap(f.executionPool.slots) {
			release, err := acquireProviderSlot(ctx, f.executionPool)
			if err != nil {
				t.Fatal(err)
			}
			releases = append(releases, release)
		}
		leave = func() {
			for _, release := range releases {
				release()
			}
		}
	}
	tick := f.begin(t, "m")
	ended := make(chan struct{})
	go func() { tick(); close(ended) }()
	eventually(t, ctx, func() bool {
		if waiting {
			return *f.executionPool.snapshot().Queued == 1
		}
		return script.started()
	})
	return ended, leave
}

// Probes give way to maintenance at once, while waiting for a slot or running,
// and nothing starts during the reservation. Accepted work still prevents it.
func TestMonitorProbeGivesWayToMaintenance(t *testing.T) {
	for _, waiting := range []bool{true, false} {
		for name, reserve := range map[string]func(*Node) bool{
			"update":  func(n *Node) bool { return n.pauseForUpdate() },
			"startup": func(n *Node) bool { return n.reserveStartupChange() == nil },
		} {
			t.Run(fmt.Sprintf("%s/waiting=%v", name, waiting), func(t *testing.T) {
				f := newMonitorFixture(t)
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				f.monitor(t, f.Identity.ID, eventMonitorFor("second"))
				f.read(t, "second", "a")
				done, leave := f.stuckProbe(t, ctx, waiting)
				defer leave()
				if f.updateBusy() {
					t.Fatal("a probe makes the node busy")
				}
				// Foreground work keeps its protection, and the probe its run.
				release, err := f.work.Enter(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if reserve(f.Node) || f.status(t, "m").Probes != 0 {
					t.Fatal("reserved during accepted work")
				}
				release()
				f.mu.Lock()
				f.lease = &model.Lease{ID: "lease", Owner: "other", Expires: time.Now().Add(time.Hour)}
				f.mu.Unlock()
				if reserve(f.Node) {
					t.Fatal("reserved during a lease")
				}
				select {
				case <-done:
					t.Fatal("a reservation that failed ended the probe")
				default:
				}
				f.mu.Lock()
				f.lease = nil
				f.mu.Unlock()
				begun := time.Now()
				if !reserve(f.Node) {
					t.Fatal("a probe prevented the reservation")
				}
				if elapsed := time.Since(begun); elapsed > probeStopTimeout {
					t.Fatal("reservation took", elapsed)
				}
				if inUse := f.executionPool.snapshot(); !waiting && inUse.InUse != 0 || *inUse.Queued != 0 {
					t.Fatal("reserved before the probe ended", inUse)
				}
				<-done
				if status := f.status(t, "m"); status.State != "" || status.Probes != 1 || status.ProbeErrors != 1 || !strings.Contains(status.LastError, "gave way") {
					t.Fatalf("%+v", status)
				}
				if status := f.read(t, "second", "b"); status.State != "a" || status.ProbeErrors != 1 || !strings.Contains(status.LastError, "not accepting work") || f.changes(t) != "" {
					t.Fatalf("probed during maintenance %+v", status)
				}
			})
		}
	}
}

// A lease is published only when no probe is left, and none starts while it is
// held. Real invocations refuse it as before.
func TestMonitorProbeGivesWayToLease(t *testing.T) {
	t.Parallel()
	for _, waiting := range []bool{true, false} {
		t.Run(fmt.Sprintf("waiting=%v", waiting), func(t *testing.T) {
			f := newMonitorFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			f.monitor(t, f.Identity.ID, eventMonitorFor("second"))
			f.read(t, "second", "a")
			done, leave := f.stuckProbe(t, ctx, waiting)
			defer leave()
			var lease model.Lease
			invocation, err := f.reserveLeaseSensitiveStream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Call(ctx, "", "leases.acquire", map[string]any{}, &lease); err == nil || !strings.Contains(err.Error(), "active invocations") {
				t.Fatal(err)
			}
			invocation()
			select {
			case <-done:
				t.Fatal("a refused lease ended the probe")
			default:
			}
			local(t, ctx, f.Node, "leases.acquire", map[string]any{}, &lease)
			if used := f.executionPool.snapshot(); !waiting && used.InUse != 0 || *used.Queued != 0 {
				t.Fatal("leased before the probe ended", used)
			}
			<-done
			if status := f.status(t, "m"); status.State != "" || status.ProbeErrors != 1 || !strings.Contains(status.LastError, "gave way") {
				t.Fatalf("%+v", status)
			}
			f.monitorRuns.probe = f.monitorRuns.runProbe
			if status := f.tick(t, "second"); status.State != "a" || !strings.Contains(status.LastError, "node is leased") {
				t.Fatalf("%+v", status)
			}
			local(t, ctx, f.Node, "leases.release", map[string]any{"id": lease.ID}, nil)
		})
	}
}

// A probe that starts while a lease is being stored waits for it, and one that
// does not end in time keeps the lease and the reservation away.
func TestMonitorProbeRacesLease(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f.monitor(t, f.Identity.ID, newProbeScript(t, "ok").monitor(t, "m", model.EventStateExit))
	settled := make(chan struct{})
	f.mu.Lock()
	f.leasePending, f.leaseSettled = true, settled
	f.mu.Unlock()
	tick := f.begin(t, "m")
	done := make(chan struct{})
	go func() { tick(); close(done) }()
	select {
	case <-done:
		t.Fatal("did not wait for the lease being stored")
	case <-time.After(100 * time.Millisecond):
	}
	f.mu.Lock()
	f.lease = &model.Lease{ID: "lease", Owner: "other", Expires: time.Now().Add(time.Hour)}
	f.leasePending = false
	close(settled)
	f.mu.Unlock()
	<-done
	if status := f.status(t, "m"); status.State != "" || !strings.Contains(status.LastError, "node is leased") {
		t.Fatalf("%+v", status)
	}
	f.mu.Lock()
	f.lease = nil
	f.mu.Unlock()

	_, release, err := f.work.EnterBackground(ctx) // Never ends by itself.
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Call(ctx, "", "leases.acquire", map[string]any{}, nil); err == nil || !strings.Contains(err.Error(), "a monitor probe has not ended") || f.lease != nil || f.leasePending {
		t.Fatal(err)
	}
	if f.pauseForUpdate() {
		t.Fatal("reserved over a running probe")
	}
	if paused, _ := f.work.Admission(); paused {
		t.Fatal("failed reservation stays in place")
	}
	release()
	if !f.pauseForUpdate() {
		t.Fatal("not idle")
	}
}

// The scheduler spreads first probes, keeps its interval without catching up,
// runs four probes at once and one per monitor, and ends with them.
func TestMonitorScheduler(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		n := &Node{Identity: f.Identity, work: workgate.New(), events: openEventLog(filepath.Join(dir, "log.jsonl"), f.Identity.ID), eventMonitors: openEventMonitors(dir, f.Identity.ID)}
		s := n.eventMonitors
		m := newMonitorScheduler(n)
		jitter := 7 * time.Second
		m.delay = func(interval time.Duration) time.Duration { return min(jitter, interval) }
		var running, most atomic.Int32
		started := make(chan string, 64)
		answers := make(chan monitorReading)
		m.probe = func(ctx context.Context, p *monitorProbe) monitorReading {
			started <- p.ID
			most.Store(max(most.Load(), running.Add(1)))
			defer running.Add(-1)
			select {
			case reading := <-answers:
				return reading
			case <-ctx.Done():
				return unknownReading(ctx.Err())
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() { m.run(ctx); close(stopped) }()
		set := func(id string, change ...func(*model.EventMonitor)) {
			t.Helper()
			if _, err := s.set(t.Context(), "owner", nil, eventMonitorFor(id, append([]func(*model.EventMonitor){func(m *model.EventMonitor) { m.IntervalSeconds = 10 }}, change...)...)); err != nil {
				t.Fatal(err)
			}
		}
		after := func(wait time.Duration, want int) {
			t.Helper()
			time.Sleep(wait - time.Millisecond)
			synctest.Wait()
			if len(started) != 0 {
				t.Fatal("probe started early", <-started)
			}
			time.Sleep(time.Millisecond)
			synctest.Wait()
			if len(started) != want {
				t.Fatal("started", len(started), "want", want)
			}
			for range want {
				<-started
			}
		}
		up := monitorReading{state: "up"}
		set("a")
		after(7*time.Second, 1)
		answers <- up
		after(10*time.Second, 1)
		// A probe that outlasts its interval skips the ticks it covers.
		after(23*time.Second, 0)
		answers <- up
		after(7*time.Second, 1)
		answers <- up
		synctest.Wait()
		// After a suspension, or any long delay, one probe runs.
		s.mu.Lock()
		s.records["a"].due = time.Now().Add(-time.Hour)
		s.wake()
		s.mu.Unlock()
		synctest.Wait()
		<-started
		answers <- up
		after(10*time.Second, 1)
		// A replacement ends the running probe, whose reading does not count.
		probes := monitorStatus(t, n, "a").Probes
		set("a", func(m *model.EventMonitor) { m.StableCount = 2 })
		after(7*time.Second, 1)
		if got := monitorStatus(t, n, "a").Probes; got != probes {
			t.Fatal("probe of an old definition counted")
		}
		answers <- up
		// A pause stops it, a resume schedules it again.
		if _, err := s.pause(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}
		after(time.Hour, 0)
		if _, err := s.resume(t.Context(), "owner", "a"); err != nil {
			t.Fatal(err)
		}
		after(7*time.Second, 1)
		if _, err := s.pause(t.Context(), "a"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if running.Load() != 0 {
			t.Fatal("paused probe is still running")
		}
		// Expiry ends the schedule.
		expires := time.Now().Add(20 * time.Second)
		set("b", func(m *model.EventMonitor) { m.Expires = &expires })
		after(7*time.Second, 1)
		answers <- up
		after(10*time.Second, 1)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if running.Load() != 0 {
			t.Fatal("probe outlived its monitor")
		}
		after(time.Hour, 0)
		if status := monitorStatus(t, n, "b"); status.State != "up" || status.Emitted != 0 {
			t.Fatalf("%+v", status)
		}
		// Six monitors share four probes.
		for i := range 6 {
			set(fmt.Sprint("n-", i))
		}
		after(7*time.Second, monitorProbes)
		for range 2 {
			answers <- up
			synctest.Wait()
		}
		if len(started) != 2 {
			t.Fatal("finished probes did not make room", len(started))
		}
		for range 2 {
			<-started
		}
		if _, err := s.remove(t.Context(), "n-0"); err != nil {
			t.Fatal(err)
		}
		cancel()
		<-stopped
		if running.Load() != 0 || most.Load() != monitorProbes {
			t.Fatal("probes outlived the scheduler", running.Load(), most.Load())
		}
		// Stopping stored every counter.
		if again := openEventMonitors(dir, f.Identity.ID); string(model.JSON(again.list())) != string(model.JSON(s.list())) {
			t.Fatal("counters were lost")
		}
		if _, due := m.next(ctx); len(due) != 0 {
			t.Fatal("probe started after the node stopped")
		}
	})
	if delay := f.monitorRuns.delay(10 * time.Second); delay < 0 || delay >= 10*time.Second {
		t.Fatal("first probe outside the interval", delay)
	}
}

func probingCount(n *Node) int {
	n.eventMonitors.mu.Lock()
	defer n.eventMonitors.mu.Unlock()
	return len(n.eventMonitors.probing)
}

// A lease lasts for its whole time, however long probes took to end.
func TestLeaseStartsAfterProbesEnd(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	background, release, err := f.work.EnterBackground(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	go func() { <-background.Done(); time.Sleep(1500 * time.Millisecond); release() }()
	begun := time.Now()
	var lease model.Lease
	local(t, t.Context(), f.Node, "leases.acquire", map[string]any{"ttlSeconds": 1}, &lease)
	if waited := lease.Expires.Sub(begun); waited < 2400*time.Millisecond {
		t.Fatal("waiting used up the lease", waited)
	}
}

// A state write that hangs keeps one goroutine, not a growing number, and holds
// up neither maintenance, nor a lease, nor other probes.
func TestMonitorStateWriteHangs(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		n := &Node{Identity: f.Identity, work: workgate.New(), events: openEventLog(filepath.Join(dir, "log.jsonl"), f.Identity.ID), eventMonitors: openEventMonitors(dir, f.Identity.ID)}
		n.Config.DataDir = dir
		s, m := n.eventMonitors, newMonitorScheduler(n)
		m.delay = func(time.Duration) time.Duration { return time.Second }
		var state atomic.Value
		state.Store("a")
		m.probe = func(context.Context, *monitorProbe) monitorReading {
			return monitorReading{state: state.Load().(string)}
		}
		write := s.writeFile
		var writes, writing, most atomic.Int32
		var hang atomic.Bool
		resume := make(chan struct{})
		s.writeFile = func(path string, value any) error {
			writes.Add(1)
			most.Store(max(most.Load(), writing.Add(1)))
			defer writing.Add(-1)
			if hang.Load() {
				<-resume
			}
			return write(path, value)
		}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() { m.run(ctx); close(stopped) }()
		set := func(id string) {
			t.Helper()
			if _, err := s.set(t.Context(), "owner", nil, eventMonitorFor(id, func(m *model.EventMonitor) { m.IntervalSeconds = 10 })); err != nil {
				t.Fatal(err)
			}
		}
		set("m")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		hang.Store(true)
		writes.Store(0)
		state.Store("b")
		time.Sleep(10 * time.Second) // Its change now waits to be stored.
		for i := range 6 {
			set(fmt.Sprint("n-", i))
		}
		time.Sleep(10 * monitorFlushInterval)
		synctest.Wait()
		for i := range 6 {
			if status := monitorStatus(t, n, fmt.Sprint("n-", i)); status.State != "b" || status.Probes < 100 {
				t.Fatalf("hanging write stopped other probes %+v", status)
			}
		}
		if writes.Load() != 1 || most.Load() != 1 {
			t.Fatal("writes queued behind the hanging one", writes.Load(), most.Load())
		}
		if probingCount(n) != 1 || len(retained(n.events)) != 0 {
			t.Fatal("change was announced before it was stored", probingCount(n))
		}
		begun := time.Now()
		if !n.pauseForUpdate() {
			t.Fatal("hanging write prevents maintenance")
		}
		n.resumeAfterUpdate()
		time.Sleep(20 * time.Second) // Waits for the write again.
		if _, err := n.leaseMethod("owner", "leases.acquire", json.RawMessage(`{"ttlSeconds":5}`)); err != nil {
			t.Fatal("hanging write prevents a lease", err)
		}
		if time.Since(begun) != 20*time.Second {
			t.Fatal("waited for the hanging write", time.Since(begun))
		}
		// Afterwards one more write holds everything.
		hang.Store(false)
		close(resume)
		synctest.Wait()
		if writes.Load() != 2 {
			t.Fatal("writes", writes.Load())
		}
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if status := monitorStatus(t, n, "m"); status.State != "b" || status.Emitted != 1 || len(retained(n.events)) != 1 {
			t.Fatalf("%+v", status)
		}
		cancel()
		<-stopped
		if again := openEventMonitors(dir, f.Identity.ID); string(model.JSON(again.list())) != string(model.JSON(s.list())) || writing.Load() != 0 {
			t.Fatal("stopped before everything was stored")
		}
	})
}

func retained(l *eventLog) []loggedEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.events
}

// While the gateway gives no answer, a monitor goes on under the last decision
// for an hour. It can then report the outage itself.
func TestMonitorDuringGatewayOutage(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	vault := &fakeFleetVault{key: "key-1", owner: "owner-1", enforced: true, allowances: [][]string{{f.Identity.ID}}}
	vault.install(f.Node)
	set := func(id string, change ...func(*model.EventMonitor)) {
		t.Helper()
		if _, err := f.eventMonitors.set(t.Context(), "owner", &standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"}, eventMonitorFor(id, change...)); err != nil {
			t.Fatal(err)
		}
		f.idle()
	}
	outage := func(v *fakeFleetVault) { v.fail = errors.New("gateway unreachable") }
	back := func(v *fakeFleetVault) { v.fail = nil }
	unknown := func(when, id string) {
		t.Helper()
		before := f.status(t, id)
		after := f.read(t, id, "x")
		if after.State != before.State || after.ProbeErrors != before.ProbeErrors+1 || after.LastError == "" {
			t.Fatalf("%s: %+v", when, after)
		}
	}
	set("m")
	set("new")
	f.read(t, "m", "up")
	vault.set(outage)
	if status := f.read(t, "m", "up", "down"); status.State != "down" || status.ProbeErrors != 0 || f.changes(t) != "up>down" {
		t.Fatalf("%+v %s", status, f.changes(t))
	}
	unknown("never allowed", "new")
	lock := func() *standingMemory { return &f.eventMonitors.records["m"].lock }
	lock().age(standingFresh, standingFresh)
	if status := f.read(t, "m", "down"); status.LastError != "" {
		t.Fatalf("%+v", status)
	}
	lock().age(standingGrace, standingGrace)
	unknown("allowed too long ago", "m")
	vault.set(back)
	f.read(t, "m", "down")
	vault.set(outage)
	if status := f.read(t, "m", "down"); status.LastError != "" {
		t.Fatalf("%+v", status)
	}
	// Another definition needs a decision of its own.
	set("m", func(m *model.EventMonitor) { m.IntervalSeconds = 10 })
	unknown("replaced", "m")
	vault.set(back)
	f.read(t, "m", "down")
	// A denial is learned with the next question, and is not followed by an earlier
	// permission.
	lock().age(standingFresh, standingFresh)
	vault.set(func(v *fakeFleetVault) { v.denyStable = true })
	unknown("denied", "m")
	vault.set(func(v *fakeFleetVault) { v.denyStable = false; outage(v) })
	unknown("unreachable after a denial", "m")
	// A restart remembers nothing.
	vault.set(back)
	f.read(t, "m", "down")
	vault.set(outage)
	f.restart(t)
	vault.install(f.Node)
	unknown("restarted", "m")
	if f.changes(t) != "up>down" {
		t.Fatal(f.changes(t))
	}
}

// A monitor created again under the same ID waits for the old one's probe, and
// changed counters reach the file without another probe.
func TestMonitorSchedulerBookkeeping(t *testing.T) {
	t.Parallel()
	f := newMonitorFixture(t)
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		n := &Node{Identity: f.Identity, work: workgate.New(), events: openEventLog(filepath.Join(dir, "log.jsonl"), f.Identity.ID), eventMonitors: openEventMonitors(dir, f.Identity.ID)}
		s, m := n.eventMonitors, newMonitorScheduler(n)
		m.delay = func(time.Duration) time.Duration { return time.Second }
		var running, most atomic.Int32
		finish := make(chan struct{})
		m.probe = func(context.Context, *monitorProbe) monitorReading {
			most.Store(max(most.Load(), running.Add(1)))
			defer running.Add(-1)
			<-finish // However long cancelling takes.
			return monitorReading{state: "up"}
		}
		write := s.writeFile
		var fail atomic.Bool
		var attempts atomic.Int32
		s.writeFile = func(path string, value any) error {
			attempts.Add(1)
			if fail.Load() {
				return errors.New("disk full")
			}
			return write(path, value)
		}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() { m.run(ctx); close(stopped) }()
		set := func(owner string) {
			t.Helper()
			if _, err := s.set(t.Context(), owner, nil, eventMonitorFor("m", func(m *model.EventMonitor) { m.IntervalSeconds = 10 })); err != nil {
				t.Fatal(err)
			}
		}
		set("owner")
		time.Sleep(time.Second)
		synctest.Wait()
		if _, err := s.remove(t.Context(), "m"); err != nil {
			t.Fatal(err)
		}
		set("other")
		time.Sleep(time.Minute)
		synctest.Wait()
		if running.Load() != 1 || most.Load() != 1 || monitorStatus(t, n, "m").Probes != 0 {
			t.Fatal("overlapping probes", most.Load())
		}
		finish <- struct{}{}
		synctest.Wait()
		if running.Load() != 1 || monitorStatus(t, n, "m").Probes != 0 {
			t.Fatal("new monitor did not take its turn", running.Load())
		}
		finish <- struct{}{}
		time.Sleep(10 * time.Second)
		finish <- struct{}{} // Only counters change.
		synctest.Wait()
		if _, err := s.pause(t.Context(), "m"); err != nil {
			t.Fatal(err)
		}
		stored := func() uint64 { return openEventMonitors(dir, f.Identity.ID).list()[0].Status.Probes }
		if monitorStatus(t, n, "m").Probes != 2 || stored() != 1 {
			t.Fatal("counter was written at once", stored())
		}
		// A failed write has a deadline again.
		fail.Store(true)
		attempts.Store(0)
		time.Sleep(monitorFlushInterval)
		synctest.Wait()
		if attempts.Load() != 1 || stored() != 1 {
			t.Fatal("attempts", attempts.Load())
		}
		fail.Store(false)
		time.Sleep(monitorFlushInterval)
		synctest.Wait()
		if attempts.Load() != 2 || stored() != 2 {
			t.Fatal("counters were not written", attempts.Load(), stored())
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if attempts.Load() != 2 {
			t.Fatal("idle monitors are written", attempts.Load())
		}
		cancel()
		<-stopped
	})
}

// A line that ends where output was left out is not a line of the probe.
func TestMonitorTruncatedOutput(t *testing.T) {
	t.Parallel()
	long := strings.Repeat(" ", captureLimit)
	for _, tc := range []struct{ output, state string }{
		{"up\n" + long, "up"},
		{"up" + long + "\ndown\n", ""},
		{"up" + long, ""},
		{"up" + strings.Repeat(" ", captureHead-3) + "\n" + long, "up"},
		{"up" + strings.Repeat(" ", captureHead-2) + "\n" + long, ""},
	} {
		c := &capture{keepTail: true}
		_, _ = c.Write([]byte(tc.output))
		stdout, omitted := c.output()
		result := commandResult{Stdout: stdout, StdoutOmitted: omitted, Truncated: true, Usage: &model.CommandUsage{}}
		if reading := commandReading(model.EventStateStdout, result, nil); reading.state != tc.state || omitted == 0 {
			t.Errorf("%.8q of %d bytes: %q, %v", tc.output, len(tc.output), reading.state, reading.err)
		}
		// Truncated errors do not matter to it.
		result = commandResult{Stdout: "up", StderrOmitted: omitted, Truncated: true, Usage: &model.CommandUsage{}}
		if reading := commandReading(model.EventStateStdout, result, nil); reading.state != "up" {
			t.Error(reading.err)
		}
	}
}

// Permission to pause a monitor does not disclose it.
func TestMonitorPauseOnlyCaller(t *testing.T) {
	t.Parallel()
	client, worker, other := cluster(t, true, func(i int, cfg *Config) {
		if i == 1 {
			cfg.Allow = map[string][]string{"source": {"*"}, "consumer": {model.MonitorsPause}}
		}
	})
	manualProbes(worker)
	call(t, client, "worker", model.MonitorsSet, newProbeScript(t, "ok").monitor(t, "m", model.EventStateExit), nil)
	var result json.RawMessage
	call(t, other, "worker", model.MonitorsPause, map[string]any{"id": "m", "disabled": true}, &result)
	if string(result) != `{"id":"m","disabled":true}` {
		t.Fatal(string(result))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := testCall(t, other, ctx, "worker", model.MonitorsPause, map[string]any{"id": "m", "disabled": false}, nil); rpcCode(err) != "event_monitor_owned" || strings.Contains(err.Error(), "command") {
		t.Fatal(err)
	}
	if err := testCall(t, other, ctx, "worker", model.MonitorsList, map[string]any{}, nil); rpcCode(err) != model.EventNotAuthorized {
		t.Fatal(err)
	}
}

// manualProbes leaves a running node's first probes to probeNow: they are due
// after a whole interval, beyond the end of any test.
func manualProbes(nodes ...*Node) {
	for _, n := range nodes {
		n.eventMonitors.mu.Lock()
		n.monitorRuns.delay = func(interval time.Duration) time.Duration { return interval }
		n.eventMonitors.mu.Unlock()
	}
}

// probeNow makes a running node's monitor due, after any probe that is still
// finishing and would choose the next time itself.
func probeNow(t *testing.T, ctx context.Context, n *Node, id string) {
	t.Helper()
	s := n.eventMonitors
	eventually(t, ctx, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		rec := s.records[id]
		if rec == nil || s.probing[id] != nil {
			return false
		}
		rec.due = time.Now()
		s.wake()
		return true
	})
}

// A change on one worker runs a command on another.
func TestMonitorTriggersSubscribedAction(t *testing.T) {
	t.Parallel()
	client, source, consumer := cluster(t, true, nil)
	manualProbes(source)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	var healthy atomic.Bool
	healthy.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	var m model.EventMonitor
	call(t, client, "worker", model.MonitorsSet, map[string]any{"id": "vpn", "type": "vpn.state", "to": "fail", "probe": map[string]any{"capability": "http.request", "args": map[string]any{"url": server.URL}}}, &m)
	if m.Owner != testOrchestrator(t, client).owner.ID || m.State != model.EventStateStatus {
		t.Fatalf("%+v", m)
	}
	call(t, client, "worker", model.EventsShare, model.EventShare{ID: "vpn", Types: []string{"vpn.*"}, Readers: []string{consumer.Identity.ID}}, nil)
	call(t, client, "consumer", model.EventsSubscribe, map[string]any{"id": "restart-vpn", "source": source.Identity.ID, "types": []string{"vpn.state"},
		"action": map[string]any{"capability": "exec.run", "args": eventExecArgs(t)}}, nil)
	eventually(t, ctx, func() bool { return len(subscriptionState(t, consumer, "restart-vpn").Cursors) == 1 })
	probeNow(t, ctx, source, "vpn")
	eventually(t, ctx, func() bool { return monitorStatus(t, source, "vpn").State == "ok" })
	healthy.Store(false)
	probeNow(t, ctx, source, "vpn")
	eventually(t, ctx, func() bool { return subscriptionState(t, consumer, "restart-vpn").Fired == 1 })
	task, err := testWaitTask(t, client, ctx, "consumer", subscriptionState(t, consumer, "restart-vpn").LastTaskID)
	if err != nil || task.State != "succeeded" {
		t.Fatal(task.State, task.Error, err)
	}
	_, envelope := eventOutput(t, task.Result)
	var change monitorChange
	if err := json.Unmarshal(envelope.Data, &change); err != nil || change.Monitor != "vpn" || change.From != "ok" || change.To != "fail" || change.Detail == nil || *change.Detail != 503 || envelope.Type != "vpn.state" {
		t.Fatalf("%+v %v", envelope, err)
	}
	var entries []map[string]any
	call(t, client, "worker", model.MonitorsList, map[string]any{}, &entries)
	if len(entries) != 1 || entries[0]["state"] != "status" || entries[0]["status"].(map[string]any)["state"] != "fail" || entries[0]["status"].(map[string]any)["emitted"] != 1.0 {
		t.Fatalf("%+v", entries)
	}
	if len(source.tasks) != 0 {
		t.Fatal("probe left a task")
	}
}

// Only an account client, its exact grant or the local API manages monitors,
// with the authority a task of the probe's capability needs.
func TestMonitorAuthority(t *testing.T) {
	t.Parallel()
	client, worker, other := cluster(t, true, func(i int, cfg *Config) {
		if i == 1 {
			cfg.Allow = map[string][]string{"source": {"*"}, "consumer": {"monitors.*", "access.grant", "http.request"}}
		}
	})
	manualProbes(worker)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	script := newProbeScript(t, "ok")
	m := script.monitor(t, "vpn", model.EventStateExit)
	if err := testCall(t, other, ctx, "worker", model.MonitorsSet, m, nil); err == nil || !strings.Contains(err.Error(), "not authorized for exec.run") {
		t.Fatal("monitor bypassed allow for its probe", err)
	}
	grant := model.Delegation{Subject: "source", Method: model.MonitorsSet, Params: model.JSON(m)}
	if err := testCall(t, other, ctx, "worker", "access.grant", grant, nil); err == nil || !strings.Contains(err.Error(), "not authorized for exec.run") {
		t.Fatal("grant bypassed allow for the probe", err)
	}
	malformed := grant
	malformed.Params = json.RawMessage(`{"probe":{"capability":"http.request"},"x":1}`)
	if err := testCall(t, other, ctx, "worker", "access.grant", malformed, nil); err == nil || !strings.Contains(err.Error(), "invalid event monitor") {
		t.Fatal(err)
	}
	for _, method := range []string{model.MonitorsSet, model.MonitorsList, model.MonitorsRemove, model.MonitorsPause} {
		if err := client.Call(ctx, "worker", method, m, nil); err == nil || err.Error() != workerRefusal {
			t.Error("worker called", method, err)
		}
		if err := testCall(t, client, ctx, "worker", method, map[string]any{"id": "vpn", "disabled": true, "unknown": 1}, nil); err == nil || strings.Contains(err.Error(), "not_found") {
			t.Error("accepted unknown parameters for", method, err)
		}
	}
	call(t, client, "worker", "access.grant", grant, &grant)
	delegated := model.WithDelegations(ctx, []model.Delegation{grant})
	changed := m
	changed.IntervalSeconds = 10
	if err := client.Call(delegated, "worker", model.MonitorsSet, changed, nil); err == nil {
		t.Fatal("grant covered another monitor")
	}
	var stored model.EventMonitor
	if err := client.Call(delegated, "worker", model.MonitorsSet, m, &stored); err != nil || stored.Owner != testOrchestrator(t, client).owner.ID {
		t.Fatal(stored, err)
	}
	// Another authorized client may list, pause and remove, but not replace or
	// resume.
	web := model.EventMonitor{ID: "vpn", Type: "vpn.state", Probe: model.EventAction{Capability: "http.request", Args: json.RawMessage(`{"url":"http://127.0.0.1:1"}`)}}
	if err := testCall(t, other, ctx, "worker", model.MonitorsSet, web, nil); rpcCode(err) != "event_monitor_owned" {
		t.Fatal(err)
	}
	call(t, other, "worker", model.MonitorsPause, map[string]any{"id": "vpn", "disabled": true}, &stored)
	if err := testCall(t, other, ctx, "worker", model.MonitorsPause, map[string]any{"id": "vpn", "disabled": false}, nil); !stored.Disabled || rpcCode(err) != "event_monitor_owned" {
		t.Fatal(stored, err)
	}
	if err := testCall(t, client, ctx, "worker", model.MonitorsPause, map[string]any{"id": "vpn"}, nil); err == nil {
		t.Fatal("omitting disabled resumed the monitor")
	}
	call(t, client, "worker", model.MonitorsPause, map[string]any{"id": "vpn", "disabled": false}, nil)
	var entries []model.EventMonitorEntry
	call(t, other, "worker", model.MonitorsList, map[string]any{}, &entries)
	if len(entries) != 1 || entries[0].ID != "vpn" || entries[0].Disabled {
		t.Fatalf("%+v", entries)
	}
	var removed struct{ Removed bool }
	eventually(t, ctx, worker.pauseForUpdate)
	call(t, other, "worker", model.MonitorsRemove, map[string]any{"id": "vpn"}, &removed)
	worker.resumeAfterUpdate()
	if !removed.Removed || len(worker.eventMonitors.list()) != 0 {
		t.Fatal("not removed during maintenance")
	}
	if discoveryMethod(model.MonitorsList) || !observational(model.MonitorsList) || trackOperation(model.MonitorsList) || !requiresAdmission(model.MonitorsSet) || !requiresAdmission(model.MonitorsPause) || observational(model.MonitorsRemove) {
		t.Fatal("admission class of monitor methods")
	}
}

// An instruction-only node stores a monitor only through an exact grant, which
// needs the probe's capability too.
func TestMonitorOnInstructionOnlyNode(t *testing.T) {
	t.Parallel()
	script := newProbeScript(t, "ok")
	for _, allowed := range []bool{true, false} {
		f := newLifetimeFixture(t, true, true, nil, func(cfg *Config) {
			cfg.Allow = map[string][]string{"@orchestrator": {"monitors.*", "access.*"}}
			if allowed {
				cfg.Allow["@orchestrator"] = append(cfg.Allow["@orchestrator"], "exec.run")
			}
		})
		manualProbes(f.second)
		m := script.monitor(t, "vpn", model.EventStateExit)
		var stored model.EventMonitor
		// The client asks for the grant itself.
		err := f.client.Call(f.ctx, "second", model.MonitorsSet, m, &stored)
		if !allowed {
			if err == nil || !strings.Contains(err.Error(), "not authorized for exec.run") || len(f.second.eventMonitors.list()) != 0 {
				t.Fatal("grant conferred a capability its issuer lacks", err)
			}
			continue
		}
		if err != nil || stored.Owner == "" || stored.Owner == f.second.Identity.ID {
			t.Fatal(stored, err)
		}
		probeNow(t, f.ctx, f.second, "vpn")
		eventually(t, f.ctx, func() bool { return monitorStatus(t, f.second, "vpn").State == "ok" })
		if err := f.first.Call(f.ctx, "second", model.MonitorsRemove, map[string]any{"id": "vpn"}, nil); err == nil {
			t.Fatal("worker removed a monitor")
		}
		if err := f.client.Call(f.ctx, "second", model.MonitorsRemove, map[string]any{"id": "vpn"}, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// The fleet lock is asked again for every probe, for this node alone and with
// the principal that created the monitor.
func TestMonitorHonoursFleetLock(t *testing.T) {
	t.Parallel()
	f := newFleetVaultFixture(t, true)
	n := f.first
	manualProbes(n)
	script := newProbeScript(t, "ok up")
	set := func(id string) error {
		return f.client.Call(f.ctx, "first", model.MonitorsSet, script.monitor(t, id, model.EventStateStdout), nil)
	}
	if err := set("unlocked"); err != nil {
		t.Fatal(err)
	}
	f.allow([]*Node{f.second})
	if err := set("locked"); rpcCode(err) != model.FleetVaultDenied {
		t.Fatal(err)
	}
	f.allow([]*Node{f.first})
	if err := set("locked"); err != nil {
		t.Fatal(err)
	}
	local(t, f.ctx, n, model.MonitorsSet, script.monitor(t, "local", model.EventStateStdout), nil)
	probe := func(id string) model.EventMonitorState {
		t.Helper()
		before := monitorStatus(t, n, id).Probes
		probeNow(t, f.ctx, n, id)
		eventually(t, f.ctx, func() bool { return monitorStatus(t, n, id).Probes > before })
		return monitorStatus(t, n, id)
	}
	f.vault.take()
	if status := probe("locked"); status.State != "up" {
		t.Fatalf("%+v", status)
	}
	if asked := f.vault.take(); len(asked) != 1 || asked[0].KeyID != "key-1" || asked[0].OwnerID != "owner-1" || strings.Join(asked[0].MachineIDs, " ") != n.Identity.ID {
		t.Fatalf("%+v", asked)
	}
	if status := probe("unlocked"); status.State != "" || status.ProbeErrors != 1 || !strings.Contains(status.LastError, "its owner must create it again") {
		t.Fatalf("%+v", status)
	}
	// The local API acts on its own node, which the lock does not cover.
	if status := probe("local"); status.State != "up" {
		t.Fatalf("%+v", status)
	}
	// Creating the same definition again records the principal.
	if err := set("unlocked"); err != nil {
		t.Fatal(err)
	}
	if status := probe("unlocked"); status.State != "up" || status.LastError != "" {
		t.Fatalf("%+v", status)
	}
	script.set(t, "ok down")
	n.eventMonitors.records["locked"].lock.age(standingFresh, standingFresh)
	for _, change := range []func(*fakeFleetVault){
		func(v *fakeFleetVault) { v.denyStable = true },
		func(v *fakeFleetVault) { v.denyStable, v.fail = false, errors.New("gateway unreachable") },
	} {
		f.vault.set(change)
		if status := probe("locked"); status.State != "up" || status.Emitted != 0 || status.LastError == "" {
			t.Fatalf("%+v", status)
		}
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	if again := openEventMonitors(filepath.Dir(n.eventMonitors.path), n.Identity.ID); *again.records["locked"].Principal != (standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"}) || again.records["local"].Principal != nil {
		t.Fatal("principal was not stored")
	}
}

// A running probe ends with its monitor and with its node, and neither is a
// reading.
func TestMonitorProbeEndsWithRemovalAndShutdown(t *testing.T) {
	_, n, _ := cluster(t, true, nil)
	manualProbes(n)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	for _, id := range []string{"removed", "stopped"} {
		script := newProbeScript(t, "ok")
		local(t, ctx, n, model.MonitorsSet, script.monitor(t, id, model.EventStateExit), nil)
		probeNow(t, ctx, n, id)
		eventually(t, ctx, func() bool { return monitorStatus(t, n, id).State == "ok" })
		script.set(t, "sleep ")
		probeNow(t, ctx, n, id)
		eventually(t, ctx, script.started)
		begun := time.Now()
		if id == "removed" {
			local(t, ctx, n, model.MonitorsRemove, map[string]string{"id": id}, nil)
			eventually(t, ctx, func() bool { return probingCount(n) == 0 })
		} else if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(begun); elapsed > 10*time.Second {
			t.Fatal(id, "waited for the probe", elapsed)
		}
	}
	if probingCount(n) != 0 || !n.work.StopBackground(ctx) {
		t.Fatal("probe outlived the node")
	}
	again := openEventMonitors(filepath.Dir(n.eventMonitors.path), n.Identity.ID)
	if entries := again.list(); len(entries) != 1 || entries[0].Status.State != "ok" || entries[0].Status.Probes != 1 || entries[0].Status.LastError != "" {
		t.Fatalf("%+v", entries)
	}
}
