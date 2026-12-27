package node

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

var digestID = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (n *Node) artifactPath(id string) string {
	return filepath.Join(n.Config.DataDir, "artifacts", id)
}

// storedArtifact is the local metadata record. Owners lists the task owners
// holding the content; an empty list is a shared record from an older version
// or one with more owners than are tracked.
type storedArtifact struct {
	model.Artifact
	Owners   []string `json:"owners,omitempty"`
	Deleting bool     `json:"deleting,omitempty"`
	// Held records the latest hold through import or pull deduplication.
	// Age-based retention counts from it, so re-exported or re-pulled
	// content is not expired just after it was handed out.
	Held time.Time `json:"held,omitempty"`
}

// retainedSince is the start of an artifact's retention period.
func (a storedArtifact) retainedSince() time.Time {
	if a.Held.After(a.Created) {
		return a.Held
	}
	return a.Created
}

const maxArtifactOwners = 256

func (n *Node) artifact(id string) (model.Artifact, error) {
	stored, err := n.storedArtifact(id)
	if err == nil && stored.Deleting {
		err = errors.New("artifact deletion is pending")
	}
	return stored.Artifact, err
}

func (n *Node) storedArtifact(id string) (storedArtifact, error) {
	var a storedArtifact
	if !digestID.MatchString(id) {
		return a, errors.New("invalid artifact ID")
	}
	err := readArtifactRecord(n.artifactPath(id)+".json", id, &a)
	return a, err
}

// readArtifactRecord returns a store.DamagedError also for a record that
// describes something else than the content its file name stands for.
func readArtifactRecord(path, id string, dst *storedArtifact) error {
	if err := store.Read(path, dst); err != nil {
		return err
	}
	if dst.ID != id {
		return &store.DamagedError{Path: path, Err: errors.New("the record is for another artifact")}
	}
	return nil
}

// recordLocked is storedArtifact with a damaged record repaired first. Caller
// holds id's transfer lock.
func (n *Node) recordLocked(ctx context.Context, id string) (storedArtifact, error) {
	a, err := n.storedArtifact(id)
	if store.Damaged(err) {
		return n.restoreArtifactLocked(ctx, id, err)
	}
	return a, err
}

// restoreArtifactLocked replaces a damaged record. The ID is the content's
// digest, so intact content can prove what it is. Its holders are lost: tasks
// that refer to it name some of them, and otherwise this node keeps it, because
// nobody asked for its removal. Content that fails the check is left without a
// record, for retention to remove. The damaged file stays for inspection.
func (n *Node) restoreArtifactLocked(ctx context.Context, id string, damage error) (storedArtifact, error) {
	path := n.artifactPath(id) + ".json"
	info, err := n.verifyArtifactContent(ctx, id)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errArtifactContent) {
		if err := store.MoveAside(path); err != nil {
			return storedArtifact{}, err
		}
		slog.Error("an artifact record is damaged and its content is not intact; moved the record aside", "error", damage)
		return storedArtifact{}, fmt.Errorf("artifact %s: %w", id, os.ErrNotExist)
	}
	if err != nil {
		return storedArtifact{}, err
	}
	// Copy the damaged file before replacing it. Content without a record would
	// be removed as unpublished if the node stopped in between.
	b, err := os.ReadFile(path)
	if err != nil {
		return storedArtifact{}, err
	}
	if err := store.Bytes(path+store.AsideSuffix, b, 0600); err != nil {
		return storedArtifact{}, err
	}
	name, owners := n.artifactReferences(id)
	if len(owners) == 0 {
		owners = []string{n.Identity.ID}
	}
	a := storedArtifact{
		Artifact: model.Artifact{Node: n.Identity.ID, ID: id, Name: name, Size: info.Size(), SHA256: id, Created: info.ModTime().UTC()},
		Owners:   owners,
		Held:     time.Now().UTC(),
	}
	if err := store.Write(path, a); err != nil {
		return storedArtifact{}, err
	}
	slog.Error("an artifact record is damaged; restored it from the artifact's content", "error", damage)
	return a, nil
}

var errArtifactContent = errors.New("content does not match its digest")

