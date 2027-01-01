package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
)

// updateStatusFreshness bounds how old a node's last update status may
// be for rollout decisions; nodes report unchanged status every 5..6s.
const updateStatusFreshness = 8 * time.Second

// Deferral lets the available fleet finish. An interrupted commit has a
// separate, longer grace before it stops blocking publication.
const updateReconnectGrace = 2 * time.Minute

type Options struct {
	Limits       Limits
	STUNServers  []string
	PublicURL    string
	SuperuserKey string
	// MetricsToken optionally admits scrapers to GET /v1/admin/metrics only.
	MetricsToken    string
	Software        buildinfo.Info
	Apply           func(string) error
	ReleaseRepo     string
	ReleaseAPI      string
	ReleaseToken    string
	ReleaseInterval time.Duration
}

func (g *Gateway) receiveUpdateStatus(n model.Node, c *connection, data []byte) bool {
	var status update.Status
	if len(data) > 8192 || json.Unmarshal(data, &status) != nil {
		return false
	}
	d := g.updates.Current()
	status.SeenAt = time.Now().UTC()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.peers[n.ID] != c || c.client {
		return false
	}
	previous := g.updateStatus[n.ID]
	latest := g.nodes[n.ID]
	before := latest
	if d != nil && status.ID == d.ID && status.State == "restarting" && (previous.ID != status.ID || previous.State != "restarting") {
		if asset, ok := d.Manifest.Asset(latest.Software.OS, latest.Software.Arch); ok && !update.IsCurrent(latest.Software, d.Manifest.Version, asset) {
			latest.UpdateUntil = status.SeenAt.Add(time.Minute)
		}
	}
	// A proxy child parks its gateway connection while its proxy restarts.
	// That disconnect is part of the rollout, not loss of the machine.
	if d != nil && proxyHeld(d, status) && !proxyHeld(d, previous) {
		latest.UpdateUntil = status.SeenAt.Add(time.Minute)
	}
	if updateAppliedAndResumed(d, status) {
		latest.UpdateUntil = time.Time{}
	}
	g.updateStatus[n.ID] = status
	c.statusAt = status.SeenAt
	if latest.UpdateUntil.Equal(before.UpdateUntil) {
		g.publishTelemetry(n.ID)
		return true
	}
	// A node chooses how often its reports alternate, so they must not each
	// cost a synchronous commit under g.mu. The grace only affects display and
	// takes effect here at once. Its batched write can lag by one flush
	// interval, but a disconnect that extends it still commits immediately.
	g.nodes[n.ID] = latest
	g.markPresenceDirtyLocked(n.ID)
	g.publishObservations(n.ID)
	return true
}

func updateAppliedAndResumed(d *update.Deployment, status update.Status) bool {
	if d == nil || status.ID != d.ID || status.Paused {
		return false
	}
	asset, ok := d.Manifest.Asset(status.Software.OS, status.Software.Arch)
	return ok && update.IsCurrent(status.Software, d.Manifest.Version, asset)
}

// Startup migration is pending only after the exact selected executable is
// running. This is not an applied acknowledgement and never authorizes a retry.
func updateStartupRefreshRequired(d *update.Deployment, status update.Status) bool {
	if d == nil || status.ID != d.ID || status.Software.Runtime != "supervised" || status.Software.Version != d.Manifest.Version {
		return false
	}
	asset, ok := d.Manifest.Asset(status.Software.OS, status.Software.Arch)
	return ok && update.Matches(status.Software, asset)
}

func updateSoftwareSettled(d *update.Deployment, status update.Status) bool {
	return !status.Paused && status.State != "restarting" &&
		(updateAppliedAndResumed(d, status) || updateStartupRefreshRequired(d, status))
}

func startupRefreshBlockers(d *update.Deployment, peers []rolloutPeer) int {
	if len(d.InFlight) != 0 {
		return 0
	}
	count := 0
	for _, peer := range peers {
		if _, ok := d.Manifest.Asset(peer.node.OS, peer.node.Software.Arch); !ok {
			continue
		}
		if !peer.fresh || !updateSoftwareSettled(d, peer.status) {
			return 0
		}
		if updateStartupRefreshRequired(d, peer.status) {
			count++
		}
	}
	return count
}

// Called under g.mu. Display grace never changes routing or rollout readiness.
func (g *Gateway) nodeUpdating(n model.Node, now time.Time, d *update.Deployment) bool {
	status := g.updateStatus[n.ID]
	return nodeUpdating(n, status, now, d)
}

// proxyHeld reports a child reservation held for its proxy's rollout.
func proxyHeld(d *update.Deployment, status update.Status) bool {
	return d != nil && status.ID == d.ID && status.Paused && status.ProxyFor != ""
}

// Called under g.mu. A committed node can close its connection before its
// final restarting report arrives. A reservation alone isn't a restart.
func (g *Gateway) updateDisconnect(n model.Node) bool {
	s := g.updateStatus[n.ID]
	restarting := (s.State == "restarting" || s.ProxyFor != "") && !n.UpdateUntil.IsZero()
	ready := s.Paused && s.State == "ready" && n.LastSeen.Sub(s.SeenAt) < updateStatusFreshness
	if !restarting && !ready {
		return false
	}
	d := g.updates.Current()
	return d != nil && s.ID == d.ID && (restarting || slices.Contains(d.InFlight, n.ID))
}

