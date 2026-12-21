// control-bundle builds cross-platform bundles consumed by the update API.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/update"
)

func main() {
	if err := build(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func build() error {
	now := time.Now().UTC()
	dir := flag.String("out", "dist", "bundle directory")
	check := flag.Bool("check", false, "verify an existing bundle in --out and exit")
	binary := flag.String("binary", "", "build a single native executable instead of a bundle")
	macApp := flag.String("mac-app", "", "signed Control.app ZIP to embed in a single Darwin executable")
	signedDarwin := flag.Bool("signed-darwin", false, "use notarized Darwin files already in --out and verify the signing job digests")
	repository := flag.String("repository", "", "embedded GitHub owner/repository; defaults to the source repository")
	version := flag.String("version", "", "version override (default: git describe --tags --always --dirty, or dev)")
	platforms := flag.String("platforms", "linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64,windows/arm64", "comma-separated OS/architecture pairs")
	flag.Parse()
	if *check {
		return checkBundle(*dir)
	}
	if *version == "" {
		*version = sourceVersion()
	}
	if *repository == "" {
		*repository = sourceRepository()
	}
	if !repositoryPattern.MatchString(*repository) {
		return fmt.Errorf("invalid GitHub repository %q", *repository)
	}
	ldflags := "-s -w -X github.com/koltyakov/control/internal/buildinfo.Version=" + *version +
		" -X github.com/koltyakov/control/internal/buildinfo.ReleaseRepo=" + *repository +
		" -X github.com/koltyakov/control/internal/buildinfo.BuildTime=" + now.Format(time.RFC3339Nano)
	manifest := update.Manifest{Version: *version, CreatedAt: now}
	if *binary != "" {
		*platforms = envOr("GOOS", runtime.GOOS) + "/" + envOr("GOARCH", runtime.GOARCH)
	}
	for _, platform := range strings.Split(*platforms, ",") {
		parts := strings.Split(platform, "/")
		if len(parts) != 2 {
			return fmt.Errorf("invalid platform %q", platform)
		}
		manifest.Assets = append(manifest.Assets, update.Asset{OS: parts[0], Arch: parts[1], File: update.AssetName(parts[0], parts[1]), Size: 1, SHA256: strings.Repeat("0", 64)})
	}
	if err := manifest.Validate(); err != nil {
		return err
	}
	assets, err := os.MkdirTemp("", "control-bundle-assets-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(assets) }()
	if *macApp != "" && (*binary == "" || manifest.Assets[0].OS != "darwin") {
		return fmt.Errorf("--mac-app requires a single Darwin --binary")
	}
	overlay, err := buildOverlay(assets, *macApp)
	if err != nil {
		return err
	}
	windowsCompiler := sync.OnceValues(func() (bundleCompiler, error) {
		return windowsBuildCompiler(overlay)
	})
	compile := func(path string, asset update.Asset) error {
		compiler := bundleCompiler{overlay: overlay}
		if asset.OS == "windows" {
			var err error
			compiler, err = windowsCompiler()
			if err != nil {
				return err
			}
		}
		return compiler.build(path, asset.OS, asset.Arch, ldflags)
	}
	if *binary != "" {
		return compile(*binary, manifest.Assets[0])
	}
	if err := os.MkdirAll(*dir, 0700); err != nil {
		return err
	}
	var checksums strings.Builder
	for i := range manifest.Assets {
		a := &manifest.Assets[i]
		path := filepath.Join(*dir, a.File)
		prebuilt := *signedDarwin && a.OS == "darwin"
		if !prebuilt {
			fmt.Fprintln(os.Stderr, "building", a.OS+"/"+a.Arch)
			if err := compile(path, *a); err != nil {
				return err
			}
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		hash := sha256.New()
		a.Size, err = io.Copy(hash, f)
		_ = f.Close()
		if err != nil {
			return err
		}
		a.SHA256 = hex.EncodeToString(hash.Sum(nil))
		if prebuilt && a.SHA256 != os.Getenv("SIGNED_"+strings.ToUpper(a.Arch)+"_SHA256") {
			return fmt.Errorf("missing or mismatched notarized digest for %s", a.File)
		}
		fmt.Fprintf(&checksums, "%s  %s\n", a.SHA256, a.File)
	}
	if err := os.WriteFile(filepath.Join(*dir, "checksums.txt"), []byte(checksums.String()), 0600); err != nil {
		return err
	}
	b, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(*dir, "control-manifest.json"), append(b, '\n'), 0600)
}

type bundleCompiler struct {
	overlay            string
	privateGOROOT      string
	checkWindowsMemory bool
}

func (c bundleCompiler) command(args ...string) *exec.Cmd {
	if c.privateGOROOT == "" {
		return exec.Command("go", args...)
	}
	goName := "go"
	if runtime.GOOS == "windows" {
		goName += ".exe"
	}
	cmd := exec.Command(filepath.Join(c.privateGOROOT, "bin", goName), args...)
	// Use the selected toolchain's copy without auto-selecting the cached
	// original again. Keep the same module cache for project dependencies.
	cmd.Env = append(os.Environ(), "GOROOT="+c.privateGOROOT, "GOTOOLCHAIN=local")
	return cmd
}

func (c bundleCompiler) build(path, osName, arch, ldflags string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	cmd := c.command("build", "-overlay", c.overlay, "-trimpath", "-ldflags", ldflags, "-o", path, "./cmd/control")
	cmd.Env = append(cmd.Environ(), "CGO_ENABLED=0", "GOOS="+osName, "GOARCH="+arch)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	if c.checkWindowsMemory {
		return checkWindowsImageMemory(path)
	}
	return nil
}

func checkBundle(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, "control-manifest.json"))
	if err != nil {
		return err
	}
	var manifest update.Manifest
	if err = json.Unmarshal(data, &manifest); err != nil {
		return err
	}
	if err = manifest.Validate(); err != nil {
		return err
	}
	var checksums strings.Builder
	for _, asset := range manifest.Assets {
		if err = update.Verify(filepath.Join(dir, asset.File), asset); err != nil {
			return fmt.Errorf("%s: %w", asset.File, err)
		}
		fmt.Fprintf(&checksums, "%s  %s\n", asset.SHA256, asset.File)
	}
	data, err = os.ReadFile(filepath.Join(dir, "checksums.txt"))
	if err != nil {
		return err
	}
	if string(data) != checksums.String() {
		return fmt.Errorf("checksums.txt does not match the manifest")
	}
	return nil
}

var repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func sourceVersion() string {
	if output, err := exec.Command("git", "describe", "--tags", "--always", "--dirty").Output(); err == nil {
		if version := strings.TrimSpace(string(output)); version != "" {
			return version
		}
	}
	return "dev"
}

func sourceRepository() string {
	if output, err := exec.Command("git", "remote", "get-url", "origin").Output(); err == nil {
		if repo := githubRepository(strings.TrimSpace(string(output))); repo != "" {
			return repo
		}
	}
	if repo := os.Getenv("GITHUB_REPOSITORY"); repositoryPattern.MatchString(repo) {
		return repo
	}
	return buildinfo.ReleaseRepo
}

func githubRepository(remote string) string {
	var repo string
	if path, ok := strings.CutPrefix(remote, "git@github.com:"); ok {
		repo = path
	} else {
		u, err := url.Parse(remote)
		if err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
			return ""
		}
		repo = strings.TrimPrefix(u.Path, "/")
	}
	repo = strings.TrimSuffix(strings.TrimSuffix(repo, "/"), ".git")
	if !repositoryPattern.MatchString(repo) {
		return ""
	}
	return repo
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
