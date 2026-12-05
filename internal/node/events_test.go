package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
	"github.com/koltyakov/control/internal/transport"
	"github.com/koltyakov/control/internal/transport/transporttest"
)

const workerRefusal = "peer execution requires an account-authenticated orchestrator or an instruction-bound delegation"

// local uses the trusted local API path of a node.
func local(t *testing.T, ctx context.Context, n *Node, method string, params, result any) {
	t.Helper()
	if err := n.Call(ctx, "", method, params, result); err != nil {
		t.Fatalf("local %s: %v", method, err)
	}
}

func fromStart(n *Node) model.EventReadRequest {
	epoch, _ := n.eventPosition()
	return model.EventReadRequest{Cursor: model.EventCursor{Epoch: epoch}.String()}
}

// A share admits a worker to events.read and nothing else. It needs no allow
// rule, and an instruction-only destination honours it too.
func TestSharedEventReadIsTheOnlyWorkerAdmission(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ relay, system bool }{{true, false}, {false, false}, {true, true}} {
		t.Run(fmt.Sprintf("relay=%v/system=%v", tc.relay, tc.system), func(t *testing.T) {
			t.Parallel()
			f := newLifetimeFixture(t, tc.relay, tc.system, nil, func(cfg *Config) { cfg.Allow = map[string][]string{} })
			reader, source := f.first, f.second
			for _, typ := range []string{"vpn.down", "secret.rotated", "vpn.up"} {
				local(t, f.ctx, source, model.EventsEmit, model.EventEmitRequest{Type: typ}, nil)
			}
			read := func() (model.EventReadResult, error) {
				var result model.EventReadResult
				err := reader.Call(f.ctx, "second", model.EventsRead, fromStart(source), &result)
				return result, err
			}
			refused := func(when string) {
				t.Helper()
				_, err := read()
				var rpc *model.RPCError
				if !errors.As(err, &rpc) || rpc.Code != model.EventsNotShared || rpc.Outcome != model.OutcomeNotAccepted || rpc.Message != "events are not shared with this node" {
					t.Fatal(when, err)
				}
			}
			refused("unshared read")
			// A share for another node does not admit this one.
			local(t, f.ctx, source, model.EventsShare, model.EventShare{ID: "other", Types: []string{"*"}, Readers: []string{strings.Repeat("a", 64)}}, nil)
			refused("read shared with another node")
			var share model.EventShare
			local(t, f.ctx, source, model.EventsShare, model.EventShare{ID: "vpn", Owner: "forged", Types: []string{"vpn.*"}, Readers: []string{reader.Identity.ID}}, &share)
			if share.Owner != source.Identity.ID || share.Created.IsZero() {
				t.Fatal("share metadata came from the request", share)
			}
			result, err := read()
			if err != nil || seqs(result.Events) != "1 3" || result.Head != 3 {
				t.Fatal(result, err)
			}
			var asked model.EventReadResult
			q := fromStart(source)
			q.Types = []string{"secret.*", "*"}
			if err := reader.Call(f.ctx, "second", model.EventsRead, q, &asked); err != nil || seqs(asked.Events) != "1 3" {
				t.Fatal("request patterns widened a share", asked, err)
			}
			for _, method := range []string{model.EventsEmit, model.EventsShare, model.EventsShares, model.EventsUnshare, model.EventsSubscribe, model.EventsSubscriptions, model.EventsUnsubscribe, model.EventsPause, "exec.run", "test.lifetime",
				"tasks.start", "tasks.get", "tasks.list", "tasks.check", "peers.call", "files.read", "artifacts.list", "artifacts.open", "activities.list", "system.info", "access.grant", "access.list", "leases.get", "runbooks.list", "mcp.discover"} {
				params := map[string]any{"id": "vpn", "type": "vpn.down", "capability": model.EventsRead, "target": "second", "method": model.EventsRead}
				if err := reader.Call(f.ctx, "second", method, params, nil); err == nil || err.Error() != workerRefusal {
					t.Errorf("%s by a share reader: %v", method, err)
				}
				if err := source.authorize(f.ctx, reader.Identity.ID, method); err == nil || !strings.HasPrefix(err.Error(), "worker credentials permit discovery only") {
					t.Errorf("authorize %s for a share reader: %v", method, err)
				}
			}
			// The empty allow map still applies to discovery and account clients.
			if err := reader.Call(f.ctx, "second", "node.describe", map[string]any{}, nil); err == nil || !strings.Contains(err.Error(), "not authorized for node.describe") {
				t.Fatal("share bypassed allow for discovery", err)
			}
			for _, method := range []string{model.EventsRead, model.EventsEmit, model.EventsShare, model.EventsShares, model.EventsUnshare} {
				if err := f.client.Call(f.ctx, "second", method, map[string]any{"id": "vpn", "type": "vpn.down"}, nil); err == nil || !strings.Contains(err.Error(), "not authorized for") {
					t.Errorf("account client bypassed allow for %s: %v", method, err)
				}
			}
			if err := source.authorize(f.ctx, strings.Repeat("b", 64), model.EventsRead); err == nil || err.Error() != "caller is outside this fleet" {
				t.Fatal("identity outside the fleet", err)
			}
			// Withdrawal and expiry apply to the next read on a warm session.
			local(t, f.ctx, source, model.EventsUnshare, map[string]string{"id": "vpn"}, nil)
			refused("read after unshare")
			expires := time.Now().Add(time.Hour)
			local(t, f.ctx, source, model.EventsShare, model.EventShare{ID: "fleet", Types: []string{"secret.rotated"}, Fleet: true, Expires: &expires}, nil)
			if result, err = read(); err != nil || seqs(result.Events) != "2" {
				t.Fatal("fleet share", result, err)
			}
			source.eventShares.mu.Lock()
			stored := source.eventShares.shares["fleet"]
			past := time.Now().Add(-time.Second)
			stored.Expires = &past
			source.eventShares.shares["fleet"] = stored
			source.eventShares.mu.Unlock()
			refused("read after expiry")
		})
	}
}