func fetchingUpdate(s update.Status) bool {
	return s.State == "checking-cache" || s.State == "downloading"
}

func nodeUpdating(n model.Node, status update.Status, now time.Time, d *update.Deployment) bool {
	fresh := n.Online && now.Sub(status.SeenAt) < updateStatusFreshness
	if fresh && updateAppliedAndResumed(d, status) {
		return false
	}
	if fresh && updateStartupRefreshRequired(d, status) {
		return true
	}
	if now.Before(n.UpdateUntil) || !n.Online && now.Before(n.GatewayReconnectUntil) {
		return true
	}
	if !fresh || d == nil || status.ID != d.ID {
		return false
	}
	return fetchingUpdate(status) || stagedStatus(status) || status.State == "applied" && status.Paused
}

func (g *Gateway) updateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/updates", g.auth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		selection := update.Selection{}
		if d := g.updates.Current(); d != nil {
			selection.ID, selection.Manifest = d.ID, d.Manifest
			selection.ReleaseRepo = g.updateReleaseRepo(d)
		}
		_ = json.NewEncoder(w).Encode(selection)
	}))
	mux.HandleFunc("GET /v1/updates/blobs/{hash}", g.auth(func(w http.ResponseWriter, r *http.Request) {
		hash := r.PathValue("hash")
		if !update.ValidDigest(hash) {
			http.NotFound(w, r)
			return
		}
		selected := false
		if deployment := g.updates.Current(); deployment != nil {
			for _, asset := range deployment.Manifest.Assets {
				selected = selected || asset.SHA256 == hash
			}
		}
		if !selected {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, g.updates.Blob(hash))
	}))
	mux.HandleFunc("PUT /v1/admin/updates/blobs/{hash}", g.admin(func(w http.ResponseWriter, r *http.Request) {
		asset := update.Asset{SHA256: r.PathValue("hash"), Size: r.ContentLength}
		if !update.ValidDigest(asset.SHA256) || asset.Size <= 0 || asset.Size > update.MaxBinarySize {
			http.Error(w, "invalid checksum or Content-Length", http.StatusBadRequest)
			return
		}
		r.Body = http.MaxBytesReader(w, &uploadBody{ReadCloser: r.Body, conn: http.NewResponseController(w)}, update.MaxBinarySize)
		if err := g.updates.Upload(r.Body, asset); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /v1/admin/updates", g.admin(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		var manifest update.Manifest
		if err := json.NewDecoder(r.Body).Decode(&manifest); err != nil {
			http.Error(w, "invalid manifest", http.StatusBadRequest)
			return
		}
		if err := g.validatePlatforms(manifest); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		g.rolloutMu.Lock()
		d, err := g.publishUpdate(manifest, "development")
		g.rolloutMu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		g.recordUpdateAudit(r, "update.publish", d)
		d.UnsupportedNodes = g.unsupportedNodes(d.Manifest)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(d)
	}))
	mux.HandleFunc("GET /v1/admin/updates", g.admin(func(w http.ResponseWriter, r *http.Request) {
		d := g.updates.Current()
		g.mu.Lock()
		now := time.Now()
		statuses := make(map[string]update.Status, len(g.nodes))
		names := make(map[string]string)
		var unsupported []update.UnsupportedNode
		if d != nil {
			unsupported = g.unsupportedNodesLocked(d.Manifest)
			// Identify blockers without turning update status into a directory
			// of unrelated machines in other accounts.
			for _, id := range d.InFlight {
				names[id] = g.nodes[id].Name
			}
			for id := range d.RecoveryPending {
				names[id] = g.nodes[id].Name
			}
		}
		deadlines := make(map[string]time.Time)
		progress := make(map[string]string, len(g.nodes))
		for id, node := range g.nodes {
			status, ok := g.updateStatus[id]
			if !ok {
				status.Software = node.Software
			}
			statuses[id] = status
			if !node.Online {
				progress[id] = disconnectedProgress(d, node, status, now)
				if d != nil && !d.OfflineSince[id].IsZero() {
					deadlines[id] = d.OfflineSince[id].Add(offlineCommitGrace)
				}
			}
		}
		for _, node := range unsupported {
			names[node.ID] = node.Name
			// A restart or gateway switch in progress is still worth showing.
			if state := progress[node.ID]; state == "" || state == "offline-pending" {
				progress[node.ID] = "unsupported-platform"
			}
		}
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		admission := make(map[string]string, len(statuses))
		for id, status := range statuses {
			admission[id] = "unknown"
			if _, known := progress[id]; known {
				continue // Disconnected, or not part of this rollout.
			}
			progress[id] = g.nodeUpdateProgress(d, status, now)
			// A parked child and a connected child can both be waiting
			// for a proxy. Only a live report tells us about admission.
			if d != nil && status.ID == d.ID && now.Sub(status.SeenAt) < updateStatusFreshness {
				admission[id] = "open"
				if status.Paused {
					admission[id] = "paused"
				}
			}
		}
		gatewayProgress := g.gatewayBlockers()
		if d != nil {
			gatewayProgress["state"] = d.GatewayState
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"deployment": d, "gateway": g.options.Software, "nodes": statuses, "nodeNames": names,
			"nodeProgress": progress, "nodeAdmission": admission, "gatewayUpdate": gatewayProgress,
			"publicationBlocker": d.PublicationBlocker(), "offlineCommitDeadlines": deadlines,
			"releaseFailure": g.releaseFailure.Load(),
		})
	}))
	mux.HandleFunc("POST /v1/admin/updates/check", g.admin(func(w http.ResponseWriter, r *http.Request) {
		d, err := g.fetchRelease(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		g.recordUpdateAudit(r, "update.check", d)
		if d != nil {
			d.UnsupportedNodes = g.unsupportedNodes(d.Manifest)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"deployment": d})
	}))
}

