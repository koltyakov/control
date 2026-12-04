package client

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/koltyakov/control/internal/model"
)

const (
	eventReadWorkers = 8
	eventReadTimeout = 15 * time.Second
	// A poll answers in bounded time even when several machines do not.
	eventPollTimeout     = 20 * time.Second
	eventPollReadTimeout = 8 * time.Second
	maxEventPollBytes    = 1 << 20

	// How long a machine's description settles whether it has events. Other
	// software on it ends that at once.
	eventSupportTTL   = 10 * time.Minute
	maxEventSupported = 4096
)

// eventNode is one machine whose events are read.
type eventNode struct {
	id, name string
	software string // Changes with the installed release.
}

func newEventNode(node model.Node) eventNode {
	return eventNode{id: node.ID, name: node.Name, software: strings.Join([]string{node.Software.Version, node.Software.BuildTime, node.Software.SHA256}, "\x00")}
}

func (n eventNode) String() string {
	if n.name != "" {
		return n.name
	}
	return n.id
}

// eventReadError is a failed read of one node. Unless it is definitive, the
// same read can succeed later without anyone changing the node.
type eventReadError struct {
	node        eventNode
	unsupported bool // The node does not implement events.
	denied      bool // Its rules, its shares or the fleet lock refuse the read.
	notShared   bool // Denied only because no share covers this worker.
	err         error
}

func (e *eventReadError) Error() string {
	switch {
	case e.unsupported:
		return fmt.Sprintf("%s does not support events; upgrade it first", e.node)
	case e.notShared:
		return fmt.Sprintf("%s does not share these events with this machine", e.node)
	}
	return fmt.Sprintf("read events from %s: %v", e.node, e.err)
}

func (e *eventReadError) Unwrap() error    { return e.err }
func (e *eventReadError) definitive() bool { return e.unsupported || e.denied }

func newEventReadError(node eventNode, err error) *eventReadError {
	var rpc *model.RPCError
	return &eventReadError{node: node, err: err, denied: eventDenied(err), notShared: errors.As(err, &rpc) && rpc.Code == model.EventsNotShared}
}

// eventSupport remembers which machines implement events.read. Asking for a
// method that a machine does not know is not harmless: an older one looks for
// a configured provider of that name and would run it.
type eventSupport struct {
	mu    sync.Mutex
	nodes map[string]eventSupportRecord
}

type eventSupportRecord struct {
	supported bool
	// assumed means that the node did not describe itself to a worker. Only a
	// worker's reads may rely on it.
	assumed  bool
	software string
	expires  time.Time
}

func (s *eventSupport) get(node eventNode, worker bool) (supported, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.nodes[node.id]
	if !ok || record.assumed && !worker || record.software != node.software || !time.Now().Before(record.expires) {
		return false, false
	}
	return record.supported, true
}

func (s *eventSupport) put(node eventNode, supported, assumed bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nodes == nil {
		s.nodes = map[string]eventSupportRecord{}
	}
	if _, ok := s.nodes[node.id]; !ok && len(s.nodes) >= maxEventSupported {
		clear(s.nodes) // Costs one description per machine.
	}
	s.nodes[node.id] = eventSupportRecord{supported: supported, assumed: assumed, software: node.software, expires: now.Add(eventSupportTTL)}
}

func (s *eventSupport) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.nodes, id)
}

// eventReader turns a combined position into events.read requests.
type eventReader struct {
	client  Client
	support *eventSupport
	// worker means requests carry a worker's authority, not an account's.
	worker bool
	types  []string
	since  time.Time
	maxAge time.Duration // Limits where reading starts; 0 means unlimited.
}

func (c Client) newEventReader(worker bool, types []string, since time.Time) eventReader {
	support := c.eventSupport
	if support == nil {
		support = &eventSupport{}
	}
	return eventReader{client: c, support: support, worker: worker, types: types, since: since}
}

// check establishes that the node implements events.read without calling it.
func (r eventReader) check(ctx context.Context, node eventNode) error {
	if supported, known := r.support.get(node, r.worker); known {
		if !supported {
			return &eventReadError{node: node, unsupported: true, err: errors.New("unknown method")}
		}
		return nil
	}
	var description struct {
		Events struct {
			Protocol int      `json:"protocol"`
			Methods  []string `json:"methods"`
		} `json:"events"`
	}
	if err := r.client.call(ctx, node.id, "node.describe", map[string]any{}, &description); err != nil {
		var rpc *model.RPCError
		if r.worker && (notAuthorized(err) || errors.As(err, &rpc) && rpc.Code == model.FleetVaultDenied) {
			// A share admits a worker that may not describe the node, because of
			// its rules or because nobody answers for a worker's discovery under
			// a fleet lock. So let the node decide about the read itself. That
			// cannot run anything: a node without events refuses every such call
			// of a worker before it looks at the method.
			r.support.put(node, true, true)
			return nil
		}
		return newEventReadError(node, err)
	}
	supported := description.Events.Protocol == model.EventsProtocol && slices.Contains(description.Events.Methods, model.EventsRead)
	r.support.put(node, supported, false)
	if !supported {
		return &eventReadError{node: node, unsupported: true, err: errors.New("unknown method")}
	}
	return nil
}

