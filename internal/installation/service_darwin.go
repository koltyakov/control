package installation

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/koltyakov/control/internal/node"
)

func detach(cmd *exec.Cmd)         { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
func addUserPath(dir string) error { return nil }

const userLabel = "com.koltyakov.control"

// Keep the plist paths stable for ownership checks. macOS caches the signer
// under the old label even when the association is added and the job reloaded.
func appLabel(label string) string {
	if label == userLabel {
		return macBundleID + ".node"
	}
	return macBundleID + strings.TrimPrefix(label, userLabel)
}

func associatedPlist(label, original string) string {
	return strings.Replace(original, "<key>Label</key><string>"+label+"</string>",
		"<key>Label</key><string>"+appLabel(label)+"</string>\n<key>AssociatedBundleIdentifiers</key><string>"+macBundleID+"</string>", 1)
}

func installedLabel(label string, data []byte) string {
	if bytes.Contains(data, []byte("<key>Label</key><string>"+appLabel(label)+"</string>")) {
		return appLabel(label)
	}
	return label
}

// User uninstall and retirement remove the file before the graceful stop.
// Only the loaded job still knows which generation it came from.
func bootoutRemoved(ctx context.Context, path, target string) error {
	for _, name := range []string{target, filepath.Dir(target) + "/" + appLabel(filepath.Base(target))} {
		out, err := exec.CommandContext(ctx, "launchctl", "print", name).Output()
		if err == nil && bytes.Contains(out, []byte("\n\tpath = "+path+"\n")) {
			return run(ctx, "launchctl", "bootout", name)
		}
	}
	return ctx.Err()
}

func finishUninstall(ctx context.Context) error {
	path, err := servicePath()
	if err != nil {
		return err
	}
	return bootoutRemoved(ctx, path, fmt.Sprintf("gui/%d/%s", os.Getuid(), userLabel))
}
func servicePath() (string, error) {
	home, err := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", "com.koltyakov.control.plist"), err
}
func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
func checkUserStartup(ctx context.Context) error {
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	if err := run(ctx, "launchctl", "print", domain); err != nil {
		return fmt.Errorf("user startup needs this user's desktop login session; log in at the Mac first: %w", err)
	}
	return nil
}
func UserStartupWarning() string { return "" }
func installService(ctx context.Context, binary, config string) error {
	path, err := servicePath()
	if err != nil {
		return err
	}
	// The login has one agent label. Never take it over from another profile.
	if _, err = checkUserLaunchAgent(path, config); err != nil {
		return err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	return launchdLoad(ctx, domain, userLabel, path, binary, userLaunchPlist(binary, config))
}

// launchdLoad writes a managed plist and loads it. A loaded job keeps the
// definition it was bootstrapped with, so a changed plist is booted out and
// bootstrapped again; an unchanged one is only kickstarted.
func launchdLoad(ctx context.Context, domain, label, path, binary, original string) error {
	return loadMacJob(ctx, domain, label, path, binary, original, macAppArchive != "", registerControlApp)
}

func loadMacJob(ctx context.Context, domain, label, path, binary, original string, signed bool, register func(context.Context, string, bool) error) error {
	if err := checkManaged(path); err != nil {
		return err
	}
	old, _ := os.ReadFile(path)
	previous := domain + "/" + installedLabel(label, old)
	target := domain + "/" + label
	content := []byte(original)
	if signed {
		target = domain + "/" + appLabel(label)
		content = []byte(associatedPlist(label, original))
	}
	if len(old) == 0 {
		previous = target
	}
	if previous != target && exec.CommandContext(ctx, "launchctl", "print", target).Run() == nil {
		return fmt.Errorf("cannot migrate launchd service: %s is already loaded", target)
	}
	if signed {
		if err := register(ctx, binary, domain == "system"); err != nil {
			return fmt.Errorf("register Control.app: %w", err)
		}
	}
	loaded := exec.CommandContext(ctx, "launchctl", "print", previous).Run() == nil
	if loaded && len(old) == 0 {
		return fmt.Errorf("refusing to replace loaded job %s without its managed plist", previous)
	}
	if loaded && bytes.Equal(old, content) {
		return run(ctx, "launchctl", "kickstart", target)
	}
	if err := writeManaged(path, content); err != nil {
		return err
	}
	if loaded {
		if err := run(ctx, "launchctl", "bootout", previous); err != nil {
			return errors.Join(err, writeManaged(path, old))
		}
	}
	if err := bootstrap(ctx, domain, path); err != nil {
		if len(old) == 0 || bytes.Equal(old, content) {
			return err
		}
		if restore := writeManaged(path, old); restore != nil || !loaded {
			return errors.Join(err, restore)
		}
		return errors.Join(err, bootstrap(ctx, domain, path))
	}
	return nil
}

func bootstrap(ctx context.Context, domain, path string) error {
	// bootout returns before launchd forgets the job; bootstrap can briefly
	// fail until it has.
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := run(ctx, "launchctl", "bootstrap", domain, path)
		if err == nil || ctx.Err() != nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func userLaunchPlist(binary, config string) string {
	log := xmlText(filepath.Join(filepath.Dir(config), "node.log"))
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!-- Managed by control -->
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>com.koltyakov.control</string>
<key>ProgramArguments</key><array><string>%s</string><string>node</string><string>--config</string><string>%s</string></array>
<key>EnvironmentVariables</key><dict><key>CONTROL_TOKEN</key><string></string></dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
<key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string></dict></plist>
`, xmlText(binary), xmlText(config), log, log)
}
func uninstallService(ctx context.Context, config string) error {
	path, err := servicePath()
	if err != nil {
		return err
	}
	if owned, err := checkUserLaunchAgent(path, config); err != nil || !owned {
		return err
	}
	// Remove the login entry first; the local API stops the process gracefully.
	if err = os.Remove(path); err != nil {
		return err
	}
	return nil
}

// checkUserStartupRegistration refuses an explicit User installation before
// credentials are issued or an invitation is redeemed, when this login's agent
// belongs to another profile. Automatic startup keeps its process fallback.
func checkUserStartupRegistration(config, mode string) error {
	if mode != "user" {
		return nil
	}
	path, err := servicePath()
	if err != nil {
		return err
	}
	_, err = checkUserLaunchAgent(path, config)
	return err
}

// checkUserLaunchAgent reports whether the login's managed agent starts config.
// Like the Linux user unit, it rejects an agent for another profile or one that
// differs from the generated definition, leaving that file untouched.
func checkUserLaunchAgent(path, config string) (bool, error) {
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !hasManagedMarker(content) {
		return false, fmt.Errorf("existing User LaunchAgent is not managed by control and was left unchanged: %s. Remove or rename it yourself only if nothing else needs it", path)
	}
	args, err := launchAgentArguments(content)
	label := installedLabel(userLabel, content)
	if err != nil || len(args) != 4 || args[1] != "node" || args[2] != "--config" || !filepath.IsAbs(args[0]) || !filepath.IsAbs(args[3]) || !matchesUserPlist(content, args[0], args[3]) {
		return false, fmt.Errorf("the User LaunchAgent %s differs from the definition Control generates and was left unchanged. Check what it starts; if nothing needs it, remove it with: launchctl bootout gui/%d/%s; rm %s. Then rerun this command", path, os.Getuid(), label, posixQuote(path))
	}
	if filepath.Clean(args[3]) != filepath.Clean(config) {
		return false, foreignLaunchAgentError(path, args[3], label)
	}
	return true, nil
}

func matchesUserPlist(content []byte, binary, config string) bool {
	original := userLaunchPlist(binary, config)
	return string(content) == original || string(content) == associatedPlist(userLabel, original)
}

func foreignLaunchAgentError(path, other, label string) error {
	if _, err := os.Stat(other); err != nil {
		return fmt.Errorf("this login's Control User LaunchAgent %s starts profile %s, which no longer exists. The agent was left unchanged. If nothing still uses it, remove it with: launchctl bootout gui/%d/%s; rm %s. Then rerun this command", path, other, os.Getuid(), label, posixQuote(path))
	}
	return fmt.Errorf("this login's Control User LaunchAgent %s already starts profile %s. macOS allows one per login, and it was left unchanged. Keep using that profile, or remove its startup first with: control --config %s service uninstall (unregistering that machine also removes it). To run another profile, use a separate macOS user or process startup", path, other, posixQuote(other))
}

func posixQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'" }

// launchAgentArguments returns the ProgramArguments strings of a plist.
func launchAgentArguments(content []byte) ([]string, error) {
	decoder := xml.NewDecoder(bytes.NewReader(content))
	pending := ""
	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		start, ok := token.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local == "key" {
			if err = decoder.DecodeElement(&pending, &start); err != nil {
				return nil, err
			}
			continue
		}
		if pending != "ProgramArguments" {
			pending = ""
			continue
		}
		if start.Name.Local != "array" {
			return nil, errors.New("ProgramArguments is not an array")
		}
		var array struct {
			Strings []string `xml:"string"`
		}
		if err = decoder.DecodeElement(&array, &start); err != nil {
			return nil, err
		}
		return array.Strings, nil
	}
}

func systemLaunchPlist(binary, config string) string {
	label := "com.koltyakov.control." + systemServiceID(config)
	log := xmlText(filepath.Join(filepath.Dir(config), "node.log"))
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!-- Managed by control -->
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>%s</string>
<key>ProgramArguments</key><array><string>%s</string><string>node</string><string>--config</string><string>%s</string></array>
<key>EnvironmentVariables</key><dict><key>CONTROL_TOKEN</key><string></string></dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
<key>StandardOutPath</key><string>%s</string><key>StandardErrorPath</key><string>%s</string></dict></plist>
`, label, xmlText(binary), xmlText(config), log, log)
}

const systemHome = "/Library/Application Support/control"

func systemPlistPath(config string) string {
	return filepath.Join("/Library/LaunchDaemons", "com.koltyakov.control."+systemServiceID(config)+".plist")
}

func registeredSystemLauncher(config string) (string, bool) {
	content, err := os.ReadFile(systemPlistPath(config))
	if err != nil {
		return "", false
	}
	return systemPlistLauncher(content, config)
}

func systemPlistLauncher(content []byte, config string) (string, bool) {
	args, err := launchAgentArguments(content)
	if err != nil || !hasManagedMarker(content) || len(args) != 4 || args[3] != config {
		return "", false
	}
	return args[0], true
}

func systemService(ctx context.Context, operation, binary, config string, _ node.Config) error {
	path := systemPlistPath(config)
	label := strings.TrimSuffix(filepath.Base(path), ".plist")
	if operation == "start" {
		return launchdLoad(ctx, "system", label, path, binary, systemLaunchPlist(binary, config))
	}
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	target := "system/" + installedLabel(label, content)
	if exec.CommandContext(ctx, "launchctl", "print", target).Run() == nil {
		if err := run(ctx, "launchctl", "bootout", target); err != nil {
			return err
		}
	}
	if operation == "uninstall" {
		return os.Remove(path)
	}
	return nil
}
