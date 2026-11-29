package enrollment

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/koltyakov/control/internal/update"
)

func extensionInvitation(platform, sha string) Invitation {
	return Invitation{ID: "fixture", HybridID: "fixture", HybridRole: "user", ServiceMode: "hybrid", ExtendSystem: strings.Repeat("c", 64), Asset: update.Asset{OS: platform, Arch: "arm64", SHA256: sha}}
}

func TestExtensionInstallerUsesOnlyTheUserTicket(t *testing.T) {
	for _, platform := range []string{"linux", "darwin"} {
		link := "https://gateway.example/install/" + strings.Repeat("a", 43)
		script, err := Script(extensionInvitation(platform, strings.Repeat("a", 64)), link)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{SystemTicket(strings.Repeat("a", 43)), "/hybrid/", "--hybrid-system", "system_installed"} {
			if strings.Contains(script, forbidden) {
				t.Fatalf("%s extension installer refers to a new companion: %q", platform, forbidden)
			}
		}
		features := strings.Index(script, `"extendSystem":true`)
		preflight := strings.Index(script, "--preflight")
		prepare := strings.Index(script, "__extend-system")
		enroll := strings.LastIndex(script, "enroll --url")
		if features < 0 || features > preflight || preflight > prepare || prepare > enroll {
			t.Fatalf("%s extension installer order: features=%d preflight=%d prepare=%d enroll=%d", platform, features, preflight, prepare, enroll)
		}
		if !strings.Contains(script, "CONTROL_SYSTEM_CONFIG") || !strings.Contains(script, "env -i") {
			t.Fatalf("%s extension installer lost its profile selection or clean privileged environment", platform)
		}
		if runtime.GOOS != "windows" {
			cmd := exec.Command("bash", "-n")
			cmd.Stdin = strings.NewReader(script)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("invalid %s Bash: %s %v", platform, output, err)
			}
		}
	}
}

