package node

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/model"
)

const (
	monitorProbes = 4 // Concurrent probes, at most one per monitor.
	monitorIdle   = time.Hour
)

var errMonitorChanged = errors.New("the monitor was changed, paused or removed, or has expired")

func (n *Node) monitorMethod(ctx context.Context, caller, owner, method string, args json.RawMessage) (any, error) {
	switch method {
	case model.MonitorsSet:
		var m model.EventMonitor
		if err := model.DecodeParams(args, &m); err != nil {
			return nil, fmt.Errorf("invalid event monitor: %w", err)
		}
		if err := model.ValidateEventProbeCapability(m.Probe.Capability); err != nil {
			return nil, err
		}
		if err := n.authorizeStanding(ctx, caller, m.Probe.Capability); err != nil {
			return nil, err
		}
		return n.eventMonitors.set(ctx, owner, standingPrincipalFor(ctx), m)
	case model.MonitorsList:
		if err := model.DecodeParams(args, &struct{}{}); err != nil {
			return nil, fmt.Errorf("invalid event monitor listing: %w", err)
		}
		return n.eventMonitors.list(), nil
	case model.MonitorsRemove:
		var q model.EventIDRequest
		if err := model.DecodeParams(args, &q); err != nil {
			return nil, fmt.Errorf("invalid event monitor removal: %w", err)
		}
		if err := q.Validate(); err != nil {
			return nil, err
		}
		removed, err := n.eventMonitors.remove(ctx, q.ID)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"removed": removed}, nil
	case model.MonitorsPause:
		var q model.EventPauseRequest
		if err := model.DecodeParams(args, &q); err != nil {
			return nil, fmt.Errorf("invalid event monitor pause: %w", err)
		}
		if err := q.Validate(); err != nil {
			return nil, err
		}
		var err error
		if *q.Disabled {
			_, err = n.eventMonitors.pause(ctx, q.ID)
		} else {
			_, err = n.eventMonitors.resume(ctx, owner, q.ID)
		}
		if err != nil {
			return nil, err
		}
		return q, nil // Permission to pause does not cover the definition.
	}
	return nil, errors.New("unknown monitor method")
}

// monitorScheduler runs each monitor's probe at its interval and emits an event
// when the observed state changes. It owns no more than monitorProbes
// goroutines, which end before run returns.
type monitorScheduler struct {
	node     *Node
	monitors *eventMonitors
	// Tests replace these. delay spreads first probes over the interval.
	delay func(interval time.Duration) time.Duration
	probe func(context.Context, *monitorProbe) monitorReading
}

// monitorProbe is one run of a definition.
type monitorProbe struct {
	storedEventMonitor
	rec     *eventMonitor
	version uint64
	ctx     context.Context // Ends when the definition changes or expires or the node stops.
	cancel  context.CancelFunc
	started time.Time
	binding *fleetVaultBinding // The fleet lock's decision for this run.
}

// standing is what the fleet lock has to allow for this run.
func (p *monitorProbe) standing() standingRule {
	return standingRule{p.Owner, p.Principal, p.version, p.ctx, nil, &p.rec.lock}
}

// monitorReading is what a probe found. An empty state means unknown: the probe
// did not run to a result, for the reason in err.
type monitorReading struct {
	state  string
	detail *int // Exit code or HTTP status.
	err    error
}

func newMonitorScheduler(n *Node) *monitorScheduler {
	m := &monitorScheduler{node: n, monitors: n.eventMonitors, delay: func(interval time.Duration) time.Duration { return rand.N(interval) }}
	m.probe = m.runProbe
	return m
}

// run keeps no clock of its own: due times compare by the monotonic clock, and
// the next one always lies ahead, so a suspended machine probes once when it
// wakes rather than once for every missed interval.
func (m *monitorScheduler) run(ctx context.Context) {
	defer m.monitors.close()
	var probes sync.WaitGroup
	defer probes.Wait()
	next := time.NewTimer(0)
	defer next.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.monitors.wakeup:
		case <-next.C:
		}
		wait, due := m.next(ctx)
		for _, probe := range due {
			probes.Go(func() { m.tick(probe) })
		}
		next.Reset(wait)
	}
}

