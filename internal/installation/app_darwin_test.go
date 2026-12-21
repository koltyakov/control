package installation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestControlAppPublication(t *testing.T) {
	for _, fault := range []string{"", "launcher", "staged", "foreign", "register"} {
		t.Run("failure="+fault, func(t *testing.T) {
			dir := t.TempDir()
			app := filepath.Join(dir, "Control.app")
			if err := os.Mkdir(app, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(app, "old"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			var checks []string
			rejected := errors.New("rejected")
			command := func(_ context.Context, name string, args ...string) error {
				var step string
				switch name {
				case "/usr/bin/codesign":
					path := args[len(args)-1]
					id := "one.varro.control"
					step = "staged"
					switch path {
					case "/bin/control":
						step, id = "launcher", "com.koltyakov.control"
					case app:
						step = "foreign"
					}
					if !strings.Contains(args[2], `identifier "`+id+`" and anchor apple generic and certificate leaf[subject.OU] = "AAAAAAAAAA"`) {
						t.Fatalf("missing identity check: %v", args)
					}
				case "/usr/bin/ditto":
					if data, err := os.ReadFile(args[2]); err != nil || string(data) != "payload" {
						t.Fatal("wrong app archive", err)
					}
					return os.Mkdir(filepath.Join(args[3], "Control.app"), 0700)
				case filepath.Join(app, "Contents/MacOS/Control"):
					if strings.Join(args, " ") != "--register" {
						t.Fatal(args)
					}
					step = "register"
				default:
					t.Fatal("unexpected tool", name)
				}
				checks = append(checks, step)
				if step == fault {
					return rejected
				}
				return nil
			}
			err := publishControlApp(t.Context(), "/bin/control", dir, "payload", "AAAAAAAAAA", command)
			if fault == "" {
				if err != nil || strings.Join(checks, " ") != "launcher staged foreign register" {
					t.Fatal(checks, err)
				}
			} else if !errors.Is(err, rejected) || checks[len(checks)-1] != fault {
				t.Fatal(checks, err)
			}
			if _, err = os.Stat(filepath.Join(app, "old")); (err == nil) != (fault != "") {
				t.Fatalf("wrong app after publication: %v", err)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 1 || files[0].Name() != "Control.app" {
				t.Fatal(files, err)
			}
		})
	}
}

func TestMacJobAttribution(t *testing.T) {
	const binary = "/bin/control"
	const config = "/profiles/Control & tools/node.json"
	for _, tc := range []struct{ domain, label, plist, want string }{
		{"gui/501", userLabel, userLaunchPlist(binary, config), "one.varro.control.node"},
		{"system", userLabel + "." + systemServiceID(config), systemLaunchPlist(binary, config), "one.varro.control." + systemServiceID(config)},
		{"gui/501", userLabel + ".tunnels." + profileName(config), tunnelLaunchPlist(binary, config), "one.varro.control.tunnels." + profileName(config)},
	} {
		t.Run(tc.label, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("PATH", home)
			t.Setenv("HOME", home)
			path := filepath.Join(home, tc.label+".plist")
			t.Setenv("PLIST", path)
			t.Setenv("LOADED", tc.domain+"/"+tc.label)
			// Only this fake launchctl is on PATH. It models one loaded job.
			const stub = `#!/bin/sh
if [ "$1" = print ]; then
  [ "$2" = "$LOADED" ] || exit 1
  printf 'job = {\n\tpath = %s\n}\n' "$PLIST"
else
  echo "$*" >> "$HOME/calls"
fi
`
			if err := os.WriteFile(filepath.Join(home, "launchctl"), []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.plist), 0600); err != nil {
				t.Fatal(err)
			}
			read := func(file string) string {
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			load := func(signed bool, register func(context.Context, string, bool) error) error {
				return loadMacJob(t.Context(), tc.domain, tc.label, path, binary, tc.plist, signed, register)
			}
			rejected := errors.New("registration failed")
			if err := load(true, func(context.Context, string, bool) error { return rejected }); !errors.Is(err, rejected) || read(path) != tc.plist {
				t.Fatal("registration failure disturbed the existing job", err)
			}
			registered := false
			if err := load(true, func(_ context.Context, exe string, system bool) error {
				registered = exe == binary && system == (tc.domain == "system") && read(path) == tc.plist
				return nil
			}); err != nil || !registered {
				t.Fatal("app must be registered before publishing the plist", err)
			}
			updated := read(path)
			if !strings.Contains(updated, "<key>AssociatedBundleIdentifiers</key><string>one.varro.control</string>") ||
				!strings.Contains(updated, "<key>Label</key><string>"+tc.want+"</string>") ||
				installedLabel(tc.label, []byte(updated)) != tc.want {
				t.Fatal(updated)
			}
			if tc.label == userLabel {
				if owned, err := checkUserLaunchAgent(path, config); err != nil || !owned {
					t.Fatal("signed agent ownership", err)
				}
				if _, err := checkUserLaunchAgent(path, "/foreign"); err == nil {
					t.Fatal("accepted another profile")
				}
				if matchesUserPlist([]byte(strings.Replace(updated, "one.varro.control</string>", "other</string>", 1)), binary, config) {
					t.Fatal("accepted modified attribution")
				}
			}
			target := tc.domain + "/" + tc.want
			t.Setenv("LOADED", target)
			if err := load(true, func(context.Context, string, bool) error { return nil }); err != nil {
				t.Fatal(err)
			}
			if err := bootoutRemoved(t.Context(), path, tc.domain+"/"+tc.label); err != nil {
				t.Fatal(err)
			}
			if err := load(false, nil); err != nil || read(path) != tc.plist {
				t.Fatal("unsigned fallback", err)
			}
			bootstrap := "bootstrap " + tc.domain + " " + path + "\n"
			want := "bootout " + tc.domain + "/" + tc.label + "\n" + bootstrap + "kickstart " + target + "\nbootout " + target + "\nbootout " + target + "\n" + bootstrap
			if got := read(filepath.Join(home, "calls")); got != want {
				t.Fatalf("unexpected launchctl changes: %s", got)
			}
		})
	}
}
