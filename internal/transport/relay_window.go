package transport

import (
	"context"
	"encoding/binary"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/protocol"
)

// The gateway queues relay data for a slow receiver and closes a session that
// exceeds its bound. Yamux windows cannot prevent that, because they apply to
// one stream while the bound covers all streams of a session, and all sessions
// of a receiver share one queue. Each receiver therefore tells the sender of a
// relay link how much it may send in total. A sender without a limit, because
// its receiver or gateway is older, is not restricted.
const relayWindowKind = "window"

// relayAmount counts payload bytes and packets. Both are bounded in the
// gateway's queue, where many small records run out of packets first.
type relayAmount struct{ bytes, packets uint64 }

func (a relayAmount) add(b relayAmount) relayAmount {
	return relayAmount{a.bytes + b.bytes, a.packets + b.packets}
}

func (a relayAmount) atMost(b relayAmount) relayAmount {
	return relayAmount{min(a.bytes, b.bytes), min(a.packets, b.packets)}
}

// relayBudget is what all active relay links of one receiver may have
// outstanding together. The gateway accepts 7.5 MiB and 960 data packets per
// destination, counting packet overhead. The difference covers that overhead,
// the minimum of links that find the budget taken, and idle links, which keep a
// small window so that they can start at once.
var relayBudget = relayAmount{6 << 20, 768}

// relayMinimum lets a link progress when others hold the budget. It exceeds
// the largest packet. On a slow path every receiving link keeps this much in
// flight, and new requests wait behind all of it. A fast path carries twice as
// much in no time, and a link with a long round trip needs it.
var (
	relayMinimum     = relayAmount{128 << 10, 32}
	relayMinimumFast = uint64(256 << 10)
)

// relayIdleAfter without data ends a link's claim on the budget, unless its data
// may still wait behind that of other links.
const relayIdleAfter = 2 * time.Second

// relayRecentPeriod limits what is in flight to the bytes that arrived within
// it. The gateway's heartbeat waits behind data already on its way to a peer,
// and its answer behind data the peer sends. A full window took 18 seconds at
// 2 Mbps, while the gateway drops a peer that does not answer within 10.
const relayRecentPeriod = 3 * time.Second

// relayRecent counts the bytes of the last relayRecentPeriod. A new transfer
// doubles its window every round trip, and a burst after a stall counts only as
// the bytes it brought, so neither needs a measured rate.
type relayRecent struct {
	slots [6]uint64
	last  int64 // The slot that now belongs to, counted since relayEpoch.
}

var relayEpoch = time.Now()

func (r *relayRecent) add(now time.Time, n uint64) (total uint64) {
	slot := int64(now.Sub(relayEpoch) / (relayRecentPeriod / time.Duration(len(r.slots))))
	if slot-r.last >= int64(len(r.slots)) {
		*r = relayRecent{last: slot}
	}
	for r.last < slot {
		r.last++
		r.slots[r.last%int64(len(r.slots))] = 0
	}
	r.slots[r.last%int64(len(r.slots))] += n
	for _, bytes := range r.slots {
		total += bytes
	}
	return total
}

// relayWindows returns a link's largest window and its window while idle. The
// bulk window leaves a single 4 MiB stream unrestricted. The accepting side
// does not know which lane the sender uses.
func relayWindows(lane Lane) (full, idle relayAmount) {
	switch lane {
	case BulkLane:
		return relayAmount{4608 << 10, 256}, relayAmount{512 << 10, 128}
	case ControlLane:
		return relayAmount{768 << 10, 128}, relayAmount{256 << 10, 64}
	}
	return relayAmount{2 << 20, 512}, relayAmount{512 << 10, 128}
}

// relayMinimumFor returns the smallest window when this many links share the
// budget and all of them received recent bytes within relayRecentPeriod, of
// which the minimum is what arrives in a quarter of a second. Together the
// minimums must also fit the gateway's queue.
func relayMinimumFor(links int, recent uint64) relayAmount {
	n := uint64(max(links, 1))
	bytes := min(max(relayMinimum.bytes, recent/12), relayMinimumFast)
	return relayAmount{
		bytes:   max(min(bytes, relayBudget.bytes/n), largePacketSize),
		packets: max(min(relayMinimum.packets, relayBudget.packets/n), 4),
	}
}