// next reserves the probes to start now, longest waiting first, and returns when
// to look again.
func (m *monitorScheduler) next(ctx context.Context) (wait time.Duration, probes []*monitorProbe) {
	s := m.monitors
	s.mu.Lock()
	defer s.mu.Unlock()
	wait = monitorIdle
	if ctx.Err() != nil {
		return wait, nil
	}
	wall, now := s.now(), time.Now()
	var due []*eventMonitor
	for _, rec := range s.records {
		if rec.Disabled || rec.Expired(wall) {
			continue
		}
		if rec.due.IsZero() {
			rec.due = now.Add(m.delay(time.Duration(rec.IntervalSeconds) * time.Second))
		}
		switch {
		case s.probing[rec.ID] != nil: // Its end wakes the scheduler.
		case rec.due.After(now):
			wait = min(wait, rec.due.Sub(now))
		default:
			due = append(due, rec)
		}
	}
	switch {
	case s.write != nil || s.flush.IsZero(): // The end of a write wakes the scheduler.
	case s.flush.After(now):
		wait = min(wait, s.flush.Sub(now))
	default:
		s.writeLocked()
	}
	slices.SortFunc(due, func(a, b *eventMonitor) int { return a.due.Compare(b.due) })
	// A finishing probe looks for what remains.
	due = due[:min(len(due), monitorProbes-len(s.probing))]
	for _, rec := range due {
		probes = append(probes, m.beginLocked(ctx, rec, now))
	}
	return wait, probes
}

// Caller holds monitors.mu.
func (m *monitorScheduler) beginLocked(ctx context.Context, rec *eventMonitor, now time.Time) *monitorProbe {
	p := &monitorProbe{storedEventMonitor: rec.storedEventMonitor, rec: rec, version: rec.version, started: now}
	if p.Expires == nil {
		p.ctx, p.cancel = context.WithCancel(ctx)
	} else {
		p.ctx, p.cancel = context.WithDeadline(ctx, *p.Expires)
	}
	m.monitors.probing[p.ID] = p
	return p
}

// tick runs one probe and announces the change it completes. A maintenance
// reservation or a lease can cancel it and then waits for its end.
func (m *monitorScheduler) tick(p *monitorProbe) {
	defer m.finish(p)
	s := m.monitors
	// The same admission covers announcing and probing: the ticket, the lease and
	// the fleet lock. Work that has to end for maintenance or a lease ends with
	// the ticket. Writing the state file is not part of it.
	ctx, release, err := m.node.enterBackground(p.ctx)
	if err != nil {
		s.observe(p, unknownReading(err))
		return
	}
	defer release()
	if p.binding, err = m.node.standingAdmission(ctx, p.standing(), nil); err != nil {
		if ctx.Err() != nil {
			err = errGaveWay
		}
		s.observe(p, unknownReading(err))
		return
	}
	// A change left over from a stop or a failed write comes first. What the
	// probe finds now may already be the next one.
	if !m.announce(ctx, p) {
		return
	}
	reading := m.probe(ctx, p)
	if reading.state == "" && ctx.Err() != nil {
		reading.err = errGaveWay
	}
	if s.observe(p, reading) {
		m.announce(ctx, p)
	}
}

// finish schedules the next probe at the first multiple of the interval that is
// still ahead.
func (m *monitorScheduler) finish(p *monitorProbe) {
	p.cancel()
	s := m.monitors
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.probing, p.ID)
	if p.rec.version == p.version {
		interval := time.Duration(p.IntervalSeconds) * time.Second
		p.rec.due = p.started.Add((time.Since(p.started)/interval + 1) * interval)
	}
	s.wake()
}

// announce stores the event of a pending change and then makes the new state
// current. It reports whether nothing is pending any more. The change itself is
// stored first, and its event has an ID of its own, so that however this ends, a
// later attempt stores the same event or finds it.
func (m *monitorScheduler) announce(ctx context.Context, p *monitorProbe) bool {
	s := m.monitors
	pending, id := s.pending(p)
	if pending == nil {
		return true
	}
	if pending.Type != p.Type || !announces(p.EventMonitor, pending.Change.From, pending.Change.To) {
		// Observed under a definition that announced something else. If its event
		// was stored, this is the new state. If not, the present definition has
		// yet to observe the change.
		s.settle(p, pending, m.node.events.holds(id), nil)
		return true
	}
	if err := s.save(ctx, false); err != nil {
		if ctx.Err() == nil {
			s.emitFailed(p, pending, err)
		}
		return false
	}
	err := m.renew(ctx, p) // The probe and storing the change can take long.
	var data []byte
	if err == nil {
		data, err = json.Marshal(pending.Change)
	}
	if err == nil {
		_, err = m.node.emitEventWhile(ctx, func() (func(), error) { return s.commit(ctx, p) }, pending.Type, data, id, "monitor:"+p.ID, 0)
	}
	var rpc *model.RPCError
	switch {
	case err == nil || errors.As(err, &rpc) && rpc.Code == model.EventConflict:
		// Nothing else uses this ID, so a conflict means an earlier version of
		// Control stored the event in another form.
		s.settle(p, pending, true, nil)
	case errors.As(err, &rpc) && rpc.Code == model.EventRateLimited:
		// Waiting would only add to what exceeds the limit. The event is lost and
		// the state advances.
		s.settle(p, pending, true, err)
	case ctx.Err() != nil || errors.Is(err, errMonitorChanged):
		return false
	default:
		s.emitFailed(p, pending, err)
		return false
	}
	return true
}

