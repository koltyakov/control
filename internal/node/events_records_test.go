package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

// standingKind exercises what shares, subscriptions and monitors have in common.
type standingKind struct {
	dir      string
	path     string
	rename   *func(from, to string) error
	sync     *func(dir string) error
	writing  chan struct{}
	set      func(ctx context.Context, id string) error
	remove   func(id string) (bool, error)
	listed   func() []string
	live     func(id string) bool
	reopened func() []string // What a restart would load.
	// halting reports whether a withdrawal waits for the writer.
	halting func(id string) bool
	pause   func(id string) error
	// The same for a request.
	removeAs, pauseAs func(ctx context.Context, id string) error
}

func halting[D any](s *standingSet[D]) func(id string) bool {
	return func(id string) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.halting[id] != halts{}
	}
}

func standingKinds(t *testing.T) map[string]*standingKind {
	dir := t.TempDir()
	self := strings.Repeat("f", 64)
	shares, subs, monitors := openEventShares(filepath.Join(dir, "shares.json")), openEventSubscriptions(dir, self), openEventMonitors(dir, self)
	var calls atomic.Int32
	monitors.writeFile = func(string, any) error { return nil } // Observed state is not part of this.
	shareIDs := func(s *eventShares) (ids []string) {
		for _, share := range s.list() {
			ids = append(ids, share.ID)
		}
		return ids
	}
	subIDs := func(s *eventSubscriptions) (ids []string) {
		for _, entry := range s.list() {
			ids = append(ids, entry.ID)
		}
		return ids
	}
	monitorIDs := func(s *eventMonitors) (ids []string) {
		for _, entry := range s.list() {
			ids = append(ids, entry.ID)
		}
		return ids
	}
	return map[string]*standingKind{
		"share": {
			dir: dir, path: shares.path, rename: &shares.rename, sync: &shares.sync, writing: shares.writing,
			set: func(ctx context.Context, id string) error {
				_, err := shares.set(ctx, "owner", nil, model.EventShare{ID: id, Types: []string{id}, Fleet: true})
				return err
			},
			remove:   func(id string) (bool, error) { return shares.remove(t.Context(), model.EventUnshareRequest{ID: id}) },
			listed:   func() []string { return shareIDs(shares) },
			live:     func(id string) bool { return slices.Contains(shares.access("reader").types, id) },
			reopened: func() []string { return shareIDs(openEventShares(shares.path)) },
			halting:  halting(&shares.standingSet),
			removeAs: func(ctx context.Context, id string) error {
				_, err := shares.remove(ctx, model.EventUnshareRequest{ID: id})
				return err
			},
		},
		"subscription": {
			dir: dir, path: subs.path, rename: &subs.rename, sync: &subs.sync, writing: subs.writing,
			set: func(ctx context.Context, id string) error {
				_, err := subs.set(ctx, "owner", nil, eventSub(id))
				return err
			},
			remove: func(id string) (bool, error) {
				return subs.remove(t.Context(), model.EventUnsubscribeRequest{ID: id})
			},
			listed: func() []string { return subIDs(subs) },
			live: func(id string) bool {
				return slices.ContainsFunc(nextPage(subs).readers, func(rec *eventSubscription) bool { return rec.ID == id })
			},
			reopened: func() []string { return subIDs(openEventSubscriptions(dir, self)) },
			halting:  halting(&subs.standingSet),
			removeAs: func(ctx context.Context, id string) error {
				_, err := subs.remove(ctx, model.EventUnsubscribeRequest{ID: id})
				return err
			},
			pauseAs: func(ctx context.Context, id string) error { _, err := subs.pause(ctx, id); return err },
			pause:   func(id string) error { _, err := subs.pause(t.Context(), id); return err },
		},
		"monitor": {
			dir: dir, path: monitors.path, rename: &monitors.rename, sync: &monitors.sync, writing: monitors.writing,
			set: func(ctx context.Context, id string) error {
				// Unlike the others, an identical monitor is not stored again.
				interval := int(calls.Add(1)) + model.MinEventMonitorIntervalSeconds
				_, err := monitors.set(ctx, "owner", nil, eventMonitorFor(id, func(m *model.EventMonitor) { m.IntervalSeconds = interval }))
				return err
			},
			remove: func(id string) (bool, error) { return monitors.remove(t.Context(), id) },
			listed: func() []string { return monitorIDs(monitors) },
			live: func(id string) bool {
				monitors.mu.Lock()
				defer monitors.mu.Unlock()
				return monitors.records[id] != nil
			},
			reopened: func() []string { return monitorIDs(openEventMonitors(dir, self)) },
			halting:  halting(&monitors.standingSet),
			removeAs: func(ctx context.Context, id string) error { _, err := monitors.remove(ctx, id); return err },
			pauseAs:  func(ctx context.Context, id string) error { _, err := monitors.pause(ctx, id); return err },
			pause:    func(id string) error { _, err := monitors.pause(t.Context(), id); return err },
		},
	}
}

