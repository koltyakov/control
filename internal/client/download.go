package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

// DownloadSpec names one artifact and the local file that receives it.
type DownloadSpec struct {
	Node      string `json:"node"`
	ID        string `json:"id"`
	LocalPath string `json:"localPath"`
	Overwrite bool   `json:"overwrite,omitempty"`
	// TimeoutSeconds bounds the attempt; zero leaves that to the caller.
	TimeoutSeconds int                         `json:"timeoutSeconds,omitempty"`
	Progress       func(received, total int64) `json:"-"`
}

// DownloadResult is metadata only. BytesReceived counts this attempt, also when
// it failed; ResumedFrom is the retained prefix it did not fetch again.
type DownloadResult struct {
	ID            string `json:"id"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256"`
	Path          string `json:"path"`
	ResumedFrom   int64  `json:"resumedFrom"`
	BytesReceived int64  `json:"bytesReceived"`
	// Partial is the file a failed attempt left for the next one.
	Partial string `json:"partial,omitempty"`
	// Warning reports a cleanup that failed after Path was published.
	Warning string `json:"warning,omitempty"`
}

// DownloadError carries what a failed attempt received and where it is kept.
type DownloadError struct {
	Result DownloadResult
	Err    error
}

func (e *DownloadError) Error() string { return e.Err.Error() }
func (e *DownloadError) Unwrap() error { return e.Err }

func downloadExists(outcome, message string) error {
	return &model.RPCError{Code: "destination_exists", Outcome: outcome, Message: message}
}

// DownloadArtifact fetches one artifact into a local file, resuming a retained
// partial beside it. The file appears at its name complete and verified, and
// replaces an existing one only with Overwrite. Nothing on the worker changes,
// so repeating an interrupted download is safe.
func (c Client) DownloadArtifact(ctx context.Context, s DownloadSpec) (DownloadResult, error) {
	var result DownloadResult
	if s.Node == "" || s.ID == "" || s.LocalPath == "" {
		return result, model.OperationError(errors.New("download requires node, id, and localPath"), "not_sent")
	}
	if s.TimeoutSeconds < 0 || s.TimeoutSeconds > 86400 {
		return result, model.OperationError(errors.New("download timeoutSeconds must be 1..86400"), "not_sent")
	}
	if s.TimeoutSeconds != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(s.TimeoutSeconds)*time.Second)
		defer cancel()
	}
	ctx, closeLifetime := c.lifetimeContext(ctx)
	defer closeLifetime()
	if os.IsPathSeparator(s.LocalPath[len(s.LocalPath)-1]) {
		return result, model.OperationError(errors.New("the destination must name a file, not a directory"), "not_sent")
	}
	// Later changes of the working directory must not move the destination.
	path, err := filepath.Abs(s.LocalPath)
	if err != nil {
		return result, model.OperationError(err, "not_sent")
	}
	// Refuse before transferring anything. Publication checks again.
	if err = downloadDestination(path, s.Overwrite); err != nil {
		return result, err
	}
	// Older workers ignore the ID filter and return every artifact; the loop
	// still selects the requested one.
	var artifacts []model.Artifact
	if err = c.Call(ctx, s.Node, "artifacts.list", map[string]any{"id": s.ID}, &artifacts); err != nil {
		return result, err
	}
	for _, a := range artifacts {
		if a.ID == s.ID {
			result = DownloadResult{ID: a.ID, Size: a.Size, SHA256: a.SHA256, Path: path}
			return c.downloadFile(ctx, a, s, result)
		}
	}
	return result, errors.New("artifact not found")
}

// downloadDestination refuses a destination that this download may not create
// or replace. Overwriting replaces a regular file, or a symbolic link itself
// and never its target.
func downloadDestination(path string, overwrite bool) error {
	parent, err := os.Stat(filepath.Dir(path))
	if err == nil && !parent.IsDir() {
		err = fmt.Errorf("%s is not a directory", filepath.Dir(path))
	}
	if err != nil {
		return model.OperationError(fmt.Errorf("destination directory: %w; it is not created automatically", err), "not_sent")
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return model.OperationError(err, "not_sent")
	}
	if kind := info.Mode().Type(); kind != 0 && kind != os.ModeSymlink {
		return downloadExists("not_sent", fmt.Sprintf("destination %s exists and is not a regular file; it is never replaced. Choose another path", path))
	}
	if overwrite {
		return nil
	}
	message := fmt.Sprintf("destination %s exists and was not replaced; nothing was downloaded. Choose another path, or replace it with --overwrite (MCP: overwrite: true)", path)
	if kept, err := os.Lstat(path + ".partial"); err == nil && !os.SameFile(kept, info) {
		message += ", which continues from the download kept at " + path + ".partial"
	}
	return downloadExists("not_sent", message)
}