// renew asks the fleet lock again if what it allowed for this run does not hold any
// more. Caller holds no lock.
func (m *monitorScheduler) renew(ctx context.Context, p *monitorProbe) error {
	if p.binding.stillAllowed() {
		return nil
	}
	binding, err := m.node.standingAdmission(ctx, p.standing(), nil)
	if err == nil {
		p.binding = binding
	}
	return err
}

func announces(m model.EventMonitor, from, to string) bool {
	return (m.From == "" || m.From == from) && (m.To == "" || m.To == to)
}

// commit is the last decision on an event, with the log's writer held: the
// definition is in effect, and what the fleet lock allowed still holds. Otherwise
// the change stays pending for the next run. The definition cannot change, and no
// change of it returns, before the event is stored or refused.
func (s *eventMonitors) commit(ctx context.Context, p *monitorProbe) (func(), error) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := s.liveLocked(p, now); err != nil {
		return nil, err
	}
	if !p.binding.stillAllowed() {
		return nil, errAskAgain
	}
	return s.commitLocked(p.ID), nil
}

// liveLocked reports whether the definition a probe belongs to is still in
// effect.
func (s *eventMonitors) liveLocked(p *monitorProbe, now time.Time) error {
	if p.ctx.Err() != nil || s.records[p.ID] != p.rec || p.rec.version != p.version || p.rec.Expired(now) {
		return errMonitorChanged
	}
	return nil
}

// pending returns the change to announce and its event ID, which depends only on
// the series of observations and the number of the change in it.
func (s *eventMonitors) pending(p *monitorProbe) (*pendingMonitorChange, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := p.rec.state
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%d", state.Instance, state.Baseline, state.Occurrence))
	return state.Pending, hex.EncodeToString(sum[:16])
}

// observe accounts for a reading, unless its definition is no longer in effect.
// A completed change becomes pending, or the state at once when the definition
// does not announce it.
func (s *eventMonitors) observe(p *monitorProbe, reading monitorReading) bool {
	now := s.now().UTC().Round(0)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.liveLocked(p, now) != nil || !model.ValidEventTime(now) {
		return false
	}
	state := &p.rec.state
	before := *state
	state.Probes++
	state.LastProbeAt, state.LastError = now, ""
	if reading.state == "" {
		state.ProbeErrors++
		state.LastError = printable(reading.err.Error(), maxEventErrorBytes)
		state.forget()
	} else if state.read(reading.state, p.StableCount, now) {
		if announces(p.EventMonitor, state.State, state.Candidate) {
			state.Occurrence++
			state.Pending = &pendingMonitorChange{Type: p.Type, Since: state.CandidateSince,
				Change: monitorChange{Monitor: p.ID, Title: p.Title, From: state.State, To: state.Candidate, Since: state.Since, Detail: reading.detail}}
		} else {
			state.State, state.Since = state.Candidate, state.CandidateSince
		}
		state.forget()
	}
	s.touchLocked(before.observed() != state.observed())
	return true
}

// settle ends a pending change. happened makes it the state; err is set when its
// event was given up. The definition can have been replaced meanwhile by one
// that still observes the same thing.
func (s *eventMonitors) settle(p *monitorProbe, pending *pendingMonitorChange, happened bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := &p.rec.state
	if state.Pending != pending {
		return
	}
	state.Pending, state.EmitError = nil, ""
	if happened {
		state.State, state.Since = pending.Change.To, pending.Since
	}
	if err != nil {
		state.EmitError = emitFailure(err)
	} else if happened {
		state.Emitted++
	}
	s.touchLocked(true)
}

// emitFailed records why a pending change is not announced yet.
func (s *eventMonitors) emitFailed(p *monitorProbe, pending *pendingMonitorChange, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := &p.rec.state; state.Pending == pending && state.EmitError != emitFailure(err) {
		state.EmitError = emitFailure(err)
		s.touchLocked(true)
	}
}

func emitFailure(err error) string { return printable("emit event: "+err.Error(), maxEventErrorBytes) }

func unknownReading(err error) monitorReading { return monitorReading{err: err} }

