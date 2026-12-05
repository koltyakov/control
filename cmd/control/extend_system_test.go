package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
)

type companionFixture struct {
	dir, config string
	id          *identity.Identity
	steps       systemCompanion
	calls       *[]string
}

// newCompanionFixture has an installed, idle standalone System profile.
func newCompanionFixture(t *testing.T) companionFixture {
	t.Helper()
	dir := t.TempDir()
	config := filepath.Join(dir, "node.json")
	profile := `{"name":"existing","gateway":"https://gateway.test","token":"local-api","dataDir":"state","workDir":"work","listen":"127.0.0.1:7331","futureSetting":{"keep":true}}`
	if err := os.WriteFile(config, []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := identity.Load(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatal(err)
	}
	calls := &[]string{}
	record := func(call string) { *calls = append(*calls, call) }
	steps := systemCompanion{
		goos:        "linux",
		executable:  func() (string, error) { return filepath.Join(dir, "staging", "control"), nil },
		checkPath:   func(context.Context, string, string) error { return nil },
		serviceMode: func(string) (string, error) { return "system", nil },
		install: func(_ context.Context, target string) (string, error) {
			record("install")
			return filepath.Join(target, "control"), nil
		},
		checkAPI: func(_ context.Context, cfg node.Config, _ *identity.Identity) error {
			record("api " + cfg.Listen)
			return nil
		},
		activity: func(context.Context, node.Config) (model.NodeActivitySnapshot, error) {
			record("activity")
			return model.NodeActivitySnapshot{}, nil
		},
		service: func(_ context.Context, operation, binary, _ string) error {
			if binary != filepath.Join(dir, "hybrid-bin", "control") {
				return errors.New("service used an unprotected binary: " + binary)
			}
			record(operation)
			return nil
		},
	}
	return companionFixture{dir: dir, config: config, id: id, steps: steps, calls: calls}
}

func (f companionFixture) profile(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func (f companionFixture) prepare(t *testing.T) error {
	t.Helper()
	*f.calls = nil
	return f.steps.prepare(t.Context(), f.config, f.id.ID)
}

func TestPrepareSystemCompanionRetainsProfile(t *testing.T) {
	f := newCompanionFixture(t)
	if err := f.prepare(t); err != nil {
		t.Fatal(err)
	}
	if want := []string{"install", "api 127.0.0.1:7332", "activity", "stop", "start"}; !slices.Equal(*f.calls, want) {
		t.Fatalf("calls %v, want %v", *f.calls, want)
	}
	cfg, err := node.LoadConfig(f.config)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.HybridSystem || !cfg.InstructionOnly || cfg.Listen != hybridSystemListen || cfg.Name != "existing" || cfg.Token != "local-api" || cfg.DataDir != filepath.Join(f.dir, "state") {
		t.Fatalf("profile not retained as a companion: %+v", cfg)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(f.profile(t), &fields); err != nil || !model.SameJSON(fields["futureSetting"], json.RawMessage(`{"keep":true}`)) {
		t.Fatal("unknown profile settings lost", err)
	}
	retained, err := identity.Load(cfg.DataDir)
	if err != nil || retained.ID != f.id.ID {
		t.Fatal("System identity changed", err)
	}
	info, err := os.Stat(filepath.Join(f.dir, "hybrid-bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm() != 0700 {
		t.Fatal("unexpected binary directory mode", info.Mode())
	}
}

func TestPrepareSystemCompanionRetriesInterruptedPreparation(t *testing.T) {
	t.Run("start failed", func(t *testing.T) {
		f := newCompanionFixture(t)
		service := f.steps.service
		failed := false
		f.steps.service = func(ctx context.Context, operation, binary, config string) error {
			if operation == "start" && !failed {
				failed = true
				return errors.New("interrupted")
			}
			return service(ctx, operation, binary, config)
		}
		if err := f.prepare(t); err == nil {
			t.Fatal("interrupted start reported success")
		}
		prepared := f.profile(t)
		// The prepared profile is restarted without another stop or idle check.
		if err := f.prepare(t); err != nil {
			t.Fatal(err)
		}
		if want := []string{"install", "api 127.0.0.1:7332", "start"}; !slices.Equal(*f.calls, want) {
			t.Fatalf("retry calls %v, want %v", *f.calls, want)
		}
		if !bytes.Equal(prepared, f.profile(t)) {
			t.Fatal("retry rewrote the prepared profile")
		}
	})
	t.Run("stop failed", func(t *testing.T) {
		f := newCompanionFixture(t)
		original := f.profile(t)
		service := f.steps.service
		failed := false
		f.steps.service = func(ctx context.Context, operation, binary, config string) error {
			if operation == "stop" && !failed {
				failed = true
				return errors.New("stop failed")
			}
			return service(ctx, operation, binary, config)
		}
		if err := f.prepare(t); err == nil {
			t.Fatal("failed stop reported success")
		}
		if !bytes.Equal(original, f.profile(t)) {
			t.Fatal("profile changed before System stopped")
		}
		if err := f.prepare(t); err != nil {
			t.Fatal(err)
		}
		if want := []string{"install", "api 127.0.0.1:7332", "activity", "stop", "start"}; !slices.Equal(*f.calls, want) {
			t.Fatalf("retry calls %v, want %v", *f.calls, want)
		}
	})
}

func TestPrepareSystemCompanionRequiresIdleSystem(t *testing.T) {
	unreachable := func(context.Context, node.Config) (model.NodeActivitySnapshot, error) {
		return model.NodeActivitySnapshot{}, errors.New("connection refused")
	}
	for _, tc := range []struct {
		name     string
		activity func(context.Context, node.Config) (model.NodeActivitySnapshot, error)
		running  bool
		want     string
	}{
		{name: "active task", activity: func(context.Context, node.Config) (model.NodeActivitySnapshot, error) {
			return model.NodeActivitySnapshot{Active: []model.Activity{{ID: "task", Kind: "task"}}}, nil
		}, want: "1 active operation"},
		{name: "untracked operation", activity: func(context.Context, node.Config) (model.NodeActivitySnapshot, error) {
			return model.NodeActivitySnapshot{Omitted: 2}, nil
		}, want: "2 active operation"},
		{name: "lease", activity: func(context.Context, node.Config) (model.NodeActivitySnapshot, error) {
			return model.NodeActivitySnapshot{LeaseOwner: "orchestrator"}, nil
		}, want: "active lease"},
		{name: "running but unreadable", activity: unreachable, running: true, want: "could not confirm"},
		{name: "stopped", activity: unreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCompanionFixture(t)
			f.steps.activity = tc.activity
			if tc.running {
				runtime := flock.New(filepath.Join(f.dir, "state", "runtime.lock"))
				if held, err := runtime.TryLock(); err != nil || !held {
					t.Fatal("could not hold the runtime lock", err)
				}
				defer func() { _ = runtime.Close() }()
			}
			original := f.profile(t)
			err := f.prepare(t)
			if tc.want == "" {
				if err != nil || !slices.Contains(*f.calls, "stop") {
					t.Fatal("stopped System was not prepared", err, *f.calls)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if slices.Contains(*f.calls, "stop") || slices.Contains(*f.calls, "start") || !bytes.Equal(original, f.profile(t)) {
				t.Fatal("busy System was changed", *f.calls)
			}
		})
	}
}

func TestPrepareSystemCompanionRejectsUnsafeProfiles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *companionFixture) (config, expected string)
		want  string
	}{
		{name: "windows", setup: func(_ *testing.T, f *companionFixture) (string, string) {
			f.steps.goos = "windows"
			return f.config, f.id.ID
		}, want: "absolute Unix System profile"},
		{name: "relative path", setup: func(_ *testing.T, f *companionFixture) (string, string) {
			return "node.json", f.id.ID
		}, want: "absolute Unix System profile"},
		{name: "unclean path", setup: func(_ *testing.T, f *companionFixture) (string, string) {
			return f.dir + "/./node.json", f.id.ID
		}, want: "absolute Unix System profile"},
		{name: "unprotected profile", setup: func(_ *testing.T, f *companionFixture) (string, string) {
			f.steps.checkPath = func(_ context.Context, _, path string) error {
				if path == f.config {
					return errors.New("hybrid system path must be root-owned")
				}
				return nil
			}
			return f.config, f.id.ID
		}, want: "root-owned"},
		{name: "unprotected identity", setup: func(_ *testing.T, f *companionFixture) (string, string) {
			f.steps.checkPath = func(_ context.Context, _, path string) error {
				if strings.HasSuffix(path, "identity.key") {
					return errors.New("hybrid system path must be root-owned")
				}
				return nil
			}
			return f.config, f.id.ID
		}, want: "root-owned"},
		{name: "concurrent installation", setup: func(t *testing.T, f *companionFixture) (string, string) {
			lock := flock.New(f.config + ".install.lock")
			if held, err := lock.TryLock(); err != nil || !held {
				t.Fatal("could not hold the installation lock", err)
			}
			t.Cleanup(func() { _ = lock.Close() })
			return f.config, f.id.ID
		}, want: "installation already running"},
		{name: "user startup", setup: func(_ *testing.T, f *companionFixture) (string, string) {
			f.steps.serviceMode = func(string) (string, error) { return "user", nil }
			return f.config, f.id.ID
		}, want: "does not have installed System startup"},
		{name: "pending enrollment", setup: func(t *testing.T, f *companionFixture) (string, string) {
			if err := os.WriteFile(filepath.Join(f.dir, "pending-enrollment.json"), []byte(`{}`), 0600); err != nil {
				t.Fatal(err)
			}
			return f.config, f.id.ID
		}, want: "pending enrollment"},
		{name: "other machine", setup: func(_ *testing.T, f *companionFixture) (string, string) {
			return f.config, identity.NewID()
		}, want: "does not match the invitation's machine"},
		{name: "install failed", setup: func(_ *testing.T, f *companionFixture) (string, string) {
			f.steps.install = func(context.Context, string) (string, error) { return "", errors.New("disk full") }
			return f.config, f.id.ID
		}, want: "disk full"},
		{name: "companion port busy", setup: func(_ *testing.T, f *companionFixture) (string, string) {
			f.steps.checkAPI = func(context.Context, node.Config, *identity.Identity) error {
				return errors.New("local API address 127.0.0.1:7332 is in use by another process")
			}
			return f.config, f.id.ID
		}, want: "7332 is in use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCompanionFixture(t)
			original := f.profile(t)
			config, expected := tc.setup(t, &f)
			*f.calls = nil
			err := f.steps.prepare(t.Context(), config, expected)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if slices.Contains(*f.calls, "stop") || slices.Contains(*f.calls, "start") || !bytes.Equal(original, f.profile(t)) {
				t.Fatal("rejected preparation changed the System", *f.calls)
			}
		})
	}
}

func TestExtensionRequiresFreshUserProfile(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "node.json")
	if err := checkFreshExtensionProfile(config, pendingEnrollment{}); err != nil {
		t.Fatal(err)
	}
	err := checkFreshExtensionProfile(config, pendingEnrollment{URL: "https://gateway.test/install/other"})
	if err == nil || !strings.Contains(err.Error(), "pending installation") || !strings.Contains(err.Error(), "CONTROL_CONFIG") {
		t.Fatal("pending installation accepted or unexplained", err)
	}
	if err = os.WriteFile(config, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	err = checkFreshExtensionProfile(config, pendingEnrollment{})
	if err == nil || !strings.Contains(err.Error(), config) || !strings.Contains(err.Error(), "CONTROL_CONFIG") || !strings.Contains(err.Error(), "unregister") {
		t.Fatal("existing User profile accepted or unexplained", err)
	}
}
