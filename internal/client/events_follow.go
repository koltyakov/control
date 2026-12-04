package client

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
)

const (
	// Reads that no hint asked for: hints are best effort.
	eventReconcileInterval = 30 * time.Second
	eventDirectoryInterval = 2 * time.Minute
	eventDirectoryRetry    = 5 * time.Second
	// A slow machine must not hold back the others' events.
	eventReadyTimeout = 10 * time.Second
	eventBackoffMin   = 5 * time.Second
	eventBackoffMax   = 5 * time.Minute
	eventUnsupported  = 10 * time.Minute
	// Without hints a read waits at the source. Waits get shorter when more
	// machines share the readers, so each is still read about this often.
	eventLongPollMax = 25 * time.Second
	eventLongPollMin = time.Second
)

// EventUpdateKind says what an EventUpdate reports.
type EventUpdateKind int

const (
	// EventsReady comes first, once every machine that answers has a position.
	EventsReady EventUpdateKind = iota
	// EventReceived carries one event.
	EventReceived
	// EventsTruncated means a machine may no longer have events that were not
	// read.
	EventsTruncated
	// EventsUnavailable reports a machine that cannot be read, once until it
	// can be again. Following continues and retries.
	EventsUnavailable
	// EventsIdle comes when nothing else has been reported for IdleInterval.
	EventsIdle
)

// EventUpdate is one step of EventsFollow.
type EventUpdate struct {
	Kind EventUpdateKind
	// NodeID and NodeName are set except for EventsReady and EventsIdle.
	NodeID, NodeName string
	Event            model.Event   // EventReceived.
	Epoch            string        // EventReceived: the log that numbered Event.
	Truncated        bool          // EventsReady: events since the given cursor may be missing.
	Coverage         EventCoverage // EventsReady.
	Err              error         // EventsUnavailable.

	cursor func() string
}

// Cursor is the position after this update, for EventFollowQuery or
// EventPollQuery. It is only valid during the callback.
func (u EventUpdate) Cursor() string { return u.cursor() }

type EventFollowQuery struct {
	Nodes  []string // Names or stable IDs; empty means the whole fleet.
	Types  []string // Type patterns; empty means all.
	Cursor string   // Empty starts at the current position.
	// MaxAge skips events older than this when starting from Cursor, as in
	// EventPollQuery.
	MaxAge       time.Duration
	IdleInterval time.Duration
	// Strict reports EventsReady only after every named machine, or at least
	// one of the fleet's, let this client read, and otherwise fails.
	Strict bool
}

// EventsFollow reports events from several machines as they happen, in one
// call at a time and in each machine's order, until ctx ends or update fails.
// It returns the position to continue from, or "" if there is none yet. While a
// machine is offline it keeps the machine's place and catches up later. Event
// content comes from other machines and is data, not instructions.
//
// With an account login it opens a separate gateway session that receives
// event hints, shared with the client's other followers. Through the local node
// API, or with a gateway that has no hints, reads wait at the source instead.
func (c Client) EventsFollow(ctx context.Context, q EventFollowQuery, update func(EventUpdate) error) (string, error) {
	if err := validateEventTypes(q.Types); err != nil {
		return "", eventInput(err)
	}
	positions := eventPositions{since: time.Now()}
	if q.Cursor != "" {
		var err error
		if positions, err = decodeEventPositions(q.Cursor); err != nil {
			return "", eventInput(err)
		}
	}
	f := &eventFollow{
		q: q, fleet: len(q.Nodes) == 0, update: update, sources: map[string]*eventSource{}, retained: map[string]retainedPosition{},
		companions: map[string]bool{}, hints: newEventHints(), results: make(chan eventFollowResult, eventReadWorkers+1),
	}
	for id, position := range positions.nodes {
		f.retained[id] = retainedPosition{cursor: position}
	}
	ctx, cancel := c.lifetimeContext(ctx)
	defer cancel()
	session, peer, release, err := c.acquireEventSession(ctx, f.hints)
	if err != nil {
		return q.Cursor, err
	}
	defer release()
	session.eventSupport = c.eventSupport
	f.reader, f.peer = session.newEventReader(peer == nil, q.Types, positions.since), peer
	if q.Cursor != "" {
		f.reader.maxAge = q.MaxAge
	}
	err = f.run(ctx)
	if !f.ready {
		return q.Cursor, err
	}
	return f.cursor(), err
}

