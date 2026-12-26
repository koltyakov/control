package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

// maxEventSharesBytes is well above 64 records with every field at its limit.
const maxEventSharesBytes = 1 << 20

// storedEventShare is one record of the shares file. A fleet lock has to allow
// its principal to bring this node and a reader together. Without one, as for a
// share from the local API, it grants nothing while the fleet is locked.
type storedEventShare struct {
	model.EventShare
	Principal *standingPrincipal `json:"principal,omitempty"`
}

// eventShares holds the standing read permissions for this node's events.
type eventShares struct {
	standingSet[storedEventShare]
	now func() time.Time

	// Protected by mu.
	shares  map[string]storedEventShare
	changed chan struct{} // Closed and replaced on every change.
}

// openEventShares never fails. Permissions that cannot be read are moved aside
// and grant nothing until an owner creates them again.
func openEventShares(path string) *eventShares {
	s := &eventShares{now: time.Now, shares: map[string]storedEventShare{}, changed: make(chan struct{})}
	s.standingSet = newStandingSet(path, maxEventSharesBytes, eventRefused("event_share_limit", "this node's event shares are too large together; remove one first"), shareID, s.sharesLocked)
	shares, err := readEventShares(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("event shares are unreadable; other workers cannot read events until they are shared again", "path", path, "error", err)
			if err := store.MoveAside(path); err != nil {
				slog.Warn("move unreadable event shares aside", "path", path, "error", err)
			}
		}
		return s
	}
	s.shares = shares
	// Shares from before revisions existed get one to keep.
	for id, share := range shares {
		if share.Revision == "" {
			share.Revision = identity.NewID()
			shares[id] = share
			s.stored = 0
		}
	}
	if err := s.storeCurrent(); err != nil {
		slog.Warn("store event share revisions", "path", path, "error", err)
	}
	return s
}

func shareID(share storedEventShare) string { return share.ID }

func readEventShares(path string) (map[string]storedEventShare, error) {
	data, err := readBoundedFile(path, maxEventSharesBytes)
	if err != nil {
		return nil, err
	}
	var stored []storedEventShare
	if err := model.DecodeParams(data, &stored); err != nil {
		return nil, err
	}
	if len(data) == 0 || stored == nil || len(stored) > model.MaxEventShares {
		return nil, errors.New("missing or too many records")
	}
	shares := make(map[string]storedEventShare, len(stored))
	for _, share := range stored {
		if _, duplicate := shares[share.ID]; duplicate || share.Owner == "" || share.Created.IsZero() || share.IfRevision != "" || share.Revision != "" && !model.ValidEventID(share.Revision) || share.Validate() != nil {
			return nil, fmt.Errorf("invalid record %q", bounded(share.ID, 64))
		}
		shares[share.ID] = share
	}
	return shares, nil
}

// access returns the live shares that name a worker. Whether a fleet lock
// allows them is for sharedEventAccess to ask.
func (s *eventShares) access(reader string) eventAccess {
	return s.live(func(share storedEventShare) bool { return share.Covers(reader) })
}

// console returns the live shares for the fleet owner's browser.
func (s *eventShares) console() eventAccess {
	return s.live(func(share storedEventShare) bool { return share.Console })
}

// live returns the selected shares that have not expired and the union of their
// patterns, when the first of them expires, and a channel closed on the next
// change.
func (s *eventShares) live(selected func(storedEventShare) bool) eventAccess {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	access := eventAccess{changed: s.changed}
	for _, share := range s.shares {
		if share.Expired(now) || !selected(share) {
			continue
		}
		access.shares = append(access.shares, share)
		access.types = append(access.types, share.Types...)
		if share.Expires != nil && (access.expires.IsZero() || share.Expires.Before(access.expires)) {
			access.expires = *share.Expires
		}
	}
	access.types = sortedSet(access.types)
	return access
}

func (s *eventShares) list() []model.EventShare {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetExpiredLocked(now)
	stored := s.sharesLocked()
	for id, share := range s.removing {
		if _, replaced := s.shares[id]; !replaced {
			stored = append(stored, share)
		}
	}
	shares := make([]model.EventShare, 0, len(stored))
	for _, share := range sortedByID(stored, shareID) {
		shares = append(shares, share.EventShare)
	}
	return shares
}

// Caller holds mu.
func (s *eventShares) sharesLocked() []storedEventShare {
	return sortedByID(slices.Collect(maps.Values(s.shares)), shareID)
}

// forgetExpiredLocked needs no write: the file may keep expired shares until
// the next one, since they grant nothing. Caller holds mu.
func (s *eventShares) forgetExpiredLocked(now time.Time) {
	for _, shares := range []map[string]storedEventShare{s.shares, s.removing} {
		maps.DeleteFunc(shares, func(_ string, share storedEventShare) bool { return share.Expired(now) })
	}
}

// Caller holds mu.
func (s *eventShares) changedLocked() {
	s.revision++
	close(s.changed)
	s.changed = make(chan struct{})
}