// endingContext ends between its first and its second check: after a request
// got the writer and before it publishes.
type endingContext struct {
	context.Context
	checks int
}

func (c *endingContext) Err() error {
	if c.checks++; c.checks > 1 {
		return context.Canceled
	}
	return nil
}

// Replacing the file is the commit point. Authority that ended before it leaves
// nothing behind, and authority that ends afterwards changes nothing.
func TestStandingRecordCommitPoint(t *testing.T) {
	t.Parallel()
	for name, kind := range standingKinds(t) {
		t.Run(name, func(t *testing.T) {
			rename, want := *kind.rename, []string{"kept"}
			check := func(when string) {
				t.Helper()
				if got := kind.listed(); !slices.Equal(got, want) {
					t.Fatal(when, "listed", got, want)
				}
				if got := kind.reopened(); !slices.Equal(got, want) {
					t.Fatal(when, "durable", got, want)
				}
			}
			outcome := func(when string, err error, code, want string) {
				t.Helper()
				var rpc *model.RPCError
				if !errors.As(err, &rpc) || rpc.Code != code || rpc.Outcome != want {
					t.Fatal(when, err, rpc)
				}
			}
			if err := kind.set(t.Context(), "kept"); err != nil {
				t.Fatal(err)
			}
			// Waiting for the writer.
			kind.writing <- struct{}{}
			waiting, revoke := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- kind.set(waiting, "new") }()
			revoke()
			outcome("waiting", <-done, "cancelled", model.OutcomeNotAccepted)
			<-kind.writing
			// After the new file was written, before it is published.
			published := 0
			*kind.rename = func(from, to string) error { published++; return rename(from, to) }
			outcome("writing", kind.set(&endingContext{Context: t.Context()}, "new"), "cancelled", model.OutcomeNotAccepted)
			if check("no authority"); published != 0 {
				t.Fatal("published without authority")
			}
			// After publication the record stays.
			late, revokeLate := context.WithCancel(t.Context())
			*kind.rename = func(from, to string) error { defer revokeLate(); return rename(from, to) }
			if err := kind.set(late, "late"); err != nil || !kind.live("late") {
				t.Fatal("record of a committed request", err)
			}
			want = []string{"kept", "late"}
			check("authority ended after publication")
			// The new file is not there.
			failure := errors.New("no space")
			*kind.rename = func(string, string) error { return failure }
			err := kind.set(t.Context(), "new")
			if outcome("failed rename", err, model.EventStorageFailed, model.OutcomeNotAccepted); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			check("failed rename")
			// The new file is there, but may not be durable.
			*kind.rename = rename
			sync := *kind.sync
			*kind.sync = func(string) error { return failure }
			outcome("failed sync", kind.set(t.Context(), "new"), model.EventStorageFailed, "unknown")
			want = append(want, "new")
			if check("failed sync"); !kind.live("new") {
				t.Fatal("a durable definition is not in effect")
			}
			*kind.sync = sync
			written := false
			*kind.rename = func(from, to string) error { written = true; return rename(from, to) }
			if err := kind.set(t.Context(), "new"); err != nil || !written {
				t.Fatal("repeating the request did not store it", err)
			}
			// A removal acts at once, but the record is listed while a restart
			// would bring it back.
			*kind.rename = func(string, string) error { return failure }
			_, err = kind.remove("new")
			outcome("failed removal", err, model.EventStorageFailed, "unknown")
			if check("failed removal"); kind.live("new") {
				t.Fatal("removed record is in effect")
			}
			*kind.rename = rename
			// The removal is there, but may not be durable.
			*kind.sync = func(string) error { return failure }
			_, err = kind.remove("new")
			if outcome("failed sync of a removal", err, model.EventStorageFailed, "unknown"); !strings.Contains(err.Error(), "in effect and stored") {
				t.Fatal(err)
			}
			want = []string{"kept", "late"}
			check("failed sync of a removal")
			*kind.sync = sync
			for _, existed := range []bool{false, false} {
				if removed, err := kind.remove("new"); err != nil || removed != existed {
					t.Fatal(removed, err)
				}
				check("repeated removal")
			}
		})
	}
}

