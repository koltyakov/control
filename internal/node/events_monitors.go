package node

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

const (
	maxMonitorStateBytes = 1 << 20
	// monitorFlushInterval is how long a changed state file may stay unwritten.
	// What was observed is written at once; counters alone wait this long, and
	// so does repeating a failed write when nothing else is observed.
	monitorFlushInterval = 5 * time.Minute
)

// storedEventMonitor is one record of the definitions file. Instance names what
// is observed: it changes with the probe or the way its result becomes a state,
// and states of another instance are not comparable.
type storedEventMonitor struct {
	model.EventMonitor
	Instance  string             `json:"instance"`
	Principal *standingPrincipal `json:"principal,omitempty"`
}

// storedMonitorState is one record of the state file. LastError describes the
// last probe; EmitError an event that could not be stored.
type storedMonitorState struct {
	model.EventMonitorState
	Instance string `json:"instance"`
	// Baseline names this series of observations. Together with Occurrence, the
	// number of changes to announce so far, it identifies each change. A state
	// that had to be discarded starts another series, so that its numbers never
	// name two changes.
	Baseline   string `json:"baseline"`
	Occurrence uint64 `json:"occurrence,omitempty"`
	// Candidate is a new state seen in the last Count readings, since
	// CandidateSince.
	Candidate      string    `json:"candidate,omitempty"`
	CandidateSince time.Time `json:"candidateSince,omitzero"`
	Count          int       `json:"count,omitempty"`
	// Pending is the latest change until its event is stored. It is never
	// modified.
	Pending   *pendingMonitorChange `json:"pending,omitempty"`
	EmitError string                `json:"emitError,omitempty"`
}

// pendingMonitorChange is a confirmed change as it will be announced. It is
// durable before its event is, so the event stays the same however often the
// node stops in between.
//
// The event log itself tells whether the event was stored. If the node stops
// between storing it and settling the change, and stays down until the event has
// left retention, the change is announced a second time. Keeping a receipt
// elsewhere would only move that limit.
type pendingMonitorChange struct {
	Type   string        `json:"type"`
	Change monitorChange `json:"change"`
	Since  time.Time     `json:"since"` // When the new state began.
}

// monitorChange is the data of a monitor's event.
type monitorChange struct {
	Monitor string    `json:"monitor"`
	Title   string    `json:"title,omitempty"`
	From    string    `json:"from"`
	To      string    `json:"to"`
	Since   time.Time `json:"since"` // When From began.
	Detail  *int      `json:"detail,omitempty"`
}

func newMonitorState(instance string) storedMonitorState {
	return storedMonitorState{Instance: instance, Baseline: identity.NewID()}
}

// read accounts for a known reading. It reports whether the candidate has now
// been seen often enough to become the state.
func (s *storedMonitorState) read(state string, stable int, now time.Time) bool {
	switch state {
	case s.State:
		s.forget()
		return false
	case s.Candidate:
	default:
		if s.State == "" {
			s.State, s.Since = state, now
			return false
		}
		s.Candidate, s.CandidateSince, s.Count = state, now, 0
	}
	s.Count = min(s.Count+1, stable)
	return s.Count == stable
}

// forget drops the candidate: its readings were not consecutive.
func (s *storedMonitorState) forget() { s.Candidate, s.CandidateSince, s.Count = "", time.Time{}, 0 }

// observed is the state without the counters that change with every probe.
func (s storedMonitorState) observed() storedMonitorState {
	s.LastProbeAt, s.Probes, s.ProbeErrors = time.Time{}, 0, 0
	return s
}

