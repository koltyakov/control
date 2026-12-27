package installation

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/node"
	"github.com/koltyakov/control/internal/store"
)

// Runs as root in the Compose test container. A fake systemctl keeps the real
// service manager out of it.
func TestSystemStartupRefusesUserWritableLauncher(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	root, err := os.MkdirTemp("/var/lib", "control-startup-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	tools, calls := filepath.Join(root, "tools"), filepath.Join(root, "calls")
	home, profile := filepath.Join(root, "home"), filepath.Join(root, "profile")
	for _, dir := range []string{tools, filepath.Join(home, ".local", "bin"), profile} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chown(home, 1000, 1000); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho \"$@\" >> '" + calls + "'\n"
	if err := os.WriteFile(filepath.Join(tools, "systemctl"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tools+":/usr/bin:/bin")
	binary, config := filepath.Join(home, ".local", "bin", "control"), filepath.Join(profile, "node.json")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := node.Config{Name: "startup-test", Gateway: "http://127.0.0.1:1", Token: "fixture", Listen: "127.0.0.1:1", DataDir: filepath.Join(profile, "state"), WorkDir: filepath.Join(profile, "work")}
	if _, err := identity.Load(cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(config, cfg); err != nil {
		t.Fatal(err)
	}
	unit := systemUnitPath(config)
	t.Cleanup(func() { _ = os.Remove(unit) })
	start := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		return Service(ctx, "start", binary, config, "system")
	}

	err = start()
	if err == nil || !strings.Contains(err.Error(), home+" ") {
		t.Errorf("start with a launcher below a user's home: %v", err)
	}
	for _, path := range []string{unit, calls, config + ".startup.json", binary + ".profiles", installationRecord(cfg)} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("refused registration left %s: %v", path, err)
		}
	}

	// The same launcher keeps working when it was registered before the check.
	if err := os.MkdirAll(filepath.Dir(unit), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte(systemdSystemUnit(binary, config)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := start(); err == nil || !strings.Contains(err.Error(), "did not become available") {
		t.Errorf("existing registration was not started: %v", err)
	}
	if data, err := os.ReadFile(calls); err != nil || !strings.Contains(string(data), "enable --now "+filepath.Base(unit)) {
		t.Errorf("existing registration did not reach systemd: %s, %v", data, err)
	}
	for _, operation := range []string{"stop", "uninstall"} {
		if err := Service(t.Context(), operation, binary, config, "system"); err != nil {
			t.Errorf("%s of the existing registration: %v", operation, err)
		}
	}
	if _, err := os.Lstat(unit); !os.IsNotExist(err) {
		t.Errorf("uninstall kept the unit: %v", err)
	}
}
