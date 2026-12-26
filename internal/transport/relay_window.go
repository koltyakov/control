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

// relayBudget is what all active relay links of one receiver may have
// outstanding together. The gateway accepts 7.5 MiB and 960 data packets per
// destination, counting packet overhead. The difference covers that overhead,
// the minimum of links that find the budget taken, and idle links, which keep a
// small window so that they can start at once.
var relayBudget = relayAmount{6 << 20, 768}

// relayMinimum lets a link progress when others hold the budget. It exceeds
// the largest packet. On a slow path every receiving link keeps this much in
// flight, and new requests wait behind all of it.
var relayMinimum = relayAmount{128 << 10, 32}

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

// relayShares divides relayBudget among the links that are receiving.
type relayShares struct {
	mu     sync.Mutex
	active map[*relayFlow]relayAmount // Upper bound of what each may still send.
	recent relayRecent                // What all links received.
	// Bytes that all links received, and when they last received any.
	received   uint64
	receivedAt time.Time
}

// budgetFor returns what all links may have outstanding, given the bytes that
// arrived recently. Any link may use its idle window.
func (s *relayShares) budgetFor(f *relayFlow, consumed uint64, now time.Time) relayAmount {
	budget := relayBudget
	budget.bytes = min(budget.bytes, max(f.idle.bytes, s.recent.add(now, consumed)))
	return budget
}

// claim returns the window for a link that has consumed bytes since its
// previous claim. It never promises more than the other links leave, so a
// second transfer waits for the first one's window to shrink. The bytes that
// arrived recently on all links bound the budget for a slow receiver, and those
// of this link bound its window for a slow sender.
func (s *relayShares) claim(f *relayFlow, consumed relayAmount, now time.Time) relayAmount {
	s.mu.Lock()
	defer s.mu.Unlock()
	budget := s.budgetFor(f, consumed.bytes, now)
	s.received += consumed.bytes
	s.receivedAt = now
	full := f.full
	full.bytes = min(full.bytes, max(f.idle.bytes, f.recent.add(now, consumed.bytes)))
	if s.active == nil {
		s.active = map[*relayFlow]relayAmount{}
	}
	var wanted, taken relayAmount
	for other, outstanding := range s.active {
		if other != f {
			wanted, taken = wanted.add(other.full), taken.add(outstanding)
		}
	}
	wanted = wanted.add(f.full)
	window := relayAmount{
		bytes:   min(full.bytes, relayShare(f.full.bytes, wanted.bytes, taken.bytes, budget.bytes, relayMinimum.bytes)),
		packets: relayShare(f.full.packets, wanted.packets, taken.packets, budget.packets, relayMinimum.packets),
	}
	// A smaller window does not recall what the sender was already allowed.
	previous := s.active[f]
	s.active[f] = relayAmount{
		bytes:   max(window.bytes, previous.bytes-min(previous.bytes, consumed.bytes)),
		packets: max(window.packets, previous.packets-min(previous.packets, consumed.packets)),
	}
	f.settled = s.received + taken.bytes + s.active[f].bytes
	return window
}

// starting returns the window of a link without a claim. Data that it sends
// waits behind that of active links, so beside those it only gets what they
// leave of the budget.
func (s *relayShares) starting(f *relayFlow, now time.Time) relayAmount {
	s.mu.Lock()
	defer s.mu.Unlock()
	var taken relayAmount
	for other, outstanding := range s.active {
		if other != f {
			taken = taken.add(outstanding)
		}
	}
	if taken == (relayAmount{}) {
		return f.idle
	}
	budget := s.budgetFor(f, 0, now)
	return relayAmount{
		bytes:   min(f.idle.bytes, max(budget.bytes-min(budget.bytes, taken.bytes), relayMinimum.bytes)),
		packets: min(f.idle.packets, max(budget.packets-min(budget.packets, taken.packets), relayMinimum.packets)),
	}
}

// expire ends the claim of a link that received nothing for relayIdleAfter. It
// reports false if the link's data may still wait behind that of other links.
// They share the path, so it must have arrived once the others received as much
// as all links together had outstanding at the link's last claim.
func (s *relayShares) expire(f *relayFlow, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Sub(s.receivedAt) < relayIdleAfter && s.received < f.settled {
		return false
	}
	delete(s.active, f)
	return true
}

func relayShare(full, wanted, taken, budget, minimum uint64) uint64 {
	share := full
	if wanted > budget {
		share = full * budget / wanted
	}
	return max(min(share, budget-min(budget, taken)), minimum)
}

func (s *relayShares) release(f *relayFlow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, f)
}

// relayFlow is the flow control state of one relay link, for both directions.
type relayFlow struct {
	peer       *Peer
	link       *link
	full, idle relayAmount
	recent     relayRecent // Guarded by relayShares, as is settled.
	// settled is the value of relayShares.received at which everything that was
	// in flight at the last claim has arrived.
	settled uint64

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
	f.announce(f.peer.relayShares.starting(f, time.Now()))
}

// consume runs on the link's read path, so it only schedules announcements.
func (f *relayFlow) consume(n int) {
	f.mu.Lock()
	f.consumed = f.consumed.add(relayAmount{uint64(n), 1})
	used := f.unannouncedLocked()
	due := used.bytes >= f.window.bytes/8 || used.packets >= f.window.packets/8
	f.mu.Unlock()
	if due {
		f.claim(used)
	}
}

// unannouncedLocked returns what was consumed since the last announcement.
func (f *relayFlow) unannouncedLocked() relayAmount {
	return relayAmount{f.consumed.bytes - f.announced.bytes, f.consumed.packets - f.announced.packets}
}

func (f *relayFlow) claim(used relayAmount) {
	f.announce(f.peer.relayShares.claim(f, used, time.Now()))
	f.watchIdle()
}

// announce allows window more than has been consumed so far. Only one
// goroutine per link sends, and it always sends the latest state.
func (f *relayFlow) announce(window relayAmount) {
	f.mu.Lock()
	f.window, f.announced, f.dirty = window, f.consumed, true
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
			f.peer.relayShares.release(f)
			return
		}
		f.mu.Lock()
		used := f.unannouncedLocked()
		f.mu.Unlock()
		if used != (relayAmount{}) {
			f.claim(used) // Slow, not idle.
		} else if now := time.Now(); f.peer.relayShares.expire(f, now) {
			f.announce(f.peer.relayShares.starting(f, now))
		} else {
			f.watchIdle()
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