func (n *Node) verifyArtifactContent(ctx context.Context, id string) (os.FileInfo, error) {
	info, err := os.Lstat(n.artifactPath(id))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errArtifactContent
	}
	f, err := os.Open(n.artifactPath(id))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	if _, err = io.Copy(hash, contextReader{ctx, f}); err != nil {
		return nil, err
	}
	if hex.EncodeToString(hash.Sum(nil)) != id {
		return nil, errArtifactContent
	}
	return info, nil
}

// visibleTo reports whether owner may list or remove its hold on the record.
func (a storedArtifact) visibleTo(owner, node string) bool {
	return owner == node || len(a.Owners) == 0 || slices.Contains(a.Owners, owner)
}

// artifactOwner is the task owner of the current invocation.
func (n *Node) artifactOwner(ctx context.Context) string {
	if meta, _ := ctx.Value(activityContextKey{}).(activityContext); meta.owner != "" {
		return meta.owner
	}
	return n.Identity.ID
}

// reusableArtifactLocked reads the record of content about to be stored again.
// It first completes an interrupted deletion, whose content is already gone for
// every caller, and then reports the artifact as absent. While a reader or
// grant remains, the record stays pending. Caller holds id's transfer lock.
func (n *Node) reusableArtifactLocked(ctx context.Context, id string) (storedArtifact, error) {
	a, err := n.recordLocked(ctx, id)
	if err != nil || !a.Deleting || n.artifactReading(id) || n.artifactGranted(id) {
		return a, err
	}
	if err = n.deleteArtifactLocked(a); err != nil {
		return a, fmt.Errorf("complete pending artifact deletion: %w", err)
	}
	return n.storedArtifact(id)
}

// holdArtifactLocked records owner on stored content. Caller holds the
// artifact's transfer lock.
func (n *Node) holdArtifactLocked(a storedArtifact, owner string) error {
	if a.Deleting {
		return errors.New("artifact deletion is pending")
	}
	changed := false
	if len(a.Owners) != 0 && !slices.Contains(a.Owners, owner) {
		if len(a.Owners) >= maxArtifactOwners {
			return errors.New("artifact owner limit reached; existing holds were preserved")
		}
		a.Owners = append(a.Owners, owner)
		changed = true
	}
	// Refreshing the hold only matters with age-based retention; bound the
	// extra metadata writes for repeated holds.
	if now := time.Now().UTC(); n.Config.ArtifactRetentionHours > 0 && now.Sub(a.retainedSince()) >= time.Minute {
		a.Held = now
		changed = true
	}
	if !changed {
		return nil
	}
	return store.Write(n.artifactPath(a.ID)+".json", a)
}

// contentStored reports whether a record still has its content. Something else
// may have removed or truncated the file, and storing the same bytes again must
// then repair it instead of only holding the record.
func (n *Node) contentStored(a model.Artifact) bool {
	info, err := os.Lstat(n.artifactPath(a.ID))
	return err == nil && info.Mode().IsRegular() && info.Size() == a.Size
}

type transferLock struct {
	taken chan struct{}
	refs  int
}

