package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/installation"
)

// captureRun runs the CLI in process and returns everything a user would see.
func captureRun(t *testing.T, args []string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	f, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, f
	err = run(ctx, args)
	os.Stdout, os.Stderr = stdout, stderr
	output, readErr := os.ReadFile(f.Name())
	if readErr != nil {
		t.Fatal(readErr)
	}
	return string(output), err
}

// The flag package prints every default in its usage text, so a credential used
// as a default reaches the terminal, shell logs and CI output.
func TestHelpAndBadFlagsNeverPrintCredentials(t *testing.T) {
	// Some commands check the caller's role before parsing their flags.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/auth" {
			t.Errorf("command acted before parsing its flags: %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"role":"superuser"}`))
	}))
	defer server.Close()
	gateway := server.URL
	saved := map[string]string{
		"node token": "saved-node-token-0123456789", "login": "saved-login-key-0123456789", "update authorization": "saved-update-key-0123456789",
	}
	credentials := []string{"CONTROL_USER_KEY", "CONTROL_SUPERUSER_KEY", "CONTROL_TOKEN", "CONTROL_RELEASE_TOKEN", "CONTROL_METRICS_TOKEN"}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CONTROL_HOME", home)
	config := filepath.Join(home, "node.json")
	t.Setenv("CONTROL_CONFIG", config)
	t.Setenv("CONTROL_GATEWAY", "")
	t.Setenv("CONTROL_API", "")
	if err := createNodeConfig(config, "flag-test", gateway, saved["node token"], "127.0.0.1:1", false); err != nil {
		t.Fatal(err)
	}
	if err := installation.SaveAdmin(installation.AdminProfile{Gateway: gateway, Key: saved["login"]}); err != nil {
		t.Fatal(err)
	}
	if err := installation.SaveUpdateAdmin(installation.AdminProfile{Gateway: gateway, Key: saved["update authorization"]}); err != nil {
		t.Fatal(err)
	}
	// Every command that parses its own flags, except those of an activated
	// Vault. Parsing fails before any of them acts.
	commands := [][]string{
		{}, {"login"}, {"setup"}, {"enroll"}, {"service", "status"}, {"install-self"}, {"install-mcp", "opencode"}, {"install-skill", "opencode"},
		{"gateway"}, {"gateway", "backup", "create"}, {"gateway", "backup", "verify"}, {"node"},
		{"keys", "create"}, {"users", "admin", "name"}, {"console", "password"},
		{"machines"}, {"machines", "add", "name"}, {"machines", "proxies", "enable", "name"}, {"machines", "rename", "name", "other"}, {"machines", "label", "name"},
		{"update"}, {"upgrade"}, {"update", "push"}, {"update", "authorize"},
		{"secrets", "set", "name"}, {"secrets", "list"}, {"secrets", "delete", "name"}, {"secrets", "policy", "name"},
		{"system", "node"}, {"exec", "node"}, {"task", "start", "node"}, {"task", "logs", "node", "id"}, {"task", "list", "node"}, {"task", "get", "node", "id"}, {"task", "cancel", "node", "id"},
		{"artifact", "get", "node", "id", "path"}, {"artifact", "list", "node"}, {"upload", "start", "node", "local", "remote"}, {"tunnel", "start", "node", "host:1"}, {"tunnel", "node", "host:1"},
		{"dashboard"}, {"speedtest", "node"}, {"diagnostics", "node"}, {"wake", "node"}, {"runbooks"}, {"browser", "run", "node"}, {"browser", "view", "node"}, {"screen", "host", "node"}, {"screen", "run", "node"}, {"screen", "view", "node"},
		{"doctor"}, {"event", "read", "node"}, {"monitor", "list", "node"}, {"clipboard", "paste", "node"}, {"completion"},
	}
	for _, selected := range credentials {
		for _, command := range commands {
			for _, flag := range []string{"--help", "--no-such-flag"} {
				args := append(append([]string{}, command...), flag)
				t.Run(selected+"/"+strings.Join(args, " "), func(t *testing.T) {
					// One credential at a time: the first one set hides the others.
					for _, name := range credentials {
						t.Setenv(name, "")
					}
					secret := "environment-secret-for-" + strings.ToLower(selected)
					t.Setenv(selected, secret)
					output, err := captureRun(t, args)
					if err != nil {
						output += err.Error()
					}
					if flag != "--help" && !strings.Contains(output, "flag provided but not defined") && !strings.HasPrefix(output, "usage: control users admin") {
						t.Errorf("did not reach this command's flags: %s", output)
					}
					if strings.Contains(output, secret) {
						t.Errorf("printed the value of %s", selected)
					}
					for name, value := range saved {
						if strings.Contains(output, value) {
							t.Errorf("printed the saved %s", name)
						}
					}
				})
			}
		}
	}
}