func eventAge(age time.Duration) int {
	return int(min(max(1, (age+time.Second-1)/time.Second), model.MaxEventReadAgeSeconds))
}

// now establishes the node's current position without reading events.
func (r eventReader) now(ctx context.Context, node eventNode) (model.EventReadResult, error) {
	return r.read(ctx, node, model.EventCursor{}, model.EventReadRequest{Types: r.types, Limit: 1})
}

// after reads on from position, or everything since the reader started when the
// node has none yet. Elapsed time is measured here and event age on the source,
// so clocks on different machines are never compared.
func (r eventReader) after(ctx context.Context, node eventNode, position model.EventCursor, limit, wait int) (model.EventReadResult, error) {
	q := model.EventReadRequest{Types: r.types, Limit: limit, WaitSeconds: wait}
	if position.Epoch == "" {
		q.MaxAgeSeconds = eventAge(time.Since(r.since))
	} else {
		q.Cursor = position.String()
	}
	return r.read(ctx, node, position, q)
}

// start is the first read of a node with a combined cursor. Its result is
// truncated when events since that cursor may be missing.
func (r eventReader) start(ctx context.Context, node eventNode, position model.EventCursor, limit int) (model.EventReadResult, error) {
	if r.maxAge <= 0 || position.Epoch == "" && time.Since(r.since) <= r.maxAge {
		result, err := r.after(ctx, node, position, limit, 0)
		if err == nil && position.Epoch == "" && !result.Truncated {
			var covered bool
			covered, err = r.covered(ctx, node, result.Epoch)
			result.Truncated = !covered
		}
		return result, err
	}
	// The age limit moves the start forward. The source skips older events
	// without a word, so compare with the oldest event an unlimited read gives.
	oldest, err := r.unlimited(ctx, node, position)
	if err != nil || len(oldest.Events) == 0 {
		return oldest, err
	}
	q := model.EventReadRequest{Types: r.types, Limit: limit, MaxAgeSeconds: int(r.maxAge / time.Second)}
	if q.MaxAgeSeconds == 0 {
		// Sources count age in seconds. Rounding up would replay events that
		// are too old, so start from now instead.
		result, err := r.now(ctx, node)
		result.Truncated = true
		return result, err
	}
	q.MaxAgeSeconds = min(q.MaxAgeSeconds, model.MaxEventReadAgeSeconds)
	if position.Epoch != "" {
		q.Cursor = position.String()
	}
	result, err := r.read(ctx, node, position, q)
	if err == nil && (oldest.Truncated || len(result.Events) == 0 || result.Events[0].Seq > oldest.Events[0].Seq) {
		result.Truncated = true
	}
	return result, err
}

// unlimited is start without the age limit, for one event.
func (r eventReader) unlimited(ctx context.Context, node eventNode, position model.EventCursor) (model.EventReadResult, error) {
	r.maxAge = 0
	return r.start(ctx, node, position, 1)
}

// covered reports whether the node still retains everything since the reader
// started, for a node that never gave a position. Retention drops the oldest
// events first. So it does if the first event ever is still there, or one from
// before the start.
func (r eventReader) covered(ctx context.Context, node eventNode, epoch string) (bool, error) {
	elapsed := time.Since(r.since)
	all := r
	all.types = nil
	oldest, err := all.read(ctx, node, model.EventCursor{}, model.EventReadRequest{Limit: 1, MaxAgeSeconds: model.MaxEventReadAgeSeconds})
	if err != nil {
		return false, err
	}
	outlasted := elapsed >= model.MaxEventReadAgeSeconds*time.Second
	switch {
	case oldest.Epoch != epoch:
		return false, nil
	case len(oldest.Events) == 0:
		// Only age empties a log.
		return oldest.Head == 0 || !outlasted, nil
	case oldest.Events[0].Seq == 1:
		return true, nil
	case outlasted:
		return false, nil
	}
	recent, err := all.read(ctx, node, model.EventCursor{}, model.EventReadRequest{Limit: 1, MaxAgeSeconds: eventAge(elapsed)})
	if err != nil {
		return false, err
	}
	return recent.Epoch == epoch && (len(recent.Events) == 0 || recent.Events[0].Seq > oldest.Events[0].Seq), nil
}