// lockTransfer serializes transfers of one artifact and forgets the lock once
// no transfer needs it.
func (n *Node) lockTransfer(ctx context.Context, id string) (func(), error) {
	n.artifactMu.Lock()
	lock := n.transfers[id]
	if lock == nil {
		lock = &transferLock{taken: make(chan struct{}, 1)}
		n.transfers[id] = lock
	}
	lock.refs++
	n.artifactMu.Unlock()
	drop := func() {
		n.artifactMu.Lock()
		if lock.refs--; lock.refs == 0 {
			delete(n.transfers, id)
		}
		n.artifactMu.Unlock()
	}
	select {
	case lock.taken <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-lock.taken
			drop()
			return nil, err
		}
		return func() { <-lock.taken; drop() }, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

// importArtifact stores content without retaining a pin. Use
// importArtifactPinned when the caller must reference the result elsewhere
// before deletion is permitted.
func (n *Node) importArtifact(ctx context.Context, reader io.Reader, name string) (model.Artifact, error) {
	a, unpin, err := n.importArtifactPinned(ctx, reader, name)
	if unpin != nil {
		unpin()
	}
	return a, err
}

// importArtifactPinned returns a reader pin taken under the same transfer lock
// that publishes or holds the content. Deletion therefore cannot remove a new
// or deduplicated artifact before the caller records its reference. On error
// the returned release is nil.
func (n *Node) importArtifactPinned(ctx context.Context, reader io.Reader, name string) (_ model.Artifact, _ func(), err error) {
	activity := n.beginActivity(ctx, "transfer", "artifacts.import", "", "")
	defer func() { activity.finish(err) }()
	activity.phase("storing")
	if file, ok := reader.(*os.File); ok {
		if info, e := file.Stat(); e == nil {
			activity.progress(0, info.Size())
		}
	}
	dir := filepath.Join(n.Config.DataDir, "artifacts")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return model.Artifact{}, nil, err
	}
	f, err := os.CreateTemp(dir, ".import-*")
	if err != nil {
		return model.Artifact{}, nil, err
	}
	n.artifactBudgetMu.Lock()
	n.artifactStaging[filepath.Base(f.Name())] = true
	n.artifactBudgetMu.Unlock()
	defer func() {
		_ = n.removeArtifactData(f.Name())
		n.artifactBudgetMu.Lock()
		delete(n.artifactStaging, filepath.Base(f.Name()))
		n.artifactBudgetMu.Unlock()
	}()
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	budget := &artifactBudgetWriter{node: n, writer: f, name: filepath.Base(f.Name())}
	size, err := io.Copy(activityWriter{writer: io.MultiWriter(budget, hash), counter: &activity.bytes}, contextReader{ctx, reader})
	if err != nil {
		return model.Artifact{}, nil, err
	}
	if err = f.Sync(); err != nil {
		return model.Artifact{}, nil, err
	}
	if err = f.Close(); err != nil {
		return model.Artifact{}, nil, err
	}
	id := hex.EncodeToString(hash.Sum(nil))
	owner := n.artifactOwner(ctx)
	// Serialize this artifact on its transfer lock instead of the global
	// artifactMu, so one import's synced metadata write cannot stall
	// transfers or imports of unrelated artifacts.
	unlock, err := n.lockTransfer(ctx, id)
	if err != nil {
		return model.Artifact{}, nil, err
	}
	defer unlock()
	existing, missing := n.reusableArtifactLocked(ctx, id)
	if missing != nil && !errors.Is(missing, os.ErrNotExist) {
		return model.Artifact{}, nil, missing
	}
	if missing == nil {
		if err = n.holdArtifactLocked(existing, owner); err != nil {
			return model.Artifact{}, nil, err
		}
		if n.contentStored(existing.Artifact) {
			return existing.Artifact, n.pinArtifactLocked(id), nil
		}
	}
	if err = n.publishArtifactData(f.Name(), id); err != nil {
		return model.Artifact{}, nil, err
	}
	if missing == nil {
		return existing.Artifact, n.pinArtifactLocked(id), nil
	}
	a := model.Artifact{Node: n.Identity.ID, ID: id, Name: name, Size: size, SHA256: id, Created: time.Now().UTC()}
	if err = store.Write(n.artifactPath(id)+".json", storedArtifact{Artifact: a, Owners: []string{owner}}); err != nil {
		return model.Artifact{}, nil, err
	}
	return a, n.pinArtifactLocked(id), nil
}

type artifactGrant = model.ArtifactGrant

func (n *Node) grantArtifact(a model.Artifact, subject string, ttl time.Duration) model.Artifact {
	body := model.JSON(artifactGrant{Subject: subject, Artifact: a.ID, Expires: time.Now().Add(ttl).Unix()})
	sig := ed25519.Sign(n.Identity.Private, body)
	a.Grant = base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(sig)
	return a
}

func (n *Node) validGrant(token, subject, artifact string) bool {
	var g artifactGrant
	return n.decodeGrant(token, &g) && g.Subject == subject && g.Artifact == artifact && g.Expires > time.Now().Unix()
}

