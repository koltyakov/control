package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
)

// pausedDrain is a rollout in the pause after a gateway drain attempt that the
// relay session "held" outlasted. It runs on the fake clock of its bubble.
type pausedDrain struct {
	*testing.T
	g        *Gateway
	a, b     *connection
	switches atomic.Int32
}

// Documented durations, kept apart from the constants they check.
const (
	drainAttempt = 30 * time.Second
	drainPause   = 30 * time.Second
)

// pauseDrain also checks that the first attempt lasts its full time. The first
// failures switches fail.
func pauseDrain(t *testing.T, failures int32) *pausedDrain {
	t.Helper()
	f := &pausedDrain{T: t, a: &connection{}, b: &connection{}}
	f.g = switchFixture(t, func(string) error {
		if f.switches.Add(1) <= failures {
			return errors.New("fixture failure")
		}
		return nil
	})
	f.g.metricsCancel() // Minutes of host samples are not needed here.
	f.g.routes["a"], f.g.routes["b"] = f.a, f.b
	f.open("held")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); f.g.rolloutLoop(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	for range 5 {
		if f.advance(time.Second); f.state() == "draining" {
			break
		}
	}
	f.expect("draining", 0)
	f.advance(drainAttempt - time.Second)
	f.expect("draining", 0)
	if f.send("a", "open", "during-drain") {
		t.Fatal("drain admitted a new relay")
	}
	f.advance(time.Second)
	f.expect("waiting-relays", 0)
	return f
}

// advance moves the clock and lets the rollout finish the checks that are due.
func (f *pausedDrain) advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (f *pausedDrain) state() string { return f.g.updates.Current().GatewayState }

func (f *pausedDrain) expect(state string, switches int32) {
	f.Helper()
	if s, n := f.state(), f.switches.Load(); s != state || n != switches {
		f.Fatalf("gateway is %q after %d switches, want %q after %d; blockers %v", s, n, state, switches, f.g.gatewayBlockers())
	}
}

func (f *pausedDrain) send(from, kind, session string) bool {
	if from == "a" {
		return f.g.admitRelay("a", f.a, f.b, &protocol.Packet{Kind: kind, To: "b", Session: session})
	}
	return f.g.admitRelay("b", f.b, f.a, &protocol.Packet{Kind: kind, To: "a", Session: session})
}

func (f *pausedDrain) open(session string) {
	f.Helper()
	if !f.send("a", "open", session) || !f.send("b", "answer", session) {
		f.Fatal("relay refused: ", session)
	}
}

func (f *pausedDrain) finish(session string) {
	f.Helper()
	if !f.send("a", "close", session) || !f.send("b", "close", session) {
		f.Fatal("relay close refused: ", session)
	}
}

func TestGatewaySwitchesInDrainPauseOnceRelaysClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := pauseDrain(t, 0)
		f.advance(5 * time.Second)
		f.expect("waiting-relays", 0)
		if !f.send("a", "close", "held") {
			t.Fatal("close refused")
		}
		f.advance(5 * time.Second) // The other side has not closed yet.
		f.expect("waiting-relays", 0)
		if !f.send("b", "close", "held") {
			t.Fatal("close refused")
		}
		f.advance(time.Second)
		f.expect("switching", 1)
		if f.send("a", "open", "after-switch") {
			t.Fatal("relay admitted after the restart fence")
		}
	})
}

// Ending the pause early would refuse relays for as long as something else
// blocks the restart.
func TestDrainPauseAdmitsRelaysWhileOtherTrafficBlocksRestart(t *testing.T) {
	for _, test := range []struct {
		name  string
		block func(*Gateway) (release func())
	}{
		{"download", func(g *Gateway) func() {
			started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			h := g.maintenanceHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(started); <-release }))
			go func() {
				defer close(done)
				h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/updates/blobs/digest", nil))
			}()
			<-started
			return func() { close(release); <-done }
		}},
		{"packet-write", func(g *Gateway) func() {
			g.admission.packets.used.Add(128)
			return func() { g.admission.packets.used.Add(-128) }
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := pauseDrain(t, 0)
				release := sync.OnceFunc(test.block(f.g))
				t.Cleanup(release)
				f.finish("held")
				f.advance(5 * time.Second)
				f.expect("waiting-relays", 0)
				f.open("short")
				f.finish("short")
				release()
				f.advance(time.Second)
				f.expect("switching", 1)
			})
		})
	}
}

func TestRelayOpenedInDrainPauseWaitsForNextAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := pauseDrain(t, 0)
		f.open("late")
		f.finish("held")
		f.advance(drainPause - time.Second)
		f.expect("waiting-relays", 0)
		f.advance(time.Second)
		f.expect("draining", 0)
		if f.send("a", "open", "during-drain") {
			t.Fatal("next attempt admitted a new relay")
		}
		f.finish("late")
		f.advance(time.Second)
		f.expect("switching", 1)
	})
}

func TestNodeCommitBlocksSwitchInDrainPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := pauseDrain(t, 0)
		d := f.g.updates.Current()
		old := f.g.options.Software
		f.g.mu.Lock()
		f.g.nodes["node"] = model.Node{ID: "node", OS: old.OS, Software: old, Online: true}
		f.g.peers["node"] = &connection{out: make(chan *protocol.Packet, 64)}
		f.g.updateStatus["node"] = update.Status{ID: d.ID, Software: old, State: "restarting", Paused: true, SeenAt: time.Now()}
		f.g.mu.Unlock()
		t.Cleanup(func() { clear(f.g.peers) }) // It has no WebSocket to close.
		if err := f.g.updates.NodeInstall(d.ID, "node", true); err != nil {
			t.Fatal(err)
		}
		f.finish("held")
		f.advance(10 * time.Second)
		f.expect("waiting-nodes", 0)

		updated := old
		updated.Version, updated.SHA256 = d.Manifest.Version, d.Manifest.Assets[0].SHA256
		f.g.mu.Lock()
		f.g.updateStatus["node"] = update.Status{ID: d.ID, Software: updated, State: "applied", SeenAt: time.Now()}
		f.g.mu.Unlock()
		f.advance(time.Second)
		f.expect("switching", 1)
	})
}

func TestFailedSwitchInDrainPauseWaitsFiveMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := pauseDrain(t, 1)
		f.finish("held")
		f.advance(time.Second)
		f.expect("error", 1)
		if d := f.g.updates.Current(); !strings.Contains(d.Error, "fixture failure") {
			t.Fatalf("the failure is not visible: %+v", d)
		}
		f.open("after-failure")
		f.finish("after-failure")
		f.advance(5*time.Minute - time.Second)
		f.expect("error", 1)
		f.advance(time.Second)
		f.expect("switching", 2)
	})
}
