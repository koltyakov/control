package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/update"
	"google.golang.org/protobuf/proto"
)

func TestUpdateStatusSurvivesDisconnectReconnectAndGatewayRestart(t *testing.T) {
	dir := t.TempDir()
	g, err := New(dir, commonKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	s := httptest.NewServer(g.Handler())
	t.Cleanup(s.Close)
	data := []byte("update fixture")
	sum := sha256.Sum256(data)
	asset := update.Asset{OS: "linux", Arch: "amd64", File: update.AssetName("linux", "amd64"), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	if err := g.updates.Upload(bytes.NewReader(data), asset); err != nil {
		t.Fatal(err)
	}
	d, err := g.updates.Publish(update.Manifest{Version: "v2", Assets: []update.Asset{asset}}, "development")
	if err != nil {
		t.Fatal(err)
	}
	id, err := identity.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := rawPeer(t, s.URL, commonKey, "worker", legacyUser, id)
	g.mu.Lock()
	n := g.nodes[id.ID]
	n.OS, n.Software = "linux", buildinfo.Info{OS: "linux", Arch: "amd64", Version: "v1"}
	g.nodes[id.ID] = n
	c := g.peers[id.ID]
	g.mu.Unlock()
	graceZero := func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.nodes[id.ID].UpdateUntil.IsZero()
	}
	if !g.receiveUpdateStatus(n, c, model.JSON(update.Status{ID: "old-deployment", State: "restarting"})) || !graceZero() {
		t.Fatal("stale deployment started restart grace")
	}
	g.mu.Lock()
	current := n
	current.Software.Version = "v2"
	g.nodes[id.ID] = current
	g.mu.Unlock()
	if !g.receiveUpdateStatus(current, c, model.JSON(update.Status{ID: d.ID, State: "restarting"})) || !graceZero() {
		t.Fatal("same-version skip started restart grace")
	}
	if !g.receiveUpdateStatus(current, c, model.JSON(update.Status{ID: d.ID, State: "applied"})) {
		t.Fatal("applied status rejected")
	}
	g.mu.Lock()
	g.nodes[id.ID] = n
	g.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	packet, err := proto.Marshal(&protocol.Packet{Kind: "update.status", From: "forged", Data: model.JSON(update.Status{ID: d.ID, State: "restarting"})})
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, packet); err != nil {
		t.Fatal(err)
	}
	wait := func(check func() bool) {
		t.Helper()
		for {
			g.mu.Lock()
			ok := check()
			g.mu.Unlock()
			if ok {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("update state did not change")
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	wait(func() bool { return !g.nodes[id.ID].UpdateUntil.IsZero() })
	_ = ws.CloseNow()
	wait(func() bool { return !g.nodes[id.ID].Online })
	g.mu.Lock()
	n = g.nodes[id.ID]
	g.mu.Unlock()
	if n.UpdateUntil.Before(n.LastSeen.Add(time.Minute)) {
		t.Fatal("restart grace is less than a minute")
	}
	read := func() model.NodeActivitySnapshot {
		t.Helper()
		var pool model.PoolActivitySnapshot
		if err := (testAdmin{URL: s.URL, Key: commonKey}).JSON(ctx, "GET", "/v1/status", nil, &pool); err != nil || len(pool.Nodes) != 1 {
			t.Fatal("status", err)
		}
		if pool.Nodes[0].UpdateState != "" {
			t.Fatal("common key learned owner-only update/work detail")
		}
		return pool.Nodes[0]
	}
	if got := read(); got.Status != "update" || got.Online {
		t.Fatal("restart displayed offline or falsified presence", got)
	}
	ws = rawPeer(t, s.URL, commonKey, "worker", legacyUser, id)
	if got := read(); got.Status != "update" || !got.Online {
		t.Fatal("reconnection cleared update grace", got)
	}
	_ = ws.CloseNow()
	wait(func() bool { return !g.nodes[id.ID].Online })
	s.Close()
	_ = g.Close()
	g, err = New(dir, commonKey)
	if err != nil {
		t.Fatal(err)
	}
	s = httptest.NewServer(g.Handler())
	t.Cleanup(s.Close)
	if got := read(); got.Status != "update" || got.Online {
		t.Fatal("gateway restart lost update grace", got)
	}
	n = g.nodes[id.ID]
	if !g.nodeUpdating(n, n.UpdateUntil.Add(-time.Nanosecond), g.updates.Current()) || g.nodeUpdating(n, n.UpdateUntil, g.updates.Current()) {
		t.Fatal("update grace boundary is incorrect")
	}
	g.mu.Lock()
	n.UpdateUntil = time.Now().Add(-time.Second)
	g.nodes[id.ID] = n
	g.publishObservations(id.ID)
	g.mu.Unlock()
	if got := read(); got.Status != "offline" {
		t.Fatal("expired update grace hid offline status", got)
	}
}

func TestGatewaySwitchOnlyGivesGraceToConnectedNodes(t *testing.T) {
	g, d, _ := updateStatusFixture(t)
	server := httptest.NewServer(g.Handler())
	defer server.Close()
	connect := func(name string) (*identity.Identity, *websocket.Conn) {
		t.Helper()
		id, err := identity.Load(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		return id, rawPeer(t, server.URL, commonKey, name, legacyUser, id)
	}
	_, offline := connect("offline")
	_ = offline.CloseNow()
	deadline := time.Now().Add(5 * time.Second)
	for {
		g.mu.Lock()
		gone := len(g.peers) == 0
		g.mu.Unlock()
		if gone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ordinary disconnect not observed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	connected, _ := connect("connected")
	if !g.reserveRestart(1) {
		t.Fatal("gateway restart refused")
	}
	if err := g.updates.SetGatewayState(d.ID, "switching"); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(filepath.Dir(g.path), commonKey, Options{SuperuserKey: superKey})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	s := httptest.NewServer(reopened.Handler())
	defer s.Close()
	admin := testAdmin{URL: s.URL, Key: superKey}
	var pool model.PoolActivitySnapshot
	if err := admin.JSON(t.Context(), "GET", "/v1/status", nil, &pool); err != nil || len(pool.Nodes) != 2 {
		t.Fatal("status", err)
	}
	var rollout struct{ NodeProgress, NodeAdmission map[string]string }
	if err := admin.JSON(t.Context(), "GET", "/v1/admin/updates", nil, &rollout); err != nil {
		t.Fatal(err)
	}
	for _, n := range pool.Nodes {
		// These raw peers report no platform, so no later update awaits them.
		state, detail, progress := "offline", "", "unsupported-platform"
		if n.Name == "connected" {
			state, detail, progress = "update", "reconnecting", "reconnecting"
		}
		if n.Online || n.Status != state || n.UpdateState != detail || rollout.NodeProgress[n.ID] != progress || rollout.NodeAdmission[n.ID] != "unknown" {
			t.Fatalf("after switch: %+v, progress %q", n, rollout.NodeProgress[n.ID])
		}
	}
	// The raw peer has no matching platform and never acknowledges a
	// deployment. Reconnection alone must restore its actual health.
	rawPeer(t, s.URL, commonKey, "connected", legacyUser, connected)
	reopened.mu.Lock()
	n, c := reopened.nodes[connected.ID], reopened.peers[connected.ID]
	reopened.mu.Unlock()
	if !n.GatewayReconnectUntil.IsZero() || !reopened.receiveHealth(n, c, model.JSON(model.NodeHealth{ActiveCount: 1, System: model.SystemInfo{SampledAt: time.Now()}})) {
		t.Fatal("gateway reconnect did not restore normal reporting")
	}
	var live model.PoolActivitySnapshot
	if err := admin.JSON(t.Context(), "GET", "/v1/status", nil, &live); err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range live.Nodes {
		if snapshot.ID != connected.ID {
			continue
		}
		if !snapshot.Online || snapshot.Status != "summary" || snapshot.ActiveCount != 1 || snapshot.UpdateState != "" {
			t.Fatalf("gateway grace hid live health: %+v", snapshot)
		}
		return
	}
	t.Fatal("reconnected node missing from snapshot")
}

func TestCommitDisconnectBeforeRestartReport(t *testing.T) {
	g, d, _ := updateStatusFixture(t)
	n := model.Node{ID: "worker", LastSeen: time.Now()}
	s := update.Status{ID: d.ID, State: "ready", Paused: true, SeenAt: n.LastSeen}
	g.updateStatus[n.ID] = s
	if g.updateDisconnect(n) {
		t.Fatal("reservation without commit counted as a restart")
	}
	if err := g.updates.NodeInstall(d.ID, n.ID, true); err != nil {
		t.Fatal(err)
	}
	if !g.updateDisconnect(n) {
		t.Fatal("lost final report exposed a committed restart as an outage")
	}
	n.LastSeen = s.SeenAt.Add(updateStatusFreshness)
	if g.updateDisconnect(n) {
		t.Fatal("stale reservation extended restart grace")
	}
}

func TestNodeUpdatingRequiresFreshProgressOrRestartGrace(t *testing.T) {
	g, d, asset := updateStatusFixture(t)
	now := time.Now().UTC()
	n := model.Node{ID: "worker", Online: true}
	for _, tc := range []struct {
		state    string
		online   bool
		age      time.Duration
		updating bool
	}{
		{"checking-cache", true, 0, true},
		{"downloading", true, 0, true},
		{"staged", true, 0, true},
		{"busy", true, 0, true},
		{"ready", true, 0, true},
		{"restarting", true, 0, true},
		{"applied", true, 0, false},
		{"idle", true, 0, false},
		{"error", true, 0, false},
		{"restarting", false, 0, false},
		{"ready", true, 8 * time.Second, false},
	} {
		n.Online = tc.online
		g.updateStatus[n.ID] = update.Status{ID: d.ID, State: tc.state, SeenAt: now.Add(-tc.age)}
		if got := g.nodeUpdating(n, now, d); got != tc.updating {
			t.Errorf("state=%s online=%v age=%s: updating=%v", tc.state, tc.online, tc.age, got)
		}
	}
	n.Online = true
	for _, state := range []string{"downloading", "staged", "busy", "ready", "restarting"} {
		g.updateStatus[n.ID] = update.Status{ID: "previous-deployment", State: state, SeenAt: now}
		if g.nodeUpdating(n, now, d) {
			t.Errorf("old deployment's %s status still displays update", state)
		}
	}
	current := buildinfo.Info{OS: asset.OS, Arch: asset.Arch, Version: d.Manifest.Version}
	for _, state := range []string{"applied", "idle", "ready", "staged"} {
		g.updateStatus[n.ID] = update.Status{ID: d.ID, State: state, Software: current, SeenAt: now}
		n.UpdateUntil = now.Add(time.Minute)
		if g.nodeUpdating(n, now, d) {
			t.Errorf("current resumed node's %s status still displays update", state)
		}
	}
	g.updateStatus[n.ID] = update.Status{ID: d.ID, State: "applied", Software: current, Paused: true, SeenAt: now}
	n.UpdateUntil = time.Time{}
	if !g.nodeUpdating(n, now, d) {
		t.Fatal("current node still in maintenance displayed normal availability")
	}
}

func updateStatusFixture(t *testing.T) (*Gateway, *update.Deployment, update.Asset) {
	t.Helper()
	g, err := New(t.TempDir(), commonKey, Options{SuperuserKey: superKey})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	data := []byte("update display fixture")
	sum := sha256.Sum256(data)
	asset := update.Asset{OS: "linux", Arch: "amd64", File: update.AssetName("linux", "amd64"), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	if err := g.updates.Upload(bytes.NewReader(data), asset); err != nil {
		t.Fatal(err)
	}
	d, err := g.updates.Publish(update.Manifest{Version: "v2", Assets: []update.Asset{asset}}, "development")
	if err != nil {
		t.Fatal(err)
	}
	return g, d, asset
}

func TestResumedUpdateClearsGraceAndRestoresHealthDurably(t *testing.T) {
	g, d, asset := updateStatusFixture(t)
	s := httptest.NewServer(g.Handler())
	defer s.Close()
	id, err := identity.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := rawPeer(t, s.URL, commonKey, "worker", legacyUser, id)
	defer func() { _ = ws.CloseNow() }()
	g.mu.Lock()
	n := g.nodes[id.ID]
	n.OS, n.Software = asset.OS, buildinfo.Info{OS: asset.OS, Arch: asset.Arch, Version: "v1"}
	g.nodes[id.ID] = n
	c := g.peers[id.ID]
	g.mu.Unlock()
	if !g.receiveUpdateStatus(n, c, model.JSON(update.Status{ID: d.ID, State: "restarting", Software: n.Software})) {
		t.Fatal("restart status rejected")
	}
	current := buildinfo.Info{OS: asset.OS, Arch: asset.Arch, Version: d.Manifest.Version}
	for _, status := range []update.Status{
		{ID: "previous-deployment", State: "applied", Software: current},
		{ID: d.ID, State: "applied", Software: n.Software},
		{ID: d.ID, State: "applied", Software: current, Paused: true},
	} {
		if !g.receiveUpdateStatus(n, c, model.JSON(status)) {
			t.Fatal("status rejected")
		}
		g.mu.Lock()
		pending := !g.nodes[id.ID].UpdateUntil.IsZero()
		g.mu.Unlock()
		if !pending {
			t.Fatal("unconfirmed or still-paused update cleared restart grace", status)
		}
	}
	system := model.SystemInfo{OS: asset.OS, Arch: asset.Arch, SampledAt: time.Now()}
	if !g.receiveHealth(n, c, model.JSON(model.NodeHealth{System: system})) {
		t.Fatal("health rejected")
	}
	read := func() model.NodeActivitySnapshot {
		t.Helper()
		var pool model.PoolActivitySnapshot
		if err := (testAdmin{URL: s.URL, Key: superKey}).JSON(t.Context(), "GET", "/v1/status", nil, &pool); err != nil || len(pool.Nodes) != 1 {
			t.Fatal("status", err)
		}
		return pool.Nodes[0]
	}
	if got := read(); got.Status != "update" || got.UpdateState != "reserved" {
		t.Fatal("maintenance was not displayed")
	}
	if !g.receiveUpdateStatus(n, c, model.JSON(update.Status{ID: d.ID, State: "applied", Software: current})) {
		t.Fatal("resumed status rejected")
	}
	if got := read(); got.Status != "summary" || got.ActiveCount != 0 {
		t.Fatal("completed update did not restore idle health", got)
	}
	if !g.receiveHealth(n, c, model.JSON(model.NodeHealth{ActiveCount: 2, System: system})) {
		t.Fatal("busy health rejected")
	}
	if got := read(); got.Status != "summary" || got.ActiveCount != 2 {
		t.Fatal("completed update did not preserve actual busy health", got)
	}
	g.mu.Lock()
	cleared := g.nodes[id.ID].UpdateUntil.IsZero()
	g.mu.Unlock()
	if !cleared {
		t.Fatal("completed update retained restart grace")
	}
	_ = ws.CloseNow()
	s.Close()
	_ = g.Close()
	reopened, err := New(filepath.Dir(g.path), commonKey)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if !reopened.nodes[id.ID].UpdateUntil.IsZero() {
		t.Fatal("gateway restart restored cleared update grace")
	}
}

func TestProxyParkedChildShowsWaitingForProxy(t *testing.T) {
	dir := t.TempDir()
	g, err := New(dir, commonKey, Options{SuperuserKey: superKey})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	s := httptest.NewServer(g.Handler())
	t.Cleanup(s.Close)
	data := []byte("proxy park fixture")
	sum := sha256.Sum256(data)
	asset := update.Asset{OS: "linux", Arch: "amd64", File: update.AssetName("linux", "amd64"), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	if err := g.updates.Upload(bytes.NewReader(data), asset); err != nil {
		t.Fatal(err)
	}
	d, err := g.updates.Publish(update.Manifest{Version: "v2", Assets: []update.Asset{asset}}, "development")
	if err != nil {
		t.Fatal(err)
	}
	id, err := identity.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := rawPeer(t, s.URL, commonKey, "child", legacyUser, id)
	g.mu.Lock()
	n := g.nodes[id.ID]
	n.OS, n.Software = "linux", buildinfo.Info{OS: "linux", Arch: "amd64", Version: "v1"}
	g.nodes[id.ID] = n
	c := g.peers[id.ID]
	g.mu.Unlock()
	held := update.Status{ID: d.ID, State: "staged", Paused: true, ProxyFor: "proxy", LeaseUntil: time.Now().Add(2 * time.Minute)}
	if !g.receiveUpdateStatus(n, c, model.JSON(held)) {
		t.Fatal("proxy reservation status rejected")
	}
	checkAdmission := func(want string) {
		t.Helper()
		var rollout struct{ NodeProgress, NodeAdmission map[string]string }
		if err := (testAdmin{URL: s.URL, Key: superKey}).JSON(t.Context(), "GET", "/v1/admin/updates", nil, &rollout); err != nil {
			t.Fatal(err)
		}
		if rollout.NodeProgress[n.ID] != "waiting-proxy" || rollout.NodeAdmission[n.ID] != want {
			t.Fatalf("proxy hold: %+v, want admission %q", rollout, want)
		}
	}
	checkAdmission("paused")
	g.mu.Lock()
	if g.nodes[id.ID].UpdateUntil.IsZero() {
		g.mu.Unlock()
		t.Fatal("proxy reservation did not start the display grace")
	}
	g.mu.Unlock()
	_ = ws.CloseNow() // The child parks its gateway connection.
	deadline := time.Now().Add(5 * time.Second)
	for {
		g.mu.Lock()
		latest, status := g.nodes[id.ID], g.updateStatus[id.ID]
		g.mu.Unlock()
		if !latest.Online {
			now := time.Now()
			if !nodeUpdating(latest, status, now, d) || g.nodeUpdateProgress(d, status, now) != "waiting-proxy" {
				t.Fatalf("parked child shows updating=%v progress=%q", nodeUpdating(latest, status, now, d), g.nodeUpdateProgress(d, status, now))
			}
			if latest.UpdateUntil.Sub(latest.LastSeen) != time.Minute {
				t.Fatal("park disconnect did not extend the display grace")
			}
			checkAdmission("unknown")
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("child stayed online after closing its connection")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A node decides how often its reports alternate, so they must not each cost a
// synchronous commit. The grace still applies at once, and a disconnect that
// extends it is durable without waiting for the batched write.
func TestAlternatingUpdateStatusDoesNotCommitPerPacket(t *testing.T) {
	g, d, asset := updateStatusFixture(t)
	s := httptest.NewServer(g.Handler())
	defer s.Close()
	id, err := identity.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := rawPeer(t, s.URL, commonKey, "worker", legacyUser, id)
	defer func() { _ = ws.CloseNow() }()
	g.mu.Lock()
	n := g.nodes[id.ID]
	n.OS, n.Software = asset.OS, buildinfo.Info{OS: asset.OS, Arch: asset.Arch, Version: "v1"}
	g.nodes[id.ID] = n
	c := g.peers[id.ID]
	g.mu.Unlock()
	changes := func() (rows int64) {
		t.Helper()
		if err := g.db.QueryRow("SELECT total_changes()").Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows
	}
	stored := func() (n model.Node) {
		t.Helper()
		var data []byte
		if err := g.db.QueryRow("SELECT data FROM nodes WHERE id=?", id.ID).Scan(&data); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	report := func(status update.Status, grace bool) {
		t.Helper()
		if !g.receiveUpdateStatus(n, c, model.JSON(status)) {
			t.Fatal("status rejected", status)
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.nodes[id.ID].UpdateUntil.IsZero() == grace || g.observed[legacyUser].nodes[id.ID].node.UpdateUntil.IsZero() == grace {
			t.Fatalf("grace=%v was not applied at once for %+v", grace, status)
		}
	}
	plain := update.Status{ID: d.ID, State: "staged"}
	held := update.Status{ID: d.ID, State: "staged", Paused: true, ProxyFor: "proxy", LeaseUntil: time.Now().Add(time.Hour)}
	restarting := update.Status{ID: d.ID, State: "restarting"}
	applied := update.Status{ID: d.ID, State: "applied", Software: buildinfo.Info{OS: asset.OS, Arch: asset.Arch, Version: d.Manifest.Version}}
	before := changes()
	for range 50 {
		report(held, true)
		report(plain, true)
		report(restarting, true)
		report(applied, false)
	}
	// One batched write can fall into a slow run.
	if rows := changes() - before; rows > 1 {
		t.Fatalf("200 alternating reports committed %d rows", rows)
	}
	flush := func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.flushPresenceLocked()
	}
	report(restarting, true)
	flush()
	if stored().UpdateUntil.IsZero() {
		t.Fatal("batched write lost the restart grace")
	}
	report(applied, false)
	flush()
	if !stored().UpdateUntil.IsZero() {
		t.Fatal("batched write kept a cleared grace")
	}
	report(held, true)
	_ = ws.CloseNow()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if n := stored(); !n.Online && !n.UpdateUntil.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("disconnect grace was not committed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