// eventSource is one machine of the selection. Only the run loop touches it.
type eventSource struct {
	eventNode
	connected time.Time // When it last connected to the gateway.
	// position is empty until the machine was read for the first time.
	position model.EventCursor
	used     time.Time // When position was last confirmed.
	offline  bool      // The directory says so; a hint or a later listing ends it.
	surplus  bool      // Beyond MaxFollowedEventNodes; not read.
	due      time.Time
	started  time.Time // When the last read began.
	running  bool
	again    bool // Something happened during the running read.
	returned bool // The machine, or this client, reconnected during it.
	more     bool // The last page was not the end.
	tried    bool
	begun    bool // A first read succeeded and gave a position.
	failures int
	failed   error // The last read's, nil after a success.
	reported bool
	relisted bool // A hint since the failure already caused a new listing.
	// held is what the first read returned, kept until EventsReady is out. It
	// is at most one event.
	held *model.EventReadResult
}

// retainedPosition belongs to a machine that is not in the directory now.
type retainedPosition struct {
	cursor model.EventCursor
	left   time.Time
}

type eventFollowResult struct {
	source   *eventSource // Nil for a directory listing.
	baseline bool         // Only asked for the current position.
	waited   bool
	page     model.EventReadResult
	nodes    []model.Node
	err      error
}

type eventFollow struct {
	q      EventFollowQuery
	fleet  bool
	update func(EventUpdate) error
	reader eventReader
	peer   *transport.Peer
	hints  *eventHints

	sources map[string]*eventSource
	// retained keeps at most MaxFollowedEventNodes places of machines missing
	// from the directory. Beyond that the one missing longest is forgotten. If
	// it returns, it is read from when following began, and that read reports
	// a gap unless the machine still has everything since then.
	retained   map[string]retainedPosition
	companions map[string]bool // System companions left out of the fleet.
	ready      bool
	truncated  bool
	crowded    bool
	results    chan eventFollowResult
	running    int

	listing      bool
	listed       time.Time
	directoryDue time.Time // Zero when no listing is wanted.
	readyBy      time.Time
	updated      time.Time
}

// cursor holds the machines being read first, and then, as far as they fit, the
// places of those that are away, the most recently read ones first.
func (f *eventFollow) cursor() string {
	p := eventPositions{since: f.reader.since, nodes: map[string]model.EventCursor{}}
	type place struct {
		id     string
		cursor model.EventCursor
		used   time.Time
	}
	var away []place
	for id, source := range f.sources {
		switch {
		case source.position.Epoch == "":
		case source.offline || source.surplus || !source.begun:
			away = append(away, place{id, source.position, source.used})
		default:
			p.nodes[id] = source.position
		}
	}
	for id, position := range f.retained {
		away = append(away, place{id, position.cursor, position.left})
	}
	if len(p.nodes)+len(away) > MaxFollowedEventNodes {
		slices.SortFunc(away, func(a, b place) int { return cmp.Or(b.used.Compare(a.used), cmp.Compare(a.id, b.id)) })
	}
	for _, place := range away {
		if len(p.nodes) == MaxFollowedEventNodes {
			break
		}
		p.nodes[place.id] = place.cursor
	}
	return p.encode()
}

func (f *eventFollow) retain(id string, cursor model.EventCursor, left time.Time) {
	f.retained[id] = retainedPosition{cursor: cursor, left: left}
	if len(f.retained) <= MaxFollowedEventNodes {
		return
	}
	oldest := id
	for other, position := range f.retained {
		if c := position.left.Compare(f.retained[oldest].left); c < 0 || c == 0 && other < oldest {
			oldest = other
		}
	}
	delete(f.retained, oldest)
}