// The fixture runs the generated command with stubbed sudo and platform tools.
// It never requests real elevation or writes privileged paths.
func TestExtensionInstallerFlow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Bash fixture runs on Unix")
	}
	for _, platform := range []string{"linux", "darwin"} {
		for _, scenario := range []string{"fresh", "custom-profile", "retry", "preflight-rejected", "old-installer", "tampered", "root"} {
			t.Run(platform+"/"+scenario, func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				staging, profiles, cwd := filepath.Join(root, "staging"), filepath.Join(root, "profiles"), filepath.Join(root, "cwd")
				for _, dir := range []string{staging, profiles, cwd} {
					if err := os.MkdirAll(dir, 0700); err != nil {
						t.Fatal(err)
					}
				}
				calls := filepath.Join(root, "calls")
				// The privileged step runs with a cleared environment, so the
				// fixture binary records to a path fixed in its own content.
				binary := fmt.Sprintf(`#!/usr/bin/env bash
set -euo pipefail
printf '%%s\n' "$*" >> %[1]s
case "${1:-}" in
__installer-features)
  if [ -e %[2]s ]; then echo '{"gatewayProxy":true}'; else echo '{"extendSystem":true,"gatewayProxy":true}'; fi ;;
__extend-system)
  env | sort > %[3]s
  if [ -e %[4]s ]; then echo 'System worker is busy' >&2; exit 1; fi ;;
*)
  if [[ " $* " == *' --preflight '* ]] && [ -e %[5]s ]; then echo 'User profile already exists' >&2; exit 1; fi ;;
esac
`, ShellQuote(calls), ShellQuote(filepath.Join(root, "old-installer")), ShellQuote(filepath.Join(root, "extend-env")), ShellQuote(filepath.Join(root, "fail-extend")), ShellQuote(filepath.Join(root, "fail-preflight")))
				if err := os.WriteFile(filepath.Join(cwd, "control"), []byte(binary), 0700); err != nil {
					t.Fatal(err)
				}
				marker := map[string]string{"retry": "fail-extend", "preflight-rejected": "fail-preflight", "old-installer": "old-installer"}[scenario]
				if marker != "" {
					if err := os.WriteFile(filepath.Join(root, marker), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				link := "https://gateway.example/install/ticket"
				script, err := Script(extensionInvitation(platform, Hash(binary)), link)
				if err != nil {
					t.Fatal(err)
				}
				script = strings.NewReplacer("staging=/root;", "staging="+ShellQuote(staging)+";", "staging=/private/var/root;", "staging="+ShellQuote(staging)+";", "/var/lib/control", profiles, "/Library/Application Support/control", profiles).Replace(script)
				uid := "1000"
				if scenario == "root" {
					uid = "0"
				}
				harness := fmt.Sprintf(`
uname() { if [ "$1" = -s ]; then echo %s; else echo arm64; fi; }
sysctl() { echo 1; }
id() { echo %s; }
curl() { echo 'unexpected download' >&2; return 1; }
# A swapped copy must fail the privileged checksum before it executes.
sudo() { if [ "$FIXTURE_SCENARIO" = tampered ]; then { cat; printf '# swapped\n'; } | "$@"; else "$@"; fi; }
`, map[string]string{"linux": "Linux", "darwin": "Darwin"}[platform], uid)
				run := func() (string, error) {
					cmd := exec.CommandContext(t.Context(), "bash", "-c", harness+script)
					cmd.Dir = cwd
					cmd.Env = append(os.Environ(), "HOME="+filepath.Join(root, "home"), "CONTROL_TOKEN=must-not-leak", "FIXTURE_SCENARIO="+scenario)
					if scenario == "custom-profile" {
						cmd.Env = append(cmd.Env, "CONTROL_SYSTEM_CONFIG=/opt/control/node.json")
					}
					output, err := cmd.CombinedOutput()
					return string(output), err
				}
				output, runErr := run()
				read := func() string {
					data, err := os.ReadFile(calls)
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					return string(data)
				}
				config := filepath.Join(profiles, "node.json")
				if scenario == "custom-profile" {
					config = "/opt/control/node.json"
				}
				prepare := "__extend-system " + config + " " + strings.Repeat("c", 64)
				enroll := "enroll --url " + link + " --service user\n"
				switch scenario {
				case "root":
					if runErr == nil || !strings.Contains(output, "must run as the intended user") || read() != "" {
						t.Fatalf("root installation must stop before running anything: %v\n%s%s", runErr, output, read())
					}
					return
				case "old-installer":
					if runErr == nil || !strings.Contains(output, "supporting System extension") || strings.Contains(read(), "enroll") {
						t.Fatalf("installer without extension support continued: %v\n%s%s", runErr, output, read())
					}
					return
				case "preflight-rejected", "tampered":
					want := map[string]string{"preflight-rejected": "User profile already exists"}[scenario]
					if runErr == nil || !strings.Contains(output, want) || strings.Contains(read(), "__extend-system") || strings.Contains(read(), enroll) {
						t.Fatalf("%s must stop before System preparation: %v\n%s%s", scenario, runErr, output, read())
					}
					return
				case "retry":
					if runErr == nil || !strings.Contains(output, "System worker is busy") || strings.Contains(read(), enroll) {
						t.Fatalf("failed System preparation must stop before User enrollment: %v\n%s%s", runErr, output, read())
					}
					// Rerunning the same command repeats the preflight and preparation.
					if err = os.Remove(filepath.Join(root, "fail-extend")); err != nil {
						t.Fatal(err)
					}
					if err = os.Remove(calls); err != nil {
						t.Fatal(err)
					}
					output, runErr = run()
				}
				if runErr != nil {
					t.Fatalf("installer: %v\n%s", runErr, output)
				}
				got := read()
				preflight := strings.Index(got, "enroll --url "+link+" --preflight --service user")
				prepared := strings.Index(got, prepare+"\n")
				enrolled := strings.Index(got, enroll)
				if preflight < 0 || prepared < preflight || enrolled < prepared || strings.Count(got, "__extend-system") != 1 {
					t.Fatalf("installer order wrong:\n%s", got)
				}
				environment, err := os.ReadFile(filepath.Join(root, "extend-env"))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(environment), "CONTROL_TOKEN") || strings.Contains(string(environment), "FIXTURE_") || !strings.Contains(string(environment), "HOME="+staging+"\n") {
					t.Fatalf("privileged step inherited the user's environment:\n%s", environment)
				}
				if leftovers, _ := filepath.Glob(filepath.Join(staging, "control-extend.*")); len(leftovers) != 0 {
					t.Fatalf("privileged staging copy not removed: %v", leftovers)
				}
			})
		}
	}
}
