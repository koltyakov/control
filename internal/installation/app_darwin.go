package installation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const macBundleID = "one.varro.control"

type macCommand func(context.Context, string, ...string) error

// The app is shared by profiles. System jobs need a machine-wide bundle that
// Launch Services can discover at future logins, including after a headless install.
func registerControlApp(ctx context.Context, binary string, system bool) error {
	dir := "/Applications"
	if !system && os.Geteuid() != 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		dir = filepath.Join(home, "Applications")
	}
	return publishControlApp(ctx, binary, dir, macAppArchive, macAppTeam, run)
}

func publishControlApp(ctx context.Context, binary, dir, archive, team string, command macCommand) error {
	// macOS only attributes a legacy job when the job executable and the
	// registered app have the same team. Never run the CLI to identify it.
	requirement := `anchor apple generic and certificate leaf[subject.OU] = "` + team + `"`
	verify := func(path, id string) error {
		return command(ctx, "/usr/bin/codesign", "--verify", "--strict", `-R=identifier "`+id+`" and `+requirement, path)
	}
	if err := verify(binary, "com.koltyakov.control"); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(dir, ".control-install-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	zip := filepath.Join(stage, "app.zip")
	if err = os.WriteFile(zip, []byte(archive), 0600); err != nil {
		return err
	}
	if err = command(ctx, "/usr/bin/ditto", "-x", "-k", zip, stage); err != nil {
		return err
	}
	next := filepath.Join(stage, "Control.app")
	dest := filepath.Join(dir, "Control.app")
	if err = verify(next, macBundleID); err != nil {
		return err
	}
	// Never overwrite a different Control.app. Swap directories atomically so
	// a failed registration can restore the previous signed app.
	flags := uint32(unix.RENAME_EXCL)
	if info, statErr := os.Lstat(dest); statErr == nil {
		if !info.IsDir() {
			return fmt.Errorf("expected an app directory at %s", dest)
		}
		if err = verify(dest, macBundleID); err != nil {
			return err
		}
		flags = unix.RENAME_SWAP
	} else if !os.IsNotExist(statErr) {
		return statErr
	}
	if err = unix.RenamexNp(next, dest, flags); err != nil {
		return err
	}
	if err = command(ctx, filepath.Join(dest, "Contents/MacOS/Control"), "--register"); err != nil {
		if rollback := unix.RenamexNp(dest, next, flags); rollback != nil {
			stage = "" // Keep the backup if the swap could not be undone.
			return errors.Join(err, fmt.Errorf("restore Control.app from %s: %w", next, rollback))
		}
		return err
	}
	return nil
}
