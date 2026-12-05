package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/consoleevents"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

const (
	eventLogVersion       = 1
	maxRetainedEventBytes = 8 << 20
	maxEventAge           = model.MaxEventReadAgeSeconds * time.Second
	// Dropped events stay in the file until this much has accumulated or the
	// first of them has waited this long, so a log at its bounds is not
	// rewritten for every new event.
	eventLogSlackEvents = 1024
	eventLogSlackBytes  = 2 << 20
	eventLogSlackAge    = time.Hour
	// maxEventLogBytes is above anything this code writes. A larger file is
	// not a log this node can read.
	maxEventLogBytes = 32 << 20

	maxEventResponseBytes = 1<<20 - 4096 // Leaves room for the response envelope.
	maxEventWaiters       = 64

	eventBurst           = 60
	eventRefillPerSecond = 1
)

// eventLogHeader is the first line of the file. Seq is the sequence number
// before the first event line, so a compacted or empty log keeps its position.
type eventLogHeader struct {
	Version int    `json:"version"`
	Epoch   string `json:"epoch"`
	Seq     uint64 `json:"seq"`
}

type loggedEvent struct {
	event model.Event
	size  int // Encoded line length, including its newline.
}

// eventLog is this node's bounded journal of emitted events. The file holds a
// header line followed by one event per line with consecutive sequence
// numbers. Events are adopted in memory only after they are synced.
type eventLog struct {
	path, source string
	epoch        string // Fixed once loaded.
	now          func() time.Time
	// writeFile and appendFile default to the store functions. Tests inject
	// faults here.
	writeFile  func(path string, data []byte, mode os.FileMode) error
	appendFile func(path string, data []byte) error
	directory  *eventDirectory
	// committed, when set, observes each stored event in sequence order. It runs
	// before the next event can be written and must not block.
	committed func(model.Event)

	// writing is held during disk I/O, separately from mu, so readers never
	// wait for a sync. It protects the fields below it.
	writing    chan struct{}
	diskEvents int
	diskBytes  int64
	dirty      bool // The file may hold torn or unadopted bytes; rewrite before appending.
	unreadable bool // A log this node could not read still occupies path.

	waiters chan struct{}

	mu   sync.Mutex
	head uint64
	// events is append-only between reallocations: readers scan a copied slice
	// header without holding mu.
	events     []loggedEvent
	bytes      int64
	staleCount int // Dropped entries still pinned by the backing array.
	staleBytes int64
	// droppedSince is when the first event that the file still holds was dropped.
	droppedSince time.Time
	ids          map[string]uint64
	changed      chan struct{} // Closed and replaced on every append and on close.
	closed       bool
	ended        chan struct{} // Closed with it, and never replaced.
	tokens       float64
	refilled     time.Time
}

// openEventLog never fails: a log that cannot be read is moved aside so a
// damaged journal cannot keep a remote machine offline.
func openEventLog(path, source string) *eventLog {
	l := &eventLog{
		path: path, source: source, now: time.Now, writeFile: store.Bytes, appendFile: store.Append, directory: newEventDirectory(filepath.Dir(path)),
		writing: make(chan struct{}, 1), waiters: make(chan struct{}, maxEventWaiters),
		ids: map[string]uint64{}, changed: make(chan struct{}), ended: make(chan struct{}), tokens: eventBurst,
	}
	l.load()
	return l
}

func (l *eventLog) load() {
	rewrite := false
	data, err := readBoundedFile(l.path, maxEventLogBytes)
	switch {
	case errors.Is(err, os.ErrNotExist):
		l.epoch, rewrite = identity.NewID(), true
	case err == nil:
		rewrite, err = l.parse(data)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Warn("event log is unreadable; moving it aside and starting a new one", "path", l.path, "error", err)
		l.epoch, l.unreadable, rewrite = identity.NewID(), true, true
		l.head, l.events, l.bytes, l.ids = 0, nil, 0, map[string]uint64{}
		l.diskEvents, l.diskBytes = 0, 0
	}
	l.trimLocked(l.now())
	if rewrite || l.diskEvents != len(l.events) {
		if err := l.compact(); err != nil {
			slog.Warn("write event log; events cannot be emitted until this succeeds", "path", l.path, "error", err)
		}
	}
}

// readBoundedFile refuses anything but a regular file within limit.
func readBoundedFile(path string, limit int64) ([]byte, error) {
	// Check before opening: opening a named pipe can block.
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("larger than %d bytes", limit)
	}
	return data, err
}