func (f *eventFollow) emit(ctx context.Context, u EventUpdate) error {
	// A cancelled follower reports nothing more, even in the middle of a page.
	if err := ctx.Err(); err != nil {
		return err
	}
	u.cursor = f.cursor
	err := f.update(u)
	f.updated = time.Now()
	return err
}

func (f *eventFollow) run(ctx context.Context) error {
	nodes, err := f.reader.client.eventMachines(ctx, f.q.Nodes)
	if err != nil {
		return err
	}
	if !f.fleet && len(nodes) > MaxFollowedEventNodes {
		return ErrTooManyEventNodes
	}
	now := time.Now()
	f.adopt(nodes, now)
	f.listed, f.readyBy = now, now.Add(eventReadyTimeout)
	if f.fleet {
		f.directoryDue = now.Add(eventDirectoryInterval)
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		if err := f.becomeReady(ctx); err != nil {
			return err
		}
		now := time.Now()
		if f.ready && f.q.IdleInterval > 0 && now.Sub(f.updated) >= f.q.IdleInterval {
			if err := f.emit(ctx, EventUpdate{Kind: EventsIdle}); err != nil {
				return err
			}
		}
		f.startReads(ctx, &wg, now)
		timer.Reset(time.Until(f.nextWake()))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		case <-f.hints.wake:
			f.receiveHints(time.Now())
		case r := <-f.results:
			if err := f.finish(ctx, r); err != nil {
				return err
			}
		}
	}
}

// adopt adds machines from a directory listing and updates known ones.
func (f *eventFollow) adopt(nodes []model.Node, now time.Time) {
	listed := map[string]bool{}
	clear(f.companions)
	for _, node := range nodes {
		if f.fleet && !eventCandidate(node) {
			f.companions[node.ID] = true
			continue
		}
		listed[node.ID] = true
		// A named machine is always tried, so its state is reported.
		offline := f.fleet && (!node.Online || node.Disabled)
		// The gateway reports when an online machine connected.
		connected := time.Time{}
		if node.Online {
			connected = node.LastSeen
		}
		current := newEventNode(node)
		source := f.sources[node.ID]
		if source == nil {
			retained := f.retained[node.ID]
			source = &eventSource{eventNode: current, position: retained.cursor, used: retained.left, due: now, connected: connected}
			delete(f.retained, node.ID)
			f.sources[node.ID] = source
		} else if source.offline && !offline || node.Online && !connected.Equal(source.connected) || current.software != source.software {
			// Only a machine that came back or runs other software may be
			// retried before its time.
			source.due, source.returned = now, source.running
		}
		source.eventNode, source.offline, source.connected = current, offline, connected
	}
	for id, source := range f.sources {
		if listed[id] {
			continue
		}
		if source.position.Epoch != "" {
			f.retain(id, source.position, now)
		}
		delete(f.sources, id)
	}
}

func (f *eventFollow) hinted() bool { return f.peer != nil && f.peer.EventHints() }

// active counts the machines being read.
func (f *eventFollow) active() int {
	active := 0
	for _, source := range f.sources {
		if source.begun && !source.offline && !source.surplus {
			active++
		}
	}
	return active
}

// longPoll is how long one read may wait at its source without hints.
func (f *eventFollow) longPoll() time.Duration {
	wait := eventReconcileInterval * eventReadWorkers / time.Duration(max(1, f.active()))
	return max(eventLongPollMin, min(eventLongPollMax, wait)).Truncate(time.Second)
}