// relayShares divides relayBudget among the links that are receiving. It also
// guards the claim fields of their flows.
type relayShares struct {
	mu     sync.Mutex
	active map[*relayFlow]bool // Links whose credit counts against the budget.
	recent relayRecent         // What all links received.
	// Bytes that all links received, and when they last received any.
	received   uint64
	receivedAt time.Time
}

// relayClaim is what relayShares knows about one link.
type relayClaim struct {
	closed bool
	recent relayRecent
	at     time.Time   // The last claim.
	window relayAmount // The last grant.
	// credit bounds what the sender may still send or has on its way.
	credit relayAmount
	// settled is the value of relayShares.received at which everything that was
	// in flight at the last claim has arrived.
	settled uint64
	// quiet is set while the link received nothing for relayIdleAfter, but its
	// data may still wait behind that of other links.
	quiet bool
}

// othersLocked sums up what the other active links may use at most, and what
// they may still send. Most quiet links have finished, so together they reserve
// only one minimum. With their whole credit, a path with a long round trip would
// leave the next transfer so little that the credit would not settle for long.
func (s *relayShares) othersLocked(f *relayFlow) (wanted, taken relayAmount) {
	var quiet relayAmount
	for other := range s.active {
		switch {
		case other == f:
		case other.claimed.quiet:
			quiet = relayMinimum
		default:
			wanted, taken = wanted.add(other.full), taken.add(other.claimed.credit)
		}
	}
	return wanted.add(quiet), taken.add(quiet)
}

// settleLocked notes when everything that is in flight now will have arrived.
func (s *relayShares) settleLocked(f *relayFlow) {
	f.claimed.quiet, f.claimed.settled = false, s.received
	for link := range s.active {
		f.claimed.settled += link.claimed.credit.bytes
	}
}

// budgetLocked returns what all links may have outstanding, given the bytes that
// arrived recently, and the least that each of this many links gets. Any link
// may use its idle window.
func (s *relayShares) budgetLocked(f *relayFlow, links int, consumed uint64, now time.Time) (budget, minimum relayAmount) {
	recent := s.recent.add(now, consumed)
	budget = relayBudget
	budget.bytes = min(budget.bytes, max(f.idle.bytes, recent))
	return budget, relayMinimumFor(links, recent)
}

func (s *relayShares) activateLocked(f *relayFlow) {
	if s.active == nil {
		s.active = map[*relayFlow]bool{}
	}
	s.active[f] = true
}

// claim returns the window for a link that has consumed bytes since its
// previous claim. It never promises more than the other links leave, so a
// second transfer waits for the first one's window to shrink. The bytes that
// arrived recently on all links bound the budget for a slow receiver, and those
// of this link bound its window for a slow sender.
func (s *relayShares) claim(f *relayFlow, consumed relayAmount, now time.Time) relayAmount {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.claimed.closed {
		return relayMinimum
	}
	s.activateLocked(f)
	budget, minimum := s.budgetLocked(f, len(s.active), consumed.bytes, now)
	s.received += consumed.bytes
	s.receivedAt = now
	full := f.full
	full.bytes = min(full.bytes, max(f.idle.bytes, f.claimed.recent.add(now, consumed.bytes)))
	wanted, taken := s.othersLocked(f)
	wanted = wanted.add(f.full)
	window := relayAmount{
		bytes:   min(full.bytes, relayShare(f.full.bytes, wanted.bytes, taken.bytes, budget.bytes, minimum.bytes)),
		packets: relayShare(f.full.packets, wanted.packets, taken.packets, budget.packets, minimum.packets),
	}
	// A smaller window does not recall what the sender was already allowed.
	credit := f.claimed.credit
	f.claimed.credit = relayAmount{
		bytes:   max(window.bytes, credit.bytes-min(credit.bytes, consumed.bytes)),
		packets: max(window.packets, credit.packets-min(credit.packets, consumed.packets)),
	}
	f.claimed.at, f.claimed.window = now, window
	s.settleLocked(f)
	return window
}