// parse reports whether the file ends in a torn record. Each append is synced
// before the next one starts, so a crash can leave at most one record without
// its newline, and that one was never acknowledged. A complete record that does
// not validate was acknowledged and then damaged: continuing would reuse its
// sequence number, so it fails the whole file.
func (l *eventLog) parse(data []byte) (torn bool, err error) {
	line, rest, ok := bytes.Cut(data, []byte{'\n'})
	var header eventLogHeader
	if !ok || model.DecodeParams(line, &header) != nil || header.Version != eventLogVersion || !model.ValidEventID(header.Epoch) {
		return false, errors.New("missing or unsupported header")
	}
	l.epoch, l.head = header.Epoch, header.Seq
	l.diskBytes = int64(len(line) + 1)
	for len(rest) != 0 {
		line, rest, ok = bytes.Cut(rest, []byte{'\n'})
		if !ok {
			return true, nil
		}
		event, err := l.recoverEvent(line)
		if err != nil {
			return false, fmt.Errorf("damaged record after sequence %d: %w", l.head, err)
		}
		l.adoptLocked(loggedEvent{event: event, size: len(line) + 1})
		l.diskEvents++
		l.diskBytes += int64(len(line) + 1)
	}
	return false, nil
}

func (l *eventLog) recoverEvent(line []byte) (event model.Event, err error) {
	if len(line) == 0 {
		return event, errors.New("empty record")
	}
	if err = model.DecodeParams(line, &event); err != nil {
		return event, err
	}
	if err = event.Validate(); err != nil {
		return event, err
	}
	if event.Seq != l.head+1 || event.Source != l.source {
		return event, errors.New("unexpected sequence number or source")
	}
	event.Data, err = model.NormalizeEventData(event.Data)
	return event, err
}

func (l *eventLog) lockWriting(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l.writing <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *eventLog) unlockWriting() { <-l.writing }

// compact rewrites the file from retained events. Caller holds writing or is
// loading. A failed replacement can still have become visible without a durable
// directory entry, so nothing may be appended until a rewrite succeeds.
func (l *eventLog) compact() error {
	l.mu.Lock()
	events, head := l.events, l.head
	l.droppedSince = time.Time{}
	l.mu.Unlock()
	// Until the rewrite succeeds, dirty requests it again.
	l.dirty = true
	if err := l.directory.ensure(); err != nil {
		return err
	}
	if l.unreadable {
		if err := moveAside(l.path); err != nil {
			return err
		}
		l.unreadable = false
	}
	var b bytes.Buffer
	b.Write(model.JSON(eventLogHeader{Version: eventLogVersion, Epoch: l.epoch, Seq: head - uint64(len(events))}))
	b.WriteByte('\n')
	for _, e := range events {
		b.Write(model.JSON(e.event))
		b.WriteByte('\n')
	}
	if err := l.writeFile(l.path, b.Bytes(), 0600); err != nil {
		return err
	}
	l.dirty, l.diskEvents, l.diskBytes = false, len(events), int64(b.Len())
	return nil
}