// validate checks a restored state against its definition. Continuing from a
// state that was never observed would announce a change that never happened.
func (s storedMonitorState) validate(m model.EventMonitor) error {
	moment := func(t time.Time) bool { return !t.IsZero() && model.ValidEventTime(t) }
	switch {
	case !model.ValidEventID(s.Baseline):
		return errors.New("no baseline")
	case !model.ValidEventTime(s.LastProbeAt) || len(s.LastError) > maxEventErrorBytes || len(s.EmitError) > maxEventErrorBytes:
		return errors.New("invalid probe record")
	case s.State == "":
		if !s.Since.IsZero() || s.Candidate != "" || s.Count != 0 || !s.CandidateSince.IsZero() || s.Occurrence != 0 || s.Pending != nil {
			return errors.New("details of a state that is missing")
		}
		return nil
	case !m.Observes(s.State) || !moment(s.Since):
		return errors.New("a state this monitor cannot have observed")
	case s.Candidate == "":
		if s.Count != 0 || !s.CandidateSince.IsZero() {
			return errors.New("details of a candidate that is missing")
		}
	case !m.Observes(s.Candidate) || s.Candidate == s.State || !moment(s.CandidateSince) || s.Count < 1 || s.Count > model.MaxEventMonitorStableCount || s.Pending != nil:
		return errors.New("inconsistent candidate")
	}
	if p := s.Pending; p != nil {
		if s.Occurrence == 0 || !model.ValidEventType(p.Type) || model.ReservedEventType(p.Type) || !moment(p.Since) ||
			p.Change.Monitor != m.ID || p.Change.From != s.State || !p.Change.Since.Equal(s.Since) || p.Change.To == s.State || !m.Observes(p.Change.To) {
			return errors.New("inconsistent pending change")
		}
	}
	return nil
}

// eventMonitor is a live definition. Its fields are protected by
// eventMonitors.mu.
type eventMonitor struct {
	storedEventMonitor
	version uint64 // Changes with the definition.
	state   storedMonitorState
	// due is the next probe, or zero until the scheduler has chosen one for this
	// version.
	due  time.Time
	lock standingMemory
}

// eventMonitors holds this node's monitors. Changing, pausing or removing one
// ends the probe that is running. Observed state has its own file.
type eventMonitors struct {
	standingSet[storedEventMonitor]
	statePath string
	self      string
	now       func() time.Time
	writeFile func(path string, value any) error // store.Write; tests inject faults in state writes.
	wakeup    chan struct{}                      // Wakes the scheduler.

	// Protected by mu.
	records map[string]*eventMonitor
	// probing holds the running probe of each ID until it has ended, whatever
	// became of its definition. A monitor created again under the same ID waits
	// for it.
	probing map[string]*monitorProbe
	// touched counts changes of the states, and observed is its value after the
	// last one that was more than a counter. The file holds them up to flushed.
	touched, observed, flushed uint64
	write                      *monitorStateWrite // In progress; there is never more than one.
	flush                      time.Time          // When to write at the latest; zero without changes.
	writeFailed                bool
	closed                     bool
}

// monitorStateWrite is one attempt to write the state file.
type monitorStateWrite struct {
	states map[string]storedMonitorState
	covers uint64 // Value of touched.
	done   chan struct{}
	err    error // Set before done is closed.
}

// openEventMonitors never fails. Definitions that cannot be read are moved aside
// and nothing is probed until their owners create them again.
func openEventMonitors(dir, self string) *eventMonitors {
	s := &eventMonitors{
		statePath: filepath.Join(dir, "monitor-state.json"), self: self, now: time.Now, writeFile: store.Write,
		wakeup: make(chan struct{}, 1), records: map[string]*eventMonitor{}, probing: map[string]*monitorProbe{},
	}
	s.standingSet = newStandingSet(filepath.Join(dir, "monitors.json"), maxEventDefinitionsBytes,
		eventRefused("event_monitor_limit", fmt.Sprintf("this node's event monitors would exceed %d bytes; shorten probe arguments or remove one first", maxEventDefinitionsBytes)),
		monitorID, s.definitionsLocked)
	s.paused = func(m storedEventMonitor) storedEventMonitor { m.Disabled = true; return m }
	s.drop = func(id string) {
		if rec := s.records[id]; rec != nil {
			s.dropLocked(rec)
		}
	}
	records, err := readMonitorDefinitions(s.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("event monitors are unreadable; nothing is monitored until they are created again", "path", s.path, "error", err)
			if err := store.MoveAside(s.path); err != nil {
				slog.Warn("move unreadable event monitors aside", "path", s.path, "error", err)
			}
		}
		return s
	}
	s.records = records
	states, err := readMonitorStates(s.statePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("event monitor state is unreadable; every monitor starts from a new baseline", "path", s.statePath, "error", err)
		if err := store.MoveAside(s.statePath); err != nil {
			slog.Warn("move unreadable event monitor state aside", "path", s.statePath, "error", err)
		}
	}
	for id, state := range states {
		rec := s.records[id]
		if rec == nil || rec.Instance != state.Instance {
			continue
		}
		if err := state.validate(rec.EventMonitor); err != nil {
			slog.Warn("event monitor state is damaged; the monitor starts from a new baseline", "monitor", id, "error", err)
			continue
		}
		rec.state = state
	}
	return s
}