func (n *Node) decodeGrant(token string, g *artifactGrant) bool {
	return decodeArtifactGrant(token, n.Identity.Public, g)
}

func decodeArtifactGrant(token string, public ed25519.PublicKey, g *artifactGrant) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return false
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	if !ed25519.Verify(public, body, sig) {
		return false
	}
	return json.Unmarshal(body, g) == nil
}

// artifactReceiveTimeout bounds how long a sender waits for the receiver to
// read what is still buffered or in flight after the last write.
const artifactReceiveTimeout = 2 * time.Minute

// awaitReceiver waits until the peer closes a stream that has carried its
// complete payload. If the sender closed first, the multiplexer would reset
// the stream after its short close timeout, and a reset discards everything a
// slow receiver has not read yet.
func awaitReceiver(ctx context.Context, conn net.Conn) error {
	ctx, cancel := context.WithTimeoutCause(ctx, artifactReceiveTimeout, errors.New("receiver did not finish reading"))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()
	var b [1]byte
	_, err := conn.Read(b[:])
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

func (n *Node) serveArtifact(ctx context.Context, caller string, conn net.Conn, args json.RawMessage) {
	var q struct {
		ID     string `json:"id"`
		Offset int64  `json:"offset"`
		Grant  string `json:"grant"`
		// AwaitClose is set by receivers that close the stream themselves
		// after the last byte. Others may read until the sender closes it.
		AwaitClose bool `json:"awaitClose"`
	}
	err := json.Unmarshal(args, &q)
	if err == nil && !n.validGrant(q.Grant, caller, q.ID) {
		err = n.authorize(ctx, caller, "artifacts.open")
	}
	var a model.Artifact
	var unpin func()
	if err == nil {
		unpin, err = n.pinArtifact(ctx, q.ID)
		if err == nil {
			defer unpin()
		}
	}
	if err == nil {
		a, err = n.artifact(q.ID)
	}
	if err == nil && (q.Offset < 0 || q.Offset > a.Size) {
		err = errors.New("invalid artifact offset")
	}
	if err != nil {
		_ = writeFrame(conn, model.Response{Error: err.Error()})
		return
	}
	activity := n.beginActivity(ctx, "transfer", "artifacts.send", n.executionOwner(ctx, caller), caller)
	workCtx, release, gateErr := n.enterWork(ctx)
	if gateErr != nil {
		activity.finish(gateErr)
		_ = writeFrame(conn, model.Response{Error: gateErr.Error()})
		return
	}
	defer release()
	ctx = workCtx
	defer func() { activity.finish(err) }()
	activity.phase("sending")
	activity.progress(q.Offset, a.Size)
	f, err := os.Open(n.artifactPath(q.ID))
	if err != nil {
		_ = writeFrame(conn, model.Response{Error: err.Error()})
		return
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Seek(q.Offset, io.SeekStart); err != nil {
		_ = writeFrame(conn, model.Response{Error: err.Error()})
		return
	}
	if err = writeFrame(conn, model.Response{Result: model.JSON(a)}); err != nil {
		return
	}
	if _, err = io.CopyN(activityWriter{writer: conn, counter: &activity.bytes}, contextReader{ctx, f}, a.Size-q.Offset); err != nil || !q.AwaitClose {
		return
	}
	// The wait needs no file, so it must not keep the artifact from deletion.
	_ = f.Close()
	unpin()
	err = awaitReceiver(ctx, conn)
}

func (n *Node) Download(ctx context.Context, a model.Artifact, offset int64, dest io.Writer) (err error) {
	workCtx, release, gateErr := n.enterWork(ctx)
	if gateErr != nil {
		return gateErr
	}
	defer release()
	ctx = workCtx
	activity := n.beginActivity(ctx, "transfer", "artifacts.download", "", a.Node)
	defer func() { activity.finish(err) }()
	activity.phase("receiving")
	activity.progress(offset, a.Size)
	dest = activityWriter{writer: dest, counter: &activity.bytes}
	if a.Node == n.Identity.ID || a.Node == n.Config.Name {
		unpin, err := n.pinArtifact(ctx, a.ID)
		if err != nil {
			return err
		}
		defer unpin()
		stored, err := n.artifact(a.ID)
		if err != nil {
			return err
		}
		if offset < 0 || offset > stored.Size {
			return errors.New("invalid artifact offset")
		}
		f, err := os.Open(n.artifactPath(a.ID))
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		if _, err = f.Seek(offset, io.SeekStart); err != nil {
			return err
		}
		_, err = io.CopyN(dest, contextReader{ctx, f}, stored.Size-offset)
		return err
	}
	conn, data, err := n.open(ctx, a.Node, "artifacts.open", map[string]any{"id": a.ID, "offset": offset, "grant": a.Grant, "awaitClose": true})
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	var remote model.Artifact
	if err = json.Unmarshal(data, &remote); err != nil {
		return err
	}
	if remote.ID != a.ID || remote.SHA256 != a.ID || remote.Size != a.Size {
		return errors.New("artifact metadata mismatch")
	}
	_, err = io.CopyN(dest, conn, remote.Size-offset)
	return err
}

// pausedTransfer begins every failure that leaves a changed partial.
const pausedTransfer = "transfer paused at resumable partial"

func (n *Node) pullArtifact(ctx context.Context, a model.Artifact) (_ model.Artifact, err error) {
	activity := n.beginActivity(ctx, "operation", "artifacts.pull", "", a.Node)
	defer func() { activity.finish(err) }()
	activity.phase("waiting for transfer slot")
	if !digestID.MatchString(a.ID) || a.SHA256 != a.ID || a.Size < 0 {
		return model.Artifact{}, errors.New("invalid artifact reference")
	}
	unlock, err := n.lockTransfer(ctx, a.ID)
	if err != nil {
		return model.Artifact{}, err
	}
	defer unlock()
	owner := n.artifactOwner(ctx)
	activity.phase("checking local cache")
	local, missing := n.reusableArtifactLocked(ctx, a.ID)
	if missing != nil && !errors.Is(missing, os.ErrNotExist) {
		return model.Artifact{}, missing
	}
	if missing == nil {
		if err = n.holdArtifactLocked(local, owner); err != nil || n.contentStored(local.Artifact) {
			return local.Artifact, err
		}
	}
	if missing == nil && a.Node != n.Identity.ID && a.Node != n.Config.Name {
		// What is left of the content is of no use, and a nearly exhausted
		// budget could not take its replacement besides.
		if err = n.removeArtifactData(n.artifactPath(a.ID)); err != nil {
			return model.Artifact{}, err
		}
	}
	if a.Node == n.Identity.ID || a.Node == n.Config.Name {
		if missing == nil {
			missing = errors.New("the stored content of this artifact is missing; export it again")
		}
		return model.Artifact{}, missing
	}
	if err := os.MkdirAll(filepath.Dir(n.artifactPath(a.ID)), 0700); err != nil {
		return model.Artifact{}, err
	}
	partial := n.artifactPath(a.ID) + ".partial"
	f, err := os.OpenFile(partial, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return model.Artifact{}, err
	}
	defer func() { _ = f.Close() }()
	offset, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return model.Artifact{}, err
	}
	if offset > a.Size {
		if err = f.Truncate(0); err != nil {
			return model.Artifact{}, err
		}
		offset = 0
	}
	// Something else may have removed or shortened the partial.
	n.chargeArtifact(partial, offset)
	// Hash while receiving so a completed download is not read a second time.
	// A resumed transfer hashes only its retained prefix first.
	hash := sha256.New()
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return model.Artifact{}, err
	}
	if offset > 0 {
		activity.phase("verifying resumed prefix")
		if _, err = io.CopyN(hash, contextReader{ctx, f}, offset); err != nil {
			return model.Artifact{}, err
		}
	}
	activity.phase("receiving")
	if err = n.Download(ctx, a, offset, io.MultiWriter(&artifactBudgetWriter{node: n, writer: f, name: filepath.Base(partial)}, hash)); err != nil {
		return model.Artifact{}, model.Uncertain(fmt.Errorf(pausedTransfer+": %w", err))
	}
	activity.phase("verifying checksum")
	if hex.EncodeToString(hash.Sum(nil)) != a.SHA256 && offset > 0 {
		// The retained prefix may not belong to this artifact's bytes, for
		// example after a producer-side change. Refetch once from offset zero
		// instead of failing staging on a partial that can never verify.
		activity.phase("refetching after resumed checksum mismatch")
		if err = f.Truncate(0); err != nil {
			return model.Artifact{}, err
		}
		n.chargeArtifact(partial, 0)
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return model.Artifact{}, err
		}
		hash.Reset()
		activity.phase("receiving")
		if err = n.Download(ctx, a, 0, io.MultiWriter(&artifactBudgetWriter{node: n, writer: f, name: filepath.Base(partial)}, hash)); err != nil {
			return model.Artifact{}, model.Uncertain(fmt.Errorf(pausedTransfer+": %w", err))
		}
		activity.phase("verifying checksum")
	}
	if hex.EncodeToString(hash.Sum(nil)) != a.SHA256 {
		_ = f.Close()
		_ = n.removeArtifactData(partial)
		return model.Artifact{}, errors.New("artifact checksum mismatch")
	}
	if err = f.Sync(); err != nil {
		return model.Artifact{}, err
	}
	if err = f.Close(); err != nil {
		return model.Artifact{}, err
	}
	// Already serialized on this artifact's transfer lock (see above);
	// the global artifactMu is not held through the synced write.
	if err = n.publishArtifactData(partial, a.ID); err != nil {
		return model.Artifact{}, err
	}
	if missing == nil {
		return local.Artifact, nil
	}
	a.Node, a.Grant, a.Created = n.Identity.ID, "", time.Now().UTC()
	return a, store.Write(n.artifactPath(a.ID)+".json", storedArtifact{Artifact: a, Owners: []string{owner}})
}