func TestLoginCredentialPrecedence(t *testing.T) {
	var used string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Replacing a saved login checks the previous key afterwards.
		if used == "" {
			used = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		_, _ = w.Write([]byte(`{"role":"user"}`))
	}))
	defer server.Close()
	for _, test := range []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{"user key first", map[string]string{"CONTROL_USER_KEY": "user", "CONTROL_SUPERUSER_KEY": "super", "CONTROL_TOKEN": "token"}, nil, "user"},
		{"then superuser key", map[string]string{"CONTROL_SUPERUSER_KEY": "super", "CONTROL_TOKEN": "token"}, nil, "super"},
		{"then token", map[string]string{"CONTROL_TOKEN": "token"}, nil, "token"},
		{"flag before environment", map[string]string{"CONTROL_USER_KEY": "user"}, []string{"--api-key", "flag"}, "flag"},
		{"environment before saved login", map[string]string{"CONTROL_USER_KEY": "user"}, nil, "user"},
		{"saved login last", nil, nil, "saved"},
		{"empty flag is not replaced", map[string]string{"CONTROL_USER_KEY": "user"}, []string{"--api-key", ""}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("CONTROL_HOME", t.TempDir())
			for _, name := range []string{"CONTROL_USER_KEY", "CONTROL_SUPERUSER_KEY", "CONTROL_TOKEN", "CONTROL_GATEWAY"} {
				t.Setenv(name, test.env[name])
			}
			if err := installation.SaveAdmin(installation.AdminProfile{Gateway: server.URL, Key: "saved"}); err != nil {
				t.Fatal(err)
			}
			// Standard input that is not a terminal never prompts.
			stdin := os.Stdin
			null, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}
			os.Stdin = null
			defer func() { os.Stdin = stdin; _ = null.Close() }()
			used = ""
			err = loginCLI(t.Context(), append([]string{"--gateway", server.URL}, test.args...), filepath.Join(t.TempDir(), "node.json"))
			if (err != nil) != (test.want == "") || used != test.want {
				t.Fatalf("login used %q, want %q: %v", used, test.want, err)
			}
		})
	}
}

// The global token keeps its precedence without being a printable default.
func TestGlobalTokenPrecedence(t *testing.T) {
	var used string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		used = strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
		http.Error(w, "fixture", http.StatusForbidden)
	}))
	defer server.Close()
	home := t.TempDir()
	t.Setenv("CONTROL_HOME", home)
	t.Setenv("CONTROL_CONFIG", filepath.Join(home, "node.json"))
	t.Setenv("CONTROL_API", server.URL)
	t.Setenv("CONTROL_TOKEN", "environment")
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"call", "node", "system.info"}, "environment"},
		{[]string{"--token", "flag", "call", "node", "system.info"}, "flag"},
		{[]string{"--token", "", "call", "node", "system.info"}, ""},
	} {
		used = "unset"
		if _, err := captureRun(t, test.args); err == nil {
			t.Fatalf("fixture call succeeded: %q", test.args)
		}
		if used != test.want {
			t.Fatalf("%q used token %q, want %q", test.args, used, test.want)
		}
	}
}
