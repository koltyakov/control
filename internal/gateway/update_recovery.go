package gateway

import (
	"slices"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/update"
)

// Longer than both the two-minute maintenance reservation and restart grace.
// Expiry releases the global barrier, never the affected node's commit fence.
const offlineCommitGrace = 5 * time.Minute

// Called under rolloutMu, including for completed deployments and immediately
// before publication. Hold mu through the transition so registration and the
// last offline check cannot straddle the durable write.
func (g *Gateway) reconcileCommits(d *update.Deployment, now time.Time) (*update.Deployment, error) {
	if d == nil || d.Contract < 2 || len(d.InFlight)+len(d.RecoveryPending) == 0 {
		return d, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	changed := false
	for id, recovery := range d.RecoveryPending {
		peer := g.snapshotRolloutPeer(id, now)
		if recovery.DeploymentID == d.ID && wentBack(d, peer) && !g.machineStates[id].Unregistered {
			continue // advanceNodes also has to keep that this happened.
		}
		if g.machineStates[id].Unregistered || recovered(d, recovery, peer) {
			delete(d.RecoveryPending, id)
			changed = true
		}
	}
	for _, id := range d.InFlight {
		n := g.nodes[id]
		since := d.OfflineSince[id]
		if g.peers[id] != nil || n.Online {
			if !since.IsZero() {
				delete(d.OfflineSince, id)
				changed = true
			}
			continue
		}
		// A pre-upgrade intent has no clock. Backdate only with evidence of
		// this restart's disconnect, not an arbitrary old registration time.
		s := g.updateStatus[id]
		if since.IsZero() {
			since = now
			if !n.LastSeen.IsZero() && (s.ID == d.ID || slices.Contains(d.Deferred, id)) {
				since = n.LastSeen
			}
		}
		// A reconnect/disconnect between ticks starts a new grace period.
		if n.LastSeen.After(since) && !n.LastSeen.After(now) {
			since = n.LastSeen
		}
		if since.After(now) {
			since = now
		}
		if now.Sub(since) < offlineCommitGrace && !g.machineStates[id].Unregistered {
			if !since.Equal(d.OfflineSince[id]) {
				if d.OfflineSince == nil {
					d.OfflineSince = make(map[string]time.Time)
				}
				d.OfflineSince[id] = since.UTC()
				changed = true
			}
			continue
		}
		asset, _ := d.Manifest.Asset(n.OS, n.Software.Arch)
		target := buildinfo.Info{Version: d.Manifest.Version, OS: asset.OS, Arch: asset.Arch, SHA256: asset.SHA256}
		if s.ID == d.ID && s.StagedSoftware.Version == target.Version && update.Matches(s.StagedSoftware, asset) {
			target = s.StagedSoftware
		}
		if d.RecoveryPending == nil {
			d.RecoveryPending = make(map[string]update.Recovery)
		}
		d.RecoveryPending[id] = update.Recovery{DeploymentID: d.ID, OfflineSince: since.UTC(), Previous: n.Software, Target: target}
		delete(d.OfflineSince, id)
		changed = true
	}
	if !changed {
		return d, nil
	}
	if err := g.updates.SaveRecovery(d.ID, d.OfflineSince, d.RecoveryPending); err != nil {
		return nil, err
	}
	return g.updates.Current(), nil
}

// wentBack reports whether a node returned to its previous version after a
// commit. A previous version that does not know this cannot report it, but only
// Windows has a helper that starts it again. There it went back if another
// process of it accepts work since the commit, still without the release.
func wentBack(d *update.Deployment, peer rolloutPeer) bool {
	s, id := peer.status, peer.node.ID
	if !peer.fresh || s.Paused || s.State == "restarting" {
		return false
	}
	if s.ID == d.ID && s.WentBack() {
		return true
	}
	committed := slices.Contains(d.InFlight, id) || d.RecoveryPending[id].DeploymentID == d.ID
	asset, ok := d.Manifest.Asset(peer.node.OS, peer.node.Software.Arch)
	return peer.node.OS == "windows" && committed && d.Commits[id].Replaced(peer.instance, peer.connected) &&
		ok && !update.IsSoftwareCurrent(s.Software, d.Manifest.Version, asset)
}

// A newly started updater may already have staged a newer selection before
// reporting. Check the running bytes against registration, not just the label
// or a staged download. This resolves uncertainty, not historical success.
func recovered(d *update.Deployment, r update.Recovery, peer rolloutPeer) bool {
	s := peer.status
	if !peer.fresh || s.Paused || s.State == "restarting" || s.ID != r.DeploymentID && s.ID != d.ID {
		return false
	}
	if s.State == "error" && s.ID == r.DeploymentID {
		return true
	}
	running := s.Software
	matches := func(info buildinfo.Info) bool {
		return running.OS == info.OS && running.Arch == info.Arch && running.Version == info.Version &&
			running.SHA256 == info.SHA256 && update.ValidDigest(info.SHA256)
	}
	if !matches(peer.node.Software) {
		return false
	}
	if matches(r.Target) {
		return true
	}
	asset, ok := d.Manifest.Asset(running.OS, running.Arch)
	if !ok || s.ID != d.ID || d.ID == r.DeploymentID {
		return false
	}
	if running.Version == d.Manifest.Version && update.Matches(running, asset) {
		return true
	}
	// The original runtime finished staging a different verified selection
	// on its serialized command loop. Never reissue the uncertain old commit.
	return matches(r.Previous) && s.State == "staged" && s.StagedSoftware.Version == d.Manifest.Version &&
		update.Matches(s.StagedSoftware, asset) && asset.SHA256 != r.Target.SHA256
}

// An interrupted switch can return on either side. Don't cross a protocol
// boundary that would prevent one of those executables from reconnecting.
func recoverySupportsGateway(d *update.Deployment, current, next int) bool {
	if current != next {
		for _, r := range d.RecoveryPending {
			if !r.Previous.SupportsGateway(next) || !r.Target.SupportsGateway(next) {
				return false
			}
		}
	}
	return true
}