func (f *eventFollow) startReads(ctx context.Context, wg *sync.WaitGroup, now time.Time) {
	if !f.listing && !f.directoryDue.IsZero() && !now.Before(f.directoryDue) {
		f.listing = true
		var ids []string // A name may meanwhile belong to another machine.
		if !f.fleet {
			ids = slices.Sorted(maps.Keys(f.sources))
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, eventReadTimeout)
			defer cancel()
			nodes, err := f.reader.client.eventMachines(ctx, ids)
			f.results <- eventFollowResult{nodes: nodes, err: err}
		})
	}
	if f.running == eventReadWorkers {
		return
	}
	var due []*eventSource
	for _, source := range f.sources {
		if f.startable(source) && !now.Before(source.due) {
			due = append(due, source)
		}
	}
	slices.SortFunc(due, func(a, b *eventSource) int { return cmp.Or(a.due.Compare(b.due), cmp.Compare(a.id, b.id)) })
	for _, source := range due[:min(len(due), eventReadWorkers-f.running)] {
		f.running++
		source.running, source.again, source.returned, source.started = true, false, false, now
		read := f.request(source)
		wg.Go(func() { f.results <- read(ctx) })
	}
}

// startable excludes machines whose first result waits for EventsReady.
func (f *eventFollow) startable(source *eventSource) bool {
	return !source.running && !source.offline && !source.surplus && (f.ready || !source.tried)
}

// request decides on the run loop what to ask, and returns the read to perform
// outside of it.
func (f *eventFollow) request(source *eventSource) func(context.Context) eventFollowResult {
	node, position, reader := source.eventNode, source.position, f.reader
	result := eventFollowResult{source: source}
	read := func(ctx context.Context) (model.EventReadResult, error) {
		return reader.after(ctx, node, position, model.DefaultEventReadLimit, 0)
	}
	timeout := eventReadTimeout
	switch {
	case !source.begun && f.q.Cursor == "" && !f.ready:
		result.baseline = true
		read = func(ctx context.Context) (model.EventReadResult, error) { return reader.now(ctx, node) }
	case !source.begun:
		limit := model.DefaultEventReadLimit
		if !f.ready {
			limit = 1 // The event is held, for every machine at once.
		}
		read = func(ctx context.Context) (model.EventReadResult, error) {
			return reader.start(ctx, node, position, limit)
		}
	case !f.hinted() && source.failures == 0 && !source.more:
		wait := f.longPoll()
		timeout += wait
		result.waited = true
		read = func(ctx context.Context) (model.EventReadResult, error) {
			return reader.after(ctx, node, position, model.DefaultEventReadLimit, int(wait/time.Second))
		}
	}
	return func(ctx context.Context) eventFollowResult {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		result.page, result.err = read(ctx)
		return result
	}
}

func (f *eventFollow) nextWake() time.Time {
	now := time.Now()
	next := now.Add(eventReconcileInterval)
	earlier := func(t time.Time) {
		if t.Before(next) {
			next = t
		}
	}
	if !f.listing && !f.directoryDue.IsZero() {
		earlier(f.directoryDue)
	}
	if !f.ready {
		if f.readyBy.After(now) { // Afterwards only results matter.
			earlier(f.readyBy)
		}
	} else if f.q.IdleInterval > 0 {
		earlier(f.updated.Add(f.q.IdleInterval))
	}
	if f.running < eventReadWorkers {
		for _, source := range f.sources {
			if f.startable(source) {
				earlier(source.due)
			}
		}
	}
	return next
}

func (f *eventFollow) receiveHints(now time.Time) {
	latest, all := f.hints.take()
	for id, hint := range latest {
		source := f.sources[id]
		switch {
		case source == nil:
			// Most likely a machine that enrolled since the last listing.
			if f.fleet && !f.companions[id] {
				f.relist()
			}
		case source.offline || source.failures != 0:
			// The hint proves that the machine is connected, but not that it
			// reconnected since its failure. The directory tells.
			if !source.relisted {
				source.relisted = true
				f.relist()
			}
		case source.surplus, source.position.Reached(hint.Epoch, hint.Seq):
		case len(f.q.Types) != 0 && len(hint.Types) != 0 &&
			!slices.ContainsFunc(hint.Types, func(typ string) bool { return model.EventPatternsMatch(f.q.Types, typ) }):
		default:
			source.due, source.again = now, source.running
		}
	}
	if all {
		// This client was cut off, which can also be why reads failed.
		for _, source := range f.sources {
			source.due, source.returned = now, source.running
			if soon := source.started.Add(eventBackoffMin); source.failures != 0 && soon.After(now) {
				source.due = soon
			}
		}
		f.relist()
	}
}