func monitorID(m storedEventMonitor) string { return m.ID }

func readMonitorDefinitions(path string) (map[string]*eventMonitor, error) {
	data, err := readBoundedFile(path, maxEventDefinitionsBytes)
	if err != nil {
		return nil, err
	}
	var stored []storedEventMonitor
	if err := model.DecodeParams(data, &stored); err != nil {
		return nil, err
	}
	if len(data) == 0 || stored == nil || len(stored) > model.MaxEventMonitors {
		return nil, errors.New("missing or too many records")
	}
	records := make(map[string]*eventMonitor, len(stored))
	for _, m := range stored {
		if records[m.ID] != nil || m.Owner == "" || m.Instance == "" || m.Created.IsZero() || !model.ValidEventTime(m.Created) || m.Validate() != nil || validateProbe(m.Probe) != nil {
			return nil, fmt.Errorf("invalid record %q", bounded(m.ID, 64))
		}
		m.EventMonitor = m.Normalize()
		records[m.ID] = &eventMonitor{storedEventMonitor: m, state: newMonitorState(m.Instance)}
	}
	return records, nil
}

func readMonitorStates(path string) (map[string]storedMonitorState, error) {
	data, err := readBoundedFile(path, maxMonitorStateBytes)
	if err != nil {
		return nil, err
	}
	var states map[string]storedMonitorState
	if err := model.DecodeParams(data, &states); err != nil {
		return nil, err
	}
	if len(data) == 0 || states == nil {
		return nil, errors.New("missing records")
	}
	return states, nil
}

// validateProbe refuses probes that could never produce a reading. The provider
// checks everything else whenever it runs.
func validateProbe(probe model.EventAction) error {
	var input struct {
		Command    string            `json:"command"`
		URL        string            `json:"url"`
		Env        map[string]string `json:"env"`
		EnvSecrets map[string]string `json:"envSecrets"`
	}
	if len(probe.Args) != 0 {
		if err := json.Unmarshal(probe.Args, &input); err != nil {
			return fmt.Errorf("invalid monitor probe: %w", err)
		}
	}
	if probe.Capability == "exec.run" {
		if input.Command == "" {
			return errors.New("an exec.run probe requires a command")
		}
		return validateActionEnv(input.Env, input.EnvSecrets)
	}
	if probe.Capability == "http.request" && input.URL == "" {
		return errors.New("an http.request probe requires a url")
	}
	return nil
}

// validateProbePort refuses a port no server can have. A URL accepts any number,
// and only dialing would notice, which looks like a target that is down.
func validateProbePort(probe model.EventAction) error {
	var input struct {
		URL string `json:"url"`
	}
	if probe.Capability != "http.request" || json.Unmarshal(probe.Args, &input) != nil {
		return nil // The provider refuses malformed arguments.
	}
	if target, err := url.Parse(input.URL); err == nil && target.Port() != "" {
		if port, err := strconv.ParseUint(target.Port(), 10, 16); err != nil || port == 0 {
			return fmt.Errorf("invalid port %s in the probe's url", bounded(target.Port(), 16))
		}
	}
	return nil
}

func (s *eventMonitors) list() []model.EventMonitorEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := make([]model.EventMonitorEntry, 0, len(s.records))
	for _, rec := range s.records {
		status := rec.state.EventMonitorState
		status.LastError = cmp.Or(status.LastError, rec.state.EmitError)
		entries = append(entries, model.EventMonitorEntry{EventMonitor: rec.EventMonitor, Status: status})
	}
	for id, m := range s.removing {
		if s.records[id] == nil {
			m.Expires = ended(m.Created)
			entries = append(entries, model.EventMonitorEntry{EventMonitor: m.EventMonitor, Status: model.EventMonitorState{LastError: removalPending}})
		}
	}
	return sortedByID(entries, func(e model.EventMonitorEntry) string { return e.ID })
}

