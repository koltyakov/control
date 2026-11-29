package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/installation"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
)

// systemCompanion holds the privileged operations used to prepare an installed
// System worker as a Hybrid companion. Tests replace the host-specific steps.
type systemCompanion struct {
	goos string
	// executable returns the verified installer copy running this command.
	executable func() (string, error)
	// checkPath requires a root-owned path that only root can change.
	checkPath func(ctx context.Context, binary, path string) error
	// serviceMode reads the profile's saved startup selection.
	serviceMode func(config string) (string, error)
	// install copies the executable into dir and returns the installed path.
	install func(ctx context.Context, dir string) (string, error)
	// checkAPI reports a local API address held by another process.
	checkAPI func(ctx context.Context, cfg node.Config, id *identity.Identity) error
	// activity reads the running System's local activity snapshot.
	activity func(ctx context.Context, cfg node.Config) (model.NodeActivitySnapshot, error)
	// service runs a System startup operation for the profile.
	service func(ctx context.Context, operation, binary, config string) error
}

// Run locally from root-owned, checksum-verified installer staging. Keep the
// existing identity, credential, directories and profile-scoped startup job.
func prepareSystemCompanion(ctx context.Context, config, expectedID string) error {
	return hostSystemCompanion().prepare(ctx, config, expectedID)
}

func hostSystemCompanion() systemCompanion {
	return systemCompanion{
		goos:       runtime.GOOS,
		executable: os.Executable,
		checkPath: func(ctx context.Context, binary, path string) error {
			return installation.CheckHybridSystem(ctx, binary, path, "system")
		},
		serviceMode: func(config string) (string, error) { return installation.ServiceMode(config, "") },
		install: func(ctx context.Context, dir string) (string, error) {
			if err := os.Setenv("CONTROL_INSTALL_DIR", dir); err != nil {
				return "", err
			}
			return installation.InstallSystemSelf(ctx)
		},
		checkAPI: installation.CheckLocalAPI,
		activity: func(ctx context.Context, cfg node.Config) (model.NodeActivitySnapshot, error) {
			var snapshot model.NodeActivitySnapshot
			c := client.Client{URL: installation.API(cfg), Token: cfg.Token}
			return snapshot, c.Call(ctx, "", "activities.list", model.ActivityQuery{}, &snapshot)
		},
		service: func(ctx context.Context, operation, binary, config string) error {
			return installation.Service(ctx, operation, binary, config, "system")
		},
	}
}

func (s systemCompanion) prepare(ctx context.Context, config, expectedID string) error {
	if s.goos == "windows" || !filepath.IsAbs(config) || filepath.Clean(config) != config {
		return errors.New("a protected absolute Unix System profile path is required")
	}
	self, err := s.executable()
	if err != nil {
		return err
	}
	if err = s.checkPath(ctx, self, config); err != nil {
		return err
	}
	lock := flock.New(config + ".install.lock")
	held, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !held {
		return errors.New("installation already running")
	}
	defer func() { _ = lock.Close() }()
	mode, err := s.serviceMode(config)
	if err != nil {
		return err
	}
	if mode != "system" {
		return errors.New("the selected profile does not have installed System startup")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(config), "pending-enrollment.json")); err == nil {
		return errors.New("finish the System profile's pending enrollment before extending it")
	} else if !os.IsNotExist(err) {
		return err
	}
	cfg, err := node.LoadConfig(config)
	if err != nil {
		return err
	}
	if err = s.checkPath(ctx, self, filepath.Join(cfg.DataDir, "identity.key")); err != nil {
		return err
	}
	id, err := identity.Load(cfg.DataDir)
	if err != nil {
		return err
	}
	if id.ID != expectedID {
		return errors.New("the selected System profile does not match the invitation's machine")
	}
	dest := filepath.Join(filepath.Dir(config), "hybrid-bin")
	if err = os.MkdirAll(dest, 0700); err != nil {
		return err
	}
	if err = s.checkPath(ctx, self, dest); err != nil {
		return err
	}
	binary, err := s.install(ctx, dest)
	if err != nil {
		return err
	}
	if err = s.checkPath(ctx, binary, config); err != nil {
		return err
	}
	next := cfg
	next.Listen = hybridSystemListen
	if err = s.checkAPI(ctx, next, id); err != nil {
		return err
	}
	// A prepared profile is already the companion. A retry only restarts it.
	if !cfg.HybridSystem {
		if err = s.requireIdle(ctx, cfg); err != nil {
			return err
		}
		if err = s.service(ctx, "stop", binary, config); err != nil {
			return err
		}
		if _, err = configureHybridSystem(config); err != nil {
			return err
		}
	}
	return s.service(ctx, "start", binary, config)
}

// requireIdle refuses to stop a System worker with admitted work. This is a
// check, not a reservation: run the installer while the worker is idle.
func (s systemCompanion) requireIdle(ctx context.Context, cfg node.Config) error {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snapshot, err := s.activity(probe, cfg)
	if err != nil {
		// A stopped worker has nothing to interrupt. A running worker whose
		// activity cannot be read is treated as busy.
		lock := flock.New(filepath.Join(cfg.DataDir, "runtime.lock"))
		defer func() { _ = lock.Close() }()
		if held, lockErr := lock.TryLock(); lockErr == nil && held {
			return nil
		}
		return fmt.Errorf("could not confirm the System worker is idle; nothing was changed: %w", err)
	}
	if busy := activeWork(snapshot); busy != "" {
		return fmt.Errorf("the System worker has %s; nothing was changed. Wait until it is idle, then rerun the same command", busy)
	}
	return nil
}

func activeWork(s model.NodeActivitySnapshot) string {
	if n := len(s.Active) + s.Omitted; n != 0 {
		return fmt.Sprintf("%d active operation(s), including tasks, sessions, transfers or tunnels", n)
	}
	if s.LeaseOwner != "" {
		return "an active lease"
	}
	return ""
}