// Caller holds rolloutMu. Both GitHub and development publication must see
// expired offline commits even if the completed rollout loop is between ticks.
func (g *Gateway) publishUpdate(manifest update.Manifest, source string) (*update.Deployment, error) {
	if _, err := g.reconcileCommits(g.updates.Current(), time.Now()); err != nil {
		return nil, err
	}
	d, err := g.updates.Publish(manifest, source)
	if err != nil {
		return nil, err
	}
	if skipped := g.unsupportedNodes(d.Manifest); len(skipped) != 0 {
		platforms := make([]string, 0, len(skipped))
		for _, node := range skipped {
			platforms = append(platforms, node.OS+"/"+cmp.Or(node.Arch, "unknown"))
		}
		slices.Sort(platforms)
		slog.Warn("update lacks a binary for some nodes; they keep their current software", "version", d.Manifest.Version, "nodes", len(skipped), "platforms", slices.Compact(platforms))
	}
	return d, nil
}

func (g *Gateway) updateReleaseRepo(d *update.Deployment) string {
	if repository, ok := strings.CutPrefix(d.Source, "github:"); ok {
		return repository
	}
	if g.options.ReleaseRepo != "" {
		return g.options.ReleaseRepo
	}
	return g.options.Software.ReleaseRepo
}

// validatePlatforms requires only the gateway's own platform. Any account can
// enroll a machine the bundle does not cover, so nodes cannot veto a selection.
func (g *Gateway) validatePlatforms(manifest update.Manifest) error {
	if err := manifest.Validate(); err != nil {
		return err
	}
	if _, ok := manifest.Asset(g.options.Software.OS, g.options.Software.Arch); !ok {
		return errors.New("manifest must include the gateway platform")
	}
	return nil
}

func (g *Gateway) unsupportedNodes(manifest update.Manifest) []update.UnsupportedNode {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.unsupportedNodesLocked(manifest)
}

// unsupportedNodesLocked lists registered nodes the rollout skips because the
// manifest has no binary for them. It spans accounts, so only the superuser may
// see it. Caller holds g.mu.
func (g *Gateway) unsupportedNodesLocked(manifest update.Manifest) []update.UnsupportedNode {
	var skipped []update.UnsupportedNode
	for id, node := range g.nodes {
		if _, ok := manifest.Asset(node.OS, node.Software.Arch); !ok {
			skipped = append(skipped, update.UnsupportedNode{ID: id, Name: node.Name, OS: node.OS, Arch: node.Software.Arch})
		}
	}
	slices.SortFunc(skipped, func(a, b update.UnsupportedNode) int { return strings.Compare(a.ID, b.ID) })
	return skipped
}