// start returns the first window of a link. The link counts as active, so that
// links that start together share the budget.
func (s *relayShares) start(f *relayFlow, now time.Time) relayAmount {
	s.mu.Lock()
	defer s.mu.Unlock()
	window := s.idleLocked(f, now)
	f.claimed.at = now
	if !f.claimed.closed {
		s.activateLocked(f)
		s.settleLocked(f)
	}
	return window
}

// idleLocked grants the window of a link that does not receive. Data that it
// sends waits behind that of active links, so beside those it only gets what
// they leave of the budget.
func (s *relayShares) idleLocked(f *relayFlow, now time.Time) relayAmount {
	window := f.idle
	if _, taken := s.othersLocked(f); taken != (relayAmount{}) {
		budget, minimum := s.budgetLocked(f, len(s.active)+1, 0, now)
		window.bytes = min(window.bytes, max(budget.bytes-min(budget.bytes, taken.bytes), minimum.bytes))
		window.packets = min(window.packets, max(budget.packets-min(budget.packets, taken.packets), minimum.packets))
	}
	f.claimed.credit, f.claimed.window = window, window
	return window
}

// expire ends the claim of a link that received nothing for relayIdleAfter and
// returns its idle window. It reports false if the link's data may still wait
// behind that of other links. Such a link gets nothing new, but loses what
// exceeds an idle window, because others may now use its share. All links share
// the path, so the data has most likely arrived once the others received as much
// as all links together had outstanding at the link's last claim. The gateway
// serves links in turn, so a link with many small packets can take longer. It
// then holds only an idle window too much, for which the gateway's queue has
// room.
func (s *relayShares) expire(f *relayFlow, now time.Time) (relayAmount, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(f.claimed.at) < relayIdleAfter {
		return f.claimed.window, false // It received data while the timer fired.
	}
	if s.active[f] && now.Sub(s.receivedAt) < relayIdleAfter && s.received < f.claimed.settled {
		f.claimed.quiet = true
		f.claimed.window = f.claimed.window.atMost(f.idle)
		return f.claimed.window, false
	}
	delete(s.active, f)
	return s.idleLocked(f, now), true
}

func relayShare(full, wanted, taken, budget, minimum uint64) uint64 {
	share := full
	if wanted > budget {
		share = full * budget / wanted
	}
	return max(min(share, budget-min(budget, taken)), minimum)
}

// release removes a closed link. A claim that comes later is ignored.
func (s *relayShares) release(f *relayFlow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f.claimed.closed = true
	delete(s.active, f)
}

// relayFlow is the flow control state of one relay link, for both directions.
type relayFlow struct {
	peer       *Peer
	link       *link
	full, idle relayAmount
	claimed    relayClaim // Guarded by relayShares.
	// claiming keeps the read path and the idle timer from claiming the same
	// bytes twice, and their announcements in order.
	claiming sync.Mutex

	mu sync.Mutex
	// Sending. The latest limit replaces the previous one, even with a lower
	// value: the receiver reduces windows that it can no longer afford.
	sent, limit relayAmount
	limited     bool
	changed     chan struct{}
	// Receiving.
	consumed, announced, window relayAmount // announced is consumed at the last announcement.
	dirty, sending              bool
	timer                       *time.Timer
}

func newRelayFlow(p *Peer, l *link) *relayFlow {
	return &relayFlow{peer: p, link: l, changed: make(chan struct{})}
}