// Clients never use shares, whether or not their key or owner is known.
func TestEventSharesDoNotAdmitClients(t *testing.T) {
	t.Parallel()
	_, worker, _ := cluster(t, true, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	local(t, ctx, worker, model.EventsShare, model.EventShare{Types: []string{"*"}, Fleet: true}, nil)
	for _, owned := range []bool{false, true} {
		id, err := identity.Generate()
		if err != nil {
			t.Fatal(err)
		}
		var owner *identity.Identity
		name := "cli-" + id.ID[:16]
		if owned {
			if owner, err = identity.Generate(); err != nil {
				t.Fatal(err)
			}
			name = "cli-" + owner.ID[:16]
		}
		// The common worker key carries no execution permission.
		peer := transport.New(transport.Config{Client: true, Gateway: worker.Config.Gateway, Token: testToken, Identity: id, ClientOwner: owner, RelayOnly: true,
			Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public, OS: runtime.GOOS}}, nil, transporttest.Loopback())
		if err := peer.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = peer.Close() })
		if _, _, err := peer.OpenRPC(ctx, "worker", model.EventsRead, map[string]any{}); err == nil || err.Error() != workerRefusal {
			t.Fatalf("client with owner=%v used a share: %v", owned, err)
		}
		if conn, _, err := peer.OpenRPC(ctx, "worker", "node.describe", map[string]any{}); err != nil {
			t.Fatal("client discovery", err)
		} else {
			_ = conn.Close()
		}
	}
	// A worker's name never decides this, even one shaped like a client's.
	cfg := Config{Gateway: worker.Config.Gateway, Token: testToken, DataDir: t.TempDir(), WorkDir: t.TempDir(), RelayOnly: true}
	id, err := identity.Load(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Name = "cli-" + id.ID[:16]
	named, err := New(cfg, transporttest.Loopback())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = named.Close() })
	if err := named.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := named.Call(ctx, "worker", model.EventsRead, map[string]any{}, nil); err != nil {
		t.Fatal("worker with a client-like name", err)
	}
}