// moveAside keeps the most recent unreadable file for inspection.
func moveAside(path string) error {
	err := store.RenameInDirectory(path, path+".corrupt")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Caller holds writing.
func (l *eventLog) needsCompaction(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	dropped := l.diskEvents - len(l.events)
	return dropped >= eventLogSlackEvents || dropped > 0 && (l.diskBytes-l.bytes >= eventLogSlackBytes || now.Sub(l.droppedSince) > eventLogSlackAge)
}

// prune drops expired events and removes them from the file on an idle log.
func (l *eventLog) prune(ctx context.Context) error {
	if err := l.lockWriting(ctx); err != nil {
		return err
	}
	defer l.unlockWriting()
	now := l.now()
	l.mu.Lock()
	closed := l.closed
	l.trimLocked(now)
	if l.staleCount != 0 {
		l.releaseLocked()
	}
	l.mu.Unlock()
	if closed || !l.dirty && !l.needsCompaction(now) {
		return nil
	}
	return l.compact()
}

// Caller holds mu or is loading.
func (l *eventLog) adoptLocked(e loggedEvent) {
	l.head = e.event.Seq
	l.events = append(l.events, e)
	l.bytes += int64(e.size)
	l.ids[e.event.ID] = e.event.Seq
}

func eventTooOld(event model.Event, now time.Time) bool { return now.Sub(event.Time) > maxEventAge }

// trimLocked drops events from the front until the log is within its bounds.
// Caller holds mu or is loading.
//
// A clock that was wrong when an event was stored can put an expired event
// behind a fresh one. Dropping the fresh one with it would lose valid events
// whenever a machine starts with its clock in the past, so such an event stays
// until it reaches the front, and reads skip it. Events from the future are the
// other case: they would never expire, so one goes with an expired successor.
func (l *eventLog) trimLocked(now time.Time) {
	drop, size := 0, l.bytes
	for drop < len(l.events) && (len(l.events)-drop > model.MaxRetainedEvents || size > maxRetainedEventBytes) {
		size -= int64(l.events[drop].size)
		drop++
	}
	for i := drop; i < len(l.events); i++ {
		if eventTooOld(l.events[i].event, now) {
			drop = i + 1
		} else if !l.events[i].event.Time.After(now) {
			break
		}
	}
	if drop == 0 {
		return
	}
	for _, e := range l.events[:drop] {
		l.bytes -= int64(e.size)
		l.staleBytes += int64(e.size)
		if l.ids[e.event.ID] == e.event.Seq {
			delete(l.ids, e.event.ID)
		}
	}
	l.events = l.events[drop:]
	l.staleCount += drop
	if l.droppedSince.IsZero() {
		l.droppedSince = now
	}
	if len(l.events) == 0 || l.staleCount >= eventLogSlackEvents || l.staleBytes >= eventLogSlackBytes {
		l.releaseLocked()
	}
}

// releaseLocked moves retained events to a new array so dropped payloads can be
// collected. Readers may still be scanning the old one, so it is not cleared.
// prune does the same for a log that stopped changing.
func (l *eventLog) releaseLocked() {
	l.staleCount, l.staleBytes = 0, 0
	if len(l.events) == 0 {
		l.events = nil // An empty clone would still point into the old array.
		return
	}
	l.events = slices.Clone(l.events)
}

// Caller holds mu.
func (l *eventLog) wakeLocked() {
	close(l.changed)
	l.changed = make(chan struct{})
}

// Caller holds mu. The bucket is node-wide and covers monitors as well.
func (l *eventLog) takeTokenLocked(now time.Time) bool {
	if !l.refilled.IsZero() {
		l.tokens = min(eventBurst, l.tokens+max(0, now.Sub(l.refilled).Seconds())*eventRefillPerSecond)
	}
	l.refilled = now
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

var errEventsClosed = eventRefused("node_closing", "node is closing")

// sameEvent checks a repeated ID against the event stored for it.
func sameEvent(stored, repeated model.Event) error {
	if stored.Type == repeated.Type && bytes.Equal(stored.Data, repeated.Data) {
		return nil
	}
	return eventRefused(model.EventConflict, fmt.Sprintf("event ID %q was already used for a different event", repeated.ID))
}

// emit stores one event, whose data is in canonical form, and returns after it is synced. Repeating an
// ID returns the retained event with stored false.
func (l *eventLog) emit(ctx context.Context, event model.Event) (_ model.Event, stored bool, err error) {
	return l.emitWhile(ctx, event, nil)
}

// emitWhile is emit for an event that may become obsolete while it waits for the
// writer. live is asked directly before the event is written; its error refuses
// the event. The function it returns is called once the event is stored or
// certainly refused, so that whoever makes it obsolete can wait for that.
func (l *eventLog) emitWhile(ctx context.Context, event model.Event, live func() (func(), error)) (_ model.Event, stored bool, err error) {
	if err := l.lockWriting(ctx); err != nil {
		return model.Event{}, false, err
	}
	defer l.unlockWriting()
	now := l.now()
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return model.Event{}, false, errEventsClosed
	}
	l.trimLocked(now)
	if seq := l.ids[event.ID]; event.ID != "" && seq != 0 {
		existing := l.events[seq-1-(l.head-uint64(len(l.events)))].event
		if !eventTooOld(existing, now) {
			l.mu.Unlock()
			return existing, false, sameEvent(existing, event)
		}
	}
	if !l.takeTokenLocked(now) {
		l.mu.Unlock()
		if live != nil {
			// Whether it may be stored at all comes first: being refused for the rate
			// is final for a monitor's change, and not being allowed is not.
			done, err := live()
			if err != nil {
				return model.Event{}, false, err
			}
			done()
		}
		return model.Event{}, false, eventRefused(model.EventRateLimited, "this node is emitting events too quickly; the event was not stored")
	}
	event.Seq = l.head + 1
	l.mu.Unlock()
	if event.ID == "" {
		event.ID = identity.NewID()
	}
	event.Source, event.Time = l.source, now.UTC().Round(0)
	// A record that recovery would reject must never be acknowledged.
	if err := event.Validate(); err != nil {
		return model.Event{}, false, err
	}
	line, err := json.Marshal(event)
	if err != nil {
		return model.Event{}, false, err
	}
	line = append(line, '\n')
	err = l.directory.ensure()
	if err == nil && (l.dirty || l.needsCompaction(now)) {
		err = l.compact()
	}
	if err != nil {
		return model.Event{}, false, &model.RPCError{Code: model.EventStorageFailed, Outcome: model.OutcomeNotAccepted, Message: "event log is not writable; the event was not stored: " + err.Error(), Cause: err}
	}
	if live != nil {
		done, err := live()
		if err != nil {
			return model.Event{}, false, err
		}
		defer done()
	}
	if err := l.appendFile(l.path, line); err != nil {
		l.dirty = true
		// Some or all of the record may be in the file. Remove it now if
		// possible, so the refused event cannot appear after a restart.
		outcome := "unknown"
		if l.compact() == nil {
			outcome = model.OutcomeNotAccepted
		}
		return model.Event{}, false, &model.RPCError{Code: model.EventStorageFailed, Outcome: outcome, Message: "store event: " + err.Error(), Cause: err}
	}
	l.diskEvents++
	l.diskBytes += int64(len(line))
	l.mu.Lock()
	l.adoptLocked(loggedEvent{event: event, size: len(line)})
	l.trimLocked(now)
	l.wakeLocked()
	l.mu.Unlock()
	if l.committed != nil {
		l.committed(event)
	}
	return event, true, nil
}

// eventAccess is what a reader may see right now. changed, when set, is closed
// when that may have changed, and expires is when it next ends by itself.
type eventAccess struct {
	types   []string
	shares  []storedEventShare // Where types come from, for a worker.
	changed <-chan struct{}
	expires time.Time
}

// read returns the events after q's position that both q and access select. A
// waiting read evaluates access again on every append, on every change of
// access and before it gives up. How it ends must not depend on whether an event
// was stored after access ended. So when access is refused although nothing
// signalled a change, as after a change of the fleet lock, the read goes on
// waiting as if there were no event, and is refused when it would have ended.
func (l *eventLog) read(ctx context.Context, q model.EventReadRequest, access func() (eventAccess, error)) (model.EventReadResult, error) {
	result := model.EventReadResult{Events: []model.Event{}, Epoch: l.epoch}
	limit := q.Limit
	if limit == 0 {
		limit = model.DefaultEventReadLimit
	}
	maxAge := maxEventAge
	if q.MaxAgeSeconds != 0 {
		maxAge = min(maxAge, time.Duration(q.MaxAgeSeconds)*time.Second)
	}
	var position uint64
	var allowed eventAccess
	signalled := true // By a change of access, or because the read ends.
	var waitEnds <-chan time.Time
	waiting := q.WaitSeconds != 0
	for started := false; ; started = true {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return model.EventReadResult{}, errEventsClosed
		}
		now := l.now()
		l.trimLocked(now)
		events, head, changed := l.events, l.head, l.changed
		l.mu.Unlock()
		// Sequence numbers are consecutive, so base is the position just before
		// the oldest retained event.
		base := head - uint64(len(events))
		if !started {
			switch {
			case q.Cursor != "":
				cursor, err := model.ParseEventCursor(q.Cursor)
				if err != nil {
					return model.EventReadResult{}, err
				}
				position = cursor.Seq
				// A position beyond the head belongs to a log that was since
				// replaced by an older copy; its numbers mean other events now.
				if cursor.Epoch != l.epoch || position > head {
					result.Truncated, position = true, base
				}
			case q.MaxAgeSeconds != 0:
				position = base
			default:
				position = head
			}
		}
		if position < base {
			result.Truncated, position = true, base
		}
		// Evaluated after the snapshot: an event stored once access ended is
		// either not in it or refused here.
		current, err := access()
		if err != nil && signalled {
			return model.EventReadResult{}, err
		}
		size := 0
		if err != nil {
			events = events[:position-base]
		} else {
			allowed = current
		}
		for _, e := range events[position-base:] {
			if now.Sub(e.event.Time) <= maxAge && (len(q.Types) == 0 || model.EventPatternsMatch(q.Types, e.event.Type)) && model.EventPatternsMatch(allowed.types, e.event.Type) {
				if len(result.Events) == limit || len(result.Events) != 0 && size+e.size > maxEventResponseBytes {
					result.HasMore = true
					break
				}
				result.Events = append(result.Events, e.event)
				size += e.size
			}
			position = e.event.Seq
		}
		result.Head, result.Cursor = head, model.EventCursor{Epoch: l.epoch, Seq: position}.String()
		result.Now = l.now().UTC().Round(0)
		if len(result.Events) != 0 || !waiting {
			return result, nil
		}
		if waitEnds == nil {
			select {
			case l.waiters <- struct{}{}:
				defer func() { <-l.waiters }()
			default:
				return result, nil
			}
			timer := time.NewTimer(time.Duration(q.WaitSeconds) * time.Second)
			defer timer.Stop()
			waitEnds = timer.C
		}
		err = nil
		var accessEnds <-chan time.Time
		var expiry *time.Timer
		if !allowed.expires.IsZero() {
			// Round up so an early timer cannot spin.
			expiry = time.NewTimer(time.Until(allowed.expires) + time.Millisecond)
			accessEnds = expiry.C
		}
		select {
		case <-changed:
		case <-allowed.changed:
		case <-accessEnds:
		case <-waitEnds:
			waiting = false // Take one last look with current access.
		case <-ctx.Done():
			err = ctx.Err()
		}
		if expiry != nil {
			expiry.Stop()
		}
		if err != nil {
			return model.EventReadResult{}, err
		}
		// Several of these can have been ready.
		signalled = !waiting || !allowed.expires.IsZero() && !time.Now().Before(allowed.expires)
		select {
		case <-allowed.changed:
			signalled = true
		default:
		}
	}
}