// grantNode is a node that only has instruction grants.
func grantNode(t *testing.T) (n *Node, grant func() (context.Context, *delegationState), revoke func(*delegationState)) {
	n = &Node{Identity: &identity.Identity{ID: "self"}, delegations: map[string]*delegationState{}, publications: map[string]*delegationPublication{}, delegationWake: make(chan struct{}, 1)}
	grant = func() (context.Context, *delegationState) {
		ctx, cancel := context.WithCancel(t.Context())
		s := &delegationState{grant: model.Delegation{ID: identity.NewID(), Owner: "owner"}, ctx: ctx, cancel: cancel, lastActivity: time.Now()}
		if err := n.addDelegation(s); err != nil {
			t.Fatal(err)
		}
		return context.WithValue(ctx, authorityContextKey{}, authority{owner: "owner", grant: s}), s
	}
	owner := context.WithValue(t.Context(), authorityContextKey{}, authority{owner: "owner"})
	revoke = func(s *delegationState) {
		if _, err := n.delegationMethod(owner, "client", "access.revoke", model.JSON(map[string]string{"id": s.grant.ID})); err != nil {
			t.Error(err)
		}
	}
	return n, grant, revoke
}

// Nothing is published under a grant once its revocation has returned or it has
// expired, whether or not anything noticed yet. What was published before stays.
func TestStandingRecordPublicationGuard(t *testing.T) {
	t.Parallel()
	for name, kind := range standingKinds(t) {
		t.Run(name, func(t *testing.T) {
			n, grant, revoke := grantNode(t)
			rename, published := *kind.rename, 0
			*kind.rename = func(from, to string) error { published++; return rename(from, to) }
			refused := func(when string, err error) {
				t.Helper()
				var rpc *model.RPCError
				if !errors.As(err, &rpc) || rpc.Code != model.EventNotAuthorized || rpc.Outcome != model.OutcomeNotAccepted {
					t.Fatal(when, err)
				}
				if published != 0 || len(kind.listed()) != 0 || len(kind.reopened()) != 0 {
					t.Fatal(when, "published", kind.listed())
				}
			}
			ctx, s := grant()
			s.expiresAt = time.Now().Add(-time.Second)
			refused("expired grant that was not swept", kind.set(ctx, "new"))
			ctx, s = grant()
			s.lastActivity = time.Now().Add(-2 * delegationIdleTimeout)
			refused("idle grant that was not swept", kind.set(ctx, "new"))
			// Whatever ends the authority of a request while it waits for another
			// publication of its grant counts, even if nothing cancelled the request.
			ctx, s = grant()
			waiting := func(ctx context.Context, meanwhile func()) error {
				end, err := beginPublication(ctx)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- kind.set(ctx, "new") }()
				select {
				case err := <-done:
					t.Fatal("publications of one grant overlap", err)
				case <-time.After(50 * time.Millisecond):
				}
				meanwhile()
				end()
				return <-done
			}
			cancelled, cancel := context.WithCancel(ctx)
			if err := waiting(cancelled, cancel); rpcCode(err) != "cancelled" || published != 0 || len(kind.reopened()) != 0 {
				t.Fatal("cancelled while waiting", err)
			}
			refused("revoked while waiting", waiting(context.WithoutCancel(ctx), func() {
				go revoke(s)
				<-s.ctx.Done()
			}))
			ctx, s = grant()
			refused("expired while waiting", waiting(ctx, func() {
				n.delegationMu.Lock()
				s.expiresAt = time.Now()
				n.delegationMu.Unlock()
			}))
			// A revocation that comes later waits until the record is in effect, and
			// not until it is durable: nothing appears after it has returned.
			ctx, s = grant()
			revoked := make(chan struct{})
			*kind.rename = func(from, to string) error {
				// Repeating a revocation, or revoking what has expired, waits as well.
				go func() { revoke(s); revoke(s); close(revoked) }()
				select {
				case <-revoked:
					t.Error("revocation returned before the rename")
				case <-time.After(50 * time.Millisecond):
				}
				return rename(from, to)
			}
			sync := *kind.sync
			*kind.sync = func(dir string) error {
				select {
				case <-revoked:
				case <-time.After(10 * time.Second):
					t.Error("revocation waits for the directory")
				}
				if !kind.live("new") || !slices.Equal(kind.listed(), []string{"new"}) {
					t.Error("the record appears after the revocation returned")
				}
				return errors.Join(sync(dir), errors.New("not durable"))
			}
			if err := kind.set(ctx, "new"); rpcCode(err) != model.EventStorageFailed || !strings.Contains(err.Error(), "it is in effect") || len(n.delegations) != 0 {
				t.Fatal("record of a committed request", err)
			}
			*kind.rename, *kind.sync = rename, sync
			// Withdrawing under a grant that has ended changes nothing.
			ctx, s = grant()
			revoke(s)
			for what, withdraw := range map[string]func(context.Context, string) error{"removal": kind.removeAs, "pause": kind.pauseAs} {
				if withdraw == nil {
					continue
				}
				if err := withdraw(context.WithoutCancel(ctx), "new"); rpcCode(err) != model.EventNotAuthorized || !kind.live("new") {
					t.Fatal(what, "without authority", err)
				}
			}
		})
	}
}

