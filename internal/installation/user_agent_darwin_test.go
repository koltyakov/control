package installation

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// userAgentFixture installs profile A's LaunchAgent under a temporary HOME.
// Every refusal must happen before launchctl or any file change.
func userAgentFixture(t *testing.T) (home, agent, configA, configB string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	// A regression must not reach the real login session's launchd.
	t.Setenv("PATH", t.TempDir())
	configA, configB = filepath.Join(home, "a", "node.json"), filepath.Join(home, "b", "node.json")
	for _, config := range []string{configA, configB} {
		if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(config, []byte(`{"name":"`+filepath.Base(filepath.Dir(config))+`","dataDir":"state"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	agent, err := servicePath()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(agent), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(agent, []byte(userLaunchPlist("/Users/a/.local/bin/control", configA)), 0600); err != nil {
		t.Fatal(err)
	}
	return home, agent, configA, configB
}

func TestUserLaunchAgentOwnership(t *testing.T) {
	_, agent, configA, configB := userAgentFixture(t)
	missing := filepath.Join(t.TempDir(), "gone", "node.json")
	for _, tc := range []struct {
		name, content, config string
		owned                 bool
		want                  []string
	}{
		{name: "same profile", content: userLaunchPlist("/Users/a/.local/bin/control", configA), config: configA, owned: true},
		{name: "moved launcher", content: userLaunchPlist("/opt/control & tools/control", configA), config: configA, owned: true},
		{name: "unclean config path", content: userLaunchPlist("/bin/control", configA), config: filepath.Dir(configA) + "/./node.json", owned: true},
		{name: "another profile", content: userLaunchPlist("/bin/control", configA), config: configB, want: []string{configA, "already starts profile", "one per login", "left unchanged", "control --config '" + configA + "' service uninstall"}},
		{name: "deleted profile", content: userLaunchPlist("/bin/control", missing), config: configB, want: []string{missing, "no longer exists", "launchctl bootout gui/", "rm '" + agent + "'"}},
		{name: "customized", content: strings.Replace(userLaunchPlist("/bin/control", configB), "<key>RunAtLoad</key><true/>", "<key>RunAtLoad</key><false/>", 1), config: configB, want: []string{"differs from the definition", "left unchanged"}},
		{name: "extra arguments", content: strings.Replace(userLaunchPlist("/bin/control", configB), "<string>node</string>", "<string>--debug</string><string>node</string>", 1), config: configB, want: []string{"differs from the definition"}},
		{name: "malformed", content: "<!-- Managed by control --><plist><dict><key>ProgramArguments</key><array>", config: configB, want: []string{"differs from the definition"}},
		{name: "unmanaged", content: strings.Replace(userLaunchPlist("/bin/control", configB), "<!-- Managed by control -->", "", 1), config: configB, want: []string{"not managed by control"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(agent, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			owned, err := checkUserLaunchAgent(agent, tc.config)
			if tc.want == nil {
				if err != nil || owned != tc.owned {
					t.Fatalf("owned=%t err=%v, want owned=%t", owned, err, tc.owned)
				}
				return
			}
			if err == nil || owned {
				t.Fatalf("accepted %s", tc.name)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error lacks %q: %v", want, err)
				}
			}
		})
	}
	if err := os.Remove(agent); err != nil {
		t.Fatal(err)
	}
	if owned, err := checkUserLaunchAgent(agent, configB); owned || err != nil {
		t.Fatal("a missing agent must be free to install", owned, err)
	}
}

func TestSecondUserProfileKeepsExistingLaunchAgent(t *testing.T) {
	_, agent, configA, configB := userAgentFixture(t)
	original, err := os.ReadFile(agent)
	if err != nil {
		t.Fatal(err)
	}
	unchanged := func(step string) {
		t.Helper()
		current, err := os.ReadFile(agent)
		if err != nil || !bytes.Equal(current, original) {
			t.Fatalf("%s changed profile A's LaunchAgent: %v", step, err)
		}
	}
	ctx := context.Background()
	// Explicit User enrollment and preflight refuse before redemption.
	if err = CheckServiceProfile(configB, "user"); err == nil || !strings.Contains(err.Error(), configA) {
		t.Fatal("explicit User profile check accepted another profile's agent", err)
	}
	unchanged("profile check")
	for _, mode := range []string{"auto", "process"} {
		if err = CheckServiceProfile(configB, mode); err != nil {
			t.Fatalf("%s startup must keep its own handling: %v", mode, err)
		}
	}
	if err = CheckServiceProfile(configA, "user"); err != nil {
		t.Fatal("the owning profile was refused", err)
	}
	if err = installService(ctx, "/Users/b/.local/bin/control", configB); err == nil || !strings.Contains(err.Error(), "already starts profile") {
		t.Fatal("installed a second profile over the existing agent", err)
	}
	unchanged("install")
	if err = Service(ctx, "start", "/Users/b/.local/bin/control", configB, "user"); err == nil || !strings.Contains(err.Error(), "already starts profile") {
		t.Fatal("service start replaced the existing agent", err)
	}
	unchanged("service start")
	if _, err = os.Stat(filepath.Join(filepath.Dir(configB), "state", "installation.json")); !os.IsNotExist(err) {
		t.Fatal("refused start recorded an installation", err)
	}
	if err = uninstallService(ctx, configB); err == nil || !strings.Contains(err.Error(), "already starts profile") {
		t.Fatal("another profile's uninstall removed the existing agent", err)
	}
	unchanged("uninstall")
	// The owner can still remove its own registration.
	if err = uninstallService(ctx, configA); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(agent); !os.IsNotExist(err) {
		t.Fatal("owning profile could not remove its agent", err)
	}
}
