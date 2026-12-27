package gateway

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/store"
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

func (f *limitFixture) publish(version string, assets ...update.Asset) {
	f.t.Helper()
	if len(assets) == 0 {
		assets = f.g.updates.Current().Manifest.Assets
	}
	d, err := f.g.updates.Publish(update.Manifest{Version: version, Assets: assets}, "development")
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
	f.g.peers[id] = &connection{since: time.Now(), out: make(chan *protocol.Packet, 16)}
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
			s.SeenAt = f.clock // Never before the real time, which some checks use.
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

// A machine that restores its previous version comes back, but proves the same.
// That must last, since its status is lost with its connection. A previous
// version that does not know the field only reports the text.
func TestReleaseThatMachinesUndoStopsAfterTwo(t *testing.T) {
	for name, report := range map[string]func(*update.Status){
		"field": func(s *update.Status) { s.Error, s.Restored = "fixture failure", true },
		"older version": func(s *update.Status) {
			s.Error = "prepare temporary updater: the update to v2 failed and the previous runtime was started again: fixture failure"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t, nodeNames(6)...)
			attempts := map[string]int{}
			f.restart = func(id string) {
				attempts[id]++
				f.join(id, f.old)
				s := f.g.updateStatus[id]
				s.State = "error"
				report(&s)
				f.g.updateStatus[id] = s
			}
			if got := f.run(time.Hour); len(got) != 2 {
				t.Fatal("a release that machines undo was not limited to two of them", got)
			}
			halted := []string{"linux/amd64", "name-" + f.commits[0], "name-" + f.commits[1], "v2"}
			f.halted(halted...)
			for id, count := range attempts {
				if count != 1 {
					t.Fatalf("%s was stopped for the failed release %d times", id, count)
				}
			}
			// They connect again, or the gateway restarted, before they report.
			for _, id := range f.commits {
				f.join(id, f.old)
				s := f.g.updateStatus[id]
				s.State = "idle"
				f.g.updateStatus[id] = s
			}
			if saved, err := update.OpenRepository(filepath.Join(filepath.Dir(f.g.path), "updates")); err != nil || len(saved.Current().WentBack) != 2 {
				t.Fatal("the failures were not saved", err)
			}
			if got := f.run(time.Minute); len(got) != 0 {
				t.Fatal("the release went on to other machines", got)
			}
			f.restart = func(id string) { f.join(id, f.target()) }
			f.join(f.commits[0], f.target())
			if got := f.run(time.Minute); len(got) != 4 {
				t.Fatal("the rollout did not continue", got)
			}
		})
	}
}