// latest returns the newest events before q's position that access selects,
// newest first. A position from another log, or beyond the head of a restored
// one, means nothing here and gets the newest page; its epoch and head tell the
// reader. Access is evaluated after the snapshot, as in read.
func (l *eventLog) latest(q consoleevents.Query, access func() []string) (consoleevents.Page, error) {
	events, head, now, err := l.snapshot()
	if err != nil {
		return consoleevents.Page{}, err
	}
	base := head - uint64(len(events))
	page := consoleevents.Page{Events: []model.Event{}, Epoch: l.epoch, Head: head, Base: base}
	if q.Before != "" {
		before, err := model.ParseEventCursor(q.Before)
		if err != nil {
			return consoleevents.Page{}, err
		}
		switch {
		case before.Epoch != l.epoch || before.Seq > head:
		case before.Seq <= base:
			events = nil
		default:
			events = events[:before.Seq-1-base]
		}
	}
	types, size := access(), 0
	for _, e := range slices.Backward(events) {
		if eventTooOld(e.event, now) || !model.EventPatternsMatch(types, e.event.Type) {
			continue
		}
		if len(page.Events) == q.Limit || size+e.size > consoleevents.EventBudget {
			page.Older = model.EventCursor{Epoch: l.epoch, Seq: page.Events[len(page.Events)-1].Seq}.String()
			break
		}
		page.Events = append(page.Events, e.event)
		size += e.size
	}
	page.Now = l.now().UTC().Round(0)
	return page, nil
}