// A slow rename under one grant does not hold up any other.
func TestPublicationsOfGrantsAreIndependent(t *testing.T) {
	t.Parallel()
	n, grant, revoke := grantNode(t)
	kinds := standingKinds(t)
	slow, quick := kinds["share"], kinds["subscription"]
	rename := *slow.rename
	entered, release := make(chan struct{}), make(chan struct{})
	*slow.rename = func(from, to string) error { close(entered); <-release; return rename(from, to) }
	ctx, s := grant()
	done := make(chan error, 1)
	go func() { done <- slow.set(ctx, "new") }()
	<-entered
	others := make(chan struct{})
	go func() {
		defer close(others)
		_, revoked := grant()
		revoke(revoked)
		_, expired := grant()
		n.delegationMu.Lock()
		expired.expiresAt = time.Now()
		n.delegationMu.Unlock()
		n.expireDelegations(time.Now())
		admitted, _ := grant()
		if err := quick.set(admitted, "new"); err != nil || revoked.ctx.Err() == nil || expired.ctx.Err() == nil || authorityEnded(admitted) != nil {
			t.Error("other grants", err)
		}
	}()
	select {
	case <-others:
	case <-time.After(10 * time.Second):
		t.Error("a rename under one grant holds up others")
	}
	// Someone who does not want to wait for it learns that it is not over.
	owner, cancel := context.WithCancel(context.WithValue(t.Context(), authorityContextKey{}, authority{owner: "owner"}))
	cancel()
	var rpc *model.RPCError
	if _, err := n.delegationMethod(owner, "client", "access.revoke", model.JSON(map[string]string{"id": s.grant.ID})); !errors.As(err, &rpc) || rpc.Outcome != "unknown" || s.ctx.Err() == nil {
		t.Error("revocation that did not wait", err)
	}
	close(release)
	if err := <-done; err != nil || len(n.publications) != 0 {
		t.Error(err, len(n.publications))
	}
}

// A withdrawal that comes first decides what the record is, also if a failed sync
// leaves open what a crash brings back. The error says what it is.
func TestStandingRecordFencedWriteReportsState(t *testing.T) {
	t.Parallel()
	failure := errors.New("not durable")
	for name, kind := range standingKinds(t) {
		for _, paused := range []bool{false, true} {
			id, code, want := "removed", "event_"+name+"_not_found", "removed since and is not in effect"
			if name == "share" {
				code, want = model.EventStorageFailed, "not in effect, because the record was removed"
			}
			withdraw := func() error { _, err := kind.remove(id); return err }
			if paused {
				if kind.pause == nil {
					continue
				}
				id, code, want = "paused", model.EventSuperseded, "paused since"
				withdraw = func() error { return kind.pause(id) }
			}
			rename, sync := *kind.rename, *kind.sync
			entered, release := make(chan struct{}), make(chan struct{})
			*kind.rename = func(from, to string) error { close(entered); <-release; return rename(from, to) }
			*kind.sync = func(string) error { *kind.rename, *kind.sync = rename, sync; return failure }
			set, withdrawn := make(chan error, 1), make(chan error, 1)
			go func() { set <- kind.set(t.Context(), id) }()
			<-entered
			go func() { withdrawn <- withdraw() }()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			eventually(t, ctx, func() bool { return kind.halting(id) })
			close(release)
			err := <-set
			var rpc *model.RPCError
			if !errors.As(err, &rpc) || rpc.Code != code || rpc.Outcome != "unknown" || !errors.Is(err, failure) || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "it is in effect") {
				t.Error(name, id, err)
			}
			if err := <-withdrawn; err != nil || slices.Contains(kind.reopened(), id) != paused {
				t.Error(name, id, err)
			}
		}
	}
}

