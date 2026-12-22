package gateway

import (
	"slices"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/update"
)

type reservationFixture struct {
	t     *testing.T
	g     *Gateway
	d     *update.Deployment
	peers []rolloutPeer
}

func newReservationFixture(t *testing.T, ids ...string) *reservationFixture {
	g, d, info := deferralFixture(t)
	f := &reservationFixture{t: t, g: g, d: d}
	for _, id := range ids {
		s := update.Status{ID: d.ID, Software: info, State: "staged"}
		s.Software.Version, s.Software.SHA256 = "older", "older"
		f.peers = append(f.peers, rolloutPeer{node: model.Node{ID: id, OS: info.OS, Software: info, Online: true}, status: s, fresh: true})
	}
	return f
}

// advance returns the nodes that received kind in one coordinator pass.
func (f *reservationFixture) advance(kind string) []string {
	f.t.Helper()
	var sent []string
	if _, err := f.g.advanceNodes(f.g.updates.Current(), f.peers, true, false, func(id, k string, _ update.Command) {
		if k == kind {
			sent = append(sent, id)
		}
	}); err != nil {
		f.t.Fatal(err)
	}
	slices.Sort(sent)
	return sent
}

// elapse moves every recorded request into the past instead of sleeping.
func (f *reservationFixture) elapse(d time.Duration) {
	for id, r := range f.g.reservations {
		if !r.since.IsZero() {
			r.since = r.since.Add(-d)
		}
		if !r.failedAt.IsZero() {
			r.failedAt = r.failedAt.Add(-d)
		}
		f.g.reservations[id] = r
	}
}

func (f *reservationFixture) expect(want ...string) {
	f.t.Helper()
	if got := f.advance("update.prepare"); !slices.Equal(got, want) {
		f.t.Fatalf("prepared %v, want %v", got, want)
	}
}

// Two staged, idle nodes that ignore every request sort first and used to hold
// both slots forever.
func TestUnansweredReservationsReleaseSlots(t *testing.T) {
	f := newReservationFixture(t, "a", "b", "c", "d")
	f.expect("a", "b")
	f.elapse(reservationTimeout - time.Second)
	f.expect("a", "b")
	f.elapse(time.Second)
	f.expect("c", "d")

	// A responsive node proceeds to its ordinary durable commit.
	f.peers[2].status.State, f.peers[2].status.Paused, f.peers[2].status.LeaseUntil = "ready", true, time.Now().Add(time.Minute)
	if got := f.advance("update.commit"); !slices.Equal(got, []string{"c"}) || !slices.Equal(f.g.updates.Current().InFlight, []string{"c"}) {
		t.Fatal("responsive node did not commit", got)
	}

	// Timed-out nodes are asked again after the retry delay, for one more
	// bounded attempt. Here d has now ignored its own request too.
	f.peers = slices.Delete(f.peers, 2, 3)
	if err := f.g.updates.NodeInstall(f.d.ID, "c", false); err != nil {
		t.Fatal(err)
	}
	f.elapse(reservationRetry)
	f.expect("a", "b")
	f.elapse(reservationRetry)
	f.expect("d")
}

func TestManyUnresponsiveNodesCannotStarveOne(t *testing.T) {
	ids := []string{}
	for i := range 40 {
		ids = append(ids, string(rune('A'+i/26))+string(rune('a'+i%26)))
	}
	f := newReservationFixture(t, append(ids, "zz")...)
	for range len(ids)/2 + 1 {
		if slices.Contains(f.advance("update.prepare"), "zz") {
			return
		}
		f.elapse(reservationTimeout)
	}
	t.Fatal("retries starved the last node")
}

// The attempt clock runs only while the gateway is actually asking.
func TestReservationTimeoutIgnoresInterruptedRequests(t *testing.T) {
	for name, interrupt := range map[string]func(*rolloutPeer){
		"stale": func(p *rolloutPeer) { p.fresh = false },
		"busy":  func(p *rolloutPeer) { p.status.Busy = true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newReservationFixture(t, "a")
			f.expect("a")
			original := f.peers[0]
			interrupt(&f.peers[0])
			f.expect()
			f.elapse(reservationTimeout)
			f.peers[0] = original
			f.expect("a")
		})
	}
}

// Whether a committed switch ran is unknown, so its slot is never reassigned.
func TestReservationTimeoutKeepsCommittedSlots(t *testing.T) {
	f := newReservationFixture(t, "a", "b", "c")
	for _, id := range []string{"a", "b"} {
		if err := f.g.updates.NodeInstall(f.d.ID, id, true); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		f.expect("a", "b")
		f.elapse(reservationTimeout)
	}
	if got := f.g.updates.Current().InFlight; !slices.Equal(got, []string{"a", "b"}) {
		t.Fatal("timeout discarded commit intent", got)
	}
}