func (r eventReader) read(ctx context.Context, node eventNode, position model.EventCursor, q model.EventReadRequest) (model.EventReadResult, error) {
	var result model.EventReadResult
	if err := r.check(ctx, node); err != nil {
		return result, err
	}
	if err := r.client.call(ctx, node.id, model.EventsRead, q, &result); err != nil {
		failed := newEventReadError(node, err)
		if !failed.denied {
			r.support.forget(node.id) // The node may run other software now.
		}
		return model.EventReadResult{}, failed
	}
	if err := checkEventPage(node.id, position, q, result); err != nil {
		return model.EventReadResult{}, &eventReadError{node: node, err: err}
	}
	return result, nil
}

// checkEventPage refuses a whole response before any of it is used if it would
// corrupt the combined cursor, attribute an event to another machine, deliver
// what was not asked for or make reading loop without progress. Event times are
// not checked: nothing here depends on them, and a source whose clock was set
// back still has valid events from before.
func checkEventPage(id string, position model.EventCursor, q model.EventReadRequest, result model.EventReadResult) error {
	cursor, err := model.ParseEventCursor(result.Cursor)
	// A page ends at the newest event unless another one is waiting.
	if err != nil || cursor.Epoch != result.Epoch || cursor.Seq > result.Head || result.HasMore != (cursor.Seq < result.Head) ||
		len(result.Events) > q.Limit || result.HasMore && len(result.Events) == 0 {
		return errors.New("the node returned an invalid page of events")
	}
	if q.Cursor == "" && q.MaxAgeSeconds == 0 && len(result.Events) != 0 {
		return errors.New("the node returned events where only its position was asked for")
	}
	last := uint64(0)
	if position.Epoch != "" {
		// Positions only lose their meaning when the log was replaced: by a new
		// one, or by an older copy that has not come as far.
		replaced := cursor.Epoch != position.Epoch || position.Seq > result.Head
		if replaced && !result.Truncated {
			return errors.New("the node replaced its event log without reporting a gap")
		}
		if !replaced {
			last = position.Seq
		}
	}
	if cursor.Seq < last {
		return errors.New("the node moved its event position backwards")
	}
	for _, event := range result.Events {
		if event.Validate() != nil || event.Source != id || event.Seq <= last || event.Seq > cursor.Seq || len(q.Types) != 0 && !model.EventPatternsMatch(q.Types, event.Type) {
			return errors.New("the node returned an invalid event")
		}
		last = event.Seq
	}
	return nil
}

// before is the position just ahead of a page, from which reading it again
// returns the same events.
func before(position model.EventCursor, result model.EventReadResult) model.EventCursor {
	if position.Epoch == result.Epoch && !result.Truncated {
		return position
	}
	if len(result.Events) != 0 {
		return model.EventCursor{Epoch: result.Epoch, Seq: result.Events[0].Seq - 1}
	}
	return after(result)
}

// after is the position behind a page that checkEventPage accepted.
func after(result model.EventReadResult) model.EventCursor {
	cursor, _ := model.ParseEventCursor(result.Cursor)
	return cursor
}

// eventMachines lists the machines a query selects. Without names that is the
// whole fleet, from which eventCandidate chooses.
func (c Client) eventMachines(ctx context.Context, names []string) ([]model.Node, error) {
	var nodes []model.Node
	if len(names) == 0 {
		err := c.call(ctx, "", "nodes.list", map[string]any{}, &nodes)
		return nodes, err
	}
	for _, name := range names {
		node, err := c.eventNode(ctx, name)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(nodes, func(n model.Node) bool { return n.ID == node.ID }) {
			nodes = append(nodes, node)
		}
	}
	return nodes, nil
}

// eventCandidate excludes System companions from a whole-fleet query. They need
// an exact grant for every read and are only used when named.
func eventCandidate(node model.Node) bool {
	return !node.InstructionOnly && model.ValidEventSource(node.ID) && node.ID != model.EventSourceAny
}

// ErrTooManyEventNodes means a query selects more machines that offer events
// than one cursor can hold.
var ErrTooManyEventNodes = fmt.Errorf("more than %d machines offer events; name the machines to read", MaxFollowedEventNodes)

func validateEventTypes(types []string) error { return model.EventReadRequest{Types: types}.Validate() }