// When the file cannot be read back after a failed write, it is not known what a
// restart finds. A new definition has no effect then and a withdrawal has.
func TestStandingRecordUnknownOutcome(t *testing.T) {
	t.Parallel()
	for name, kind := range standingKinds(t) {
		t.Run(name, func(t *testing.T) {
			if err := kind.set(t.Context(), "old"); err != nil {
				t.Fatal(err)
			}
			rename, failure := *kind.rename, errors.New("broken")
			unknown := func(when string, err error) {
				t.Helper()
				var rpc *model.RPCError
				if !errors.As(err, &rpc) || rpc.Code != model.EventStorageFailed || rpc.Outcome != "unknown" || !errors.Is(err, failure) || !strings.Contains(err.Error(), "not known whether") {
					t.Fatal(when, err)
				}
			}
			*kind.rename = func(_, to string) error { return errors.Join(failure, os.RemoveAll(to), os.Mkdir(to, 0700)) }
			unknown("new definition", kind.set(t.Context(), "new"))
			if kind.live("new") || !kind.live("old") {
				t.Fatal("effect of an uncertain write")
			}
			_, err := kind.remove("old")
			unknown("removal", err)
			if kind.live("old") || !slices.Equal(kind.listed(), []string{"old"}) {
				t.Fatal("uncertain removal", kind.listed())
			}
			unknown("another definition", kind.set(t.Context(), "new"))
			if kind.live("old") || kind.live("new") {
				t.Fatal("an uncertain write undid a removal")
			}
			*kind.rename = rename
			if err := os.Remove(kind.path); err != nil {
				t.Fatal(err)
			}
			if removed, err := kind.remove("old"); err != nil || !removed || len(kind.listed()) != 0 || len(kind.reopened()) != 0 {
				t.Fatal("repeated removal", removed, err)
			}
			if err := kind.set(t.Context(), "new"); err != nil || !kind.live("new") {
				t.Fatal("repeated request", err)
			}
		})
	}
}

// A definition that is withdrawn while it is being written never has an effect,
// not even before the withdrawal is stored.
func TestStandingRecordWithdrawalFence(t *testing.T) {
	t.Parallel()
	for name, kind := range standingKinds(t) {
		if kind.halting == nil {
			continue
		}
		for _, existed := range []bool{false, true} {
			t.Run(fmt.Sprint(name, existed), func(t *testing.T) {
				id := fmt.Sprint("id", existed)
				if existed {
					if err := kind.set(t.Context(), id); err != nil {
						t.Fatal(err)
					}
				}
				rename := *kind.rename
				defer func() { *kind.rename = rename }()
				entered, release := make(chan struct{}), make(chan struct{})
				*kind.rename = func(from, to string) error { entered <- struct{}{}; <-release; return rename(from, to) }
				set, removed := make(chan error, 1), make(chan error, 1)
				go func() { set <- kind.set(t.Context(), id) }()
				<-entered
				go func() { _, err := kind.remove(id); removed <- err }()
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				eventually(t, ctx, func() bool { return kind.halting(id) })
				stop, observed := make(chan struct{}), make(chan bool, 1)
				go func() {
					seen := false
					for {
						select {
						case <-stop:
							observed <- seen
							return
						default:
							seen = seen || kind.live(id)
						}
					}
				}()
				release <- struct{}{}
				if err := <-set; rpcCode(err) != map[string]string{"subscription": "event_subscription_not_found", "monitor": "event_monitor_not_found"}[name] {
					t.Fatal(err)
				}
				<-entered // The removal is not stored yet.
				if kind.live(id) {
					t.Error("withdrawn definition is in effect")
				}
				release <- struct{}{}
				if err := <-removed; err != nil {
					t.Fatal(err)
				}
				close(stop)
				if <-observed {
					t.Error("withdrawn definition was briefly in effect")
				}
				if slices.Contains(kind.listed(), id) || slices.Contains(kind.reopened(), id) {
					t.Error("removed definition is left")
				}
			})
		}
	}
}