// newest returns the sequence number of the newest retained event that one of
// the patterns selects, or 0.
func (l *eventLog) newest(types []string) uint64 {
	events, _, now, err := l.snapshot()
	if err != nil {
		return 0
	}
	for _, e := range slices.Backward(events) {
		if !eventTooOld(e.event, now) && model.EventPatternsMatch(types, e.event.Type) {
			return e.event.Seq
		}
	}
	return 0
}

// snapshot returns the retained events, which stay readable without mu.
func (l *eventLog) snapshot() (events []loggedEvent, head uint64, now time.Time, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, 0, time.Time{}, errEventsClosed
	}
	now = l.now()
	l.trimLocked(now)
	return l.events, l.head, now, nil
}

// holds reports whether an event with this ID is retained.
func (l *eventLog) holds(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ids[id] != 0
}

func (l *eventLog) position() (epoch string, head uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.epoch, l.head
}

// closing is closed when the node stops.
func (l *eventLog) closing() <-chan struct{} { return l.ended }

// close refuses new events, ends waiting reads and returns once no write is in
// progress. The log keeps no file open between writes.
func (l *eventLog) close() {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		l.wakeLocked()
		close(l.ended)
	}
	l.mu.Unlock()
	l.writing <- struct{}{}
	<-l.writing
}