// EventCoverage tells how much of the selection is being read. System
// companions that were not named are not part of it.
type EventCoverage struct {
	Read        int `json:"read"`
	Offline     int `json:"offline,omitempty"`
	Unsupported int `json:"unsupported,omitempty"` // Without events.
	NotShared   int `json:"notShared,omitempty"`   // Only for a worker's own reads.
	Unreadable  int `json:"unreadable,omitempty"`  // Denied or failed.
}

func (c EventCoverage) Partial() bool {
	return c.Offline+c.Unsupported+c.NotShared+c.Unreadable != 0
}

func (c EventCoverage) String() string {
	text := fmt.Sprintf("reading %d of %d machines", c.Read, c.Read+c.Offline+c.Unsupported+c.NotShared+c.Unreadable)
	for _, part := range []struct {
		n    int
		what string
	}{{c.Offline, "offline"}, {c.Unsupported, "without event support"}, {c.NotShared, "not sharing events"}, {c.Unreadable, "unreadable"}} {
		if part.n != 0 {
			text += fmt.Sprintf(", %d %s", part.n, part.what)
		}
	}
	return text
}

func (c *EventCoverage) add(err error) {
	var failed *eventReadError
	switch {
	case err == nil:
		c.Read++
	case errors.As(err, &failed) && failed.unsupported:
		c.Unsupported++
	case errors.As(err, &failed) && failed.notShared:
		c.NotShared++
	default:
		c.Unreadable++
	}
}

// eventFailures chooses the error for a fleet none of whose machines could be
// read. A refusal only stands when no machine might answer later.
type eventFailures struct{ denied, transient error }

func (f *eventFailures) add(err error) {
	var failed *eventReadError
	switch {
	case !errors.As(err, &failed) || !failed.definitive():
		if f.transient == nil {
			f.transient = err
		}
	case failed.denied && !failed.notShared && f.denied == nil:
		f.denied = err
	}
}

func (f eventFailures) err() error {
	if f.transient != nil {
		return f.transient
	}
	return f.denied
}

// eachEventNode calls visit for every index from a bounded number of
// goroutines until it returns false, and waits for them.
func eachEventNode(count int, visit func(int) bool) {
	var wg sync.WaitGroup
	var next atomic.Int64
	for range min(eventReadWorkers, count) {
		wg.Go(func() {
			for {
				i := int(next.Add(1)) - 1
				if i >= count || !visit(i) {
					return
				}
			}
		})
	}
	wg.Wait()
}

// EventPollQuery reads once from several machines.
type EventPollQuery struct {
	Nodes  []string // Names or stable IDs; empty means the whole fleet.
	Types  []string // Type patterns; empty means all.
	Cursor string   // Empty establishes the current position.
	// MaxAge skips older events when Cursor is set. Sources count whole
	// seconds; a fraction shortens it, and less than one second starts from
	// now. Zero does not limit.
	MaxAge time.Duration
	Limit  int
}

type PolledEvent struct {
	model.Event
	SourceName string `json:"sourceName,omitempty"`
	// Epoch identifies the log that numbered the event. Sequence numbers start
	// again in a new one.
	Epoch string `json:"epoch"`
}

type EventPollResult struct {
	Events    []PolledEvent `json:"events"`
	Cursor    string        `json:"cursor"`
	Truncated bool          `json:"truncated"`
	HasMore   bool          `json:"hasMore"`
	Coverage  EventCoverage `json:"coverage"`
}