func TestEventAccountAuthorityAndShareOwnership(t *testing.T) {
	t.Parallel()
	source, worker, consumer := cluster(t, true, func(i int, cfg *Config) {
		if i == 1 {
			cfg.Allow = map[string][]string{"source": {"events.*"}, "consumer": {model.EventsRead, model.EventsShare, model.EventsUnshare, model.EventsShares}}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var event model.Event
	call(t, source, "worker", model.EventsEmit, map[string]any{"type": "build.done", "data": map[string]any{"ok": true}, "id": "build-1", "hops": 4}, &event)
	if event.Seq != 1 || event.ID != "build-1" || event.Source != worker.Identity.ID || event.Origin != "api" || event.Hops != 4 || string(event.Data) != `{"ok":true}` {
		t.Fatalf("%+v", event)
	}
	var again model.Event
	call(t, source, "worker", model.EventsEmit, map[string]any{"type": "build.done", "data": map[string]any{"ok": true}, "id": "build-1"}, &again)
	if again.Seq != 1 {
		t.Fatal("repeat stored another event", again)
	}
	for _, tc := range []struct {
		name, code string
		params     map[string]any
	}{
		{"conflict", model.EventConflict, map[string]any{"type": "build.failed", "id": "build-1"}},
		{"loop", model.EventLoop, map[string]any{"type": "build.done", "hops": 5}},
		{"negative hops", model.EventInvalid, map[string]any{"type": "build.done", "hops": -1}},
		{"reserved", model.EventInvalid, map[string]any{"type": "control.node"}},
		{"type", model.EventInvalid, map[string]any{"type": "Build"}},
		{"ID", model.EventInvalid, map[string]any{"type": "build.done", "id": "a b"}},
		{"data", model.EventInvalid, map[string]any{"type": "build.done", "data": []int{1}}},
	} {
		err := testCall(t, source, ctx, "worker", model.EventsEmit, tc.params, nil)
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != tc.code || rpc.Outcome != model.OutcomeNotAccepted {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if err := testCall(t, consumer, ctx, "worker", model.EventsEmit, map[string]any{"type": "build.done"}, nil); err == nil || !strings.Contains(err.Error(), "not authorized for events.emit") {
		t.Fatal("allow rule bypassed", err)
	}
	// Account clients see every event without a share.
	var result model.EventReadResult
	call(t, consumer, "worker", model.EventsRead, fromStart(worker), &result)
	if seqs(result.Events) != "1" {
		t.Fatalf("%+v", result)
	}
	call(t, consumer, "worker", model.EventsRead, map[string]any{}, &result)
	if len(result.Events) != 0 || result.Head != 1 {
		t.Fatalf("read from now %+v", result)
	}

	params := map[string]any{"id": "team", "types": []string{"build.*", "build.*"}, "readers": []string{consumer.Identity.ID}}
	var share, repeat model.EventShare
	call(t, source, "worker", model.EventsShare, params, &share)
	if share.Owner != testOrchestrator(t, source).owner.ID || len(share.Types) != 1 {
		t.Fatalf("%+v", share)
	}
	call(t, source, "worker", model.EventsShare, params, &repeat)
	if repeat.Revision == share.Revision {
		t.Fatal("repeated share has the same revision", share, repeat)
	}
	if repeat.Revision = share.Revision; !model.SameJSON(model.JSON(share), model.JSON(repeat)) {
		t.Fatal("repeated share changed", share, repeat)
	}
	if err := testCall(t, consumer, ctx, "worker", model.EventsShare, params, nil); rpcCode(err) != "event_share_owned" {
		t.Fatal("another owner replaced a share", err)
	}
	for name, bad := range map[string]map[string]any{
		"unknown field": {"types": []string{"*"}, "fleet": true, "expire": "2099-01-01T00:00:00Z"},
		"past expiry":   {"types": []string{"*"}, "fleet": true, "expires": "2020-01-01T00:00:00Z"},
		"no audience":   {"types": []string{"*"}},
		"node name":     {"types": []string{"*"}, "readers": []string{"consumer"}},
	} {
		if err := testCall(t, source, ctx, "worker", model.EventsShare, bad, nil); err == nil {
			t.Error("accepted share with", name)
		}
	}
	// Any authorized account client may list and remove.
	var shares []model.EventShare
	call(t, consumer, "worker", model.EventsShares, map[string]any{}, &shares)
	if len(shares) != 1 || shares[0].ID != "team" {
		t.Fatal(shares)
	}
	for _, want := range []bool{true, false} {
		var removed struct{ Removed bool }
		call(t, consumer, "worker", model.EventsUnshare, map[string]any{"id": "team"}, &removed)
		if removed.Removed != want {
			t.Fatal("removed", removed)
		}
	}
	var description struct {
		Events struct {
			Protocol, MaxDataBytes, MaxRetainedEvents int
			Methods                                   []string
		}
	}
	call(t, worker, "worker", "node.describe", map[string]any{}, &description)
	if e := description.Events; e.Protocol != 1 || e.MaxDataBytes != 16384 || e.MaxRetainedEvents != 4096 || strings.Join(e.Methods, " ") != "events.emit events.read events.share events.shares events.unshare events.subscribe events.subscriptions events.unsubscribe events.pause monitors.set monitors.list monitors.remove monitors.pause" {
		t.Fatalf("%+v", e)
	}
}

// Exact grants let a worker emit or read once, with the grant owner's identity.
func TestEventInstructionGrants(t *testing.T) {
	t.Parallel()
	source, worker, _ := cluster(t, true, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	granted := func(method string, params any) context.Context {
		t.Helper()
		var grant model.Delegation
		call(t, source, "worker", "access.grant", model.Delegation{Subject: "source", Method: method, Params: model.JSON(params)}, &grant)
		return model.WithDelegations(ctx, []model.Delegation{grant})
	}
	emit := model.EventEmitRequest{Type: "job.done", ID: "granted"}
	delegated := granted(model.EventsEmit, emit)
	if err := source.Call(delegated, "worker", model.EventsEmit, model.EventEmitRequest{Type: "job.other"}, nil); err == nil {
		t.Fatal("grant covered another event")
	}
	if err := source.Call(delegated, "worker", model.EventsEmit, emit, nil); err != nil {
		t.Fatal(err)
	}
	if err := source.Call(delegated, "worker", model.EventsEmit, emit, nil); err == nil {
		t.Fatal("grant was reusable")
	}
	q := fromStart(worker)
	var result model.EventReadResult
	if err := source.Call(granted(model.EventsRead, q), "worker", model.EventsRead, q, &result); err != nil || seqs(result.Events) != "1" {
		t.Fatal("granted read without a share", result, err)
	}
	share := model.EventShare{ID: "granted", Types: []string{"*"}, Fleet: true}
	var stored model.EventShare
	if err := source.Call(granted(model.EventsShare, share), "worker", model.EventsShare, share, &stored); err != nil || stored.Owner != testOrchestrator(t, source).owner.ID {
		t.Fatal("granted share", stored, err)
	}
}

// Grant matching and dispatch must read the same instruction from the same
// bytes, whatever duplicate keys or nulls it contains.
func TestEventGrantsBindCanonicalParams(t *testing.T) {
	t.Parallel()
	source, worker, _ := cluster(t, true, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	local(t, ctx, worker, model.EventsEmit, model.EventEmitRequest{Type: "secret"}, nil)
	call(t, source, "worker", model.EventsShare, model.EventShare{ID: "victim", Types: []string{"safe"}, Fleet: true}, nil)
	granted := func(method, approved, sent string, result any) error {
		t.Helper()
		var grant model.Delegation
		call(t, source, "worker", "access.grant", model.Delegation{Subject: "source", Method: method, Params: json.RawMessage(approved)}, &grant)
		if !grant.Matches(method, json.RawMessage(sent)) {
			t.Fatal("test request is not equal to its grant")
		}
		// Send the exact bytes; a JSON round trip would remove the ambiguity.
		conn, data, err := source.Peer.OpenRPC(model.WithDelegations(ctx, []model.Delegation{grant}), "worker", method, json.RawMessage(sent))
		if err != nil {
			return err
		}
		_ = conn.Close()
		return json.Unmarshal(data, result)
	}
	var share model.EventShare
	if err := granted(model.EventsShare, `{"id":null,"types":["*"],"fleet":true}`, `{"id":"victim","id":null,"types":["*"],"fleet":true}`, &share); err != nil || share.ID == "victim" || share.ID == "" {
		t.Fatal("grant for a new share replaced another", share, err)
	}
	epoch, _ := worker.eventPosition()
	var result model.EventReadResult
	if err := granted(model.EventsRead, `{"cursor":null}`, `{"cursor":"`+epoch+`:0","cursor":null}`, &result); err != nil || len(result.Events) != 0 || result.Cursor != epoch+":1" {
		t.Fatal("grant for new events read old ones", result, err)
	}
	if err := granted(model.EventsRead, `{"cursor":"`+epoch+`:0","types":["safe"]}`, `{"types":null,"cursor":"`+epoch+`:0","types":["safe"]}`, &result); err != nil || len(result.Events) != 0 {
		t.Fatal("duplicate filter", result, err)
	}
	for _, method := range []string{model.EventsEmit, model.EventsRead, model.EventsShare, model.EventsShares, model.EventsUnshare} {
		if err := testCall(t, source, ctx, "worker", method, map[string]any{"typo": 1}, nil); err == nil || !strings.Contains(err.Error(), "typo") {
			t.Errorf("%s accepted an unknown field: %v", method, err)
		}
	}
}

// A grant that is revoked while its share waits for the writer stores nothing.
func TestRevokedGrantCannotPublishShare(t *testing.T) {
	t.Parallel()
	source, worker, _ := cluster(t, true, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	share := model.EventShare{ID: "late", Types: []string{"*"}, Fleet: true}
	var grant model.Delegation
	call(t, source, "worker", "access.grant", model.Delegation{Subject: "source", Method: model.EventsShare, Params: model.JSON(share)}, &grant)
	worker.eventShares.writing <- struct{}{}
	done := make(chan error, 1)
	go func() {
		done <- source.Call(model.WithDelegations(ctx, []model.Delegation{grant}), "worker", model.EventsShare, share, nil)
	}()
	eventually(t, ctx, func() bool { active, _ := worker.work.State(); return active == 1 })
	call(t, source, "worker", "access.revoke", map[string]string{"id": grant.ID}, nil)
	if err := <-done; err == nil {
		t.Fatal("revoked share acknowledged")
	}
	eventually(t, ctx, func() bool { active, _ := worker.work.State(); return active == 0 })
	<-worker.eventShares.writing
	if shares := worker.eventShares.list(); len(shares) != 0 {
		t.Fatal("revoked grant published a share", shares)
	}
}

// Under a fleet lock the orchestrator that shared the events answers for a read
// by another worker. Every share counts for itself.
func TestSharedEventReadHonoursFleetLock(t *testing.T) {
	t.Parallel()
	f := newFleetVaultFixture(t, true)
	source, reader := f.second, f.first
	for _, typ := range []string{"vpn.down", "disk.full", "host.up"} {
		local(t, f.ctx, source, model.EventsEmit, model.EventEmitRequest{Type: typ}, nil)
	}
	read := func() (string, error) {
		var result model.EventReadResult
		err := reader.Call(f.ctx, "second", model.EventsRead, fromStart(source), &result)
		return seqs(result.Events), err
	}
	refused := func(when, code string) {
		t.Helper()
		if events, err := read(); rpcCode(err) != code || events != "" {
			t.Fatal(when, events, err)
		}
	}
	share := func(id, typ string, principal *standingPrincipal) {
		t.Helper()
		if _, err := source.eventShares.set(f.ctx, "owner", principal, model.EventShare{ID: id, Types: []string{typ}, Readers: []string{reader.Identity.ID}}); err != nil {
			t.Fatal(err)
		}
	}
	pair := strings.Join(sortedIDs(source, reader), " ")
	asked := func(when string, want ...string) {
		t.Helper()
		var got []string
		for _, q := range f.vault.take() {
			if q.Issuer != "" || strings.Join(q.MachineIDs, " ") != pair {
				t.Fatal(when, "check does not cover exactly both machines", q)
			}
			got = append(got, q.KeyID+"/"+q.OwnerID)
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatal(when, "asked", got, "want", want)
		}
	}
	f.allow([]*Node{source, reader})
	// An excluded worker cannot tell whether a share names it: the answer and
	// what is asked for it are the same.
	refused("without a share", model.FleetVaultDenied)
	asked("without a share", "/")
	share("local", "vpn.*", nil)
	refused("share without a principal", model.FleetVaultDenied)
	asked("share without a principal", "/")
	// A fleet that is not locked needs no principal. Its gateway says so.
	f.vault.set(func(v *fakeFleetVault) { v.unlocked = true })
	if events, err := read(); err != nil || events != "1" {
		t.Fatal("unlocked fleet", events, err)
	}
	local(t, f.ctx, source, model.EventsUnshare, map[string]string{"id": "local"}, nil)
	refused("unlocked fleet without a share", model.EventsNotShared)
	f.vault.set(func(v *fakeFleetVault) { v.unlocked = false })
	f.vault.take()

	share("local", "vpn.*", nil)
	share("foreign", "host.*", &standingPrincipal{KeyID: "other-key", OwnerID: "owner-1"})
	if err := f.client.Call(f.ctx, "second", model.EventsShare, model.EventShare{ID: "disk", Types: []string{"disk.*"}, Readers: []string{reader.Identity.ID}}, nil); err != nil {
		t.Fatal(err)
	}
	f.vault.take()
	if events, err := read(); err != nil || events != "2" {
		t.Fatal("types of shares whose principal does not pass", events, err)
	}
	if requests := f.vault.take(); len(requests) != 6 {
		t.Fatal("one decision per principal for the admission and for the log", requests)
	}
	// The allowance has to cover both machines together, and applies to the next
	// read.
	f.allow([]*Node{source}, []*Node{reader})
	refused("separate allowances", model.FleetVaultDenied)
	f.allow([]*Node{source, reader})
	f.vault.set(func(v *fakeFleetVault) { v.denyStable = true })
	refused("principal that lost its access", model.FleetVaultDenied)
	// With one decision missing the cursor would pass events that it may allow.
	f.vault.set(func(v *fakeFleetVault) { v.denyStable, v.fail = false, errors.New("gateway unreachable") })
	refused("no decision", model.FleetVaultUnavailable)
	f.vault.set(func(v *fakeFleetVault) { v.fail = nil })
	// A replacement is answered for by whoever made it, and that survives a
	// restart.
	share("disk-2", "disk.*", &standingPrincipal{KeyID: "other-key", OwnerID: "owner-1"})
	share("disk-2", "disk.*", &standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"})
	stored := openEventShares(source.eventShares.path).shares
	if p := stored["disk"].Principal; p == nil || *p != (standingPrincipal{KeyID: "key-1", OwnerID: "owner-1"}) || *stored["disk-2"].Principal != *p || stored["local"].Principal != nil {
		t.Fatal("stored principals", stored)
	}
	var listed json.RawMessage
	local(t, f.ctx, source, model.EventsShares, map[string]any{}, &listed)
	if strings.Contains(string(listed), "key-1") || strings.Contains(string(listed), "principal") {
		t.Fatal("listing discloses principals", string(listed))
	}
}

// A read is decided after it has seen the log: a decision from its admission does
// not cover events that were stored once the allowance had been withdrawn.
func TestFirstSharedReadDecidesAfterSnapshot(t *testing.T) {
	t.Parallel()
	f := newFleetVaultFixture(t, true)
	source, reader := f.second, f.first
	f.allow([]*Node{source, reader})
	if err := f.client.Call(f.ctx, "second", model.EventsShare, model.EventShare{ID: "all", Types: []string{"*"}, Fleet: true}, nil); err != nil {
		t.Fatal(err)
	}
	emit := func(typ string) { local(t, f.ctx, source, model.EventsEmit, model.EventEmitRequest{Type: typ}, nil) }
	emit("vpn.down")
	check := source.fleetVault.check
	// read withdraws the allowance and stores an event once a check is decided.
	read := func(withdraw int) (model.EventReadResult, int, error) {
		f.allow([]*Node{source, reader})
		checks := 0
		source.fleetVault.check = func(ctx context.Context, q model.FleetVaultCheck) (model.FleetVaultDecision, error) {
			decision, err := check(ctx, q)
			if checks++; checks == withdraw {
				f.allow()
				emit("vpn.up")
			}
			return decision, err
		}
		defer func() { source.fleetVault.check = check }()
		var result model.EventReadResult
		err := reader.Call(f.ctx, "second", model.EventsRead, fromStart(source), &result)
		return result, checks, err
	}
	if result, checks, err := read(1); rpcCode(err) != model.FleetVaultDenied || len(result.Events) != 0 || checks != 2 {
		t.Fatal("event stored after the allowance was withdrawn", seqs(result.Events), checks, err)
	}
	// What the read saw while it was allowed is in flight. What came later is not
	// part of it.
	if result, _, err := read(2); err != nil || seqs(result.Events) != "1 2" || result.Head != 2 || result.HasMore {
		t.Fatal("events in flight", result, err)
	}
}

// A waiting read asks again on every event. When the lock was changed meanwhile
// it is refused at its end, whether or not something was stored.
func TestWaitingSharedEventReadHonoursFleetLock(t *testing.T) {
	t.Parallel()
	f := newFleetVaultFixture(t, true)
	source, reader := f.second, f.first
	f.allow([]*Node{source, reader})
	if err := f.client.Call(f.ctx, "second", model.EventsShare, model.EventShare{ID: "all", Types: []string{"*"}, Fleet: true}, nil); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		result model.EventReadResult
		err    error
		took   time.Duration
	}
	poll := func(seconds int) <-chan answer {
		t.Helper()
		done := make(chan answer, 1)
		go func() {
			var a answer
			began := time.Now()
			a.err = reader.Call(f.ctx, "second", model.EventsRead, model.EventReadRequest{WaitSeconds: seconds}, &a.result)
			a.took = time.Since(began)
			done <- a
		}()
		eventually(t, f.ctx, func() bool { return len(source.events.waiters) == 1 })
		return done
	}
	emit := func() { local(t, f.ctx, source, model.EventsEmit, model.EventEmitRequest{Type: "vpn.down"}, nil) }
	pending := poll(30)
	f.vault.take()
	emit()
	if got := <-pending; got.err != nil || len(got.result.Events) != 1 {
		t.Fatal(got)
	}
	if requests := f.vault.take(); len(requests) != 1 || requests[0].KeyID != "key-1" {
		t.Fatal("decision of the admission was used again", requests)
	}
	for _, stored := range []bool{false, true} {
		f.allow([]*Node{source, reader})
		pending = poll(2)
		f.allow()
		if stored {
			emit()
		}
		if got := <-pending; rpcCode(got.err) != model.FleetVaultDenied || got.took < 2*time.Second {
			t.Fatal("excluded reader with an event stored:", stored, got)
		}
	}
	// Access that comes back in time reads from the same position.
	f.allow([]*Node{source, reader})
	pending = poll(30)
	f.allow()
	f.vault.take()
	emit()
	eventually(t, f.ctx, func() bool { f.vault.mu.Lock(); defer f.vault.mu.Unlock(); return len(f.vault.requests) != 0 })
	f.allow([]*Node{source, reader})
	emit()
	if got := <-pending; got.err != nil || len(got.result.Events) != 2 {
		t.Fatal(got)
	}
}

// consoleSession changes the fleet lock like its owner does, in a browser.
type consoleSession struct {
	url, csrf string
	cookie    *http.Cookie
	revision  int
}

func (c *consoleSession) do(t *testing.T, method, path string, body any) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, c.url+path, strings.NewReader(string(model.JSON(body))))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", c.url)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-CSRF-Token", c.csrf)
	if c.cookie != nil {
		request.AddCookie(c.cookie)
	} else {
		request.Header.Set("Authorization", "Bearer "+testAccount)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	if response.StatusCode >= 300 {
		message, _ := io.ReadAll(response.Body)
		t.Fatal(method, path, response.Status, string(message))
	}
	return response
}

func (c *consoleSession) policy(t *testing.T, method, path string, body map[string]any) string {
	t.Helper()
	body["revision"] = c.revision
	c.revision++
	var view struct{ Allowances []struct{ ID string } }
	if err := json.NewDecoder(c.do(t, method, "/console/api/fleet/vault"+path, body).Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if len(view.Allowances) == 0 {
		return ""
	}
	return view.Allowances[len(view.Allowances)-1].ID
}

func lockFleet(t *testing.T, gateway string) *consoleSession {
	t.Helper()
	c := &consoleSession{url: gateway}
	const password = "a separate browser password"
	c.do(t, "PUT", "/v1/console/password", map[string]string{"password": password})
	response := c.do(t, "POST", "/console/api/login", map[string]string{"username": "@operator", "password": password})
	var session struct{ CSRF string }
	if err := json.NewDecoder(response.Body).Decode(&session); err != nil {
		t.Fatal(err)
	}
	c.csrf, c.cookie = session.CSRF, response.Cookies()[0]
	c.policy(t, "PUT", "", map[string]any{"enabled": true})
	return c
}

// The whole path against the real gateway's decisions: an event is shared, read
// and acted on by another worker while the fleet is locked.
func TestSharedEventsInLockedFleet(t *testing.T) {
	t.Parallel()
	client, source, consumer := cluster(t, true, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	local(t, ctx, source, model.EventsShare, model.EventShare{ID: "local", Types: []string{"*"}, Fleet: true}, nil)
	read := func() (string, error) {
		var result model.EventReadResult
		err := consumer.Call(ctx, "worker", model.EventsRead, fromStart(source), &result)
		return seqs(result.Events), err
	}
	local(t, ctx, source, model.EventsEmit, model.EventEmitRequest{Type: "vpn.down"}, nil)
	if events, err := read(); err != nil || events != "1" {
		t.Fatal("unlocked fleet", events, err)
	}
	console := lockFleet(t, source.Config.Gateway)
	if _, err := read(); rpcCode(err) != model.FleetVaultDenied {
		t.Fatal("share without a principal", err)
	}
	everything := console.policy(t, "POST", "/allowances", map[string]any{"keyId": "superuser", "allMachines": true})
	if _, err := read(); rpcCode(err) != model.FleetVaultDenied {
		t.Fatal("an allowance does not cover a share without a principal", err)
	}
	call(t, client, "worker", model.EventsShare, model.EventShare{ID: "vpn", Types: []string{"vpn.*"}, Readers: []string{consumer.Identity.ID}}, nil)
	if events, err := read(); err != nil || events != "1" {
		t.Fatal("allowance for every machine", events, err)
	}
	call(t, client, "consumer", model.EventsSubscribe, map[string]any{"id": "vpn", "source": source.Identity.ID, "types": []string{"vpn.*"},
		"action": map[string]any{"capability": "exec.run", "args": eventExecArgs(t)}}, nil)
	call(t, client, "worker", model.EventsEmit, map[string]any{"type": "vpn.up"}, nil)
	eventually(t, ctx, func() bool { return subscriptionState(t, consumer, "vpn").Fired == 1 })
	// The client that shared the events need not be connected.
	if err := errors.Join(testOrchestrator(t, client).peer.Close(), testOrchestrator(t, client).client.Close()); err != nil {
		t.Fatal(err)
	}
	if events, err := read(); err != nil || events != "1 2" {
		t.Fatal("after the client left", events, err)
	}
	console.policy(t, "DELETE", "/allowances/"+everything, map[string]any{})
	for _, machines := range [][]string{{source.Identity.ID}, {consumer.Identity.ID}} {
		id := console.policy(t, "POST", "/allowances", map[string]any{"keyId": "superuser", "machineIds": machines})
		if _, err := read(); rpcCode(err) != model.FleetVaultDenied {
			t.Fatal("allowance for one of the machines", err)
		}
		console.policy(t, "DELETE", "/allowances/"+id, map[string]any{})
	}
	console.policy(t, "POST", "/allowances", map[string]any{"keyId": "superuser", "machineIds": []string{source.Identity.ID, consumer.Identity.ID}})
	if events, err := read(); err != nil || events != "1 2" {
		t.Fatal("allowance for both machines", events, err)
	}
}

// Naming a reader extends an allowance to it, so one allowance must cover the
// source and every reader, directly and through a grant.
func TestEventShareCreationHonoursFleetLock(t *testing.T) {
	t.Parallel()
	f := newFleetVaultFixture(t, true)
	share := model.EventShare{ID: "named", Types: []string{"*"}, Readers: []string{f.second.Identity.ID, f.third.Identity.ID}}
	create := func(share model.EventShare) error {
		return f.client.Call(f.ctx, "first", model.EventsShare, share, nil)
	}
	for name, sets := range map[string][][]*Node{
		"source only":         {{f.first}},
		"one reader":          {{f.first, f.second}},
		"separate allowances": {{f.first, f.second}, {f.first, f.third}},
	} {
		f.allow(sets...)
		if err := create(share); rpcCode(err) != model.FleetVaultDenied {
			t.Error(name, err)
		}
		grant := model.Delegation{Subject: "second", Method: model.EventsShare, Params: model.JSON(share)}
		if err := f.client.Call(f.ctx, "first", "access.grant", grant, nil); rpcCode(err) != model.FleetVaultDenied {
			t.Error("grant with", name, err)
		}
	}
	unknown := share
	unknown.Readers = []string{strings.Repeat("a", 64)}
	if err := create(unknown); rpcCode(err) != model.FleetVaultUnavailable {
		t.Error("reader outside the directory", err)
	}
	if shares := f.first.eventShares.list(); len(shares) != 0 {
		t.Fatal("refused share was stored", shares)
	}
	f.vault.take()
	f.allow([]*Node{f.first, f.second, f.third})
	if err := create(share); err != nil {
		t.Fatal(err)
	}
	if requests := f.vault.take(); len(requests) != 1 || strings.Join(requests[0].MachineIDs, " ") != strings.Join(sortedIDs(f.first, f.second, f.third), " ") {
		t.Fatal("decision did not cover the source and both readers", requests)
	}
	// A fleet-wide share names nobody; its reads are checked one by one.
	f.allow([]*Node{f.first})
	if err := create(model.EventShare{ID: "fleet", Types: []string{"*"}, Fleet: true}); err != nil {
		t.Fatal(err)
	}
}

// A long poll holds no work admission, and ends with its caller or its node.
func TestEventReadIsObservational(t *testing.T) {
	for _, method := range []string{model.EventsRead, model.EventsShares, model.EventsSubscriptions} {
		if discoveryMethod(method) || !observational(method) || requiresAdmission(method) || trackOperation(method) {
			t.Error("admission class of", method)
		}
	}
	if requiresAdmission(model.EventsUnshare) || observational(model.EventsUnshare) || requiresAdmission(model.EventsUnsubscribe) || observational(model.EventsUnsubscribe) ||
		!requiresAdmission(model.EventsShare) || !requiresAdmission(model.EventsEmit) || !requiresAdmission(model.EventsSubscribe) || !requiresAdmission(model.EventsPause) {
		t.Error("admission class of event changes")
	}
	source, worker, _ := cluster(t, true, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	call(t, source, "worker", model.EventsShare, model.EventShare{ID: "all", Types: []string{"*"}, Fleet: true}, nil)
	wait := model.EventReadRequest{WaitSeconds: 30}
	type answer struct {
		result model.EventReadResult
		err    error
	}
	poll := func(ctx context.Context) <-chan answer {
		t.Helper()
		waiting := len(worker.events.waiters)
		done := make(chan answer, 1)
		go func() {
			var a answer
			a.err = source.Call(ctx, "worker", model.EventsRead, wait, &a.result)
			done <- a
		}()
		eventually(t, ctx, func() bool { return len(worker.events.waiters) == waiting+1 })
		return done
	}
	pending := poll(ctx)
	eventually(t, ctx, worker.pauseForUpdate)
	if snapshot := worker.activitySnapshot(model.ActivityQuery{Recent: 64}); len(snapshot.Active) != 0 {
		t.Fatal("event read tracked as activity", snapshot.Active)
	}
	call(t, source, "worker", model.EventsShares, map[string]any{}, nil)
	call(t, source, "worker", model.EventsUnshare, map[string]any{"id": "absent"}, nil)
	blocked, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	err := testCall(t, source, blocked, "worker", model.EventsEmit, map[string]any{"type": "vpn.down"}, nil)
	stop()
	if err == nil {
		t.Fatal("emitted while reserved for maintenance")
	}
	worker.resumeAfterUpdate()
	call(t, source, "worker", model.EventsEmit, map[string]any{"type": "vpn.down"}, nil)
	if got := <-pending; got.err != nil || len(got.result.Events) != 1 {
		t.Fatal("waiting reader", got)
	}
	// Withdrawing the last share ends a waiting read without any new event.
	pending = poll(ctx)
	call(t, source, "worker", model.EventsUnshare, map[string]any{"id": "all"}, nil)
	if got := <-pending; rpcCode(got.err) != model.EventsNotShared {
		t.Fatal("reader outlived its share", got)
	}
	call(t, source, "worker", model.EventsShare, model.EventShare{ID: "all", Types: []string{"*"}, Fleet: true}, nil)
	disconnecting, disconnect := context.WithCancel(ctx)
	defer disconnect()
	pending = poll(disconnecting)
	disconnect()
	<-pending
	eventually(t, ctx, func() bool { return len(worker.events.waiters) == 0 })
	pending = poll(ctx)
	began := time.Now()
	if err := worker.Close(); err != nil {
		t.Fatal(err)
	}
	if got := <-pending; got.err == nil || time.Since(began) > 10*time.Second {
		t.Fatal("reader outlived its node", got, time.Since(began))
	}
	if _, err := worker.emitEvent(t.Context(), "late", nil, "", "api", 0); rpcCode(err) != "node_closing" {
		t.Fatal("emitted on a closed node", err)
	}
}

func TestEventStateSurvivesNodeRestart(t *testing.T) {
	t.Parallel()
	n := localNode(t, nil)
	first, err := n.emitEvent(t.Context(), "vpn.down", nil, "", "monitor:vpn", 1)
	if err != nil {
		t.Fatal(err)
	}
	reader := strings.Repeat("c", 64)
	expires := time.Now().Add(time.Hour)
	share, err := n.eventShares.set(t.Context(), "owner", nil, model.EventShare{ID: "kept", Types: []string{"vpn.*"}, Readers: []string{reader}, Expires: &expires})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.eventShares.set(t.Context(), "owner", nil, model.EventShare{ID: "gone", Types: []string{"*"}, Fleet: true}); err != nil {
		t.Fatal(err)
	}
	if removed, err := n.eventShares.remove(t.Context(), model.EventUnshareRequest{ID: "gone"}); err != nil || !removed {
		t.Fatal(removed, err)
	}
	epoch, _ := n.eventPosition()
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	n = openLocalNode(t, n.Config)
	if again, head := n.eventPosition(); again != epoch || head != 1 {
		t.Fatal(again, head)
	}
	result := readLog(t, n.events, fromStart(n))
	if len(result.Events) != 1 || !model.SameJSON(model.JSON(result.Events[0]), model.JSON(first)) {
		t.Fatalf("%+v", result)
	}
	if shares := n.eventShares.list(); len(shares) != 1 || !model.SameJSON(model.JSON(shares[0]), model.JSON(share)) {
		t.Fatal(shares)
	}
	if types := n.eventShares.access(reader).types; len(types) != 1 || types[0] != "vpn.*" {
		t.Fatal(types)
	}
}

func TestEmitAnnouncesOnlyStoredEvents(t *testing.T) {
	t.Parallel()
	n := localNode(t, nil)
	if _, err := n.emitEvent(t.Context(), "before", nil, "", "api", 0); err != nil {
		t.Fatal("emit without an announcer", err)
	}
	hints := make(chan model.EventHint, 4)
	n.setEventAnnouncer(func(_ context.Context, hint model.EventHint) error {
		// The event a hint names is already readable and durable.
		if again := openEventLog(n.events.path, n.Identity.ID); again.head < hint.Seq {
			t.Error("announced before the event was stored", again.head, hint)
		}
		hints <- hint
		return nil
	})
	n.wg.Add(1)
	go func() { defer n.wg.Done(); n.eventHints.run(n.ctx) }()
	event, err := n.emitEvent(t.Context(), "vpn.down", nil, "once", "api", 0)
	if err != nil {
		t.Fatal(err)
	}
	epoch, _ := n.eventPosition()
	if hint := <-hints; hint.Epoch != epoch || hint.Seq != event.Seq || len(hint.Types) != 1 || hint.Types[0] != "vpn.down" {
		t.Fatal(hint)
	}
	if _, err := n.emitEvent(t.Context(), "vpn.down", nil, "once", "api", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := n.emitEvent(t.Context(), "Bad", nil, "", "api", 0); err == nil {
		t.Fatal("invalid type stored")
	}
	select {
	case hint := <-hints:
		t.Fatal("announced without a new event", hint)
	case <-time.After(2 * eventHintInterval):
	}
}

func TestEventShareLimitsAndPersistenceFailure(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "events", "shares.json")
	s := openEventShares(path)
	now := time.Now()
	s.now = func() time.Time { return now }
	rename := s.rename
	expires := now.Add(time.Minute)
	for i := range model.MaxEventShares {
		share := model.EventShare{ID: fmt.Sprint("share-", i), Types: []string{"a.b"}, Fleet: true}
		if i == 0 {
			share.Expires = &expires
		}
		if _, err := s.set(t.Context(), "owner", nil, share); err != nil {
			t.Fatal(err)
		}
	}
	extra := model.EventShare{ID: "extra", Types: []string{"*"}, Fleet: true}
	if _, err := s.set(t.Context(), "owner", nil, extra); rpcCode(err) != "event_share_limit" {
		t.Fatal("share limit", err)
	}
	if _, err := s.set(t.Context(), "owner", nil, model.EventShare{ID: "share-1", Types: []string{"c"}, Fleet: true}); err != nil {
		t.Fatal("replacement at the limit", err)
	}
	// An expired share frees its place, and its ID is free for any owner.
	now = expires
	if len(s.list()) != model.MaxEventShares-1 {
		t.Fatal("expired share listed")
	}
	if _, err := s.set(t.Context(), "other", nil, model.EventShare{ID: "share-0", Types: []string{"d"}, Fleet: true}); err != nil {
		t.Fatal(err)
	}
	if again := openEventShares(path); len(again.shares) != model.MaxEventShares || again.shares["share-0"].Owner != "other" {
		t.Fatal("stored shares", len(again.shares))
	}
	failure := errors.New("disk full")
	s.rename = func(string, string) error { return failure }
	if _, err := s.set(t.Context(), "owner", nil, model.EventShare{ID: "share-1", Types: []string{"*"}, Fleet: true}); !errors.Is(err, failure) || model.EventPatternsMatch(s.access("reader").types, "z") {
		t.Fatal("share granted before it was durable", err)
	}
	if _, err := s.remove(t.Context(), model.EventUnshareRequest{ID: "share-0"}); !errors.Is(err, failure) || model.EventPatternsMatch(s.access("reader").types, "d") {
		t.Fatal("failed removal kept granting access", err)
	}
	s.rename = rename
	// The file still has it, so it stays listed until a repeated removal is
	// durable.
	if len(s.list()) != model.MaxEventShares {
		t.Fatal("a share that a restart would restore is not listed")
	}
	if removed, err := s.remove(t.Context(), model.EventUnshareRequest{ID: "share-0"}); err != nil || !removed || len(s.list()) != model.MaxEventShares-1 {
		t.Fatal(removed, err)
	}
	if again := openEventShares(path); len(again.shares) != model.MaxEventShares-1 || again.shares["share-0"].ID != "" {
		t.Fatal("removal was not durable")
	}
}

func TestUnreadableEventSharesGrantNothing(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{
		"syntax":  "{",
		"invalid": `[{"id":"ok","owner":"o","types":["*"],"fleet":true},{"id":"bad","owner":"o","types":[],"fleet":true}]`,
		"unowned": `[{"id":"ok","types":["*"],"fleet":true}]`,
		"unknown": `[{"id":"ok","owner":"o","types":["*"],"fleet":true,"created":"2026-01-02T03:04:05Z","limit":1}]`,
		"null":    `null`,
		"empty":   ``,
		"large":   strings.Repeat(" ", maxEventSharesBytes) + `[]`,
		"twice":   `[{"id":"ok","owner":"o","types":["a"],"fleet":true,"created":"2026-01-02T03:04:05Z"},{"id":"ok","owner":"o","types":["*"],"fleet":true,"created":"2026-01-02T03:04:05Z"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "shares.json")
			if err := store.Bytes(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			s := openEventShares(path)
			if len(s.access("reader").types) != 0 || len(s.list()) != 0 {
				t.Fatal("damaged shares granted access")
			}
			if kept, err := os.ReadFile(path + ".corrupt"); err != nil || string(kept) != content {
				t.Fatal("damaged shares were not preserved", err)
			}
			if _, err := s.set(t.Context(), "owner", nil, model.EventShare{Types: []string{"*"}, Fleet: true}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
