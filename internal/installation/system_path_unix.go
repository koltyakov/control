//go:build !windows

package installation

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/koltyakov/control/internal/node"
)

// CheckSystemStartup refuses to register System startup that another user could
// change, before credentials are issued or an invitation is redeemed.
func CheckSystemStartup(config, mode string) error {
	if mode != "system" {
		return nil
	}
	binary, err := BinPath()
	if err != nil {
		return err
	}
	if config, err = filepath.Abs(config); err != nil {
		return err
	}
	cfg, err := node.LoadConfig(config)
	if os.IsNotExist(err) {
		cfg.DataDir = filepath.Join(filepath.Dir(config), "state")
	} else if err != nil {
		return err
	}
	return errors.Join(checkSystemLauncher(binary), checkSystemProfile(config, cfg))
}

// checkSystemStart keeps an existing registration working and only warns about
// it. A new launcher or profile must be changeable by root alone.
func checkSystemStart(binary, config string, cfg node.Config) error {
	registered, exists := registeredSystemLauncher(config)
	launcher, profile := checkSystemLauncher(binary), checkSystemProfile(config, cfg)
	if exists {
		if profile != nil {
			fmt.Fprintln(os.Stderr, "Warning:", profile)
			profile = nil
		}
		if launcher != nil && registered == binary {
			fmt.Fprintln(os.Stderr, "Warning:", launcher)
			launcher = nil
		}
	}
	return errors.Join(launcher, profile)
}

func checkSystemLauncher(binary string) error {
	if err := checkRootOnlyPath(binary, os.Lstat, os.Readlink); err != nil {
		return fmt.Errorf("system startup would run %s as root, but %w. Install Control in a root-owned directory, for example with CONTROL_INSTALL_DIR=/usr/local/bin, or use User startup", binary, err)
	}
	return nil
}

func checkSystemProfile(config string, cfg node.Config) error {
	// The launcher runs managed updates from the data directory.
	for _, path := range []string{config, filepath.Join(cfg.DataDir, "runtime", "control")} {
		if err := checkRootOnlyPath(path, os.Lstat, os.Readlink); err != nil {
			return fmt.Errorf("system startup would trust %s as root, but %w. Set CONTROL_HOME to a root-owned directory such as %s, or use User startup", path, err, systemHome)
		}
	}
	return nil
}

// checkRootOnlyPath walks path from the root, through symlinks, and names the
// first component that a user other than root can change. Components that do not
// exist yet are left to root, which owns the directory they will be created in.
func checkRootOnlyPath(path string, lstat func(string) (os.FileInfo, error), readlink func(string) (string, error)) error {
	pending, current := path, "/"
	for links := 0; ; {
		info, err := lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			// Only the directory's owner could replace the link, and that
			// directory has already been checked.
			target, err := readlink(current)
			if err != nil {
				return err
			}
			if links++; links > 40 {
				return fmt.Errorf("%s has too many symbolic links", path)
			}
			current = filepath.Dir(current)
			if filepath.IsAbs(target) {
				current = "/"
			}
			pending = target + "/" + pending
		} else if err = checkRootOnly(current, info); err != nil {
			return err
		}
		pending = strings.TrimLeft(pending, "/")
		if pending == "" {
			return nil
		}
		name, rest, _ := strings.Cut(pending, "/")
		current, pending = filepath.Join(current, name), rest
	}
}

func checkRootOnly(path string, info os.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("the owner of %s is unknown", path)
	}
	switch {
	case stat.Uid != 0:
		return fmt.Errorf("%s belongs to user ID %d", path, stat.Uid)
	case info.Mode().Perm()&0002 != 0:
		return fmt.Errorf("%s is writable by every user", path)
	case info.Mode().Perm()&0020 != 0 && stat.Gid != 0:
		return fmt.Errorf("%s is writable by group ID %d", path, stat.Gid)
	}
	return nil
}