// StartUpdates begins managed rollout after the server is configured. A fresh
// heartbeat and an acknowledged idle reservation are required from every online
// peer before any binary replacement can start.
func (g *Gateway) StartUpdates(ctx context.Context) {
	if g.superuser == "" || g.options.Apply == nil {
		return
	}
	g.updateCtx, g.updateCancel = context.WithCancel(ctx)
	g.updateWG.Add(1)
	go func() { defer g.updateWG.Done(); g.rolloutLoop(g.updateCtx) }()
	if g.options.ReleaseRepo != "" {
		g.updateWG.Add(1)
		go func() {
			defer g.updateWG.Done()
			interval := g.options.ReleaseInterval
			if interval <= 0 {
				interval = 15 * time.Minute
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				if _, err := g.fetchRelease(g.updateCtx); err != nil && g.updateCtx.Err() == nil {
					slog.Warn("release check", "error", err)
				}
				select {
				case <-g.updateCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
}

func (g *Gateway) control(id, kind string, command update.Command) bool {
	g.mu.Lock()
	peer := g.peers[id]
	g.mu.Unlock()
	if peer == nil || peer.client {
		return false
	}
	return peer.enqueue(&protocol.Packet{Kind: kind, From: update.GatewaySender, Data: model.JSON(command)})
}

type rolloutPeer struct {
	node          model.Node
	status        update.Status
	fresh         bool
	proxyWorkIdle bool
	connected     time.Time // When its current connection began, or zero.
	instance      string    // Of the process that connected, if it told.
}

// Caller holds mu. Both reports must belong to the same live connection.
func (g *Gateway) snapshotRolloutPeer(id string, now time.Time) rolloutPeer {
	c := g.peers[id]
	status, ok := g.updateStatus[id]
	var connected time.Time
	var instance string
	if c != nil {
		connected, instance = c.since, c.instance
	}
	return rolloutPeer{
		node:      g.nodes[id],
		status:    status,
		connected: connected,
		instance:  instance,
		fresh:     c != nil && ok && now.Sub(status.SeenAt) < updateStatusFreshness,
		// ActiveCount includes application tunnels and tasks, but not the
		// listener's CONNECT sockets that child parking is meant to drain.
		proxyWorkIdle: c != nil && c.health != nil && now.Sub(c.healthAt) < model.NodeHealthTTL &&
			c.health.ActiveCount == 0 && !c.health.Leased,
	}
}

func (g *Gateway) rolloutPeers(d *update.Deployment) []rolloutPeer {
	g.mu.Lock()
	defer g.mu.Unlock()
	ids := make(map[string]bool, len(g.peers))
	for id, c := range g.peers {
		if !c.client {
			ids[id] = true
		}
	}
	if d.Phase == "installing" {
		deferred := make(map[string]bool, len(d.Deferred))
		for _, id := range d.Deferred {
			deferred[id] = true
		}
		for _, id := range d.Participants {
			if !deferred[id] {
				ids[id] = true
			}
		}
	}
	// Each snapshot includes full node and update metadata. Growing this slice
	// repeatedly copies and abandons much more storage than the ID index.
	peers := make([]rolloutPeer, 0, len(ids))
	now := time.Now()
	for id := range ids {
		if g.clientOwners[id] {
			continue
		}
		peers = append(peers, g.snapshotRolloutPeer(id, now))
	}
	slices.SortFunc(peers, func(a, b rolloutPeer) int { return strings.Compare(a.node.ID, b.node.ID) })
	return peers
}

// Called under rolloutMu. Offline participants remain pending, never applied.
// Live connections always join rolloutPeers, even while marked deferred.
func (g *Gateway) reconcileDeferred(d *update.Deployment, now time.Time) (*update.Deployment, error) {
	// Only an installing deployment can gain deferred participants. Other
	// phases just reconcile existing deferrals when those nodes return.
	if d.Phase != "installing" && len(d.Deferred) == 0 {
		return d, nil
	}
	deferred := make(map[string]bool, len(d.Deferred))
	count := len(d.Deferred)
	if d.Phase == "installing" {
		count += len(d.Participants)
	}
	tracked := make(map[string]bool, count)
	for _, id := range d.Deferred {
		deferred[id] = true
		tracked[id] = true
	}
	if d.Phase == "installing" {
		for _, id := range d.Participants {
			tracked[id] = true
		}
	}
	g.mu.Lock()
	for id := range tracked {
		if g.clientOwners[id] {
			delete(deferred, id)
			continue
		}
		status := g.updateStatus[id]
		if g.peers[id] != nil {
			if now.Sub(status.SeenAt) < updateStatusFreshness && updateAppliedAndResumed(d, status) {
				delete(deferred, id)
			}
			continue
		}
		lastSeen := g.nodes[id].LastSeen
		if status.SeenAt.After(lastSeen) {
			lastSeen = status.SeenAt
		}
		if lastSeen.IsZero() {
			lastSeen = d.UpdatedAt
		}
		if d.Phase == "installing" && now.Sub(lastSeen) >= updateReconnectGrace {
			deferred[id] = true
		}
	}
	g.mu.Unlock()
	ids := make([]string, 0, len(deferred))
	for id := range deferred {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if slices.Equal(ids, d.Deferred) {
		return d, nil
	}
	if err := g.updates.SetDeferred(d.ID, ids); err != nil {
		return nil, err
	}
	return g.updates.Current(), nil
}

func (g *Gateway) stageGateway(ctx context.Context, d *update.Deployment) (string, buildinfo.Info, error) {
	asset, ok := d.Manifest.Asset(g.options.Software.OS, g.options.Software.Arch)
	if !ok {
		return "", buildinfo.Info{}, errors.New("gateway platform missing")
	}
	if update.IsCurrent(g.options.Software, d.Manifest.Version, asset) {
		return "", g.options.Software, nil
	}
	path := filepath.Join(filepath.Dir(g.path), "updates", "staged", asset.SHA256, asset.File)
	if update.Verify(path, asset) != nil {
		f, err := os.Open(g.updates.Blob(asset.SHA256))
		if err != nil {
			return "", buildinfo.Info{}, err
		}
		err = update.SaveBinary(f, path, asset)
		_ = f.Close()
		if err != nil {
			return "", buildinfo.Info{}, err
		}
	}
	info, err := update.ValidatedExecutable(ctx, path, d.Manifest.Version, asset)
	return path, info, err
}

// completeRolloutInterval spaces checks for late joiners once a rollout is
// complete; completeCleanupInterval spaces repeated binary pruning.
const (
	completeRolloutInterval = 10 * time.Second
	completeCleanupInterval = 15 * time.Minute
)

func (g *Gateway) rolloutLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var stagedID, stagedPath string
	var stagedInfo buildinfo.Info
	var stagedAt, selectedAt time.Time
	// A failed switch already drained relays; do not repeat that every second.
	var nextSwitch time.Time
	// gatewayBlocked records a selection whose gateway drain attempt timed
	// out; its nodes stop waiting for the gateway to go first.
	var gatewayBlocked string
	var nextAttempt time.Time
	var cleanedID string
	var nextCleanup, nextCompleteCheck time.Time
	requestedRestart := false
	defer func() {
		if !requestedRestart {
			g.cancelGatewayDrain()
		}
	}()
	type commandKey struct{ id, kind string }
	lastSent := map[commandKey]time.Time{}
	var sentDeployment string
	send := func(id, kind string, command update.Command) {
		key := commandKey{id, kind}
		if time.Since(lastSent[key]) < 5*time.Second {
			return
		}
		if g.control(id, kind, command) {
			lastSent[key] = time.Now()
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		func() {
			g.rolloutMu.Lock()
			defer g.rolloutMu.Unlock()
			d := g.updates.Current()
			if d == nil {
				return
			}
			if sentDeployment != d.ID {
				g.cancelGatewayDrain()
				clear(lastSent)
				sentDeployment = d.ID
				selectedAt = time.Now()
				nextSwitch = time.Time{}
			}
			if stagedID != d.ID {
				if !time.Now().Before(nextAttempt) {
					path, info, err := g.stageGateway(ctx, d)
					if err != nil {
						_ = g.updates.SetPhase(d.ID, "error", err)
						nextAttempt = time.Now().Add(30 * time.Second)
					} else {
						stagedID, stagedPath = d.ID, path
						stagedInfo = info
						stagedAt = time.Now()
						requestedRestart = false
					}
				}
			}
			var err error
			d, err = g.reconcileCommits(d, time.Now())
			if err != nil {
				slog.Warn("persist node update recovery", "error", err)
				return
			}
			d, err = g.reconcileDeferred(d, time.Now())
			if err != nil {
				return
			}
			// A completed, cleaned rollout only needs to notice late joiners;
			// copying every node each second buys nothing.
			if d.Phase == "complete" && cleanedID == d.ID {
				if time.Now().Before(nextCompleteCheck) {
					return
				}
				nextCompleteCheck = time.Now().Add(completeRolloutInterval)
			}
			peers := g.rolloutPeers(d)
			if len(lastSent) != 0 {
				retained := make(map[string]bool, len(peers))
				for _, peer := range peers {
					retained[peer.node.ID] = true
				}
				for key := range lastSent {
					if !retained[key.id] {
						delete(lastSent, key)
					}
				}
			}
			if requestedRestart {
				return
			}
			gatewayAsset, hasGateway := d.Manifest.Asset(g.options.Software.OS, g.options.Software.Arch)
			gatewayCurrent := hasGateway && update.IsCurrent(g.options.Software, d.Manifest.Version, gatewayAsset)
			// The selected gateway code can coordinate compatible node updates
			// even while its own startup entry still needs supervisor migration.
			gatewaySoftwareCurrent := hasGateway && update.IsSoftwareCurrent(g.options.Software, d.Manifest.Version, gatewayAsset)
			holdNodes := hasGateway && !gatewaySoftwareCurrent && gatewayBlocked != d.ID &&
				gatewayGoesFirst(peers, stagedID == d.ID, stagedPath, stagedInfo, selectedAt, time.Now())
			if !holdNodes {
				g.coordinateProxyRollout(d, peers, gatewaySoftwareCurrent, time.Now(), send)
			}
			peersApplied, err := g.advanceNodes(d, peers, gatewaySoftwareCurrent, holdNodes, send)
			if err != nil {
				return
			}
			d = g.updates.Current()
			if gatewayCurrent {
				if blocked := startupRefreshBlockers(d, peers); blocked != 0 {
					if err := g.updates.SetGatewayState(d.ID, "applied"); err != nil {
						return
					}
					if d.Phase != "blocked" {
						_ = g.updates.SetPhase(d.ID, "blocked", fmt.Errorf("startup refresh required for %d node profiles; selected software is running, but legacy supervisors remain", blocked))
					}
					return
				}
			}
			if peersApplied && gatewayCurrent {
				if err := g.updates.SetGatewayState(d.ID, "applied"); err != nil {
					return
				}
				if d.Phase != "complete" {
					if err := g.updates.SetPhase(d.ID, "complete", nil); err != nil {
						return
					}
				}
				if cleanedID != d.ID || !time.Now().Before(nextCleanup) {
					g.cleanupUpdates(ctx, d.ID)
					cleanedID, nextCleanup = d.ID, time.Now().Add(completeCleanupInterval)
				}
				return
			}
			if stagedID != d.ID {
				return
			}
			if time.Now().Before(nextSwitch) {
				return // The failure stays visible until the next attempt.
			}
			g.showInstalling(d)
			if stagedPath == "" {
				_ = g.updates.SetGatewayState(d.ID, "applied")
				return
			}
			// Do not interrupt a live commit handshake or proxy drain.
			if len(d.InFlight) != 0 {
				_ = g.updates.SetGatewayState(d.ID, "waiting-nodes")
				return
			}
			if g.proxyRollout != nil && !g.proxyRollout.releasing {
				_ = g.updates.SetGatewayState(d.ID, "waiting-proxy")
				return
			}
			if !recoverySupportsGateway(d, g.options.Software.GatewayProtocol, stagedInfo.GatewayProtocol) {
				_ = g.updates.SetGatewayState(d.ID, "waiting-recovery")
				return
			}
			for _, peer := range peers {
				if peer.status.Software.NodeGatewayMax > 0 && !peer.status.Software.SupportsGateway(stagedInfo.GatewayProtocol) {
					_ = g.updates.SetGatewayState(d.ID, "waiting-compatibility")
					return
				}
			}
			if gatewayHoldForDownloads(d, peers, stagedAt, time.Now()) {
				_ = g.updates.SetGatewayState(d.ID, "waiting-downloads")
				return
			}
			if g.drainGateway(time.Now()) {
				if err := g.updates.SetGatewayState(d.ID, "draining"); err != nil {
					g.cancelGatewayDrain()
					return
				}
			} else {
				// Relayed traffic outlasted a drain attempt and may persist
				// indefinitely; it must not also postpone node updates.
				gatewayBlocked = d.ID
				_ = g.updates.SetGatewayState(d.ID, "waiting-relays")
				// The pause before the next attempt keeps relay admission open.
				// Still try the fence: it passes once no traffic is left, and
				// otherwise changes nothing.
			}
			if !g.reserveRestart(stagedInfo.GatewayProtocol) {
				return
			}
			if err := g.updates.SetGatewayState(d.ID, "switching"); err != nil {
				g.releaseRestart()
				return
			}
			if err := g.options.Apply(stagedPath); err != nil {
				g.releaseRestart()
				_ = g.updates.SetGatewayState(d.ID, "error")
				_ = g.updates.SetPhase(d.ID, "error", err)
				nextSwitch = time.Now().Add(gatewaySwitchRetry)
				return
			}
			requestedRestart = true
		}()
	}
}

// showInstalling is called under rolloutMu. A platform that stopped is an error
// of a deployment that is still installing, as other platforms continue.
func (g *Gateway) showInstalling(d *update.Deployment) {
	if d.Phase == "installing" && d.Error == update.ShortError(g.rolloutHalt) {
		return
	}
	if g.rolloutHalt != nil {
		slog.Error("update rollout stopped for a platform", "error", g.rolloutHalt)
	}
	_ = g.updates.SetPhase(d.ID, "installing", g.rolloutHalt)
}

const (
	// gatewayFirstWindow bounds how long nodes wait for the gateway to switch
	// before they update independently. Staging, drain, and a restart normally
	// take seconds. A timed-out drain attempt releases nodes sooner.
	gatewayFirstWindow = 2 * time.Minute
	// gatewaySwitchRetry spaces attempts after a restart that did not happen.
	gatewaySwitchRetry = 5 * time.Minute
	// gatewayDownloadHold bounds how long node downloads can postpone the
	// gateway restart, so a stalled download cannot block it indefinitely.
	gatewayDownloadHold = 5 * time.Minute
)

// gatewayGoesFirst reports whether node offers wait for the gateway's own
// switch. Nodes then download from, and commit under, the new gateway, and the
// gateway restart never interrupts a node download or commit. Nodes that cannot
// connect to the staged gateway protocol must update first instead.
func gatewayGoesFirst(peers []rolloutPeer, staged bool, stagedPath string, info buildinfo.Info, selectedAt, now time.Time) bool {
	if selectedAt.IsZero() || now.Sub(selectedAt) >= gatewayFirstWindow {
		return false
	}
	if !staged {
		return true // Staging, or retrying a failed stage, within the window.
	}
	if stagedPath == "" {
		return false
	}
	for _, peer := range peers {
		software := peer.status.Software
		if software.NodeGatewayMax == 0 {
			software = peer.node.Software
		}
		if software.NodeGatewayMax > 0 && !software.SupportsGateway(info.GatewayProtocol) ||
			software.NodeGatewayMax == 0 && info.GatewayProtocol > 1 {
			return false
		}
	}
	return true
}

// gatewayHoldForDownloads reports whether the gateway should postpone its own
// restart while nodes fetch the selected executable from it. Gateway-first
// ordering normally prevents that overlap; it remains possible when a node
// starts and stages on its own, or after the gateway-first window. A restart
// during a download fails it with a proxy error and sends the node, and any
// companion waiting on the shared machine cache, into retry backoff.
func gatewayHoldForDownloads(d *update.Deployment, peers []rolloutPeer, stagedAt, now time.Time) bool {
	if stagedAt.IsZero() || now.Sub(stagedAt) >= gatewayDownloadHold {
		return false
	}
	for _, peer := range peers {
		if !peer.fresh || !peer.node.Online {
			continue
		}
		asset, ok := d.Manifest.Asset(peer.node.Software.OS, peer.node.Software.Arch)
		if !ok || update.IsCurrent(peer.node.Software, d.Manifest.Version, asset) {
			continue
		}
		if peer.status.ID == d.ID && fetchingUpdate(peer.status) {
			return true
		}
	}
	return false
}

func (g *Gateway) releaseRestart() {
	g.mu.Lock()
	g.restarting = false
	g.mu.Unlock()
	g.cancelGatewayDrain()
}

func stagedStatus(s update.Status) bool {
	return s.State == "staged" || s.State == "ready" || s.State == "busy" || s.State == "restarting"
}

func (g *Gateway) nodeMayUpdate(d *update.Deployment, s update.Status, gatewaySoftwareCurrent bool) bool {
	if s.StagedSoftware.NodeGatewayMax != 0 {
		asset, ok := d.Manifest.Asset(s.Software.OS, s.Software.Arch)
		return ok && s.StagedSoftware.Version == d.Manifest.Version && update.Matches(s.StagedSoftware, asset) && s.StagedSoftware.SupportsGateway(g.options.Software.GatewayProtocol)
	}
	return gatewaySoftwareCurrent
}

func disconnectedProgress(d *update.Deployment, n model.Node, s update.Status, now time.Time) string {
	if !now.Before(n.UpdateUntil) {
		if now.Before(n.GatewayReconnectUntil) {
			return "reconnecting"
		}
		return "offline-pending"
	}
	if proxyHeld(d, s) {
		return "waiting-proxy"
	}
	if d != nil && (s.ID == d.ID && s.State == "restarting" || slices.Contains(d.InFlight, n.ID)) {
		return "restarting"
	}
	return "reconnecting"
}

func (g *Gateway) nodeUpdateProgress(d *update.Deployment, s update.Status, now time.Time) string {
	if proxyHeld(d, s) {
		return "waiting-proxy" // Also while parked offline for the proxy restart.
	}
	if d == nil || s.ID != d.ID || now.Sub(s.SeenAt) >= updateStatusFreshness {
		return "awaiting-status"
	}
	if updateAppliedAndResumed(d, s) {
		return "applied"
	}
	if updateStartupRefreshRequired(d, s) && !s.Paused && s.State != "restarting" {
		return "startup-refresh-required"
	}
	if s.State == "error" || fetchingUpdate(s) || s.State == "restarting" {
		return s.State
	}
	asset, ok := d.Manifest.Asset(g.options.Software.OS, g.options.Software.Arch)
	if stagedStatus(s) && !g.nodeMayUpdate(d, s, ok && update.IsSoftwareCurrent(g.options.Software, d.Manifest.Version, asset)) {
		return "waiting-gateway"
	}
	if s.Busy {
		return "waiting-idle"
	}
	if s.Paused {
		return "reserved"
	}
	return s.State
}

// advanceNodes never reserves an unrelated node or waits for a fleet-wide idle
// snapshot. At most two live contexts receive commit intent concurrently, and
// commitGate limits each platform further until the release has proven itself.
// Excess reservations, including those left by an older coordinator, are
// released, and a node that does not answer a reservation request gives up its
// slot after reservationTimeout. Node-owned admission rechecks work immediately
// before replacement.
func (g *Gateway) advanceNodes(d *update.Deployment, peers []rolloutPeer, gatewaySoftwareCurrent, holdNodes bool, send func(string, string, update.Command)) (bool, error) {
	for _, peer := range peers {
		if wentBack(d, peer) {
			_, recorded := d.WentBack[peer.node.ID]
			if !recorded || slices.Contains(d.InFlight, peer.node.ID) || d.RecoveryPending[peer.node.ID].DeploymentID == d.ID {
				if err := g.updates.NodeWentBack(d.ID, peer.node.ID, time.Now()); err != nil {
					return false, err
				}
			}
			continue
		}
		if peer.fresh && peer.status.ID == d.ID && slices.Contains(d.InFlight, peer.node.ID) &&
			(updateSoftwareSettled(d, peer.status) || peer.status.State == "error" && !peer.status.Paused) {
			if err := g.updates.NodeInstall(d.ID, peer.node.ID, false); err != nil {
				return false, err
			}
		}
	}
	d = g.updates.Current()
	now := time.Now()
	g.retainReservations(d, peers)
	peers = g.reservationOrder(peers)
	asked := make(map[string]bool, 2)
	defer func() { g.suspendReservations(asked) }()
	slots := 0
	for _, peer := range peers {
		if slices.Contains(d.Deferred, peer.node.ID) && !peer.node.Online {
			continue
		}
		if slices.Contains(d.InFlight, peer.node.ID) {
			slots++
		}
	}
	gate, halted := g.newCommitGate(d, now), map[string]bool{}
	allApplied := true
	for _, peer := range peers {
		asset, ok := d.Manifest.Asset(peer.node.OS, peer.node.Software.Arch)
		s := peer.status
		if !ok {
			// This deployment has nothing to offer the node, so it cannot hold up
			// completion. Only an earlier commit with an unknown outcome can.
			allApplied = allApplied && !slices.Contains(d.InFlight, peer.node.ID)
			// Release a reservation left by the selection this one superseded.
			// Proxy holds belong to their group coordinator.
			if peer.fresh && s.Paused && s.State != "restarting" && s.ProxyFor == "" {
				send(peer.node.ID, "update.resume", update.Command{ID: s.ID})
			}
			continue
		}
		command := update.Command{ID: d.ID, Version: d.Manifest.Version, Asset: asset, ReleaseRepo: g.updateReleaseRepo(d)}
		if recovery, pending := d.RecoveryPending[peer.node.ID]; pending {
			allApplied = false
			if peer.fresh && s.State != "restarting" && s.ProxyFor == "" {
				if s.Paused && (s.ID == recovery.DeploymentID || s.ID == d.ID) {
					send(peer.node.ID, "update.resume", update.Command{ID: s.ID})
				} else if !s.Paused && !holdNodes && (s.ID != d.ID || s.State == "error") &&
					(d.ID != recovery.DeploymentID || update.Matches(s.Software, asset)) {
					send(peer.node.ID, "update.offer", command)
				}
			}
			continue
		}
		matching := peer.fresh && s.ID == d.ID
		applied := matching && update.IsCurrent(s.Software, d.Manifest.Version, asset)
		allApplied = allApplied && applied && !s.Paused
		if !applied && !updateStartupRefreshRequired(d, s) && gate.halts(peer.node) {
			halted[platformKey(peer.node)] = true
		}
		if holdNodes {
			// The gateway switches first. Nodes receive offers from the new
			// process; existing commits above still complete normally.
			continue
		}
		if at, back := d.WentBack[peer.node.ID]; back && !applied && now.Sub(at) < update.RuntimeRetryDelay &&
			(!peer.fresh || matching && s.WentBack()) {
			// The node refuses the same build for as long. A previous version
			// that does not know this would stop admitting work for each attempt.
			// After a new connection its report comes first.
			continue
		}
		if g.proxyBlocks[peer.node.ID] && !applied || s.ProxyFor != "" {
			// Staging may continue, but only the group coordinator releases a
			// child's hold. That pause must never authorize a child commit.
			if !matching || !applied && !stagedStatus(s) {
				send(peer.node.ID, "update.offer", command)
			}
			continue
		}
		if applied {
			if s.Paused {
				send(peer.node.ID, "update.resume", update.Command{ID: d.ID})
			}
			continue
		}
		if matching && updateStartupRefreshRequired(d, s) {
			// The binary switch has settled; retrying this same selection cannot
			// retire an unsupported launcher and would monopolize commit slots.
			if s.Paused && s.State != "restarting" {
				send(peer.node.ID, "update.resume", update.Command{ID: d.ID})
			}
			continue
		}
		if !matching || !stagedStatus(s) {
			send(peer.node.ID, "update.offer", command)
			continue
		}
		if !g.nodeMayUpdate(d, s, gatewaySoftwareCurrent) {
			continue
		}
		if s.State == "restarting" {
			continue
		}
		if s.Busy {
			if s.Paused {
				send(peer.node.ID, "update.resume", update.Command{ID: d.ID})
			}
			continue
		}
		owned := slices.Contains(d.InFlight, peer.node.ID)
		// Durable commit intent keeps its slot: whether that switch ran is
		// unknown. Only an unanswered request to reserve can lose one.
		if !owned && !s.Paused && g.reservationHeld(peer.node, now) {
			continue
		}
		if !owned && (slots >= 2 || !gate.allows(peer.node)) {
			if s.Paused {
				send(peer.node.ID, "update.resume", update.Command{ID: d.ID})
			}
			continue
		}
		if !owned {
			slots++
			gate.take(peer.node)
		}
		if !owned && !s.Paused {
			g.requestReservation(d.ID, peer.node.ID, now)
			asked[peer.node.ID] = true
		}
		if !s.Paused || time.Until(s.LeaseUntil) <= 30*time.Second {
			send(peer.node.ID, "update.prepare", update.Command{ID: d.ID, LeaseUntil: now.Add(2 * time.Minute).UTC()})
			continue
		}
		if err := g.updates.NodeCommit(d.ID, peer.node.ID, peer.instance); err != nil {
			return false, err
		}
		send(peer.node.ID, "update.commit", update.Command{ID: d.ID})
	}
	g.rolloutHalt = gate.halted(halted)
	return allApplied, nil
}

// Called under rolloutMu, after the gateway and online participants acknowledge
// the selected software. Keep invitations pinned until they can no longer download.
func (g *Gateway) cleanupUpdates(ctx context.Context, id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	retained := []string{g.options.Software.SHA256}
	now := time.Now()
	for _, invitation := range g.installations {
		if invitation.Revoked || (invitation.RedeemedID != "" && !invitation.pendingHybrid()) || !now.Before(invitation.ExpiresAt) {
			continue
		}
		retained = append(retained, invitation.Asset.SHA256)
		for _, asset := range invitation.Assets {
			retained = append(retained, asset.SHA256)
		}
	}
	result, err := g.updates.Prune(ctx, id, retained)
	if err != nil && ctx.Err() == nil {
		slog.Warn("update cleanup", "error", err)
	}
	if result.Blobs != 0 || result.Staged != 0 {
		slog.Info("update cleanup", "blobs", result.Blobs, "staged", result.Staged)
	}
}