// Caller holds mu.
func (s *eventMonitors) definitionsLocked() []storedEventMonitor {
	definitions := make([]storedEventMonitor, 0, len(s.records))
	for _, rec := range s.records {
		definitions = append(definitions, rec.storedEventMonitor)
	}
	return sortedByID(definitions, monitorID)
}

// changedLocked puts a changed, paused or removed definition into effect: its
// running probe ends without a reading, and a new one is scheduled. Caller holds
// mu.
func (s *eventMonitors) changedLocked(rec *eventMonitor) {
	s.revision++
	rec.version, rec.due = s.revision, time.Time{}
	if p := s.probing[rec.ID]; p != nil {
		p.cancel()
	}
	s.wake()
}

func (s *eventMonitors) wake() {
	select {
	case s.wakeup <- struct{}{}:
	default:
	}
}

// put stores next and puts it into effect, in the place of reclaimed. Caller holds
// writing, which release ends before put waits for anything but the file.
func (s *eventMonitors) put(ctx context.Context, release func(), next storedEventMonitor, resuming bool, reclaimed ...string) error {
	var version uint64 // Of the definition, if it took effect.
	var changed *eventMonitor
	adopted, steps, err := s.adoptAs(ctx, next, func(next storedEventMonitor) {
		rec := s.records[next.ID]
		if rec == nil {
			rec = &eventMonitor{}
			s.records[next.ID] = rec
		}
		if rec.state.Instance != next.Instance {
			rec.state = newMonitorState(next.Instance)
			s.touchLocked(true)
		}
		rec.storedEventMonitor = next
		s.changedLocked(rec)
		changed, version = rec, rec.version
	}, nil, reclaimed...)
	if !adopted {
		return err // Nothing was replaced.
	}
	release()
	// With the clock set back during the write, a reclaimed one can have begun a step.
	record := fmt.Sprintf("event monitor %q", next.ID)
	return s.settled(ctx, err, steps, monitorEventStep, record+" is in effect", func() (string, string) {
		rec := s.records[next.ID]
		exists := rec != nil
		return overtakenBy(record, "event_monitor_not_found", exists, rec == changed, exists && rec.Disabled && !next.Disabled, false, exists && rec.version != version && !resuming)
	})
}

const monitorEventStep = "an event that an earlier definition was recording"

func eventMonitorOwned(id string) error {
	return eventRefused("event_monitor_owned", fmt.Sprintf("event monitor %q belongs to another orchestrator; remove it or use another ID", id))
}

func eventMonitorMissing(id string) error {
	return eventRefused("event_monitor_not_found", fmt.Sprintf("event monitor %q does not exist", id))
}

// set creates a monitor or replaces its definition. What it observed is kept
// while the probe and state mode stay the same; otherwise it starts over from a
// new baseline. owner and principal come from the authenticated caller.
func (s *eventMonitors) set(ctx context.Context, owner string, principal *standingPrincipal, m model.EventMonitor) (model.EventMonitor, error) {
	if m.ID == "" {
		m.ID = identity.NewID()
	}
	if err := m.Validate(); err != nil {
		return model.EventMonitor{}, err
	}
	if err := errors.Join(validateProbe(m.Probe), validateProbePort(m.Probe)); err != nil {
		return model.EventMonitor{}, err
	}
	m = m.Normalize()
	if err := s.lock(ctx); err != nil {
		return model.EventMonitor{}, err
	}
	release := sync.OnceFunc(s.unlock)
	defer release()
	now := s.now().UTC().Round(0)
	m.Owner, m.Created = owner, now
	if m.Expired(now) {
		return model.EventMonitor{}, errors.New("event monitor expiry must be in the future")
	}
	if !model.ValidEventTime(now) {
		return model.EventMonitor{}, errors.New("this node's clock is outside years 0 to 9999")
	}
	next := storedEventMonitor{EventMonitor: m, Instance: identity.NewID(), Principal: principal}
	s.mu.Lock()
	s.adopting.id = m.ID
	var reclaimed []string
	for id, rec := range s.records {
		// An expired monitor stays listed until its place is needed.
		blocks := id == m.ID && rec.Owner != owner || id != m.ID && s.records[m.ID] == nil && len(s.records)-len(reclaimed) >= model.MaxEventMonitors
		if blocks && rec.Expired(now) {
			reclaimed = append(reclaimed, id)
		}
	}
	existing, full, clean := storedEventMonitor{}, len(s.records)-len(reclaimed) >= model.MaxEventMonitors, s.stored == s.revision
	if rec := s.records[m.ID]; rec != nil && !slices.Contains(reclaimed, m.ID) {
		existing = rec.storedEventMonitor
	}
	steps := s.stepsLocked(reclaimed...)
	s.mu.Unlock()
	switch {
	case existing.ID == "":
		if full {
			return model.EventMonitor{}, eventRefused("event_monitor_limit", fmt.Sprintf("this node already has %d event monitors; remove one first", model.MaxEventMonitors))
		}
	case existing.Owner != owner:
		return model.EventMonitor{}, eventMonitorOwned(m.ID)
	default:
		next.Created = existing.Created
		if existing.State == m.State && existing.Probe.Capability == m.Probe.Capability && bytes.Equal(existing.Probe.Args, m.Probe.Args) {
			next.Instance = existing.Instance
		}
		if clean && sameRecord(existing, next) {
			return existing.EventMonitor, nil
		}
	}
	if len(steps) != 0 {
		// An expired monitor begins nothing more. Others can make changes while this
		// waits, so everything is decided anew after it.
		release()
		if err := s.await(ctx, steps); err != nil {
			return model.EventMonitor{}, err
		}
		return s.set(ctx, owner, principal, m)
	}
	if err := s.put(ctx, release, next, false, reclaimed...); err != nil {
		return model.EventMonitor{}, err
	}
	return next.EventMonitor, nil
}