func listArtifacts(entries []os.DirEntry, owner, node string, read func(string, *storedArtifact) error) ([]model.Artifact, error) {
	artifacts := []model.Artifact{}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var a storedArtifact
		if err := read(entry.Name(), &a); errors.Is(err, os.ErrNotExist) {
			continue // A concurrent deletion removed this entry.
		} else if store.Damaged(err) {
			continue // Retention repairs it and reports the damage.
		} else if err != nil {
			return nil, fmt.Errorf("read artifact metadata %s: %w", entry.Name(), err)
		}
		if !a.Deleting && a.visibleTo(owner, node) {
			artifacts = append(artifacts, a.Artifact)
		}
	}
	return artifacts, nil
}

func (n *Node) artifactMethod(ctx context.Context, caller, method string, args json.RawMessage) (any, error) {
	var q struct {
		ID          string         `json:"id"`
		Path        string         `json:"path"`
		Target      string         `json:"target"`
		Artifact    model.Artifact `json:"artifact"`
		TTLSeconds  int            `json:"ttlSeconds"`
		OutputIndex *int           `json:"outputIndex"`
		// Limit or Cursor selects a compact newest-first page instead of
		// the legacy complete array of full references.
		Limit  int    `json:"limit"`
		Cursor string `json:"cursor"`
	}
	if err := json.Unmarshal(args, &q); err != nil {
		return nil, err
	}
	switch method {
	case "artifacts.export":
		if err := n.uploads.CheckPath(q.Path); err != nil {
			return nil, err
		}
		if a, ok, err := n.exportDirectory(ctx, q.Path); ok {
			return a, err
		}
		f, _, err := openRegularFile(n.root, q.Path)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		return n.importArtifact(ctx, f, filepath.Base(q.Path))
	case "artifacts.list":
		if q.ID != "" {
			a, err := n.storedArtifact(q.ID)
			if errors.Is(err, os.ErrNotExist) || err == nil && (a.Deleting || !a.visibleTo(n.artifactOwner(ctx), n.Identity.ID)) {
				return []model.Artifact{}, nil
			}
			if err != nil {
				return nil, err
			}
			return []model.Artifact{a.Artifact}, nil
		}
		dir := filepath.Join(n.Config.DataDir, "artifacts")
		entries, err := readRecordDir(dir)
		if err != nil {
			return nil, err
		}
		artifacts, err := listArtifacts(entries, n.artifactOwner(ctx), n.Identity.ID, n.artifactMetadata.reader(dir, entries))
		if err != nil || (q.Limit == 0 && q.Cursor == "") {
			return artifacts, err
		}
		return model.PageArtifacts(n.Identity.ID, artifacts, q.Cursor, q.Limit)
	case "artifacts.delete":
		if !digestID.MatchString(q.ID) {
			return nil, errors.New("invalid artifact ID")
		}
		owner := n.artifactOwner(ctx)
		unlock, err := n.lockTransfer(ctx, q.ID)
		if err != nil {
			return nil, err
		}
		defer unlock()
		stored, err := n.recordLocked(ctx, q.ID)
		if err != nil {
			return nil, err
		}
		if !stored.visibleTo(owner, n.Identity.ID) {
			return nil, fmt.Errorf("open %s: %w", n.artifactPath(q.ID)+".json", os.ErrNotExist)
		}
		// Another owner's hold keeps the content; only this owner's is released.
		if owner != n.Identity.ID && len(stored.Owners) > 1 {
			stored.Owners = slices.DeleteFunc(stored.Owners, func(o string) bool { return o == owner })
			return nil, store.Write(n.artifactPath(q.ID)+".json", stored)
		}
		if n.artifactReferenced(q.ID) {
			return nil, errors.New("artifact is referenced by retained tasks; it can be deleted after task retention (taskRetentionHours, maxRetainedTasks) removes them")
		}
		if n.artifactGranted(q.ID) || n.artifactReading(q.ID) {
			return nil, errors.New("artifact has an active grant or reader")
		}
		return nil, n.deleteArtifactLocked(stored)
	case "artifacts.pull":
		return n.pullArtifact(ctx, q.Artifact)
	case "artifacts.grant", "artifacts.deliver":
		unpin, err := n.pinArtifact(ctx, q.ID)
		if err != nil {
			return nil, err
		}
		defer unpin()
		if caller == n.Identity.ID {
			if _, ok := ctx.Value(authorityContextKey{}).(authority); !ok {
				return nil, errors.New("artifact delegation requires an orchestrator instruction")
			}
		}
		a, err := n.artifact(q.ID)
		if err != nil {
			return nil, err
		}
		resolve := n.Peer.Resolve
		if method == "artifacts.grant" {
			// A grant names an identity, which need not be online to receive it.
			// After a gateway restart a recipient may still be reconnecting.
			resolve = n.Peer.Lookup
		}
		peer, err := resolve(ctx, q.Target)
		if err != nil {
			return nil, err
		}
		// The derived access keeps the authority's principal and is checked
		// for this destination and the resolved recipient together.
		var vault *fleetVaultBinding
		if parent := fleetVaultBindingFor(ctx); parent != nil {
			recipients := []string{}
			if peer.ClientOwner == "" && !peer.ExecutionAuthority {
				recipients = append(recipients, peer.ID)
			}
			vault = parent.derive(nil)
			if !n.fleetVaultEnforced() {
				vault.unchecked = true
			} else if err := n.admitFleetVault(ctx, vault, recipients); err != nil {
				return nil, err
			}
		}
		if q.TTLSeconds == 0 {
			q.TTLSeconds = 3600
		}
		if q.TTLSeconds < 1 || q.TTLSeconds > 86400 {
			return nil, errors.New("grant TTL must be 1..86400 seconds")
		}
		grantParent := n.ctx
		if a, ok := ctx.Value(authorityContextKey{}).(authority); ok && a.grant != nil {
			grantParent = a.grant.ctx
		}
		// The backing access ID must have the same hard expiry as the signed
		// proof, including when it is supplied directly or a stream is active.
		expiresAt := time.Unix(time.Now().Add(time.Duration(q.TTLSeconds)*time.Second).Unix(), 0).UTC()
		grantCtx, cancel := context.WithDeadline(grantParent, expiresAt)
		g := model.Delegation{ID: identity.NewID(), Target: n.Identity.ID, Subject: peer.ID, Owner: n.executionOwner(ctx, caller), Method: "artifacts.open", Params: model.JSON(map[string]any{"id": a.ID}), Expires: time.Now().Add(delegationIdleTimeout).UTC()}
		if expiresAt.Before(g.Expires) {
			g.Expires = expiresAt
		}
		if err := n.addDelegation(&delegationState{grant: g, ctx: grantCtx, cancel: cancel, lastActivity: time.Now(), expiresAt: expiresAt, vault: vault}); err != nil {
			return nil, err
		}
		proof := artifactGrant{Subject: peer.ID, Artifact: a.ID, Expires: expiresAt.Unix(), Access: g.ID}
		if auth, ok := ctx.Value(authorityContextKey{}).(authority); ok && auth.grant != nil && auth.grant.grant.TaskID() != "" {
			proof.TaskID = auth.grant.grant.TaskID()
			n.mu.Lock()
			if task := n.tasks[proof.TaskID]; task != nil {
				for index, output := range task.Artifacts {
					if output.ID == a.ID && (q.OutputIndex == nil || *q.OutputIndex == index) {
						proof.Output = index
						break
					}
				}
			}
			n.mu.Unlock()
		}
		body := model.JSON(proof)
		a.Grant = base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(n.Identity.Private, body))
		if method == "artifacts.grant" {
			return a, nil
		}
		var delivered model.Artifact
		err = n.Call(ctx, peer.ID, "artifacts.pull", map[string]any{"artifact": a}, &delivered)
		if err != nil && notAccepted(err) {
			// An older recipient passes on the outcome of its download alone. It
			// has begun if it asked for the content or could not send that request.
			// Nobody can tell once the grant expired, as it is not found then.
			n.delegationMu.Lock()
			s := n.delegations[g.ID]
			if s == nil || s.asked || !n.delegationLiveLocked(s, time.Now()) || errors.Is(err, model.ErrReplied) && model.ErrorResponse(err).Outcome == "not_sent" {
				err = model.Uncertain(err)
			} else {
				// Nobody can use the grant, and it would keep the artifact.
				n.removeDelegationLocked(g.ID)
			}
			n.delegationMu.Unlock()
		}
		return delivered, err
	}
	return nil, errors.New("unknown artifact method")
}

