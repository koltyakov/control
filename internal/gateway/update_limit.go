package gateway

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/update"
)

// maxUnconfirmedMachines bounds, for each platform, how many machines may wait
// for or have failed to confirm the selected release. A release that never
// starts again stops there instead of reaching every idle machine.
const maxUnconfirmedMachines = 2

// commitGate decides per platform whether another node may receive commit
// intent. The first commit goes out alone. Once a node has come back with the
// release, two may be under way, which the fleet-wide slots limit further.
type commitGate struct {
	version   string
	platforms map[string]*platformCommits
}

type platformCommits struct {
	proven  bool
	waiting int               // Commits that may still be confirmed in time.
	open    map[string]bool   // Machines with an unconfirmed commit.
	overdue map[string]string // Those that should have confirmed, with a name.
}

func platformKey(n model.Node) string { return n.OS + "/" + n.Software.Arch }

// machineKey counts both contexts of a Hybrid machine once, since switching the
// machine off takes both away.
func machineKey(n model.Node) string {
	if n.HybridID != "" {
		return n.UserID + "/" + n.HybridID
	}
	return n.ID
}

// Called under rolloutMu.
func (g *Gateway) newCommitGate(d *update.Deployment, now time.Time) *commitGate {
	gate := &commitGate{version: d.Manifest.Version, platforms: map[string]*platformCommits{}}
	// A connected node that never answers its commit has no offline clock, so
	// this process keeps one. Starting it again only waits longer.
	since := make(map[string]time.Time, len(d.InFlight))
	g.mu.Lock()
	defer g.mu.Unlock()
	add := func(id string, overdue bool) {
		n := g.nodes[id]
		p, key := gate.platform(n), machineKey(n)
		p.open[key] = true
		if overdue {
			p.overdue[key] = cmp.Or(n.Name, id)
		} else {
			p.waiting++
		}
	}
	for _, id := range d.InFlight {
		if since[id] = now; !g.commitSince[id].IsZero() {
			since[id] = g.commitSince[id]
		}
		if g.machineStates[id].Unregistered {
			continue
		}
		n := g.nodes[id]
		offline := g.peers[id] == nil && !n.Online
		add(id, now.Sub(since[id]) >= offlineCommitGrace ||
			offline && (slices.Contains(d.Deferred, id) || now.Sub(n.LastSeen) >= updateReconnectGrace))
	}
	g.commitSince = since
	for id, recovery := range d.RecoveryPending {
		// An intent of an earlier release says nothing about this one, and a
		// connected node did not get lost. On Windows it may have gone back, which
		// is only known from its first report.
		c := g.peers[id]
		lost := c == nil && !g.nodes[id].Online ||
			g.nodes[id].OS == "windows" && (c == nil || d.Commits[id].Replaced(c.instance, c.since))
		if recovery.DeploymentID == d.ID && lost && !g.machineStates[id].Unregistered {
			add(id, true)
		}
	}
	// A machine that went back by itself is as clear a sign as one that is gone.
	for id := range d.WentBack {
		n := g.nodes[id]
		asset, ok := d.Manifest.Asset(n.OS, n.Software.Arch)
		if !g.machineStates[id].Unregistered && (!ok || !update.IsSoftwareCurrent(n.Software, d.Manifest.Version, asset)) {
			add(id, true)
		}
	}
	for _, id := range d.Participants {
		n := g.nodes[id]
		asset, ok := d.Manifest.Asset(n.OS, n.Software.Arch)
		if ok && g.peers[id] != nil && update.IsSoftwareCurrent(n.Software, d.Manifest.Version, asset) {
			gate.platform(n).proven = true
		}
	}
	return gate
}

func (c *commitGate) platform(n model.Node) *platformCommits {
	key := platformKey(n)
	p := c.platforms[key]
	if p == nil {
		p = &platformCommits{open: map[string]bool{}, overdue: map[string]string{}}
		c.platforms[key] = p
	}
	return p
}

// allows reports whether the node may receive commit intent now.
func (c *commitGate) allows(n model.Node) bool {
	p := c.platform(n)
	if p.waiting >= maxUnconfirmedMachines || p.waiting > 0 && !p.proven {
		return false
	}
	return p.open[machineKey(n)] || len(p.open) < maxUnconfirmedMachines
}

func (c *commitGate) take(n model.Node) {
	p := c.platform(n)
	p.waiting++
	p.open[machineKey(n)] = true
}

// halts reports whether only a returning machine or a newer release lets the
// node update.
func (c *commitGate) halts(n model.Node) bool {
	p := c.platform(n)
	return len(p.overdue) >= maxUnconfirmedMachines && !p.open[machineKey(n)]
}

// halted explains the platforms that stopped, or returns nil.
func (c *commitGate) halted(platforms map[string]bool) error {
	if len(platforms) == 0 {
		return nil
	}
	parts := make([]string, 0, len(platforms))
	for _, key := range slices.Sorted(maps.Keys(platforms)) {
		names := slices.Sorted(maps.Values(c.platforms[key].overdue))
		parts = append(parts, fmt.Sprintf("%s stopped: %s did not come back after updating to %s, or went back to the previous version", key, strings.Join(names, " and "), c.version))
	}
	return errors.New(strings.Join(parts, "; ") + ". Other machines on a stopped platform keep their version until one of these runs it or a newer release is published")
}
