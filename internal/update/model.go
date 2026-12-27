// Package update implements verified binary staging and managed rollout messages.
package update

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
)

const GatewaySender = "@gateway"
const MaxBinarySize int64 = 128 << 20

type Asset struct {
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	File   string `json:"file"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type Manifest struct {
	Version   string    `json:"version"`
	CreatedAt time.Time `json:"createdAt"`
	Assets    []Asset   `json:"assets"`
}

type Deployment struct {
	ID              string               `json:"id"`
	Manifest        Manifest             `json:"manifest"`
	Source          string               `json:"source"`
	Phase           string               `json:"phase"`
	Error           string               `json:"error,omitempty"`
	UpdatedAt       time.Time            `json:"updatedAt"`
	Participants    []string             `json:"participants,omitempty"`
	Deferred        []string             `json:"deferred,omitempty"`
	Contract        int                  `json:"contract,omitempty"`
	InFlight        []string             `json:"inFlight,omitempty"`
	OfflineSince    map[string]time.Time `json:"offlineSince,omitempty"`
	RecoveryPending map[string]Recovery  `json:"recoveryPending,omitempty"`
	// Commits describes the unresolved commits. Older gateways did not save it.
	Commits map[string]Commit `json:"commits,omitempty"`
	// WentBack holds when nodes last returned to their previous version after a
	// commit of this deployment. A node that runs the selected one no longer counts.
	WentBack     map[string]time.Time `json:"wentBack,omitempty"`
	GatewayState string               `json:"gatewayState,omitempty"`
	// ReleaseFloor is the newest version ever selected from GitHub. It
	// survives development pushes so a republished older signed release
	// cannot roll the fleet back.
	ReleaseFloor string `json:"releaseFloor,omitempty"`
	// UnsupportedNodes tells the operator which registered nodes the manifest
	// has no binary for. Publication responses fill it in; it is never stored.
	UnsupportedNodes []UnsupportedNode `json:"unsupportedNodes,omitempty"`
}

// UnsupportedNode keeps its current software while a deployment without a
// binary for its platform is selected. An empty Arch means the node is too old
// to report one.
type UnsupportedNode struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	OS   string `json:"os"`
	Arch string `json:"arch,omitempty"`
}

// Recovery follows one interrupted switch across selections. Only executable
// identities are needed: recovery never downloads or replays the old commit.
type Recovery struct {
	DeploymentID string         `json:"deploymentId"`
	OfflineSince time.Time      `json:"offlineSince"`
	Previous     buildinfo.Info `json:"previous"`
	Target       buildinfo.Info `json:"target"`
}

// GitHubSource reports whether the deployment came from a GitHub release.
func (d *Deployment) GitHubSource() bool { return strings.HasPrefix(d.Source, "github:") }

// Floor returns the release rollback floor, treating a GitHub-sourced
// deployment recorded before floors existed as its own floor.
func (d *Deployment) Floor() string {
	if d.ReleaseFloor != "" {
		return d.ReleaseFloor
	}
	if _, ok := ParseReleaseVersion(d.Manifest.Version); ok && d.GitHubSource() {
		return d.Manifest.Version
	}
	return ""
}

// Selection exposes software metadata without cross-fleet rollout identities.
type Selection struct {
	ID          string   `json:"id"`
	Manifest    Manifest `json:"manifest"`
	ReleaseRepo string   `json:"releaseRepo,omitempty"`
}

type Command struct {
	ID          string    `json:"id"`
	Version     string    `json:"version,omitempty"`
	Asset       Asset     `json:"asset,omitempty"`
	LeaseUntil  time.Time `json:"leaseUntil,omitempty"`
	ReleaseRepo string    `json:"releaseRepo,omitempty"`
	// ProxyFor binds a child's maintenance reservation to its configured proxy.
	ProxyFor  string    `json:"proxyFor,omitempty"`
	ProxyURL  string    `json:"proxyUrl,omitempty"`
	ParkUntil time.Time `json:"parkUntil,omitzero"`
}

type Status struct {
	Software       buildinfo.Info `json:"software"`
	StagedSoftware buildinfo.Info `json:"stagedSoftware,omitzero"`
	ID             string         `json:"id,omitempty"`
	State          string         `json:"state"`
	Busy           bool           `json:"busy"`
	Paused         bool           `json:"paused"`
	LeaseUntil     time.Time      `json:"leaseUntil,omitempty"`
	Error          string         `json:"error,omitempty"`
	SeenAt         time.Time      `json:"seenAt"`
	ProxyDrain     bool           `json:"proxyDrain,omitempty"`
	ProxyFor       string         `json:"proxyFor,omitempty"`
	ParkUntil      time.Time      `json:"parkUntil,omitzero"`
	// Restored marks an error after which the node went back to its previous
	// version, because the selected one did not start.
	Restored bool `json:"restored,omitempty"`
}

// Commit identifies the process that a node ran when it received its commit.
type Commit struct {
	At       time.Time `json:"at"`
	Instance string    `json:"instance,omitempty"` // Older nodes do not send it.
}

// Replaced reports whether a connection belongs to a later process of the node.
// Without an instance on both sides, a later connection has to do.
func (c Commit) Replaced(instance string, connected time.Time) bool {
	if c.Instance != "" && instance != "" {
		return c.Instance != instance
	}
	return connected.After(c.At)
}

// restoredNotice is part of every failure after which the previous version runs
// again. A previous version that does not know Restored still reports the text,
// because the failed version's helper refuses its next attempt with it.
const restoredNotice = "the previous runtime was started again"

// WentBack reports whether the node returned to its previous version.
func (s Status) WentBack() bool {
	return s.State == "error" && !s.Paused && (s.Restored || strings.Contains(s.Error, restoredNotice))
}

var digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var versionPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,127}$`)