// artifactMetadataCache keeps decoded artifact metadata between listings.
// Metadata is always replaced by an atomic rename, so an entry is reused only
// while its file is the same file with the same size and modification time.
type artifactMetadataCache struct {
	mu      sync.Mutex
	entries map[string]cachedArtifactMetadata
}

type cachedArtifactMetadata struct {
	info   os.FileInfo
	stored storedArtifact
}

// reader returns a metadata reader for one listing of dir, and forgets names
// absent from that listing so the cache stays bounded by the directory.
func (c *artifactMetadataCache) reader(dir string, entries []os.DirEntry) func(string, *storedArtifact) error {
	c.mu.Lock()
	present := make(map[string]bool, len(entries))
	for _, entry := range entries {
		present[entry.Name()] = true
	}
	for name := range c.entries {
		if !present[name] {
			delete(c.entries, name)
		}
	}
	c.mu.Unlock()
	return func(name string, dst *storedArtifact) error {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		c.mu.Lock()
		cached, ok := c.entries[name]
		c.mu.Unlock()
		if ok && os.SameFile(cached.info, info) && cached.info.Size() == info.Size() && cached.info.ModTime().Equal(info.ModTime()) {
			*dst = cloneStoredArtifact(cached.stored)
			return nil
		}
		var stored storedArtifact
		if err := readArtifactRecord(path, strings.TrimSuffix(name, ".json"), &stored); err != nil {
			return err
		}
		c.mu.Lock()
		if c.entries == nil {
			c.entries = map[string]cachedArtifactMetadata{}
		}
		c.entries[name] = cachedArtifactMetadata{info: info, stored: cloneStoredArtifact(stored)}
		c.mu.Unlock()
		*dst = stored
		return nil
	}
}

func cloneStoredArtifact(a storedArtifact) storedArtifact {
	a.Owners = slices.Clone(a.Owners)
	return a
}