// revisionHolds checks the ifRevision of a write against the record that a listing
// shows, if any.
func revisionHolds(required, revision string, shown bool) bool {
	switch required {
	case "":
		return true
	case model.EventShareAbsent:
		return !shown
	}
	return shown && revision == required
}

func eventShareConflict(id string) error {
	return eventRefused(model.EventShareConflict, fmt.Sprintf("event share %q is not in the state required by ifRevision; read it again", id))
}

// set creates or replaces a share. owner and principal come from the
// authenticated caller. Every write gets a revision of its own, even one that
// repeats the share: who wrote it relies on it from now on, so a condition on an
// earlier revision must not hold any more. Holding the writer makes the
// precondition and the write one step for every other change. The precondition is
// about what a listing shows, which is also a share whose removal is not stored.
func (s *eventShares) set(ctx context.Context, owner string, principal *standingPrincipal, share model.EventShare) (model.EventShare, error) {
	if share.ID == "" {
		share.ID = identity.NewID()
	}
	if err := share.Validate(); err != nil {
		return model.EventShare{}, err
	}
	required := share.IfRevision
	share.Owner, share.Revision, share.IfRevision = owner, identity.NewID(), ""
	share.Types, share.Readers = sortedSet(share.Types), sortedSet(share.Readers)
	if share.Expires != nil {
		expires := share.Expires.UTC()
		share.Expires = &expires
	}
	if err := s.lock(ctx); err != nil {
		return model.EventShare{}, err
	}
	defer s.unlock()
	share.Created = s.now().UTC().Round(0)
	if share.Expired(share.Created) {
		return model.EventShare{}, errors.New("event share expiry must be in the future")
	}
	s.mu.Lock()
	s.adopting.id = share.ID
	s.forgetExpiredLocked(share.Created)
	existing, exists := s.shares[share.ID]
	listed, shown := existing, exists
	if !exists {
		listed, shown = s.removing[share.ID]
	}
	count := len(s.shares)
	s.mu.Unlock()
	switch {
	case !revisionHolds(required, listed.Revision, shown):
		return model.EventShare{}, eventShareConflict(share.ID)
	case exists && existing.Owner != owner:
		return model.EventShare{}, eventRefused("event_share_owned", fmt.Sprintf("event share %q belongs to another orchestrator; remove it or use another ID", share.ID))
	case !exists && count >= model.MaxEventShares:
		return model.EventShare{}, eventRefused("event_share_limit", fmt.Sprintf("this node already has %d event shares; remove one first", model.MaxEventShares))
	}
	next := storedEventShare{EventShare: share, Principal: principal}
	if exists {
		next.Created = existing.Created
	}
	_, _, err := s.adoptAs(ctx, next, func(next storedEventShare) {
		s.shares[next.ID] = next
		s.changedLocked()
	}, nil)
	if err != nil {
		return model.EventShare{}, err
	}
	return next.EventShare, nil
}

// remove withdraws a share at once, without waiting for a write in progress.
// It then makes the removal durable even if the caller has gone: removal only
// reduces authority, and stopping halfway would restore it after a restart. A
// failed write is reported, and repeating the request writes again.
//
// With a precondition it first waits for the writer, as set does: what is being
// written decides whether the precondition holds.
func (s *eventShares) remove(ctx context.Context, q model.EventUnshareRequest) (bool, error) {
	if q.IfRevision != "" {
		if err := s.lock(ctx); err != nil {
			return false, err
		}
		defer s.unlock()
		if !s.unchanged(q.ID, q.IfRevision) {
			return false, eventShareConflict(q.ID)
		}
		removed := false
		if err := s.withdraw(ctx, func() { removed = s.withdrawLocked(q.ID) }); err != nil {
			return false, err
		}
		return removed, s.storeCurrent()
	}
	removed := false
	w, err := s.halt(ctx, q.ID, true, func() bool { removed = s.withdrawLocked(q.ID) || removed; return removed })
	if err != nil || w.absent || w.unstored != nil {
		return removed, cmp.Or(err, w.unstored)
	}
	defer s.unlock()
	return removed, s.storeCurrent()
}

// unchanged reports whether a share still has a revision. An absent share has
// nothing left to protect.
func (s *eventShares) unchanged(id, revision string) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forgetExpiredLocked(now)
	for _, shares := range []map[string]storedEventShare{s.shares, s.removing} {
		if share, ok := shares[id]; ok {
			return share.Revision == revision
		}
	}
	return true
}

// Caller holds mu.
func (s *eventShares) withdrawLocked(id string) bool {
	if share, ok := s.shares[id]; ok {
		delete(s.shares, id)
		s.changedLocked()
		if share.Expired(s.now()) {
			s.unsynced[id] = true
			return false
		}
		s.removing[id] = share
	}
	// Like a listing, this knows nothing of one that has expired since.
	pending, ok := s.removing[id]
	return ok && !pending.Expired(s.now())
}

func sortedSet(values []string) []string {
	values = slices.Clone(values)
	slices.Sort(values)
	return slices.Compact(values)
}