func (f *eventFollow) relist() {
	if due := f.listed.Add(eventDirectoryRetry); f.directoryDue.IsZero() || due.Before(f.directoryDue) {
		f.directoryDue = due
	}
}

func (f *eventFollow) finishListing(ctx context.Context, r eventFollowResult, now time.Time) error {
	f.listing, f.listed, f.directoryDue = false, now, time.Time{}
	if f.fleet {
		f.directoryDue = now.Add(eventDirectoryInterval)
	}
	if r.err != nil {
		if eventDenied(r.err) {
			return r.err // The gateway withdrew this login.
		}
		// The machines known so far remain valid.
		f.directoryDue = now.Add(eventReconcileInterval)
		return nil
	}
	f.adopt(r.nodes, now)
	if f.active() >= MaxFollowedEventNodes {
		return nil
	}
	f.crowded = false
	for _, source := range f.sources {
		source.surplus = false // There is room again.
	}
	return nil
}

func (f *eventFollow) finish(ctx context.Context, r eventFollowResult) error {
	now := time.Now()
	source := r.source
	if source == nil {
		return f.finishListing(ctx, r, now)
	}
	f.running--
	source.running = false
	if f.sources[source.id] != source {
		return nil // It left the directory during the read.
	}
	first := !source.tried
	source.tried = true
	if r.err != nil {
		return f.fail(ctx, source, r.err, now)
	}
	source.failures, source.failed, source.reported, source.relisted, source.used = 0, nil, false, false, now
	if r.baseline && f.ready {
		// EventsReady went out before this answer. Events since then count, so
		// read from when following began instead of from this later position.
		source.due = now
		return nil
	}
	if !source.begun {
		if f.active() == MaxFollowedEventNodes {
			if !f.ready {
				return ErrTooManyEventNodes
			}
			source.surplus = true
			if f.crowded {
				return nil
			}
			f.crowded = true
			return f.emit(ctx, EventUpdate{Kind: EventsUnavailable, NodeID: source.id, NodeName: source.name, Err: ErrTooManyEventNodes})
		}
		source.begun = true
	}
	source.more = r.page.HasMore
	switch {
	case r.page.HasMore || source.again || source.returned:
		source.due = now
	case f.hinted():
		source.due = now.Add(eventReconcileInterval)
	case r.waited && len(r.page.Events) == 0 && now.Sub(source.started) < eventLongPollMin:
		// The source has too many waiting readers and answered at once.
		source.due = now.Add(eventLongPollMin)
	default:
		source.due = now
	}
	if !f.ready && first {
		f.truncated = f.truncated || r.page.Truncated
		source.position = before(source.position, r.page)
		if len(r.page.Events) == 0 {
			source.position = after(r.page)
		} else {
			source.held = &r.page
		}
		return nil
	}
	return f.deliver(ctx, source, r.page)
}

func (f *eventFollow) fail(ctx context.Context, source *eventSource, err error, now time.Time) error {
	var failed *eventReadError
	_ = errors.As(err, &failed)
	source.failures, source.failed, source.relisted = source.failures+1, err, false
	wait := min(eventBackoffMin<<min(source.failures-1, 6), eventBackoffMax)
	switch {
	case source.returned:
		wait = eventBackoffMin // This failure can be from before.
	case failed == nil:
	case failed.unsupported:
		wait = eventUnsupported
	case failed.denied:
		wait = eventBackoffMax
	}
	source.due = now.Add(wait)
	if !f.fleet && (failed != nil && failed.definitive() || f.q.Strict && !f.ready) {
		return err
	}
	if !f.ready {
		return nil // becomeReady reports it.
	}
	if failed != nil && failed.denied && f.allDenied() {
		return err
	}
	return f.unavailable(ctx, source)
}

