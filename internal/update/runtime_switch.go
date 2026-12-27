package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/store"
)

const (
	runtimeFailureFile = "runtime-failed.json"
	// RuntimeRetryDelay is how long a failed selection waits before it may stop
	// the node again.
	RuntimeRetryDelay = time.Hour
	// RuntimeStartingFile names the selection whose startup is unconfirmed.
	RuntimeStartingFile = "runtime-starting.json"
)

// RuntimeFailure describes an update that stopped the previous runtime and was
// not confirmed. It is written before that stop, so it also survives a crash.
type RuntimeFailure struct {
	Version  string    `json:"version"`
	SHA256   string    `json:"sha256"`
	At       time.Time `json:"at"`
	Error    string    `json:"error"`
	Restored bool      `json:"restored,omitempty"`
}

func (f RuntimeFailure) retryAt() time.Time { return f.At.Add(RuntimeRetryDelay) }

// recentRuntimeFailure returns nil when the selection may be tried.
func recentRuntimeFailure(dir, sha string) (*RuntimeFailure, error) {
	var failure RuntimeFailure
	err := store.Read(filepath.Join(dir, runtimeFailureFile), &failure)
	if errors.Is(err, os.ErrNotExist) || store.Damaged(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if failure.SHA256 != sha || now.Before(failure.At) || !now.Before(failure.retryAt()) {
		return nil, nil
	}
	return &failure, nil
}

func (f RuntimeFailure) err() error {
	return fmt.Errorf("%s; retrying after %s", f.Error, f.retryAt().UTC().Format(time.RFC3339))
}

// WindowsSwitch replaces the stable Windows runtime once the previous process
// has exited. Prepare does the work that needs disk space while that process
// still serves. Run then only renames files and writes small records, and goes
// back to the previous runtime unless the next one confirms its startup.
type WindowsSwitch struct {
	Dir           string
	Config        string // Profile whose installation lock guards recovery, if installed.
	Current, Next RuntimeBinary
	GUI           bool
	// Migration changes the startup entry of a runtime that keeps its version.
	Migration bool
	// Request names the record that authorizes this switch.
	Request string
	// Starting is stored for the next runtime to acknowledge.
	Starting any

	image    Asset
	consumed bool // Once apply removed our request, any new one belongs to a later switch.
}

func (s *WindowsSwitch) path(name string) string { return filepath.Join(s.Dir, name) }
func (s *WindowsSwitch) staged() string {
	return filepath.Join(filepath.Dir(WindowsRuntimePath(s.Dir)), "control-next.exe")
}

// recoverable reports whether there is a previous runtime to go back to.
// Relocation starts the saved selection, which has no alternative.
func (s *WindowsSwitch) recoverable() bool { return s.Current != s.Next || s.Migration }

// Prepare changes nothing that the running node uses.
func (s *WindowsSwitch) Prepare() error {
	if s.recoverable() {
		failure, err := recentRuntimeFailure(s.Dir, s.Next.Asset.SHA256)
		if err != nil {
			return err
		}
		if failure != nil {
			return failure.err()
		}
	}
	image, asset, err := WindowsRuntimeImage(s.Next, s.GUI)
	if err != nil {
		return err
	}
	s.image = asset
	if Verify(WindowsRuntimePath(s.Dir), asset) != nil {
		if err = SaveBinary(bytes.NewReader(image), s.staged(), asset); err != nil {
			return fmt.Errorf("stage the next runtime: %w", err)
		}
	}
	if s.recoverable() {
		if err = s.record("the update was interrupted before the new version confirmed its startup", false); err != nil {
			s.Discard()
			return err
		}
	}
	return nil
}

// Discard removes a preparation that was not used.
func (s *WindowsSwitch) Discard() {
	_ = os.Remove(s.staged())
	if s.recoverable() {
		_ = os.Remove(s.path(runtimeFailureFile))
	}
}

func (s *WindowsSwitch) record(message string, restored bool) error {
	return store.Write(s.path(runtimeFailureFile), RuntimeFailure{Version: s.Next.Version, SHA256: s.Next.Asset.SHA256, At: time.Now().UTC(), Error: message, Restored: restored})
}

// Run needs the previous process to have exited. start launches the next
// runtime and confirm waits until it serves. After a failure restart launches
// the previous one, once, unless a runtime still holds the data directory.
func (s *WindowsSwitch) Run(ctx context.Context, start, restart func(ctx context.Context, executable string) error, confirm func(context.Context) error) error {
	s.consumed = false
	err := s.run(ctx, start, confirm)
	if err == nil {
		s.Discard()
		return nil
	}
	if !s.recoverable() {
		_ = os.Remove(s.staged())
		return err
	}
	// The expired update deadline can be the failure itself.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	return s.recover(ctx, err, restart)
}

func (s *WindowsSwitch) recover(ctx context.Context, cause error, restart func(context.Context, string) error) error {
	// Follow the installer's lock order. Migration already holds this lock.
	// Keep it across the restart, which itself needs runtime.lock.
	if s.Config != "" && !s.Migration {
		install := flock.New(s.Config + ".install.lock")
		defer func() { _ = install.Close() }()
		if locked, err := install.TryLock(); err != nil || !locked {
			return errors.Join(cause, errors.New("another installation is changing this profile"), err)
		}
	}
	lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lock, err := s.lock(lockCtx)
	if err != nil {
		return errors.Join(cause, fmt.Errorf("the previous runtime was not started: %w", err))
	}
	// A later handoff owns its staged image and failure record too.
	if err = s.checkRequest(); err != nil {
		return errors.Join(cause, fmt.Errorf("skipping restoration: %w", err), lock.Close())
	}
	_ = os.Remove(s.staged())
	executable, err := s.restore(ctx)
	err = errors.Join(err, lock.Close())
	restored := fmt.Errorf("the update to %s failed and "+restoredNotice+": %w", s.Next.Version, cause)
	// The previous runtime reads the record when it starts, so the record comes
	// first. On a full disk the one from Prepare remains.
	var recordErr error
	if err == nil {
		recordErr = s.record(ShortError(restored), true)
		if err = restart(ctx, executable); err != nil {
			err = fmt.Errorf("the previous runtime was restored but not started: %w", err)
		}
	} else {
		err = fmt.Errorf("the previous runtime could not be restored: %w", err)
	}
	if err != nil {
		err = fmt.Errorf("the update to %s failed: %w; %w", s.Next.Version, cause, err)
		recordErr = s.record(ShortError(err), false)
	} else {
		err = restored
	}
	if recordErr != nil {
		err = errors.Join(err, fmt.Errorf("record the failed update: %w", recordErr))
	}
	return err
}

func (s *WindowsSwitch) run(ctx context.Context, start func(context.Context, string) error, confirm func(context.Context) error) error {
	lock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	if err = errors.Join(s.apply(ctx), lock.Close()); err != nil {
		return err
	}
	if err = start(ctx, WindowsRuntimePath(s.Dir)); err != nil {
		return fmt.Errorf("start the new runtime: %w", err)
	}
	return confirm(ctx)
}

func (s *WindowsSwitch) lock(ctx context.Context) (*flock.Flock, error) {
	lock := flock.New(s.path("runtime.lock"))
	locked, err := lock.TryLockContext(ctx, 100*time.Millisecond)
	if err == nil && locked {
		return lock, nil
	}
	_ = lock.Close()
	return nil, errors.Join(errors.New("the runtime data directory is still in use"), err)
}

func (s *WindowsSwitch) checkRequest() error {
	var saved RuntimeBinary
	err := store.Read(s.path(s.Request), &saved)
	if s.consumed && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if s.consumed || saved != s.Next {
		return errors.New("runtime request changed during shutdown")
	}
	return nil
}

func (s *WindowsSwitch) apply(ctx context.Context) error {
	if err := s.checkRequest(); err != nil {
		return err
	}
	if selected, err := s.selected(); err != nil {
		return err
	} else if selected != s.Current {
		return errors.New("runtime selection changed during shutdown")
	}
	if err := ValidateExecutable(ctx, s.Next.Path, s.Next.Version, s.Next.Asset); err != nil {
		return err
	}
	if s.Current != s.Next {
		if err := store.Write(s.path("runtime-previous.json"), s.Current); err != nil {
			return err
		}
	}
	stable := WindowsRuntimePath(s.Dir)
	if Verify(stable, s.image) != nil {
		if err := Verify(s.staged(), s.image); err != nil {
			return fmt.Errorf("staged runtime: %w", err)
		}
		if err := retryBusyFile(ctx, func() error { return store.RenameInDirectory(s.staged(), stable) }); err != nil {
			return err
		}
	}
	if s.Current != s.Next {
		if err := store.Write(s.path("runtime.json"), s.Next); err != nil {
			return err
		}
	}
	if err := store.Write(s.path(RuntimeStartingFile), s.Starting); err != nil {
		return err
	}
	if err := os.Remove(s.path(s.Request)); err != nil {
		return err
	}
	s.consumed = true
	return nil
}

// selected returns Current for a runtime that never saved a selection.
func (s *WindowsSwitch) selected() (RuntimeBinary, error) {
	var selected RuntimeBinary
	err := store.Read(s.path("runtime.json"), &selected)
	if errors.Is(err, os.ErrNotExist) && s.Current.Version == "" {
		return s.Current, nil
	}
	return selected, err
}

// restore selects the previous runtime again and returns its executable. An
// executable that was never replaced is not written, so this works on a full
// disk. The selection returns by rename for the same reason.
func (s *WindowsSwitch) restore(ctx context.Context) (string, error) {
	selected, err := s.selected()
	if err != nil {
		return "", err
	}
	if selected != s.Current && selected != s.Next {
		return "", errors.New("another runtime was selected meanwhile")
	}
	executable := WindowsRuntimePath(s.Dir)
	if s.Current.Version == "" || s.Current == s.Next && Verify(executable, s.image) != nil {
		executable = s.Current.Path
	} else if err = retryBusyFile(ctx, func() error {
		_, err := PrepareWindowsRuntime(s.Dir, s.Current, s.GUI)
		return err
	}); err != nil {
		return "", err
	}
	if selected != s.Current {
		var previous RuntimeBinary
		if store.Read(s.path("runtime-previous.json"), &previous) == nil && previous == s.Current {
			err = store.RenameInDirectory(s.path("runtime-previous.json"), s.path("runtime.json"))
		} else {
			err = store.Write(s.path("runtime.json"), s.Current)
		}
		if err != nil {
			return "", err
		}
	}
	remove := []string{"runtime-previous.json", RuntimeStartingFile}
	if !s.consumed {
		remove = append(remove, s.Request)
	}
	for _, name := range remove {
		if err := os.Remove(s.path(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("remove failed update record", "error", err)
		}
	}
	return executable, nil
}

// retryBusyFile waits for a scanner, or a process that is just exiting, to
// release an executable.
func retryBusyFile(ctx context.Context, operation func() error) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := operation()
		if err == nil || !busyFile(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(250 * time.Millisecond):
		}
	}
}
