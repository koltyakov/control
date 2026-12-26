package gateway

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
)

// limitFixture runs a rollout of v2 against simulated nodes on a virtual clock.
type limitFixture struct {
	t       *testing.T
	g       *Gateway
	d       *update.Deployment
	old     buildinfo.Info
	clock   time.Time
	commits []string
	// restart decides what a node that received its commit does.
	restart func(id string)
}

func newLimitFixture(t *testing.T, ids ...string) *limitFixture {
	t.Helper()
	g, _, info := deferralFixture(t)
	clear(g.nodes)
	clear(g.peers)
	clear(g.updateStatus)
	if err := g.updates.SetPhase(g.updates.Current().ID, "complete", nil); err != nil {
		t.Fatal(err)
	}
	f := &limitFixture{t: t, g: g, old: info, clock: time.Now()}
	f.old.Version, f.old.SHA256, f.old.NodeGatewayMax = "v1", strings.Repeat("a", 64), 1
	f.publish("v2")
	for _, id := range ids {
		f.join(id, f.old)
	}
	return f
}

func (f *limitFixture) publish(version string) {
	f.t.Helper()
	d, err := f.g.updates.Publish(update.Manifest{Version: version, Assets: f.g.updates.Current().Manifest.Assets}, "development")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.g.updates.SetPhase(d.ID, "installing", nil); err != nil {
		f.t.Fatal(err)
	}
	f.d = f.g.updates.Current()
	f.g.options.Software = f.target()
	f.g.options.Software.GatewayProtocol = 1
}

func (f *limitFixture) target() buildinfo.Info {
	info := f.old
	info.Version, info.SHA256 = f.d.Manifest.Version, f.d.Manifest.Assets[0].SHA256
	return info
}

// join connects a node that has staged the release or already runs it.
func (f *limitFixture) join(id string, software buildinfo.Info) {
	n := f.g.nodes[id]
	n.ID, n.Name, n.OS, n.Software, n.Online, n.LastSeen = id, "name-"+id, software.OS, software, true, f.clock
	f.g.nodes[id] = n
	f.g.peers[id] = &connection{out: make(chan *protocol.Packet, 16)}
	state := "staged"
	if software.Version == f.d.Manifest.Version {
		state = "applied"
	}
	f.g.updateStatus[id] = update.Status{ID: f.d.ID, State: state, Software: software, StagedSoftware: f.target(), SeenAt: time.Now()}
}

func (f *limitFixture) leave(id string) {
	n := f.g.nodes[id]
	n.Online, n.LastSeen = false, f.clock
	f.g.nodes[id] = n
	delete(f.g.peers, id)
}

// run advances the clock in steps of one second and returns the new commits.
func (f *limitFixture) run(duration time.Duration) []string {
	f.t.Helper()
	before := len(f.commits)
	for end := f.clock.Add(duration); f.clock.Before(end); {
		f.clock = f.clock.Add(time.Second)
		d, err := f.g.reconcileCommits(f.g.updates.Current(), f.clock)
		if err == nil {
			d, err = f.g.reconcileDeferred(d, f.clock)
		}
		if err != nil {
			f.t.Fatal(err)
		}
		for id := range f.g.peers {
			s := f.g.updateStatus[id]
			s.SeenAt = time.Now()
			f.g.updateStatus[id] = s
		}
		var committed []string
		if _, err = f.g.advanceNodes(d, f.g.rolloutPeers(d), true, false, func(id, kind string, _ update.Command) {
			s := f.g.updateStatus[id]
			switch kind {
			case "update.prepare":
				s.State, s.Paused, s.LeaseUntil = "ready", true, time.Now().Add(2*time.Minute)
			case "update.resume":
				s.State, s.Paused = "staged", false
			case "update.commit":
				committed = append(committed, id)
			}
			f.g.updateStatus[id] = s
		}); err != nil {
			f.t.Fatal(err)
		}
		for _, id := range committed {
			if !slices.Contains(f.commits, id) {
				f.commits = append(f.commits, id)
			}
			f.restart(id)
		}
	}
	return f.commits[before:]
}

func (f *limitFixture) halted(want ...string) {
	f.t.Helper()
	text := ""
	if f.g.rolloutHalt != nil {
		text = f.g.rolloutHalt.Error()
	}
	if (text != "") != (len(want) != 0) {
		f.t.Fatalf("halt is %q, want it to name %v", text, want)
	}
	for _, part := range want {
		if !strings.Contains(text, part) {
			f.t.Fatalf("halt %q does not name %s", text, part)
		}
	}
}

func nodeNames(count int) []string {
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("node%d", i)
	}
	return ids
}