// acquire waits until the receiver allows n more bytes in one packet.
func (f *relayFlow) acquire(ctx context.Context, n int) error {
	for {
		f.mu.Lock()
		next := f.sent.add(relayAmount{uint64(n), 1})
		if !f.limited || next.bytes <= f.limit.bytes && next.packets <= f.limit.packets {
			f.sent = next
			f.mu.Unlock()
			return nil
		}
		changed := f.changed
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// allow applies a limit received from the other side.
func (f *relayFlow) allow(data []byte) {
	if len(data) != 16 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limited = true
	f.limit = relayAmount{binary.BigEndian.Uint64(data), binary.BigEndian.Uint64(data[8:])}
	close(f.changed)
	f.changed = make(chan struct{})
}

// receive starts limiting the other side. It must run before the link's first
// read, and its announcement precedes any data the other side sends in bulk.
func (f *relayFlow) receive(lane Lane) {
	if !f.peer.relayWindow.Load() {
		return // The gateway would disconnect a peer that sends an unknown kind.
	}
	f.full, f.idle = relayWindows(lane)
	f.link.conn.onConsume = f.consume
	f.claiming.Lock()
	defer f.claiming.Unlock()
	f.announce(relayAmount{}, f.peer.relayShares.start(f, time.Now()))
	f.watchIdle()
}

// consume runs on the link's read path, so it only schedules announcements.
func (f *relayFlow) consume(n int) {
	f.mu.Lock()
	f.consumed = f.consumed.add(relayAmount{uint64(n), 1})
	used := f.unannouncedLocked()
	due := used.bytes >= f.window.bytes/8 || used.packets >= f.window.packets/8
	f.mu.Unlock()
	if due {
		f.claiming.Lock()
		defer f.claiming.Unlock()
		f.claimUnannounced()
	}
}

// unannouncedLocked returns what was consumed since the last announcement.
func (f *relayFlow) unannouncedLocked() relayAmount {
	return relayAmount{f.consumed.bytes - f.announced.bytes, f.consumed.packets - f.announced.packets}
}

// claimUnannounced claims for what was consumed since the last announcement, if
// anything. The caller holds claiming.
func (f *relayFlow) claimUnannounced() bool {
	f.mu.Lock()
	at, used := f.consumed, f.unannouncedLocked()
	f.mu.Unlock()
	if used == (relayAmount{}) {
		return false
	}
	f.announce(at, f.peer.relayShares.claim(f, used, time.Now()))
	f.watchIdle()
	return true
}

// announce allows window more than was consumed at the given position. Only one
// goroutine per link sends, and it always sends the latest state.
func (f *relayFlow) announce(at, window relayAmount) {
	f.mu.Lock()
	f.window, f.announced, f.dirty = window, at, true
	start := !f.sending
	f.sending = true
	f.mu.Unlock()
	if start && !f.peer.worker(f.flush) {
		f.mu.Lock()
		f.sending = false
		f.mu.Unlock()
	}
}

func (f *relayFlow) flush() {
	ctx := f.link.conn.ctx
	for {
		f.mu.Lock()
		if !f.dirty || ctx.Err() != nil {
			f.sending = false
			f.mu.Unlock()
			return
		}
		f.dirty = false
		limit := f.announced.add(f.window)
		f.mu.Unlock()
		data := binary.BigEndian.AppendUint64(make([]byte, 0, 16), limit.bytes)
		data = binary.BigEndian.AppendUint64(data, limit.packets)
		if f.peer.send(ctx, &protocol.Packet{Kind: relayWindowKind, To: f.link.remote, Session: f.link.id, Data: data}) == nil {
			continue
		}
		// The sender may be waiting for this limit, so a send that timed out
		// on a congested uplink must be repeated. A lost gateway connection
		// closes the link instead.
		f.mu.Lock()
		f.dirty = true
		f.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// watchIdle returns the link's share once it has not received for a while.
func (f *relayFlow) watchIdle() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.timer != nil {
		f.timer.Reset(relayIdleAfter)
		return
	}
	f.timer = time.AfterFunc(relayIdleAfter, func() {
		if f.link.conn.ctx.Err() != nil {
			return
		}
		f.claiming.Lock()
		defer f.claiming.Unlock()
		if f.claimUnannounced() {
			return // Slow, not idle.
		}
		window, idle := f.peer.relayShares.expire(f, time.Now())
		f.mu.Lock()
		at, changed := f.announced, f.window != window
		f.mu.Unlock()
		if changed {
			f.announce(at, window)
		}
		if !idle || window != f.idle {
			f.watchIdle() // There may be room for the whole idle window later.
		}
	})
}

func (f *relayFlow) close() {
	f.mu.Lock()
	if f.timer != nil {
		f.timer.Stop()
	}
	f.mu.Unlock()
	f.peer.relayShares.release(f)
}
