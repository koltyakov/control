package update

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/store"
)

type Repository struct {
	dir     string
	mu      sync.Mutex
	current *Deployment
	pins    map[string]int
}

func OpenRepository(dir string) (*Repository, error) {
	r := &Repository{dir: dir, pins: map[string]int{}}
	if err := store.Read(filepath.Join(dir, "deployment.json"), &r.current); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return r, nil
}

func (r *Repository) Blob(hash string) string { return filepath.Join(r.dir, "blobs", hash) }

func (r *Repository) Upload(reader io.Reader, asset Asset) error {
	if !ValidDigest(asset.SHA256) || asset.Size <= 0 || asset.Size > MaxBinarySize {
		return errors.New("invalid binary metadata")
	}
	release := r.Pin([]Asset{asset})
	defer release()
	return SaveBinary(reader, r.Blob(asset.SHA256), asset)
}

// Pin keeps assets available while a release is downloaded and published.
func (r *Repository) Pin(assets []Asset) func() {
	// Retain our own list: callers may reuse their manifest after Pin returns.
	assets = append([]Asset(nil), assets...)
	r.mu.Lock()
	for _, asset := range assets {
		r.pins[asset.SHA256]++
	}
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			for _, asset := range assets {
				r.pins[asset.SHA256]--
				if r.pins[asset.SHA256] == 0 {
					delete(r.pins, asset.SHA256)
				}
			}
		})
	}
}

// VerifyPinned hashes binaries without holding the repository mutex. The
// returned release function keeps cleanup from deleting them until their
// durable reference is published. Pins do not authorize unverified bytes.
func (r *Repository) VerifyPinned(assets []Asset) (func(), error) {
	for _, asset := range assets {
		if !ValidDigest(asset.SHA256) || asset.Size <= 0 || asset.Size > MaxBinarySize {
			return nil, errors.New("invalid binary metadata")
		}
	}
	release := r.Pin(assets)
	verified := map[Asset]bool{}
	for _, asset := range assets {
		if verified[asset] {
			continue
		}
		if err := Verify(r.Blob(asset.SHA256), asset); err != nil {
			release()
			return nil, err
		}
		verified[asset] = true
	}
	return release, nil
}

func (r *Repository) Current() *Deployment {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshot()
}

func (r *Repository) snapshot() *Deployment {
	if r.current == nil {
		return nil
	}
	copy := *r.current
	copy.Manifest.Assets = append([]Asset(nil), copy.Manifest.Assets...)
	copy.Participants = append([]string(nil), copy.Participants...)
	copy.Deferred = append([]string(nil), copy.Deferred...)
	copy.InFlight = append([]string(nil), copy.InFlight...)
	copy.OfflineSince = maps.Clone(copy.OfflineSince)
	copy.RecoveryPending = maps.Clone(copy.RecoveryPending)
	copy.Commits = maps.Clone(copy.Commits)
	copy.WentBack = maps.Clone(copy.WentBack)
	return &copy
}

// PublicationBlocked distinguishes live rollout constraints from failed
// release downloads. The constraint may disappear before the next poll.
type PublicationBlocked string

func (e PublicationBlocked) Error() string { return string(e) }

// PublicationBlocker is shared with administrative status. It applies to a
// different selection; publishing the same version is still idempotent.
func (d *Deployment) PublicationBlocker() string {
	switch {
	case d == nil:
		return ""
	case len(d.InFlight) != 0:
		return "unresolved node update commits: " + strings.Join(d.InFlight, ", ") + "; inspect control update status before publishing"
	case d.GatewayState == "switching":
		return "gateway update switch is in progress; wait for gateway readiness before publishing"
	case d.Contract == 0 && d.Phase == "installing":
		return "legacy update is installing; wait for it to complete"
	}
	return ""
}

func (r *Repository) Publish(manifest Manifest, source string) (*Deployment, error) {
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	release, err := r.VerifyPinned(manifest.Assets)
	if err != nil {
		return nil, err
	}
	defer release()
	r.mu.Lock()
	defer r.mu.Unlock()
	id := manifest.ID()
	if r.current != nil && (r.current.ID == id || r.current.Manifest.Version == manifest.Version) {
		return r.snapshot(), nil
	}
	if reason := r.current.PublicationBlocker(); reason != "" {
		return nil, PublicationBlocked(reason)
	}
	d := &Deployment{ID: id, Manifest: manifest, Source: source, Phase: "staging", Contract: 3, UpdatedAt: time.Now().UTC()}
	if r.current != nil {
		d.ReleaseFloor = r.current.Floor()
		d.RecoveryPending = r.current.RecoveryPending
	}
	if _, ok := ParseReleaseVersion(manifest.Version); ok && d.GitHubSource() && CompareReleaseVersions(manifest.Version, d.ReleaseFloor) > 0 {
		d.ReleaseFloor = manifest.Version
	}
	if err := store.Write(filepath.Join(r.dir, "deployment.json"), d); err != nil {
		return nil, err
	}
	r.current = d
	return r.snapshot(), nil
}

func (r *Repository) SetPhase(id, phase string, cause error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil || r.current.ID != id {
		return errors.New("update superseded")
	}
	copy := *r.current
	copy.Phase, copy.Error, copy.UpdatedAt = phase, ShortError(cause), time.Now().UTC()
	if err := store.Write(filepath.Join(r.dir, "deployment.json"), &copy); err != nil {
		return err
	}
	r.current = &copy
	return nil
}