// Removal does not wait for a write in progress, and what that write publishes
// is removed as well.
func TestStandingRecordRemovalDuringWrite(t *testing.T) {
	t.Parallel()
	for name, kind := range standingKinds(t) {
		t.Run(name, func(t *testing.T) {
			for _, id := range []string{"a", "b"} {
				if err := kind.set(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			}
			rename := *kind.rename
			entered, release := make(chan struct{}, 4), make(chan struct{})
			*kind.rename = func(from, to string) error { entered <- struct{}{}; <-release; return rename(from, to) }
			set, removed := make(chan error, 1), make(chan error, 1)
			go func() { set <- kind.set(t.Context(), "new") }()
			<-entered
			go func() { _, err := kind.remove("a"); removed <- err }()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			eventually(t, ctx, func() bool { return !kind.live("a") })
			close(release)
			if err := errors.Join(<-set, <-removed); err != nil {
				t.Fatal(err)
			}
			if got := kind.reopened(); !slices.Equal(got, []string{"b", "new"}) || !slices.Equal(kind.listed(), got) {
				t.Fatal(got, kind.listed())
			}
			if rest, err := filepath.Glob(filepath.Join(kind.dir, store.TempPrefix+"*")); err != nil || len(rest) != 0 {
				t.Fatal(rest, err)
			}
		})
	}
}

// Whoever wrote the current definition answers for it, even if it says the same
// as before. After a writer who proved no principal nobody does, and what the
// gateway allowed for the earlier one is not used any more.
func TestStandingRecordPrincipalFollowsWriter(t *testing.T) {
	t.Parallel()
	n := localNode(t, nil)
	t.Cleanup(n.eventMonitors.close)
	vault := &fakeFleetVault{key: "key", owner: "account", enforced: true, allowances: [][]string{{n.Identity.ID, "reader"}}}
	vault.install(n)
	proven, outage := &standingPrincipal{KeyID: "key", OwnerID: "account"}, errors.New("gateway unreachable")
	dir := filepath.Dir(n.eventSubs.path)
	for name, kind := range map[string]struct {
		set    func(owner string, principal *standingPrincipal) error
		stored func() *standingPrincipal
		admit  func() error
		grace  bool // While the gateway does not answer.
		local  bool // The local API needs no principal.
	}{
		"share": {
			set: func(owner string, principal *standingPrincipal) error {
				_, err := n.eventShares.set(t.Context(), owner, principal, model.EventShare{ID: "owner", Types: []string{"a"}, Fleet: true})
				return err
			},
			stored: func() *standingPrincipal { return openEventShares(n.eventShares.path).shares["owner"].Principal },
			admit:  func() error { _, err := n.sharedEventAccess(t.Context(), "reader"); return err },
		},
		"subscription": {
			set: func(owner string, principal *standingPrincipal) error {
				_, err := n.eventSubs.set(t.Context(), owner, principal, eventSub("r"))
				return err
			},
			stored: func() *standingPrincipal { return openEventSubscriptions(dir, n.Identity.ID).records["r"].Principal },
			admit: func() error {
				rec := n.eventSubs.records["r"]
				_, err := n.standingAdmission(t.Context(), standingRule{rec.Owner, rec.Principal, rec.version, rec.admission, nil, &rec.lock}, nil, "reader")
				return err
			},
			grace: true, local: true,
		},
		"monitor": {
			set: func(owner string, principal *standingPrincipal) error {
				_, err := n.eventMonitors.set(t.Context(), owner, principal, eventMonitorFor("r"))
				return err
			},
			stored: func() *standingPrincipal { return openEventMonitors(dir, n.Identity.ID).records["r"].Principal },
			admit: func() error {
				rec := n.eventMonitors.records["r"]
				_, err := n.standingAdmission(t.Context(), standingRule{rec.Owner, rec.Principal, rec.version, t.Context(), nil, &rec.lock}, nil)
				return err
			},
			grace: true, local: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			write := func(principal *standingPrincipal) {
				t.Helper()
				if err := kind.set("owner", principal); err != nil {
					t.Fatal(err)
				}
				if got := kind.stored(); (got == nil) != (principal == nil) || got != nil && *got != *principal {
					t.Fatal("stored principal", got, "of writer", principal)
				}
			}
			admitted := func(when, code string, fail error) {
				t.Helper()
				vault.set(func(v *fakeFleetVault) { v.fail = fail })
				defer vault.set(func(v *fakeFleetVault) { v.fail = nil })
				if err := kind.admit(); rpcCode(err) != code || (err == nil) != (code == "") {
					t.Fatal(when, err)
				}
			}
			write(proven)
			admitted("proven", "", nil)
			if kind.grace {
				admitted("proven, without an answer", "", outage)
			}
			write(nil)
			admitted("repeated without a principal, without an answer", model.FleetVaultUnavailable, outage)
			admitted("repeated without a principal", model.FleetVaultDenied, nil)
			write(&standingPrincipal{KeyID: "other", OwnerID: "account"})
			admitted("repeated with another key", model.FleetVaultDenied, nil)
			write(proven)
			admitted("proven again", "", nil)
			if !kind.local {
				return
			}
			_, removeSub := n.eventSubs.remove(t.Context(), model.EventUnsubscribeRequest{ID: "r"})
			_, removeMonitor := n.eventMonitors.remove(t.Context(), "r")
			if err := errors.Join(removeSub, removeMonitor, kind.set(n.Identity.ID, nil)); err != nil {
				t.Fatal(err)
			}
			admitted("local API", "", nil)
		})
	}
}

