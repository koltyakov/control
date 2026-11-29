package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/store"
	"github.com/koltyakov/control/internal/update"
)

// Older installed launchers still invoke __managed. Retain their request/EOF
// contract until the installed launcher and startup registration are refreshed.
var managedChild bool

type runtimeBinary = update.RuntimeBinary

type managedHandoff interface {
	commit() error
	abort()
}

type managedHandoffFactory func(context.Context, string, []string, runtimeBinary, runtimeBinary, func() error) (managedHandoff, error)

// managed runs the service in this process. Only a verified update can request
// replacement, and replacement happens after all service-owned cleanup returns.
func managed(ctx context.Context, dir string, args []string, service func(context.Context, func(string) error) error) error {
	return managedWithHandoff(ctx, dir, args, service, prepareManagedHandoff)
}

func managedWithHandoff(ctx context.Context, dir string, args []string, service func(context.Context, func(string) error) error, prepare managedHandoffFactory) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	request := filepath.Join(dir, "runtime-request.json")
	if legacyManagedRuntime(ctx) {
		handled, migrationErr := migrateLegacyManaged(ctx, dir, args)
		if handled {
			return migrationErr
		}
		return legacyManaged(ctx, request, service, migrationErr)
	}
	lock := flock.New(filepath.Join(dir, "runtime.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("runtime data directory is already in use")
	}
	defer func() { _ = lock.Close() }()
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	current := runtimeBinary{Path: executable}
	if err = store.Read(filepath.Join(dir, "runtime.json"), &current); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil && current.Version == "" {
		// Older supervisors retained their initial launcher without metadata in
		// runtime-previous.json. A manually restored selection still selects that
		// executable, rather than silently running whichever CLI was invoked.
		current, err = inspectBinary(ctx, current.Path)
		if err != nil {
			return err
		}
		if err = store.Write(filepath.Join(dir, "runtime.json"), current); err != nil {
			return err
		}
	}
	if current.Version != "" {
		if err = update.ValidateExecutable(ctx, current.Path, current.Version, current.Asset); err != nil {
			return fmt.Errorf("saved runtime: %w", err)
		}
		relocate, err := managedRelocation(dir, executable)
		if err != nil {
			return err
		}
		software := buildinfo.Current()
		if relocate || software.Version != current.Version || !update.Matches(software, current.Asset) {
			// Startup may enter through the installed CLI or an older updater's
			// versioned path, even when it already has the selected bytes.
			// Select the persisted runtime without leaving a resident launcher.
			if err = store.Write(request, current); err != nil {
				return err
			}
			handoff, err := prepare(ctx, dir, args, current, current, lock.Close)
			if err != nil {
				return err
			}
			defer handoff.abort()
			return handoff.commit()
		}
	}
	if err = os.Remove(request); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	serviceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var handoff managedHandoff
	err = service(withManagedReady(serviceCtx, dir), func(path string) error {
		mu.Lock()
		defer mu.Unlock()
		if handoff != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		next, err := inspectBinary(ctx, path)
		if err != nil {
			return err
		}
		if err = store.Write(request, next); err != nil {
			return err
		}
		handoff, err = prepare(ctx, dir, args, current, next, lock.Close)
		if err != nil {
			_ = os.Remove(request)
			return err
		}
		cancel()
		return nil
	})
	mu.Lock()
	defer mu.Unlock()
	if handoff == nil {
		return err
	}
	defer handoff.abort()
	if err != nil {
		return fmt.Errorf("service shutdown before update: %w", err)
	}
	if ctx.Err() != nil {
		return nil // An explicit stop/shutdown must not restart the service.
	}
	return handoff.commit()
}

func legacyManaged(ctx context.Context, request string, service func(context.Context, func(string) error) error, migrationErr error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	requested := false
	return service(ctx, func(path string) error {
		mu.Lock()
		defer mu.Unlock()
		if requested {
			return nil
		}
		binary, err := inspectBinary(ctx, path)
		if err != nil {
			return err
		}
		if migrationErr != nil && binary.Version == buildinfo.Current().Version {
			return migrationErr
		}
		if err = store.Write(request, binary); err != nil {
			return err
		}
		requested = true
		cancel()
		return nil
	})
}

// managedRelocation reports whether startup must hand off to the stable launch
// path before serving. The handoff execs that path, so the replacement must
// recognize itself there; otherwise it would re-exec without ever serving.
func managedRelocation(dir, executable string) (bool, error) {
	launch, err := managedLaunchPath(dir, executable)
	if err != nil {
		return false, err
	}
	same, err := sameExecutable(executable, launch)
	if err != nil {
		return false, fmt.Errorf("compare running executable with %s: %w", launch, err)
	}
	return !same, nil
}

// sameExecutable reports whether running is the launch file under its stable
// name and directory. os.Executable can spell the exec path differently, for
// example through a symlinked parent or /var versus /private/var, so files and
// directories are compared by identity rather than by string. A hard link with
// another name or directory is not equivalent. A missing or non-regular launch
// entry is not equivalent either; publication creates or replaces it. Other
// errors are returned so startup fails visibly instead of re-executing.
func sameExecutable(running, launch string) (bool, error) {
	if running == launch {
		return true, nil
	}
	if filepath.Base(running) != filepath.Base(launch) {
		return false, nil
	}
	target, err := os.Lstat(launch)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !target.Mode().IsRegular() {
		return false, nil
	}
	self, err := os.Stat(running)
	if err != nil {
		return false, err
	}
	if !os.SameFile(self, target) {
		return false, nil
	}
	runningDir, err := os.Stat(filepath.Dir(running))
	if err != nil {
		return false, err
	}
	launchDir, err := os.Stat(filepath.Dir(launch))
	if err != nil {
		return false, err
	}
	return os.SameFile(runningDir, launchDir), nil
}

func inspectBinary(ctx context.Context, path string) (runtimeBinary, error) {
	return update.InspectRuntime(ctx, path)
}