// pause stops a monitor at once, without waiting for a write in progress, and
// then makes that durable even if the caller has gone.
func (s *eventMonitors) pause(ctx context.Context, id string) (model.EventMonitor, error) {
	var paused *eventMonitor
	w, err := s.halt(ctx, id, false, func() bool {
		rec := s.records[id]
		if rec == nil {
			return false
		}
		if !rec.Disabled {
			rec.Disabled = true
			s.changedLocked(rec)
		}
		paused = rec
		return true
	})
	if err != nil {
		return model.EventMonitor{}, err
	}
	if w.absent {
		return model.EventMonitor{}, eventMonitorMissing(id)
	}
	if err = w.unstored; err == nil {
		err = s.storeCurrent()
		s.unlock()
	}
	if paused == nil {
		return model.EventMonitor{}, cmp.Or(err, eventMonitorMissing(id))
	}
	record := fmt.Sprintf("event monitor %q", id)
	var stored model.EventMonitor
	if err := s.settled(ctx, err, w.steps, monitorEventStep, record+" is paused", func() (string, string) {
		rec := s.records[id]
		stored = paused.EventMonitor
		return overtakenBy(record, "event_monitor_not_found", rec != nil, rec == paused, false, !paused.Disabled, false)
	}); err != nil {
		return model.EventMonitor{}, err
	}
	return stored, nil
}

// resume enables a monitor again for its owner or the local API. Its first probe
// compares with the state observed before the pause.
func (s *eventMonitors) resume(ctx context.Context, owner, id string) (model.EventMonitor, error) {
	s.mu.Lock()
	absent := s.records[id] == nil && s.adopting.id != id
	s.mu.Unlock()
	if absent {
		return model.EventMonitor{}, eventMonitorMissing(id)
	}
	if err := s.lock(ctx); err != nil {
		return model.EventMonitor{}, err
	}
	release := sync.OnceFunc(s.unlock)
	defer release()
	s.mu.Lock()
	s.adopting.id = id
	var next storedEventMonitor
	if rec := s.records[id]; rec != nil {
		next = rec.storedEventMonitor
	}
	clean := s.stored == s.revision
	s.mu.Unlock()
	switch {
	case next.ID == "":
		return model.EventMonitor{}, eventMonitorMissing(id)
	case next.Owner != owner && owner != s.self:
		return model.EventMonitor{}, eventMonitorOwned(id)
	case next.Expired(s.now()):
		return model.EventMonitor{}, errors.New("event monitor has expired; create it again")
	case !next.Disabled && clean:
		return next.EventMonitor, nil
	}
	next.Disabled = false
	if err := s.put(ctx, release, next, true); err != nil {
		return model.EventMonitor{}, err
	}
	return next.EventMonitor, nil
}

