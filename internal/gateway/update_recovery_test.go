package gateway

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/update"
)

func interruptedFixture(t *testing.T) (*Gateway, *update.Deployment, time.Time) {
	t.Helper()
	g, _, info := deferralFixture(t)
	// deferralFixture exercises the legacy contract. Use a real independent
	// deployment, already complete except for one late joiner's lost restart.
	if err := g.updates.SetPhase(g.updates.Current().ID, "complete", nil); err != nil {
		t.Fatal(err)
	}
	d, err := g.updates.Publish(update.Manifest{Version: "v2", Assets: g.updates.Current().Manifest.Assets}, "development")
	if err != nil {
		t.Fatal(err)
	}
	if err = g.updates.NodeInstall(d.ID, "offline", true); err != nil {
		t.Fatal(err)
	}
	if err = g.updates.SetPhase(d.ID, "complete", nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	info.Version, info.NodeGatewayMax = "v2", 1
	old := info
	old.Version, old.SHA256 = "v1", strings.Repeat("a", 64)
	g.nodes["offline"] = model.Node{ID: "offline", Name: "vm.fedora-system", LastSeen: now, OS: old.OS, Software: old}
	g.updateStatus["offline"] = update.Status{ID: d.ID, State: "restarting", Software: old, StagedSoftware: info, Paused: true, SeenAt: now}
	return g, g.updates.Current(), now
}

func TestOfflineCommitStopsBlockingWithoutForgettingRecovery(t *testing.T) {
	g, d, now := interruptedFixture(t)
	next := d.Manifest
	next.Version = "v3"
	d, err := g.reconcileCommits(d, now.Add(offlineCommitGrace-time.Nanosecond))
	if err != nil || len(d.InFlight) != 1 || !d.OfflineSince["offline"].Equal(now) {
		t.Fatal("lost offline grace", d, err)
	}
	if _, err := g.updates.Publish(next, "development"); err == nil {
		t.Fatal("published during restart grace")
	}
	reload := func() {
		t.Helper()
		g.updates, err = update.OpenRepository(filepath.Join(filepath.Dir(g.path), "updates"))
		if err != nil {
			t.Fatal(err)
		}
		clear(g.updateStatus)
	}
	reload()
	parked, err := g.reconcileCommits(g.updates.Current(), now.Add(offlineCommitGrace))
	if err != nil || len(parked.InFlight) != 0 || len(parked.OfflineSince) != 0 || parked.RecoveryPending["offline"].DeploymentID != d.ID {
		t.Fatal("lost interrupted switch or renewed grace", parked, err)
	}
	if !recoverySupportsGateway(parked, 1, 1) || recoverySupportsGateway(parked, 1, 2) {
		t.Fatal("incorrect gateway epoch fence")
	}
	delete(parked.RecoveryPending, "offline")
	for _, version := range []string{"v3", "v4"} {
		next.Version = version
		if _, err = g.publishUpdate(next, "development"); err != nil {
			t.Fatal(err)
		}
		reload()
		current := g.updates.Current()
		if len(current.RecoveryPending) != 1 || current.RecoveryPending["offline"].Target.Version != "v2" {
			t.Fatal("supersession lost or duplicated an interrupted switch", current)
		}
		if err := g.updates.NodeInstall(current.ID, "offline", true); err == nil {
			t.Fatal("authorized a second commit before recovery")
		}
	}
	current := g.updates.Current()
	r := current.RecoveryPending["offline"]
	n := g.nodes["offline"]
	n.Online, n.Software = true, r.Target
	g.nodes[n.ID], g.peers[n.ID] = n, &connection{}
	// Startup reads the newest deployment, not necessarily the interrupted ID.
	s := update.Status{ID: current.ID, State: "applied", Software: n.Software, SeenAt: now, Paused: true}
	g.updateStatus[n.ID] = s
	if d, err = g.reconcileCommits(current, now); err != nil || len(d.RecoveryPending) != 1 {
		t.Fatal("paused return settled recovery", d, err)
	}
	s.Paused = false
	g.updateStatus[n.ID] = s
	if d, err = g.reconcileCommits(d, now); err != nil || len(d.RecoveryPending) != 0 {
		t.Fatal("running target with a newer selection did not settle", d, err)
	}
	reload()
	if len(g.updates.Current().RecoveryPending) != 0 {
		t.Fatal("recovery returned after restart")
	}
}

func TestOfflineCommitRequiresContinuousDisconnectAndDurableWrite(t *testing.T) {
	g, d, now := interruptedFixture(t)
	d, err := g.reconcileCommits(d, now)
	if err != nil {
		t.Fatal(err)
	}
	g.peers["offline"] = &connection{}
	d, err = g.reconcileCommits(d, now.Add(time.Hour))
	if err != nil || len(d.OfflineSince) != 0 || len(d.InFlight) != 1 {
		t.Fatal("stale telemetry on a live connection released the barrier", d, err)
	}
	delete(g.peers, "offline")
	n := g.nodes["offline"]
	n.LastSeen = now.Add(time.Hour)
	g.nodes["offline"] = n
	d, err = g.reconcileCommits(d, n.LastSeen.Add(time.Minute))
	if err != nil || len(d.InFlight) != 1 {
		t.Fatal("counted time before reconnect", d, err)
	}
	path := filepath.Join(filepath.Dir(g.path), "updates", "deployment.json")
	if err = os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = g.reconcileCommits(d, n.LastSeen.Add(offlineCommitGrace)); err == nil {
		t.Fatal("acknowledged failed recovery write")
	}
	if current := g.updates.Current(); !slices.Equal(current.InFlight, []string{"offline"}) || len(current.RecoveryPending) != 0 {
		t.Fatal("lost intent on failed persistence", current)
	}
}

func TestRecoveryRequiresFreshEvidenceBeforeNewCommit(t *testing.T) {
	g, d, now := interruptedFixture(t)
	d, err := g.reconcileCommits(d, now.Add(offlineCommitGrace))
	if err != nil {
		t.Fatal(err)
	}
	r := d.RecoveryPending["offline"]
	info := r.Previous
	peer := rolloutPeer{node: g.nodes["offline"], fresh: true, status: update.Status{ID: d.ID, Software: info, State: "staged", StagedSoftware: r.Target}}
	if recovered(d, r, peer) {
		t.Fatal("old staged bytes authorized replay")
	}
	data := []byte("new executable")
	asset := d.Manifest.Assets[0]
	asset.Size, asset.SHA256 = int64(len(data)), fmt.Sprintf("%x", sha256.Sum256(data))
	if err := g.updates.Upload(bytes.NewReader(data), asset); err != nil {
		t.Fatal(err)
	}
	next, err := g.updates.Publish(update.Manifest{Version: "v3", Assets: []update.Asset{asset}}, "development")
	if err != nil {
		t.Fatal(err)
	}
	peer.status.ID = next.ID
	peer.status.StagedSoftware = buildinfo.Info{Version: "v3", OS: info.OS, Arch: info.Arch, SHA256: asset.SHA256}
	if !recovered(next, r, peer) {
		t.Fatal("return with verified new selection was not recognized")
	}
	for _, change := range []func(*rolloutPeer){
		func(p *rolloutPeer) { p.fresh = false },
		func(p *rolloutPeer) { p.status.State = "restarting" },
		func(p *rolloutPeer) { p.status.Paused = true },
		func(p *rolloutPeer) { p.status.ID = "wrong" },
		func(p *rolloutPeer) { p.status.StagedSoftware.SHA256 = r.Target.SHA256 },
		func(p *rolloutPeer) { p.status.Software.SHA256 = r.Target.SHA256 },
	} {
		p := peer
		change(&p)
		if recovered(next, r, p) {
			t.Fatal("unconfirmed recovery", p)
		}
	}
	var sent []string
	_, err = g.advanceNodes(next, []rolloutPeer{peer}, true, false, func(_, kind string, _ update.Command) { sent = append(sent, kind) })
	if err != nil || len(sent) != 0 {
		t.Fatal("advanced before durable reconciliation", sent, err)
	}
}

func TestOperatorSeesPublicationBlockerAndRecovery(t *testing.T) {
	g, d, now := interruptedFixture(t)
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	admin := testAdmin{URL: srv.URL, Key: superKey}
	check := func(blocked bool) {
		t.Helper()
		var result struct {
			PublicationBlocker     string
			NodeNames              map[string]string
			OfflineCommitDeadlines map[string]time.Time
			Deployment             update.Deployment
		}
		if err := admin.JSON(t.Context(), "GET", "/v1/admin/updates", nil, &result); err != nil {
			t.Fatal(err)
		}
		if (result.PublicationBlocker != "") != blocked || result.NodeNames["offline"] != "vm.fedora-system" ||
			blocked != result.OfflineCommitDeadlines["offline"].Equal(now.Add(offlineCommitGrace)) || blocked == (len(result.Deployment.RecoveryPending) > 0) {
			t.Fatal("inconsistent operator status", result)
		}
		for _, key := range []string{superKey, commonKey} {
			var snapshot model.PoolActivitySnapshot
			if err := (testAdmin{URL: srv.URL, Key: key}).JSON(t.Context(), "GET", "/v1/status", nil, &snapshot); err != nil {
				t.Fatal(err)
			}
			if snapshot.Gateway.UpdateAttention != (blocked && key == superKey) {
				t.Fatal("wrong update alert scope", snapshot.Gateway)
			}
		}
	}
	if _, err := g.reconcileCommits(d, now); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err := g.reconcileCommits(g.updates.Current(), now.Add(offlineCommitGrace)); err != nil {
		t.Fatal(err)
	}
	check(false)
}
