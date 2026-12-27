//go:build !windows

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Runs as root in the Compose test container.
func TestSystemInstallRefusesUserWritableLauncherFirst(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	root, err := os.MkdirTemp("/var/lib", "control-startup-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	home, profile := filepath.Join(root, "home"), filepath.Join(root, "profile")
	if err := os.Mkdir(home, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(home, 1000, 1000); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("gateway was contacted before the refusal: %s %s", r.Method, r.URL.Path)
		http.Error(w, "fixture", http.StatusForbidden)
	}))
	defer server.Close()
	config := filepath.Join(profile, "node.json")
	t.Setenv("CONTROL_HOME", profile)
	t.Setenv("CONTROL_INSTALL_DIR", filepath.Join(home, ".local", "bin"))
	t.Setenv("CONTROL_USER_KEY", "fixture-key")
	link := server.URL + "/install/ticket"
	for name, run := range map[string]func() error{
		"setup": func() error {
			return setupCLI(t.Context(), []string{"--gateway", server.URL, "--name", "startup-test", "--service", "system"}, config)
		},
		"enroll": func() error { return enrollCLI(t.Context(), []string{"--url", link, "--service", "system"}, config) },
		"preflight": func() error {
			return enrollCLI(t.Context(), []string{"--url", link, "--service", "system", "--preflight"}, config)
		},
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), home+" belongs to user ID 1000") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, path := range []string{profile, filepath.Join(home, ".local")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("refused installation created %s: %v", path, err)
		}
	}
}