// remove ends a monitor and its running probe at once and drops its state. It
// then makes the removal durable even if the caller has gone. Repeating a
// request whose write failed writes again. Without its definition a state is
// never loaded, so the removal does not wait for that file.
func (s *eventMonitors) remove(ctx context.Context, id string) (bool, error) {
	removed := false
	w, err := s.halt(ctx, id, true, func() bool {
		if rec := s.records[id]; rec != nil {
			s.dropLocked(rec)
			s.removing[id] = rec.storedEventMonitor
		}
		_, ok := s.removing[id]
		removed = removed || ok
		return ok
	})
	if err != nil || w.absent {
		return false, err
	}
	if err = w.unstored; err == nil {
		err = s.storeCurrent()
		s.unlock()
	}
	if !removed {
		return false, err
	}
	record := fmt.Sprintf("event monitor %q", id)
	return true, s.settled(ctx, err, w.steps, monitorEventStep, record+" is removed", func() (string, string) {
		if s.records[id] == nil {
			return "", ""
		}
		return model.EventSuperseded, record + " was removed, but has been created again since"
	})
}

// Caller holds mu.
func (s *eventMonitors) dropLocked(rec *eventMonitor) {
	delete(s.records, rec.ID)
	s.touchLocked(true)
	s.changedLocked(rec)
}

// touchLocked notes that a state differs from its file. What was observed is
// written at once, only counters wait. Caller holds mu.
func (s *eventMonitors) touchLocked(observed bool) {
	s.touched++
	if s.flush.IsZero() {
		s.flush = time.Now().Add(monitorFlushInterval)
	}
	if observed {
		s.observed = s.touched
		s.writeLocked()
	}
}

// writeLocked starts writing the states unless a write is in progress. That one
// is followed by another if something else is observed meanwhile. Nobody who
// waits for the file owns its writer, so a write that hangs holds up only those
// who need its result, and changes do not queue behind it. Caller holds mu.
func (s *eventMonitors) writeLocked() {
	if s.write != nil || s.closed {
		return
	}
	w := s.beginWriteLocked()
	go func() {
		for w != nil {
			err := s.directory.ensure()
			if err == nil {
				err = s.writeFile(s.statePath, w.states)
			}
			w = s.finishWrite(w, err)
		}
	}()
}

func (s *eventMonitors) beginWriteLocked() *monitorStateWrite {
	w := &monitorStateWrite{states: make(map[string]storedMonitorState, len(s.records)), covers: s.touched, done: make(chan struct{})}
	for id, rec := range s.records {
		w.states[id] = rec.state
	}
	s.write, s.flush = w, time.Time{}
	return w
}

// finishWrite returns the write to continue with, if any.
func (s *eventMonitors) finishWrite(w *monitorStateWrite, err error) *monitorStateWrite {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write, w.err = nil, err
	close(w.done)
	s.wake() // It did not look at flush during the write.
	if err != nil {
		if s.flush.IsZero() {
			s.flush = time.Now().Add(monitorFlushInterval)
		}
		if !s.writeFailed {
			slog.Warn("store event monitor state; changes are not announced until this succeeds", "path", s.statePath, "error", err)
		}
		s.writeFailed = true
		return nil
	}
	s.flushed, s.writeFailed = w.covers, false
	if s.observed > s.flushed {
		return s.beginWriteLocked()
	}
	return nil
}

// save waits until the file holds everything observed before the call, with all
// set including counters, and tries to write it once. Ending ctx ends only the
// wait.
func (s *eventMonitors) save(ctx context.Context, all bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	target := s.observed
	if all {
		target = s.touched
	}
	for s.flushed < target {
		s.writeLocked()
		w := s.write
		if w == nil {
			return errors.New("the node is closing")
		}
		s.mu.Unlock()
		select {
		case <-w.done:
		case <-ctx.Done():
		}
		s.mu.Lock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if w.covers >= target && w.err != nil {
			return w.err
		}
	}
	return nil
}

// close writes what is left and waits for the writer. None starts afterwards.
func (s *eventMonitors) close() {
	_ = s.save(context.Background(), true)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for s.write != nil {
		w := s.write
		s.mu.Unlock()
		<-w.done
		s.mu.Lock()
	}
}