func TestEventShareRevisions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "shares.json")
	if err := store.Bytes(path, []byte(`[{"id":"old","owner":"owner","types":["a"],"fleet":true,"created":"2026-01-02T03:04:05Z"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	s := openEventShares(path)
	old := s.list()[0]
	if old.Revision == "" || openEventShares(path).list()[0].Revision != old.Revision {
		t.Fatal("older share has no lasting revision", old)
	}
	set := func(id, required string, types ...string) (model.EventShare, error) {
		return s.set(ctx, "owner", nil, model.EventShare{ID: id, Types: types, Fleet: true, IfRevision: required, Revision: "chosen"})
	}
	remove := func(id, required string) (bool, error) {
		return s.remove(ctx, model.EventUnshareRequest{ID: id, IfRevision: required})
	}
	conflict := func(err error) {
		t.Helper()
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != model.EventShareConflict || rpc.Outcome != model.OutcomeNotAccepted {
			t.Fatal(err)
		}
	}
	first, err := set("s", model.EventShareAbsent, "a")
	if err != nil || first.IfRevision != "" || first.Revision == "" || first.Revision == "chosen" {
		t.Fatal(first, err)
	}
	// A condition on what someone else wrote again since does not hold, even if
	// the share still says the same.
	again, err := set("s", "", "a")
	if err != nil || again.Revision == first.Revision || !again.Created.Equal(first.Created) {
		t.Fatal("identical write kept its revision", again, err)
	}
	_, err = remove("s", first.Revision)
	conflict(err)
	if !model.EventPatternsMatch(s.access("reader").types, "a") {
		t.Fatal("refused removal took effect")
	}
	first = again
	_, err = set("s", model.EventShareAbsent, "a")
	conflict(err)
	second, err := set("s", "", "a", "b")
	if err != nil || second.Revision == first.Revision || !second.Created.Equal(first.Created) {
		t.Fatal(second, err)
	}
	_, err = set("s", first.Revision, "c")
	conflict(err)
	_, err = remove("s", first.Revision)
	conflict(err)
	_, err = set("gone", second.Revision, "c")
	conflict(err)
	if removed, err := remove("gone", first.Revision); err != nil || removed {
		t.Fatal(removed, err)
	}
	if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), "ifRevision") || !strings.Contains(string(data), second.Revision) {
		t.Fatal(string(data), err)
	}
	// A conditional removal is decided by a replacement that is being written,
	// and does not interrupt readers when it is refused.
	rename := s.rename
	entered, release := make(chan struct{}), make(chan struct{})
	s.rename = func(from, to string) error { entered <- struct{}{}; <-release; return rename(from, to) }
	replaced, removal := make(chan error, 1), make(chan error, 1)
	go func() { _, err := set("s", second.Revision, "c"); replaced <- err }()
	<-entered
	go func() { _, err := remove("s", second.Revision); removal <- err }()
	time.Sleep(50 * time.Millisecond)
	if !model.EventPatternsMatch(s.access("reader").types, "b") {
		t.Fatal("undecided removal took effect")
	}
	close(release)
	if err := <-replaced; err != nil {
		t.Fatal(err)
	}
	conflict(<-removal)
	s.rename = rename
	third := s.list()[1]
	if removed, err := s.remove(ctx, model.EventUnshareRequest{ID: "s", IfRevision: third.Revision}); err != nil || !removed || len(s.list()) != 1 {
		t.Fatal(removed, err)
	}
}

// Every refusal before anything is stored says so, with a code.
func TestEventRefusalsAreTyped(t *testing.T) {
	t.Parallel()
	client, worker, limited := cluster(t, true, func(i int, cfg *Config) {
		if i == 1 {
			cfg.Allow = map[string][]string{"source": {"*"}, "consumer": {"events.*", "monitors.*"}}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	past := `"expires":"2020-01-01T00:00:00Z"`
	source := `"source":"` + client.Identity.ID + `"`
	for _, tc := range []struct{ method, params, code string }{
		{model.EventsEmit, `{"type":"A"}`, model.EventInvalid},
		{model.EventsRead, `{"limit":0.5}`, model.EventInvalid},
		{model.EventsShare, `{"types":["a"],"fleet":true,` + past + `}`, model.EventInvalid},
		{model.EventsShare, `{"types":["a"],"fleet":true,"expires":"9999-12-31T23:59:59-01:00"}`, model.EventInvalid},
		{model.EventsShares, `{"x":1}`, model.EventInvalid},
		{model.EventsUnshare, `{"id":""}`, model.EventInvalid},
		{model.EventsSubscribe, `{` + source + `,"types":["a"],"action":{"capability":"exec.run","args":{"command":"x"}},` + past + `}`, model.EventInvalid},
		{model.EventsSubscribe, `{` + source + `,"types":["a"],"action":{"capability":"network.wake","args":{"target":"x"}}}`, model.EventInvalid},
		{model.EventsSubscribe, `{` + source + `,"types":["a"],"action":{"capability":"exec.run","args":{"command":"x","stdin":"y"}}}`, model.EventInvalid},
		{model.EventsSubscribe, `{` + source + `,"types":["a"],"action":{"capability":"no.such"}}`, model.EventCapabilityUnknown},
		{model.EventsUnsubscribe, `{}`, model.EventInvalid},
		{model.EventsPause, `{"id":"x"}`, model.EventInvalid},
		{model.EventsPause, `{"id":"x","disabled":true}`, "event_subscription_not_found"},
		{model.MonitorsSet, `{"type":"a","probe":{"capability":"exec.run","args":{"command":"x"}},` + past + `}`, model.EventInvalid},
		{model.MonitorsSet, `{"type":"a","probe":{"capability":"network.wake"}}`, model.EventInvalid},
		{model.MonitorsSet, `{"type":"a","probe":{"capability":"exec.run","args":{"command":"x","env":{"A=B":"c"}}}}`, model.EventInvalid},
		{model.MonitorsList, `{"x":1}`, model.EventInvalid},
		{model.MonitorsRemove, `{}`, model.EventInvalid},
		{model.MonitorsPause, `{"id":"x","disabled":true}`, "event_monitor_not_found"},
	} {
		err := testCall(t, client, ctx, "worker", tc.method, json.RawMessage(tc.params), nil)
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != tc.code || rpc.Outcome != model.OutcomeNotAccepted {
			t.Errorf("%s %s: %v", tc.method, tc.params, err)
		}
	}
	denied := func(when string, err error, message string) {
		t.Helper()
		var rpc *model.RPCError
		if !errors.As(err, &rpc) || rpc.Code != model.EventNotAuthorized || rpc.Outcome != model.OutcomeNotAccepted || !strings.Contains(rpc.Message, message) {
			t.Error(when, err)
		}
	}
	denied("action", testCall(t, limited, ctx, "worker", model.EventsSubscribe, json.RawMessage(`{`+source+`,"types":["a"],"action":{"capability":"exec.run","args":{"command":"x"}}}`), nil), "caller is not authorized for exec.run")
	denied("probe", testCall(t, limited, ctx, "worker", model.MonitorsSet, json.RawMessage(`{"type":"a","probe":{"capability":"exec.run","args":{"command":"x"}}}`), nil), "caller is not authorized for exec.run")
	denied("worker", client.Call(ctx, "worker", model.EventsSubscribe, map[string]any{}, nil), workerRefusal)
	// Other methods keep their errors.
	err := testCall(t, limited, ctx, "worker", "exec.run", map[string]any{"command": "x"}, nil)
	var rpc *model.RPCError
	if !errors.As(err, &rpc) || rpc.Code != "operation_failed" || rpc.Outcome != "unknown" {
		t.Error("denial of another method changed", err)
	}
	worker.work.SetDisabled(true)
	err = testCall(t, client, ctx, "worker", model.EventsEmit, map[string]any{"type": "a"}, nil)
	if !errors.As(err, &rpc) || rpc.Code != model.EventNotAdmitted || rpc.Outcome != model.OutcomeNotAccepted {
		t.Error("disabled node", err)
	}
	worker.work.SetDisabled(false)
	// Permission to pause a rule does not disclose it.
	call(t, client, "worker", model.EventsSubscribe, json.RawMessage(`{"id":"s",`+source+`,"types":["a"],"action":{"capability":"exec.run","args":{"command":"secret"}}}`), nil)
	call(t, client, "worker", model.MonitorsSet, json.RawMessage(`{"id":"s","type":"a","disabled":true,"probe":{"capability":"exec.run","args":{"command":"secret"}}}`), nil)
	for _, method := range []string{model.EventsPause, model.MonitorsPause} {
		for _, disabled := range []string{"true", "false"} {
			var result json.RawMessage
			call(t, client, "worker", method, json.RawMessage(`{"id":"s","disabled":`+disabled+`}`), &result)
			if string(result) != `{"id":"s","disabled":`+disabled+`}` {
				t.Error(method, string(result))
			}
		}
	}
}
