//go:build !windows

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/koltyakov/control/internal/update"
)

func withManagedNodeProfile(ctx context.Context, _ string) context.Context { return ctx }
func legacyManagedRuntime(context.Context) bool                            { return managedChild }

func managedLaunchPath(dir, _ string) (string, error) {
	// Exec the canonical path so the new process recognizes itself even if
	// the profile was opened through a symlink (e.g. /var on macOS).
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	runtimeDir := filepath.Join(dir, "runtime")
	info, err := os.Lstat(runtimeDir)
	if err == nil && !info.IsDir() {
		return "", fmt.Errorf("managed runtime is not a directory: %s", runtimeDir)
	}
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return filepath.Join(runtimeDir, "control"), nil
}

type unixManagedHandoff struct {
	ctx               context.Context
	dir               string
	args, environment []string
	current, next     runtimeBinary
	unlock            func() error
}

func prepareManagedHandoff(ctx context.Context, dir string, args []string, current, next runtimeBinary, unlock func() error) (managedHandoff, error) {
	return &unixManagedHandoff{ctx: ctx, dir: dir, args: append([]string(nil), args...), environment: os.Environ(), current: current, next: next, unlock: unlock}, nil
}

func (h *unixManagedHandoff) abort() {}

func (h *unixManagedHandoff) commit() error {
	if err := h.ctx.Err(); err != nil {
		return err
	}
	if err := update.ValidateExecutable(h.ctx, h.next.Path, h.next.Version, h.next.Asset); err != nil {
		return err
	}
	path, err := managedLaunchPath(h.dir, h.next.Path)
	if err != nil {
		return err
	}
	same, err := sameExecutable(h.next.Path, path)
	if err != nil {
		return err
	}
	if !same {
		if err := publishLaunchCopy(path, h.next); err != nil {
			return err
		}
	}
	if h.current != h.next {
		if err := update.SaveRuntimeSwitch(h.dir, h.current, h.next); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(h.dir, "runtime-request.json")); err != nil {
		return err
	}
	// No service work remains. The new image reacquires runtime.lock before
	// opening state or listeners. exec preserves PID 1, service-manager tracking,
	// the execution account, working directory and standard streams.
	if err := h.unlock(); err != nil {
		return err
	}
	return syscall.Exec(path, append([]string{path}, h.args...), h.environment)
}

// The profile lock covers publication. Keep the versioned source in the
// selection records so replacing the launch copy does not overwrite recovery.
func publishLaunchCopy(path string, source runtimeBinary) error {
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0100 != 0 && update.Verify(path, source.Asset) == nil {
		return nil
	}
	f, err := os.Open(source.Path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return update.SaveBinary(f, path, source.Asset)
}