func (r *Repository) BeginInstall(id string, participants []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil || r.current.ID != id {
		return errors.New("update superseded")
	}
	copy := *r.current
	// Legacy callers retain their conservative publication barrier.
	copy.Contract = 0
	copy.Phase, copy.Error, copy.UpdatedAt = "installing", "", time.Now().UTC()
	copy.Participants = append([]string(nil), participants...)
	// Keep deferred identities visible until they acknowledge the selected build.
	for _, deferred := range copy.Deferred {
		found := false
		for _, participant := range copy.Participants {
			found = found || participant == deferred
		}
		if !found {
			copy.Participants = append(copy.Participants, deferred)
		}
	}
	if err := store.Write(filepath.Join(r.dir, "deployment.json"), &copy); err != nil {
		return err
	}
	r.current = &copy
	return nil
}

// NodeInstall durably records commit intent, or clears it only after a fresh
// applied/resumed, exact-software/startup-blocked/resumed, or explicit failed/
// resumed acknowledgement. Moving an offline intent to recovery is separate.
func (r *Repository) NodeInstall(id, node string, pending bool) error {
	return r.nodeInstall(id, node, pending, "")
}

// NodeCommit is NodeInstall for a commit to a node's current process.
func (r *Repository) NodeCommit(id, node, instance string) error {
	return r.nodeInstall(id, node, true, instance)
}

func (r *Repository) nodeInstall(id, node string, pending bool, instance string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil || r.current.ID != id {
		return errors.New("update superseded")
	}
	copy := *r.current
	copy.InFlight = slices.Clone(copy.InFlight)
	copy.Participants = slices.Clone(copy.Participants)
	if copy.Commits = maps.Clone(copy.Commits); copy.Commits == nil {
		copy.Commits = map[string]Commit{}
	}
	if pending {
		if _, waiting := copy.RecoveryPending[node]; waiting {
			return fmt.Errorf("node %s has an interrupted update awaiting recovery", node)
		}
		if slices.Contains(copy.InFlight, node) {
			return nil
		}
		copy.InFlight = append(copy.InFlight, node)
		copy.Commits[node] = Commit{At: time.Now().UTC(), Instance: instance}
		if !slices.Contains(copy.Participants, node) {
			copy.Participants = append(copy.Participants, node)
		}
	} else {
		copy.InFlight = slices.DeleteFunc(copy.InFlight, func(n string) bool { return n == node })
		copy.OfflineSince = maps.Clone(copy.OfflineSince)
		delete(copy.OfflineSince, node)
		delete(copy.Commits, node)
	}
	if err := store.Write(filepath.Join(r.dir, "deployment.json"), &copy); err != nil {
		return err
	}
	r.current = &copy
	return nil
}

// NodeWentBack clears a commit after which the node returned to its previous
// version, and keeps that this happened. A status is lost with its connection.
func (r *Repository) NodeWentBack(id, node string, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil || r.current.ID != id {
		return errors.New("update superseded")
	}
	next := *r.current
	next.InFlight = slices.DeleteFunc(slices.Clone(next.InFlight), func(n string) bool { return n == node })
	next.OfflineSince, next.Commits = maps.Clone(next.OfflineSince), maps.Clone(next.Commits)
	delete(next.OfflineSince, node)
	delete(next.Commits, node)
	if next.RecoveryPending[node].DeploymentID == id {
		next.RecoveryPending = maps.Clone(next.RecoveryPending)
		delete(next.RecoveryPending, node)
	}
	if next.WentBack = maps.Clone(next.WentBack); next.WentBack == nil {
		next.WentBack = map[string]time.Time{}
	}
	next.WentBack[node] = at.UTC()
	if err := store.Write(filepath.Join(r.dir, "deployment.json"), &next); err != nil {
		return err
	}
	r.current = &next
	return nil
}

// SaveRecovery atomically persists the coordinator's offline clocks and
// outstanding recoveries. A commit leaves InFlight only in the same write as
// its recovery record. The caller serializes reconciliation with publication.
func (r *Repository) SaveRecovery(id string, offline map[string]time.Time, pending map[string]Recovery) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil || r.current.ID != id {
		return errors.New("update superseded")
	}
	next := *r.current
	next.Contract = 3
	next.OfflineSince = maps.Clone(offline)
	next.RecoveryPending = maps.Clone(pending)
	next.InFlight = slices.DeleteFunc(slices.Clone(next.InFlight), func(node string) bool {
		_, recovering := pending[node]
		return recovering
	})
	next.Commits = maps.Clone(next.Commits)
	maps.DeleteFunc(next.Commits, func(node string, _ Commit) bool {
		return pending[node].DeploymentID != id && !slices.Contains(next.InFlight, node)
	})
	if err := store.Write(filepath.Join(r.dir, "deployment.json"), &next); err != nil {
		return err
	}
	r.current = &next
	return nil
}

func (r *Repository) SetGatewayState(id, state string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil || r.current.ID != id {
		return errors.New("update superseded")
	}
	if r.current.GatewayState == state {
		return nil
	}
	copy := *r.current
	copy.GatewayState = state
	if err := store.Write(filepath.Join(r.dir, "deployment.json"), &copy); err != nil {
		return err
	}
	r.current = &copy
	return nil
}

// SetDeferred records unavailable participants without claiming their updates
// succeeded. The selected manifest remains available when they reconnect.
func (r *Repository) SetDeferred(id string, deferred []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil || r.current.ID != id {
		return errors.New("update superseded")
	}
	copy := *r.current
	copy.Deferred = append([]string(nil), deferred...)
	// Deferral is observation, not a new installation or renewed grace period.
	if err := store.Write(filepath.Join(r.dir, "deployment.json"), &copy); err != nil {
		return err
	}
	r.current = &copy
	return nil
}