// allDenied reports a follow with nothing left to read: every machine that
// could offer events now refuses this client.
func (f *eventFollow) allDenied() bool {
	denied := false
	for _, source := range f.sources {
		var failed *eventReadError
		switch {
		case source.offline || source.surplus:
		case source.failed == nil || !errors.As(source.failed, &failed) || !failed.definitive():
			return false
		case failed.denied && !failed.notShared:
			denied = true
		}
	}
	return denied
}

func (f *eventFollow) unavailable(ctx context.Context, source *eventSource) error {
	var failed *eventReadError
	// In a whole fleet some machines are expected not to offer events.
	if source.reported || errors.As(source.failed, &failed) && (failed.unsupported || failed.notShared) {
		return nil
	}
	source.reported = true
	return f.emit(ctx, EventUpdate{Kind: EventsUnavailable, NodeID: source.id, NodeName: source.name, Err: source.failed})
}

func (f *eventFollow) deliver(ctx context.Context, source *eventSource, page model.EventReadResult) error {
	source.position = before(source.position, page)
	if page.Truncated {
		if err := f.emit(ctx, EventUpdate{Kind: EventsTruncated, NodeID: source.id, NodeName: source.name}); err != nil {
			return err
		}
	}
	return f.deliverEvents(ctx, source, page)
}

func (f *eventFollow) deliverEvents(ctx context.Context, source *eventSource, page model.EventReadResult) error {
	for _, event := range page.Events {
		former := source.position
		source.position = model.EventCursor{Epoch: page.Epoch, Seq: event.Seq}
		if err := f.emit(ctx, EventUpdate{Kind: EventReceived, NodeID: source.id, NodeName: source.name, Event: event, Epoch: page.Epoch}); err != nil {
			// The callback did not take it, so the returned cursor repeats it.
			source.position = former
			return err
		}
	}
	source.position = after(page)
	return nil
}

// becomeReady reports EventsReady and then what the first reads returned.
func (f *eventFollow) becomeReady(ctx context.Context) error {
	if f.ready {
		return nil
	}
	var coverage EventCoverage
	var failures eventFailures
	waiting := 0
	for _, source := range f.sources {
		switch {
		case source.offline:
			coverage.Offline++
		case !source.tried:
			waiting++
		default:
			coverage.add(source.failed)
			failures.add(source.failed)
		}
	}
	// Past the deadline, go on without the machines that have not answered.
	// Strict callers need an answer first, which a read's timeout bounds.
	late := !time.Now().Before(f.readyBy) && (!f.q.Strict || f.fleet && coverage.Read != 0)
	if waiting != 0 && !late {
		return nil
	}
	coverage.Unreadable += waiting
	if err := failures.err(); f.fleet && waiting == 0 && coverage.Read == 0 && err != nil && (f.q.Strict || failures.transient == nil) {
		return err
	}
	f.ready = true
	if err := f.emit(ctx, EventUpdate{Kind: EventsReady, Truncated: f.truncated, Coverage: coverage}); err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(f.sources)) {
		source := f.sources[id]
		held := source.held
		source.held = nil
		if source.failed != nil {
			if err := f.unavailable(ctx, source); err != nil {
				return err
			}
		} else if held != nil {
			if err := f.deliverEvents(ctx, source, *held); err != nil {
				return err
			}
		}
	}
	return nil
}

// eventReason is a failure as one bounded line for logs and notifications.
func eventReason(err error) string {
	text := []rune(strings.Join(strings.Fields(err.Error()), " "))
	return string(text[:min(len(text), 512)])
}