// downloadFile holds the destination's lock from before the partial is opened
// until it is published.
func (c Client) downloadFile(ctx context.Context, a model.Artifact, s DownloadSpec, result DownloadResult) (DownloadResult, error) {
	path, partial := result.Path, result.Path+".partial"
	// Keep the lock path stable: unlinking it can split competing processes
	// across two different locks, and the partial itself moves on success.
	lock := flock.New(partial + ".lock")
	defer func() { _ = lock.Close() }()
	held, err := lock.TryLock()
	if err != nil {
		return result, fmt.Errorf("lock artifact destination: %w", err)
	}
	if !held {
		return result, fmt.Errorf("artifact download already in progress for %q", path)
	}
	// Another download may have published while this one waited for the worker.
	if err = downloadDestination(path, s.Overwrite); err != nil {
		return result, err
	}
	f, err := openDownloadPartial(path, partial)
	if err != nil {
		return result, err
	}
	defer func() { _ = f.Close() }()
	result.Partial = partial
	fail := func(err error) (DownloadResult, error) {
		return result, &DownloadError{Result: result, Err: err}
	}
	// Hash the retained prefix, then the received bytes as they arrive,
	// instead of reading the whole file again afterwards.
	hash := sha256.New()
	offset, err := io.Copy(hash, f)
	if err != nil {
		return fail(err)
	}
	if offset > a.Size {
		return fail(fmt.Errorf("partial file %s exceeds artifact size; remove it before retrying", partial))
	}
	result.ResumedFrom = offset
	fetch := func(from int64) error {
		// A download that only failed to publish is complete already.
		if from == a.Size {
			return ctx.Err()
		}
		w := &downloadWriter{w: io.MultiWriter(f, hash), at: from, total: a.Size, progress: s.Progress}
		err := c.Download(ctx, a, from, w)
		result.BytesReceived += w.at - from
		if err == nil {
			return nil
		}
		// Cancellation closes the stream, which then reports only that.
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return fmt.Errorf("artifact download stopped; nothing was published, and the same request resumes from %s: %w", partial, err)
	}
	if err = fetch(offset); err != nil {
		return fail(err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != a.SHA256 && offset > 0 {
		// The retained prefix may belong to other content downloaded to
		// the same path. Refetch once from the start instead of failing.
		if err = f.Truncate(0); err != nil {
			return fail(err)
		}
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return fail(err)
		}
		hash.Reset()
		result.ResumedFrom = 0
		if err = fetch(0); err != nil {
			return fail(err)
		}
	}
	if hex.EncodeToString(hash.Sum(nil)) != a.SHA256 {
		_ = f.Close()
		_ = os.Remove(partial)
		result.Partial = ""
		return fail(errors.New("artifact checksum mismatch; partial removed"))
	}
	if err = f.Sync(); err != nil {
		return fail(err)
	}
	if err = f.Close(); err != nil {
		return fail(err)
	}
	if err = ctx.Err(); err != nil {
		return fail(err)
	}
	if err = publishDownload(partial, path, s.Overwrite); err != nil {
		var published *store.PublishedError
		if !errors.As(err, &published) {
			return fail(err)
		}
		// The verified file is in place. Failing would invite a repeat.
		result.Warning = err.Error()
	}
	result.Partial = ""
	return result, nil
}

// openDownloadPartial opens the file that the caller's lock protects.
func openDownloadPartial(path, partial string) (*os.File, error) {
	kept, err := os.Lstat(partial)
	if err == nil {
		if !kept.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file; remove it before retrying", partial)
		}
		// An attempt that stopped between publishing and removing the partial
		// leaves two names of one file. Writing to it would change the
		// published file in place, so drop the leftover name.
		if existing, err := os.Lstat(path); err == nil && os.SameFile(kept, existing) {
			if err = os.Remove(partial); err != nil {
				return nil, err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return os.OpenFile(partial, os.O_CREATE|os.O_RDWR, 0600)
}

// publishNew lets tests report a cleanup that failed after publication.
var publishNew = store.PublishNew

// publishDownload gives the verified partial its final name. Without overwrite
// the filesystem refuses an existing entry, so one created during the transfer
// is safe as well.
func publishDownload(partial, path string, overwrite bool) error {
	publish := publishNew
	if overwrite {
		publish = store.RenameInDirectory
	}
	err := publish(partial, path)
	var published *store.PublishedError
	switch {
	case err == nil || errors.As(err, &published):
		return err
	case errors.Is(err, os.ErrExist) && !overwrite:
		return downloadExists(model.OutcomeNotAccepted, fmt.Sprintf("destination %s appeared during the download and was not replaced. The verified download is kept at %s. Rename that file, or repeat with --overwrite (MCP: overwrite: true) to replace the destination without downloading again", path, partial))
	case overwrite:
		return fmt.Errorf("the verified download is kept at %s, but could not be published: %w", partial, err)
	}
	// Such as FAT and exFAT volumes on macOS.
	return fmt.Errorf("the verified download is kept at %s, but could not be published without risking an overwrite: %w. Rename that file, or repeat with --overwrite (MCP: overwrite: true), which needs no such support and downloads nothing again", partial, err)
}

// downloadWriter counts received bytes and reports them at most once a second.
type downloadWriter struct {
	w         io.Writer
	at, total int64
	progress  func(received, total int64)
	reported  time.Time
}

func (w *downloadWriter) Write(b []byte) (int, error) {
	n, err := w.w.Write(b)
	w.at += int64(n)
	if w.progress != nil && time.Since(w.reported) >= time.Second {
		w.reported = time.Now()
		w.progress(w.at, w.total)
	}
	return n, err
}
