package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/koltyakov/control/internal/gatewayroute"
	"github.com/koltyakov/control/internal/model"
	"github.com/pion/webrtc/v4"
)

type Command struct {
	Command     string            `json:"command"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Dir         string            `json:"dir,omitempty"`
	Description string            `json:"description,omitempty"`
	InputSchema json.RawMessage   `json:"inputSchema,omitempty"`
	URL         string            `json:"url,omitempty"`
}

// DesktopConfig enables the full installed CLI and/or protected native input.
// An explicit external Command is retained for existing native-helper profiles.
type DesktopConfig struct {
	Command
	Library string `json:"library,omitempty"`
	// CLI enables the complete installed agent-desktop command surface.
	// It may coexist with Library, which retains private-pipe secret input.
	CLI string `json:"cli,omitempty"`
}

// BrowserConfig opts into an installed agent-browser CLI. Config optionally
// selects a trusted upstream configuration, not workspace auto-discovery.
type BrowserConfig struct {
	CLI    string `json:"cli"`
	Config string `json:"config,omitempty"`
}

// ScreenConfig opts into an installed TailRemote host. Port is the Direct
// Network port that viewers reach over loopback; zero selects 7444.
type ScreenConfig struct {
	CLI  string `json:"cli"`
	Port int    `json:"port,omitempty"`
}

// HybridSystemMetricsSeconds is a Hybrid System companion's default sampling
// interval. Grouped host displays use companion telemetry only while User is
// offline, so it samples less often. Explicit refreshes stay immediate.
const HybridSystemMetricsSeconds = 60

type Config struct {
	Name    string `json:"name"`
	Gateway string `json:"gateway"`
	Token   string `json:"token,omitempty"`
	// GatewayProxy sends every gateway request through one explicit CONNECT
	// proxy, ignoring inherited proxy variables and never falling back directly.
	// Peer WebRTC traffic and provider environments are unaffected.
	GatewayProxy *model.GatewayProxy `json:"gatewayProxy,omitempty"`
	// ProxyEndpoints advertises CONNECT proxies on this host that other fleet
	// machines may use to reach the gateway: separately managed software, or
	// Control's own fixed-gateway listener when managed is set.
	ProxyEndpoints []model.ProxyEndpoint `json:"proxyEndpoints,omitempty"`
	// InstructionOnly requires an exact grant even from account clients.
	// Hybrid system profiles enable it and retain a private local API.
	InstructionOnly        bool               `json:"instructionOnly,omitempty"`
	HybridSystem           bool               `json:"hybridSystem,omitempty"`
	DataDir                string             `json:"dataDir"`
	WorkDir                string             `json:"workDir"`
	Listen                 string             `json:"listen,omitempty"`
	Labels                 map[string]string  `json:"labels,omitempty"`
	RelayOnly              bool               `json:"relayOnly,omitempty"`
	ICEServers             []webrtc.ICEServer `json:"iceServers"`
	MaxTasks               int                `json:"maxTasks,omitempty"`
	MaxOperations          int                `json:"maxOperations,omitempty"`
	MaxTaskStaging         int                `json:"maxTaskStaging,omitempty"`
	MaxTaskPublications    int                `json:"maxTaskPublications,omitempty"`
	MaxDelegationsPerOwner int                `json:"maxDelegationsPerOwner,omitempty"`
	// MetricsIntervalSeconds zero selects 15 seconds, or HybridSystemMetricsSeconds
	// for a Hybrid System companion; -1 disables periodic sampling.
	MetricsIntervalSeconds int `json:"metricsIntervalSeconds,omitempty"`
	// TaskRetentionHours keeps terminal task records, logs, and workspaces for
	// reconciliation. Zero selects 168 hours; -1 disables age-based pruning.
	TaskRetentionHours int `json:"taskRetentionHours,omitempty"`
	// MaxRetainedTasks bounds retained terminal tasks. Zero selects 10000; -1
	// disables count-based pruning.
	MaxRetainedTasks int `json:"maxRetainedTasks,omitempty"`
	// Zero preserves unlimited artifact storage; a positive value caps blobs,
	// import staging and resumable partials together. The budget never evicts
	// content; age-based expiry is ArtifactRetentionHours.
	MaxArtifactBytes int64 `json:"maxArtifactBytes,omitempty"`
	// ArtifactRetentionHours zero keeps published artifacts until explicit
	// removal; 1..87600 deletes artifacts older than that age once no retained
	// task, grant or reader still uses them.
	ArtifactRetentionHours int    `json:"artifactRetentionHours,omitempty"`
	ArtifactReserveBytes   uint64 `json:"artifactReserveBytes,omitempty"`
	PartialRetentionHours  int    `json:"partialRetentionHours,omitempty"`
	MaxUploadStagingBytes  int64  `json:"maxUploadStagingBytes,omitempty"`
	MaxUploadOwnerBytes    int64  `json:"maxUploadOwnerBytes,omitempty"`
	UploadReserveBytes     uint64 `json:"uploadReserveBytes,omitempty"`
	UploadRetentionHours   int    `json:"uploadRetentionHours,omitempty"`
	// TaskReserveBytes refuses new tracked tasks while free space for task
	// workspaces or node metadata is below it. Zero selects 256 MiB; -1
	// disables the guard.
	TaskReserveBytes int64 `json:"taskReserveBytes,omitempty"`
	// Allow maps caller IDs, names, *, or @orchestrator to method glob patterns.
	// An omitted map permits same-fleet discovery and account-client execution.
	// An empty map denies incoming calls without a valid instruction/artifact grant.
	// Neither rules nor grants bypass fleet membership or task ownership.
	Allow     map[string][]string `json:"allow,omitempty"`
	Providers map[string]Command  `json:"providers,omitempty"`
	Agents    map[string]Command  `json:"agents,omitempty"`
	MCP       map[string]Command  `json:"mcp,omitempty"`
	// Desktop opts into worker-local agent-desktop control.
	Desktop *DesktopConfig `json:"desktop,omitempty"`
	Browser *BrowserConfig `json:"browser,omitempty"`
	// Screen opts into live screen viewing through a worker-local TailRemote.
	Screen *ScreenConfig `json:"screen,omitempty"`
	// ShellEnabled opts into an interactive terminal as the worker OS account.
	ShellEnabled bool `json:"shellEnabled,omitempty"`
}

// UnmarshalJSON rejects the removed RPA setting instead of silently disabling
// desktop access in existing profiles. Other unknown settings remain tolerated.
func (c *Config) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for key := range fields {
		if strings.EqualFold(key, "rpa") {
			return errors.New("rpa configuration is no longer supported: remove the rpa field and configure desktop.library for desktop.run/control_desktop; migrate tasks and callers explicitly, as native desktop has no action batches, screenshot artifacts, or physical input; see docs/desktop.md#migrate-from-rpa")
		}
	}
	type plain Config
	return json.Unmarshal(data, (*plain)(c))
}

func LoadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	if err = json.Unmarshal(b, &cfg); err != nil {
		return cfg, err
	}
	if cfg.Token == "" {
		cfg.Token = os.Getenv("CONTROL_TOKEN")
	}
	base, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return cfg, err
	}
	if cfg.DataDir == "" {
		cfg.DataDir = ".control"
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = "."
	}
	if !filepath.IsAbs(cfg.DataDir) {
		cfg.DataDir = filepath.Join(base, cfg.DataDir)
	}
	if !filepath.IsAbs(cfg.WorkDir) {
		cfg.WorkDir = filepath.Join(base, cfg.WorkDir)
	}
	return cfg, nil
}

func (c *Config) defaults() error {
	if c.HybridSystem && !c.InstructionOnly {
		return errors.New("hybridSystem requires instructionOnly")
	}
	if c.Name == "" || c.Gateway == "" || c.Token == "" {
		return errors.New("name, gateway, and token are required")
	}
	if err := c.proxyDefaults(); err != nil {
		return err
	}
	if c.DataDir == "" {
		c.DataDir = ".control"
	}
	if c.WorkDir == "" {
		c.WorkDir = "."
	}
	var err error
	c.DataDir, err = filepath.Abs(c.DataDir)
	if err != nil {
		return err
	}
	c.WorkDir, err = filepath.Abs(c.WorkDir)
	if err != nil {
		return err
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:7331"
	}
	if c.MaxTasks <= 0 {
		c.MaxTasks = 4
	}
	if c.MaxOperations == 0 {
		c.MaxOperations = 8
	}
	if c.MaxOperations < 1 || c.MaxOperations > 256 {
		return errors.New("maxOperations must be 1..256; zero selects the eight-operation default")
	}
	if c.MaxTaskStaging == 0 {
		c.MaxTaskStaging = 4
	}
	if c.MaxTaskPublications == 0 {
		c.MaxTaskPublications = 4
	}
	if c.MaxTaskStaging < 1 || c.MaxTaskStaging > 256 || c.MaxTaskPublications < 1 || c.MaxTaskPublications > 256 {
		return errors.New("maxTaskStaging and maxTaskPublications must be 1..256; zero selects the four-task default")
	}
	if c.MaxDelegationsPerOwner == 0 {
		c.MaxDelegationsPerOwner = 1024
	}
	if c.MaxDelegationsPerOwner < 1 || c.MaxDelegationsPerOwner > maxDelegations {
		return errors.New("maxDelegationsPerOwner must be 1..4096; zero selects the 1024-grant default")
	}
	if c.MetricsIntervalSeconds == 0 {
		c.MetricsIntervalSeconds = 15
		if c.HybridSystem {
			// Profiles converted before the companion default existed have no
			// saved interval. An explicit value, including 15, is preserved.
			c.MetricsIntervalSeconds = HybridSystemMetricsSeconds
		}
	}
	if c.MetricsIntervalSeconds < -1 || c.MetricsIntervalSeconds > 3600 {
		return errors.New("metricsIntervalSeconds must be -1 or 1..3600; zero selects the 15-second default, or 60 seconds for a Hybrid System companion")
	}
	if c.TaskRetentionHours == 0 {
		c.TaskRetentionHours = 168
	}
	if c.TaskRetentionHours < -1 || c.TaskRetentionHours > 87600 {
		return errors.New("taskRetentionHours must be -1 or 1..87600; zero selects the 168-hour default")
	}
	if c.MaxRetainedTasks == 0 {
		c.MaxRetainedTasks = 10000
	}
	if c.MaxRetainedTasks < -1 || c.MaxRetainedTasks > 1000000 {
		return errors.New("maxRetainedTasks must be -1 or 1..1000000; zero selects the 10000-task default")
	}
	if c.MaxArtifactBytes < 0 {
		return errors.New("maxArtifactBytes must be nonnegative")
	}
	if c.ArtifactRetentionHours < 0 || c.ArtifactRetentionHours > 87600 {
		return errors.New("artifactRetentionHours must be 0..87600; zero keeps artifacts until removed")
	}
	if c.ArtifactReserveBytes == 0 {
		c.ArtifactReserveBytes = 256 << 20
	}
	if c.PartialRetentionHours == 0 {
		c.PartialRetentionHours = 168
	}
	if c.PartialRetentionHours < 1 || c.PartialRetentionHours > 87600 {
		return errors.New("partialRetentionHours must be 1..87600")
	}
	if c.MaxUploadStagingBytes < 0 || c.MaxUploadOwnerBytes < 0 || c.UploadRetentionHours < 0 || c.UploadRetentionHours > 87600 {
		return errors.New("upload byte limits must be nonnegative and uploadRetentionHours must be 0..87600")
	}
	if err = c.taskReserveDefaults(); err != nil {
		return err
	}
	if err = os.MkdirAll(c.DataDir, 0700); err != nil {
		return err
	}
	return os.MkdirAll(c.WorkDir, 0700)
}

// Route returns this profile's gateway route.
func (c *Config) Route() (gatewayroute.Route, error) {
	route, err := gatewayroute.FromConfig(c.GatewayProxy)
	if err != nil {
		return route, fmt.Errorf("gatewayProxy: %w", err)
	}
	if err = route.CheckGateway(c.Gateway); err != nil {
		return route, err
	}
	return route, nil
}

func (c *Config) proxyDefaults() error {
	route, err := c.Route()
	if err != nil {
		return err
	}
	if route.Proxied() {
		c.GatewayProxy.URL = route.Proxy()
		if err = model.ValidateGatewayProxy(c.GatewayProxy); err != nil {
			return fmt.Errorf("gatewayProxy: %w", err)
		}
		if len(c.ProxyEndpoints) != 0 {
			return errors.New("a proxied node cannot advertise proxyEndpoints; proxy chains are not supported")
		}
	}
	for i := range c.ProxyEndpoints {
		normalized, err := model.NormalizeProxyURL(c.ProxyEndpoints[i].URL)
		if err != nil {
			return fmt.Errorf("proxyEndpoints[%d]: %w", i, err)
		}
		c.ProxyEndpoints[i].URL = normalized
	}
	if err = model.ValidateProxyEndpoints(c.ProxyEndpoints); err != nil {
		return fmt.Errorf("proxyEndpoints: %w", err)
	}
	for i, endpoint := range c.ProxyEndpoints {
		if !endpoint.Managed {
			if len(endpoint.Sources) != 0 {
				return fmt.Errorf("proxyEndpoints[%d]: sources apply only to a managed endpoint", i)
			}
			continue
		}
		// The managed listener is separate from the privileged local API and
		// accepts only explicitly allowed private/VPN sources.
		if _, err = model.ManagedSources(endpoint.Sources); err != nil {
			return fmt.Errorf("proxyEndpoints[%d]: %w", i, err)
		}
		listen, _ := model.ManagedListenAddress(endpoint.URL)
		if api, apiErr := netip.ParseAddrPort(c.Listen); apiErr == nil && api.Port() == listen.Port() && (api.Addr() == listen.Addr() || api.Addr().IsUnspecified()) {
			return fmt.Errorf("proxyEndpoints[%d]: a managed proxy cannot share the local API listener", i)
		}
	}
	if len(c.ProxyEndpoints) != 0 && !strings.HasPrefix(c.Gateway, "https://") {
		return errors.New("proxyEndpoints require an https:// gateway; children verify gateway TLS through the proxy")
	}
	return nil
}