func TestReleaseThatNeverStartsStopsAfterTwoMachines(t *testing.T) {
	f := newLimitFixture(t, nodeNames(8)...)
	f.restart = f.leave
	if got := f.run(time.Minute); len(got) != 1 {
		t.Fatal("the first node did not update alone", got)
	}
	f.halted()
	if got := f.run(time.Hour); len(got) != 1 || len(f.commits) != 2 {
		t.Fatal("a release that never starts was not limited to two machines", f.commits)
	}
	f.halted("linux/amd64", "name-"+f.commits[0], "name-"+f.commits[1], "v2")
	// The operator sees it in the deployment, which other platforms still install.
	for range 2 {
		f.g.showInstalling(f.g.updates.Current())
		if d := f.g.updates.Current(); d.Phase != "installing" || d.Error != f.g.rolloutHalt.Error() {
			t.Fatal("the stop is not visible", d.Phase, d.Error)
		}
	}

	// A machine that comes back with the release lifts the stop, and proves it.
	f.restart = func(id string) { f.join(id, f.target()) }
	f.join(f.commits[0], f.target())
	if got := f.run(time.Minute); len(got) != 6 {
		t.Fatal("the rollout did not continue", got)
	}
	f.halted()
	if f.g.showInstalling(f.g.updates.Current()); f.g.updates.Current().Error != "" {
		t.Fatal("the lifted stop is still shown", f.g.updates.Current().Error)
	}
}

func TestNewReleaseReplacesAStoppedOne(t *testing.T) {
	f := newLimitFixture(t, nodeNames(5)...)
	f.restart = f.leave
	f.run(time.Hour)
	f.halted("linux/amd64")
	f.publish("v3")
	for id := range f.g.peers {
		f.join(id, f.old)
	}
	f.restart = func(id string) { f.join(id, f.target()) }
	if got := f.run(time.Minute); len(got) != 3 {
		t.Fatal("the machines that did not return stopped the next release", got)
	}
	f.halted()
}

func TestOneOfflineMachineDoesNotStopTheOthers(t *testing.T) {
	for _, first := range []bool{true, false} {
		f := newLimitFixture(t, nodeNames(6)...)
		f.restart = func(id string) {
			if len(f.commits) == 1 == first && len(f.commits) <= 2 {
				f.leave(id)
			} else {
				f.join(id, f.target())
			}
		}
		if got := f.run(10 * time.Minute); len(got) != 6 {
			t.Fatal("one machine that did not return stopped the others; first:", first, got)
		}
		f.halted()
	}
}

func TestPlatformsStopIndependently(t *testing.T) {
	f := newLimitFixture(t, "node0")
	gate := f.g.newCommitGate(f.d, f.clock)
	broken := model.Node{ID: "x", OS: "linux", Software: buildinfo.Info{OS: "linux", Arch: "arm64"}}
	for _, id := range []string{"x1", "x2"} {
		p := gate.platform(broken)
		p.open[id], p.overdue[id] = true, id
	}
	if gate.allows(broken) || !gate.halts(broken) || !gate.allows(f.g.nodes["node0"]) || gate.halts(f.g.nodes["node0"]) {
		t.Fatal("one platform decided for another")
	}
	if err := gate.halted(map[string]bool{"linux/arm64": true}); err == nil || strings.Contains(err.Error(), "amd64") {
		t.Fatal("wrong platform reported", err)
	}
}

// A connected node that never answers its commit must not hold the platform.
func TestSilentConnectedNodeDoesNotHoldThePlatform(t *testing.T) {
	f := newLimitFixture(t, nodeNames(3)...)
	f.restart = func(id string) {
		if len(f.commits) == 1 {
			s := f.g.updateStatus[id]
			s.State = "restarting"
			f.g.updateStatus[id] = s
			return
		}
		f.join(id, f.target())
	}
	if got := f.run(time.Minute); len(got) != 1 {
		t.Fatal("nodes did not wait for the first one", got)
	}
	for id, since := range f.g.commitSince {
		f.g.commitSince[id] = since.Add(-offlineCommitGrace)
	}
	if got := f.run(time.Minute); len(got) != 2 {
		t.Fatal("a silent node held its platform", got)
	}
}

func TestHybridMachineCountsOnce(t *testing.T) {
	f := newLimitFixture(t, nodeNames(6)...)
	pair := func(id, hybrid string) {
		n := f.g.nodes[id]
		n.UserID, n.HybridID = "fleet", hybrid
		f.g.nodes[id] = n
	}
	pair("node0", "machine")
	pair("node1", "machine")
	f.restart = func(id string) {
		if id == "node0" || id == "node1" {
			f.leave("node0")
			f.leave("node1")
			return
		}
		f.join(id, f.target())
	}
	if got := f.run(10 * time.Minute); len(got) != 5 {
		t.Fatal("one Hybrid machine that went offline stopped the others", got)
	}
	f.halted()
}