// runProbe invokes the probe as a synchronous call of the monitor's owner, with
// no caller. Nothing it finds in the way of running is a result. ctx belongs to
// the admission of the tick.
func (m *monitorScheduler) runProbe(ctx context.Context, p *monitorProbe) monitorReading {
	n := m.node
	if err := validateProbePort(p.Probe); err != nil {
		return unknownReading(err)
	}
	// The owner without a grant: nothing this starts can call this node or
	// another one.
	ctx = context.WithValue(ctx, authorityContextKey{}, authority{owner: p.Owner, vault: p.binding, lifetime: p.ctx})
	ctx = context.WithValue(ctx, activityContextKey{}, activityContext{owner: p.Owner})
	activity := n.beginActivity(ctx, monitorActivity, p.Probe.Capability, p.Owner, "")
	defer activity.finish(nil)
	// Waiting for a slot does not use up the probe's own time. A slow target and
	// a busy node must not look alike.
	timeout := time.Duration(p.Probe.TimeoutSeconds) * time.Second
	waiting, stop := context.WithTimeout(ctx, timeout)
	provider, leave, err := n.enterProvider(waiting, p.Probe.Capability, activity, true)
	stop()
	if err != nil {
		return unknownReading(fmt.Errorf("probe did not start: %w", err))
	}
	defer leave()
	// The decision of the tick can have ended during the wait.
	err = m.renew(ctx, p)
	if err = cmp.Or(ctx.Err(), err); err != nil {
		return unknownReading(err)
	}
	outcome := &httpOutcome{}
	runCtx, cancel := context.WithTimeout(withHTTPOutcome(ctx, outcome), timeout)
	defer cancel()
	value, runErr := provider.Run(runCtx, p.Probe.Args, Execution{Dir: n.Config.WorkDir, Log: io.Discard, Owner: p.Owner})
	if ctx.Err() != nil {
		return unknownReading(ctx.Err())
	}
	if p.Probe.Capability == "http.request" {
		return outcome.reading(runErr)
	}
	if runErr != nil && runCtx.Err() != nil {
		return unknownReading(fmt.Errorf("probe did not finish within %s", timeout))
	}
	return commandReading(p.State, value, runErr)
}

// commandReading derives a state from an exec.run result. Only an exit status
// the program itself returned counts. Usage tells one from a result that was
// never filled in, and a program that could not start or was killed by a signal
// has a negative code.
func commandReading(mode string, value any, err error) monitorReading {
	result, ok := value.(commandResult)
	if !ok || result.Usage == nil || result.ExitCode < 0 {
		if err == nil {
			err = errors.New("probe returned no exit status")
		}
		return unknownReading(err)
	}
	reading := monitorReading{state: model.EventStateOK, detail: &result.ExitCode}
	if result.ExitCode != 0 {
		reading.state = model.EventStateFail
		return reading
	}
	if mode != model.EventStateStdout {
		return reading
	}
	if err != nil {
		// The output is incomplete or was withheld.
		return unknownReading(err)
	}
	line, _, ended := strings.Cut(result.Stdout, "\n")
	if result.StdoutOmitted != 0 && (!ended || len(line) >= strings.Index(result.Stdout, omissionMarker(result.StdoutOmitted))) {
		// The line end belongs to the marker that replaced part of the output.
		return unknownReading(errors.New("the first output line is incomplete"))
	}
	reading.state = strings.TrimSpace(line)
	if !model.ValidEventMonitorOutput(reading.state) {
		return unknownReading(fmt.Errorf("the first output line must be 1-%d printable ASCII characters", model.MaxEventMonitorStateBytes))
	}
	return reading
}

// httpOutcome is what http.request learned from the network, however its result
// is reported: the provider masks errors into plain text and refuses large
// bodies.
type httpOutcome struct {
	attempted bool // A connection was requested for a valid request.
	failed    bool // The exchange broke off.
	status    int
}

type httpOutcomeKey struct{}

func withHTTPOutcome(ctx context.Context, outcome *httpOutcome) context.Context {
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GetConn: func(string) { outcome.attempted = true }})
	return context.WithValue(ctx, httpOutcomeKey{}, outcome)
}

// reportHTTPOutcome records the response status and whether reading failed for
// a monitor, like reportCommandUsage does for a task.
func reportHTTPOutcome(ctx context.Context, status int, err error) {
	if outcome, ok := ctx.Value(httpOutcomeKey{}).(*httpOutcome); ok {
		outcome.status, outcome.failed = status, err != nil
	}
}

// reading derives a state from an http.request. Refused arguments, secrets and
// URLs never reach the network and say nothing about the target.
func (o *httpOutcome) reading(err error) monitorReading {
	var status *int
	if o.status != 0 {
		status = &o.status
	}
	switch {
	case o.failed && o.attempted:
		return monitorReading{state: model.EventStateFail, detail: status}
	case o.failed || o.status == 0:
		if err == nil {
			err = errors.New("probe returned no HTTP status")
		}
		return unknownReading(err)
	case o.status >= 200 && o.status < 400:
		return monitorReading{state: model.EventStateOK, detail: status}
	}
	return monitorReading{state: model.EventStateFail, detail: status}
}