// EventsPoll returns events after a combined cursor, each machine's in order.
// With an empty cursor it returns none and a cursor for the next call. When
// reading the whole fleet, machines that cannot be read now keep their position
// for a later poll, and it fails only when none could be read. A named machine
// that cannot be read is an error.
func (c Client) EventsPoll(ctx context.Context, q EventPollQuery) (EventPollResult, error) {
	failure := func(err error) (EventPollResult, error) { return EventPollResult{Events: []PolledEvent{}}, err }
	if err := validateEventTypes(q.Types); err != nil {
		return failure(eventInput(err))
	}
	limit := q.Limit
	if limit <= 0 {
		limit = model.DefaultEventReadLimit
	}
	limit = min(limit, model.MaxEventReadLimit)
	positions := eventPositions{since: time.Now(), nodes: map[string]model.EventCursor{}}
	if q.Cursor != "" {
		var err error
		if positions, err = decodeEventPositions(q.Cursor); err != nil {
			return failure(err)
		}
	}
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, eventPollTimeout)
	defer cancel()
	peer, err := c.backend(ctx)
	if err != nil {
		return failure(err)
	}
	machines, err := c.eventMachines(ctx, q.Nodes)
	if err != nil {
		return failure(err)
	}
	fleet := len(q.Nodes) == 0
	result := EventPollResult{Events: []PolledEvent{}}
	reader := c.newEventReader(peer == nil, q.Types, positions.since)
	reader.maxAge = q.MaxAge
	if q.Cursor == "" {
		reader.maxAge = 0
	}
	known := positions.nodes
	positions.nodes = map[string]model.EventCursor{}
	var away []string // Machines that only keep their position.
	var nodes []eventNode
	for _, machine := range machines {
		switch {
		case fleet && !eventCandidate(machine):
			continue
		case fleet && (!machine.Online || machine.Disabled):
			result.Coverage.Offline++
			away = append(away, machine.ID)
			continue
		}
		nodes = append(nodes, newEventNode(machine))
	}
	var failures eventFailures
	if fleet {
		// Only machines with events count towards the limit.
		checkCtx, cancel := context.WithTimeout(ctx, eventPollTimeout/2)
		errs := make([]error, len(nodes))
		eachEventNode(len(nodes), func(i int) bool {
			ctx, cancel := context.WithTimeout(checkCtx, eventPollReadTimeout)
			defer cancel()
			errs[i] = reader.check(ctx, nodes[i])
			return true
		})
		cancel()
		var readable []eventNode
		for i, node := range nodes {
			if errs[i] == nil {
				readable = append(readable, node)
				continue
			}
			result.Coverage.add(errs[i])
			failures.add(errs[i])
			away = append(away, node.id)
		}
		nodes = readable
		if len(nodes) > 1 {
			// A busy machine must not always fill the page before the others.
			first := rand.IntN(len(nodes))
			nodes = slices.Concat(nodes[first:], nodes[:first])
		}
	}
	if len(nodes) > MaxFollowedEventNodes {
		return failure(ErrTooManyEventNodes)
	}
	for _, node := range nodes {
		if position, ok := known[node.id]; ok {
			positions.nodes[node.id] = position
		}
	}
	slices.Sort(away)
	for _, id := range away {
		if position, ok := known[id]; ok && len(positions.nodes) < MaxFollowedEventNodes {
			positions.nodes[id] = position
		}
	}
	var (
		mu           sync.Mutex
		size         int
		full         bool
		read, unread int
	)
	// take adds a page until the response is full. The caller holds mu.
	take := func(node eventNode, position model.EventCursor, page model.EventReadResult) {
		result.Truncated = result.Truncated || page.Truncated
		position = before(position, page)
		for _, event := range page.Events {
			if len(result.Events) == limit || len(result.Events) != 0 && size+len(event.Data) > maxEventPollBytes {
				full, result.HasMore = true, true
				positions.nodes[node.id] = position
				return
			}
			result.Events = append(result.Events, PolledEvent{Event: event, SourceName: node.name, Epoch: page.Epoch})
			size += len(event.Data)
			position = model.EventCursor{Epoch: page.Epoch, Seq: event.Seq}
		}
		result.HasMore = result.HasMore || page.HasMore
		positions.nodes[node.id] = after(page)
	}
	var failed error
	eachEventNode(len(nodes), func(i int) bool {
		node := nodes[i]
		mu.Lock()
		if full || failed != nil {
			mu.Unlock()
			return false
		}
		if len(result.Events) == limit {
			// Whether the remaining machines have events is unknown.
			full, result.HasMore = true, true
			mu.Unlock()
			return false
		}
		position := positions.nodes[node.id]
		mu.Unlock()
		readCtx, cancel := context.WithTimeout(ctx, eventPollReadTimeout)
		defer cancel()
		var page model.EventReadResult
		var err error
		if q.Cursor == "" {
			page, err = reader.now(readCtx, node)
		} else {
			page, err = reader.start(readCtx, node, position, limit)
		}
		mu.Lock()
		defer mu.Unlock()
		if err == nil {
			read++
			take(node, position, page)
			return true
		}
		if !fleet && failed == nil {
			failed = err
		}
		unread++
		result.Coverage.add(err)
		failures.add(err)
		return true
	})
	if err := caller.Err(); err != nil {
		return failure(err)
	}
	if failed != nil {
		return failure(failed)
	}
	if err := failures.err(); read == 0 && err != nil {
		return failure(err)
	}
	// Machines behind a full page are read by the next poll.
	result.Coverage.Read = len(nodes) - unread
	result.Cursor = positions.encode()
	return result, nil
}