func ValidDigest(value string) bool { return digestPattern.MatchString(value) }

func (m Manifest) Validate() error {
	if !versionPattern.MatchString(m.Version) {
		return errors.New("invalid update version")
	}
	if len(m.Assets) == 0 || len(m.Assets) > 6 {
		return errors.New("manifest requires 1..6 platform assets")
	}
	seen := map[string]bool{}
	for _, a := range m.Assets {
		if a.OS != "windows" && a.OS != "linux" && a.OS != "darwin" {
			return fmt.Errorf("unsupported OS %q", a.OS)
		}
		if a.Arch != "amd64" && a.Arch != "arm64" {
			return fmt.Errorf("unsupported architecture %q", a.Arch)
		}
		if a.Size <= 0 || a.Size > MaxBinarySize || !ValidDigest(a.SHA256) {
			return errors.New("invalid asset size or checksum")
		}
		if a.File != AssetName(a.OS, a.Arch) {
			return fmt.Errorf("expected asset filename %s", AssetName(a.OS, a.Arch))
		}
		key := a.OS + "/" + a.Arch
		if seen[key] {
			return fmt.Errorf("duplicate platform %s", key)
		}
		seen[key] = true
	}
	return nil
}

func AssetName(os, arch string) string {
	name := "control_" + os + "_" + arch
	if os == "windows" {
		name += ".exe"
	}
	return name
}

func (m Manifest) Asset(os, arch string) (Asset, bool) {
	for _, a := range m.Assets {
		if a.OS == os && a.Arch == arch {
			return a, true
		}
	}
	return Asset{}, false
}

func (m Manifest) ID() string {
	b, _ := json.Marshal(m)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func Matches(info buildinfo.Info, asset Asset) bool {
	return info.OS == asset.OS && info.Arch == asset.Arch && info.SHA256 == asset.SHA256
}

// IsSoftwareCurrent checks the selected release independently of process
// topology. A running version still matches after a rebuild changes its checksum;
// Matches remains strict for binary validation.
func IsSoftwareCurrent(info buildinfo.Info, version string, asset Asset) bool {
	return info.OS == asset.OS && info.Arch == asset.Arch &&
		((version != "" && info.Version == version) || Matches(info, asset))
}

// IsCurrent also requires retirement of a reported legacy supervisor. Runtime
// migration must not be used to gate software/protocol compatibility.
func IsCurrent(info buildinfo.Info, version string, asset Asset) bool {
	return info.Runtime != "supervised" && IsSoftwareCurrent(info, version, asset)
}

func ShortError(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 512 {
		s = strings.ToValidUTF8(s[:512], "")
	}
	return s
}