// A previous version from before this limit cannot tell that Windows started it
// again. It only connects anew, still without the release, and must count.
func TestWindowsMachinesThatReturnUnchangedCount(t *testing.T) {
	for name, tc := range map[string]struct {
		away      time.Duration
		error     string
		proxy     bool
		inherited bool // From a gateway that did not save when it committed.
	}{
		"soon":                  {away: time.Minute},
		"soon, staging failed":  {away: time.Minute, error: "validation timed out"},
		"later":                 {away: 2 * offlineCommitGrace},
		"later, staging failed": {away: 2 * offlineCommitGrace, error: "validation timed out"},
		"proxy":                 {away: time.Minute, proxy: true}, // Is not committed again by itself.
		"inherited commit":      {away: 2 * offlineCommitGrace, error: "validation timed out", inherited: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newWindowsLimitFixture(t, 5)
			back := func(id, message string, restored bool) {
				f.join(id, f.old)
				if s := f.g.updateStatus[id]; message != "" {
					s.State, s.Error, s.Restored = "error", message, restored
					f.g.updateStatus[id] = s
				}
			}
			f.restart = func(id string) { back(id, "fixture failure", true) }
			if got := f.run(2 * time.Second); len(got) != 1 {
				t.Fatal("unexpected start", got)
			}
			f.restart = f.leave
			got := f.run(tc.away)
			if len(got) != 1 {
				t.Fatal("unexpected second commit", got)
			}
			second := got[0]
			f.g.proxyBlocks = map[string]bool{second: tc.proxy}
			if tc.inherited {
				path := filepath.Join(filepath.Dir(f.g.path), "updates")
				saved := f.g.updates.Current()
				saved.Commits = nil
				err := store.Write(filepath.Join(path, "deployment.json"), saved)
				if err == nil {
					f.g.updates, err = update.OpenRepository(path)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			f.restart = func(id string) { back(id, "fixture failure", true) }
			back(second, tc.error, false)
			if got := f.run(time.Hour); len(got) != 0 {
				t.Fatal("the release went on to other machines", got)
			}
			f.halted("windows/amd64", "name-"+f.commits[0], "name-"+second, "v3")
			if d := f.g.updates.Current(); len(d.InFlight)+len(d.RecoveryPending)+len(d.Commits) != 0 || len(d.WentBack) != 2 {
				t.Fatalf("the commit is still open: %v, %v, %v, %v", d.InFlight, d.RecoveryPending, d.Commits, d.WentBack)
			}
			f.restart = func(id string) { f.join(id, f.target()) }
			f.join(second, f.target())
			if got := f.run(time.Minute); len(got) != 3 {
				t.Fatal("the rollout did not continue", got)
			}
		})
	}
}

// An update that fails before it stops the machine says nothing about others,
// and neither does a new connection while the machine still holds its work back.
func TestWindowsMachinesThatStayedDoNotCount(t *testing.T) {
	f := newWindowsLimitFixture(t, 6)
	failures := 0
	f.restart = func(id string) {
		if failures++; failures > 3 {
			f.join(id, f.target())
			return
		}
		s := f.g.updateStatus[id]
		s.State, s.Error, s.Paused = "error", "insufficient disk space", false
		f.g.updateStatus[id] = s
	}
	f.run(time.Minute)
	if d := f.g.updates.Current(); failures < 4 || len(d.WentBack) != 0 {
		t.Fatal("failures without a restart counted", failures, d.WentBack)
	}
	f.halted()
	committed := time.Now().Add(-time.Second)
	peer := rolloutPeer{fresh: true, connected: time.Now(), node: model.Node{ID: "a", OS: "windows", Software: f.old}, status: update.Status{ID: f.d.ID, State: "staged", Software: f.old}}
	d := f.g.updates.Current()
	d.InFlight, d.Commits = []string{"a"}, map[string]update.Commit{"a": {At: committed, Instance: "first"}}
	inherited := *d // From a gateway that did not save this.
	inherited.InFlight, inherited.Commits = nil, nil
	inherited.RecoveryPending = map[string]update.Recovery{"a": {DeploymentID: d.ID}}
	restarted := peer
	restarted.instance = "second"
	if !wentBack(d, peer) || !wentBack(d, restarted) || !wentBack(&inherited, peer) {
		t.Fatal("a return was not recognized")
	}
	for name, change := range map[string]func(*rolloutPeer){
		"no report":        func(p *rolloutPeer) { p.fresh = false },
		"reserved":         func(p *rolloutPeer) { p.status.Paused = true },
		"restarting":       func(p *rolloutPeer) { p.status.State = "restarting" },
		"same connection":  func(p *rolloutPeer) { p.connected = committed.Add(-time.Second) },
		"runs the release": func(p *rolloutPeer) { p.status.Software = f.target() },
		"no helper":        func(p *rolloutPeer) { p.node.OS = "linux" },
		"same process":     func(p *rolloutPeer) { p.instance, p.status.State = "first", "error" },
		"no commit":        func(p *rolloutPeer) { p.node.ID = "b" },
	} {
		p := peer
		if change(&p); wentBack(d, p) {
			t.Error("counts as a return:", name)
		}
	}
}

func newWindowsLimitFixture(t *testing.T, count int) *limitFixture {
	t.Helper()
	f := newLimitFixture(t)
	asset := f.d.Manifest.Assets[0]
	asset.OS, asset.File = "windows", update.AssetName("windows", "amd64")
	if err := f.g.updates.Upload(strings.NewReader("deferral fixture executable"), asset); err != nil {
		t.Fatal(err)
	}
	f.publish("v3", asset)
	f.old.OS = "windows"
	for _, id := range nodeNames(count) {
		f.join(id, f.old)
	}
	return f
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
