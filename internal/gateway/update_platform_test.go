package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/protocol"
	"github.com/koltyakov/control/internal/testutil"
	"github.com/koltyakov/control/internal/update"
)

// addUnsupportedNodes registers machines of another account that a Linux-only
// bundle cannot update, one of them online.
func addUnsupportedNodes(g *Gateway) {
	g.nodes["foreign-offline"] = model.Node{ID: "foreign-offline", UserID: "other", Name: "their-mac", OS: "darwin", Software: buildinfo.Info{OS: "darwin", Arch: "arm64"}}
	g.nodes["foreign-disabled"] = model.Node{ID: "foreign-disabled", UserID: "other", Name: "their-legacy", OS: "linux", Disabled: true}
	g.nodes["foreign-online"] = model.Node{ID: "foreign-online", UserID: "other", Name: "their-pc", OS: "windows", Online: true, Software: buildinfo.Info{OS: "windows", Arch: "amd64", Version: "older"}}
}

func TestUnsupportedPlatformsDoNotVetoPublication(t *testing.T) {
	g, d, _ := deferralFixture(t)
	if err := g.updates.SetPhase(d.ID, "complete", nil); err != nil {
		t.Fatal(err)
	}
	addUnsupportedNodes(g)
	server := httptest.NewServer(g.Handler())
	defer server.Close()
	admin := testAdmin{URL: server.URL, Key: superKey}
	manifest := d.Manifest
	manifest.Version = "v2"
	var published update.Deployment
	if err := admin.JSON(t.Context(), "POST", "/v1/admin/updates", manifest, &published); err != nil {
		t.Fatal("another account's platform vetoed publication", err)
	}
	want := []update.UnsupportedNode{
		{ID: "foreign-disabled", Name: "their-legacy", OS: "linux"},
		{ID: "foreign-offline", Name: "their-mac", OS: "darwin", Arch: "arm64"},
		{ID: "foreign-online", Name: "their-pc", OS: "windows", Arch: "amd64"},
	}
	if published.Manifest.Version != "v2" || !slices.Equal(published.UnsupportedNodes, want) {
		t.Fatalf("publication hid the skipped nodes: %+v", published)
	}
	// The list describes the current directory, so it is never stored.
	stored, err := os.ReadFile(strings.TrimSuffix(g.path, "nodes.json") + "updates/deployment.json")
	if err != nil || bytes.Contains(stored, []byte("unsupportedNodes")) {
		t.Fatal("persisted a transient node list", err)
	}
	var status struct {
		NodeProgress, NodeNames, NodeAdmission map[string]string
	}
	if err := admin.JSON(t.Context(), "GET", "/v1/admin/updates", nil, &status); err != nil {
		t.Fatal(err)
	}
	for _, node := range want {
		if status.NodeProgress[node.ID] != "unsupported-platform" || status.NodeNames[node.ID] != node.Name || status.NodeAdmission[node.ID] != "unknown" {
			t.Fatalf("operator cannot see why %s is skipped: %+v", node.ID, status)
		}
	}
	if status.NodeProgress["offline"] != "offline-pending" || status.NodeProgress["online"] == "unsupported-platform" {
		t.Fatal("supported node misreported", status.NodeProgress)
	}

	// The gateway itself must still be able to run the selection.
	manifest.Version = "v3"
	manifest.Assets = []update.Asset{{OS: "darwin", Arch: "arm64", File: update.AssetName("darwin", "arm64"), Size: 1, SHA256: strings.Repeat("a", 64)}}
	if err := admin.JSON(t.Context(), "POST", "/v1/admin/updates", manifest, nil); err == nil {
		t.Fatal("published a bundle without the gateway platform")
	}

	// Other credentials learn nothing about the skipped machines.
	for _, path := range []string{"/v1/updates", "/v1/status"} {
		request, _ := http.NewRequest(http.MethodGet, server.URL+path, nil)
		request.Header.Set("Authorization", "Bearer "+commonKey)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		var body bytes.Buffer
		_, _ = body.ReadFrom(response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK || strings.Contains(body.String(), "their-") || strings.Contains(body.String(), "foreign-") {
			t.Fatalf("%s exposed another account's machines: %s", path, body.String())
		}
	}
}

func TestReleaseFetchIgnoresUnsupportedPlatforms(t *testing.T) {
	data := []byte("release executable fixture")
	sum := sha256.Sum256(data)
	asset := update.Asset{OS: "linux", Arch: "amd64", File: update.AssetName("linux", "amd64"), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	manifest := update.Manifest{Version: "v0.2.0", Assets: []update.Asset{asset}}
	signer := testutil.NewReleaseSigner(t)
	keys := update.ReleaseKeyring{"owner/repo": {signer.KeyID: signer.PublicKey()}}
	var base string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/releases/latest":
			_ = json.NewEncoder(w).Encode(release{Tag: manifest.Version, Published: time.Now(), Assets: []releaseAsset{{"control-manifest.json", base + "/manifest"}, {"control-manifest.sig", base + "/proof"}, {asset.File, base + "/binary"}}})
		case "/manifest":
			_ = json.NewEncoder(w).Encode(manifest)
		case "/proof":
			body, _ := json.Marshal(manifest)
			_, _ = w.Write(signer.Sign(t, "owner/repo", manifest.Version, append(body, '\n')))
		case "/binary":
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	base = server.URL
	g, err := New(t.TempDir(), commonKey, Options{SuperuserKey: superKey, Software: buildinfo.Info{OS: "linux", Arch: "amd64"}, ReleaseRepo: "owner/repo", ReleaseAPI: base})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	addUnsupportedNodes(g)
	d, err := g.fetchReleaseVerified(t.Context(), keys.Verify)
	if err != nil || d.Manifest.Version != manifest.Version {
		t.Fatal("another account's platform vetoed a release", err)
	}
}

func TestRolloutCompletesAndPrunesWithUnsupportedNodeOnline(t *testing.T) {
	g, d, info := deferralFixture(t)
	delete(g.nodes, "offline")
	delete(g.updateStatus, "offline")
	addUnsupportedNodes(g)
	obsolete := oldUpdateAsset(t, g, "obsolete binary")
	out := make(chan *protocol.Packet, 16)
	g.peers["foreign-online"] = &connection{out: out}
	// It was reserved for an earlier selection that this bundle superseded.
	earlier := update.Status{ID: "earlier", Software: buildinfo.Info{OS: "windows", Arch: "amd64", Version: "older"}, State: "ready", Paused: true, SeenAt: time.Now()}
	g.updateStatus["foreign-online"] = earlier
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); g.rolloutLoop(ctx) }()
	defer func() { cancel(); <-done }()
	for g.updates.Current().Phase != "complete" {
		if ctx.Err() != nil {
			t.Fatalf("unsupported node kept the rollout open: %+v", g.updates.Current())
		}
		g.mu.Lock()
		g.updateStatus["online"] = update.Status{ID: d.ID, Software: info, State: "applied", SeenAt: time.Now()}
		earlier.SeenAt = time.Now()
		g.updateStatus["foreign-online"] = earlier
		g.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	// Pruning follows completion in the same iteration.
	for {
		if _, err := os.Stat(g.updates.Blob(obsolete.SHA256)); errors.Is(err, os.ErrNotExist) {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("unsupported node blocked pruning")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	close(out)
	resumed := false
	for packet := range out {
		var command update.Command
		if err := json.Unmarshal(packet.Data, &command); err != nil {
			t.Fatal(err)
		}
		if packet.Kind != "update.resume" || command.ID != "earlier" {
			t.Fatal("unsupported node received a rollout command", packet.Kind, command)
		}
		resumed = true
	}
	if !resumed {
		t.Fatal("superseded reservation was left to expire")
	}
}

// An uncertain switch is reconciled, not skipped, even if the node came back
// reporting a platform the bundle lacks.
func TestUnsupportedPlatformKeepsCommitIntent(t *testing.T) {
	g, d, info := deferralFixture(t)
	if err := g.updates.NodeInstall(d.ID, "online", true); err != nil {
		t.Fatal(err)
	}
	info.Arch = "arm64"
	peers := []rolloutPeer{{node: model.Node{ID: "online", OS: info.OS, Software: info, Online: true}, status: update.Status{ID: d.ID, Software: info, State: "restarting", Paused: true}, fresh: true}}
	applied, err := g.advanceNodes(g.updates.Current(), peers, true, false, func(_, kind string, _ update.Command) { t.Error("sent", kind) })
	if err != nil || applied || len(g.updates.Current().InFlight) != 1 {
		t.Fatal("unresolved commit counted as complete", applied, err)
	}
}

func TestUnsupportedNodeDoesNotHideStartupBlockers(t *testing.T) {
	_, d, info := deferralFixture(t)
	supervised := info
	supervised.Runtime = "supervised"
	peers := []rolloutPeer{
		{node: model.Node{ID: "supervised", OS: info.OS, Software: supervised}, status: update.Status{ID: d.ID, Software: supervised, State: "error"}, fresh: true},
		{node: model.Node{ID: "foreign", OS: "windows", Software: buildinfo.Info{OS: "windows", Arch: "amd64"}}},
	}
	if blocked := startupRefreshBlockers(&update.Deployment{ID: d.ID, Manifest: d.Manifest}, peers); blocked != 1 {
		t.Fatalf("startup blockers = %d, want 1", blocked)
	}
}

// A proxy still waits for its child's hold when the bundle cannot update that
// child. The child accepts one only for the selection it already knows.
func TestProxyRolloutHoldsUnsupportedChild(t *testing.T) {
	f := newProxyRolloutFixture(t)
	child := f.children[0]
	node, status := f.g.nodes[child], f.g.updateStatus[child]
	node.OS, node.Software.OS = "windows", "windows"
	status.Software.OS, status.ID, status.State = "windows", "earlier", "applied"
	f.g.nodes[child], f.g.updateStatus[child] = node, status
	command := func(kind string) string {
		for _, s := range f.sent {
			if s.id == child && s.kind == kind {
				return s.command.ID
			}
		}
		return "not sent"
	}
	f.tick(t)
	if id := command("update.proxy-prepare"); id != "earlier" {
		t.Fatal("child cannot accept the proxy hold", id)
	}
	f.reserveChildren()
	f.tick(t)
	if id := command("update.proxy-park"); id != "earlier" {
		t.Fatal("child cannot accept the proxy park", id)
	}
	// The proxy finishes its own update; the child must then be released.
	parent := f.g.updateStatus[f.parent]
	parent.Busy, parent.Software, parent.State = false, f.info, "applied"
	f.g.updateStatus[f.parent] = parent
	f.tick(t)
	if id := command("update.resume"); id != "earlier" {
		t.Fatal("child stayed reserved after its proxy updated", id)
	}
	for _, kind := range []string{"update.offer", "update.prepare", "update.commit"} {
		if f.has(child, kind) {
			t.Fatal("unsupported child received", kind)
		}
	}
}
