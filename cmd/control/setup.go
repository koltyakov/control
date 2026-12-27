package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/enrollment"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/installation"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
	"github.com/koltyakov/control/internal/store"
	"golang.org/x/term"
)

func randomCredential() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "ctl_" + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func setupCLI(ctx context.Context, args []string, config string) error {
	saved, err := installation.ReadAdmin()
	if err != nil {
		return err
	}
	f := flag.NewFlagSet("setup", flag.ContinueOnError)
	base := f.String("gateway", env("CONTROL_GATEWAY", saved.Gateway), "gateway URL")
	name := f.String("name", "", "this machine's name")
	agent := f.String("client", "", "install MCP and skill for this AI client")
	listen := f.String("listen", "127.0.0.1:7331", "loopback local API address")
	mode := f.String("service", env("CONTROL_SERVICE_MODE", "auto"), "auto (platform default), user (at login), system (at boot), or process")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *base == "" || *name == "" {
		return errors.New("usage: control setup --gateway URL --name NAME [--client opencode] [--service auto|user|process]")
	}
	if !machineName.MatchString(*name) {
		return errors.New("machine name must be 1..63 letters, digits, dots, underscores, or hyphens and start with a letter or digit")
	}
	if *agent != "" {
		if _, err := installation.AgentLocations(*agent, "", ""); err != nil {
			return err
		}
	}
	if err := installation.CheckServiceProfile(config, *mode); err != nil {
		return err
	}
	if err := installation.CheckSystemStartup(config, *mode); err != nil {
		return err
	}
	host, _, listenErr := net.SplitHostPort(*listen)
	if listenErr != nil || (host != "localhost" && !net.ParseIP(host).IsLoopback()) {
		return errors.New("setup listen address must be a loopback host:port")
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		return err
	}
	lock := flock.New(config + ".install.lock")
	held, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !held {
		return errors.New("installation already running")
	}
	defer func() { _ = lock.Close() }()
	if _, err := os.Stat(config); err == nil {
		return errors.New("node config already exists; use control service start or install-mcp/install-skill")
	} else if !os.IsNotExist(err) {
		return err
	}
	gatewayURL, err := enrollment.GatewayURL(*base)
	if err != nil {
		return err
	}
	key := env("CONTROL_USER_KEY", env("CONTROL_SUPERUSER_KEY", os.Getenv("CONTROL_TOKEN")))
	if key == "" && gatewayURL == strings.TrimRight(saved.Gateway, "/") {
		key = saved.Key
	}
	if key == "" && term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "Gateway API key: ")
		b, err := readHidden(ctx, os.Stdin)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		key = strings.TrimSpace(string(b))
	}
	if key == "" {
		return errors.New("run control login or set CONTROL_USER_KEY for initial setup")
	}
	admin := client.Admin{URL: gatewayURL, Key: key}
	var auth struct {
		Role string `json:"role"`
	}
	if err = admin.JSON(ctx, "GET", "/v1/auth", nil, &auth); err != nil {
		return err
	}
	if !client.EnrollmentRole(auth.Role) {
		return errors.New("this key cannot enroll machines; use a key with enrollment permission or a machine invitation")
	}
	credential, createdKey := key, ""
	if client.OwnerRole(auth.Role) {
		var created struct {
			Key   struct{ ID string } `json:"key"`
			Token string              `json:"token"`
		}
		if err = admin.JSON(ctx, "POST", "/v1/fleet/keys", map[string]string{"name": "host:" + *name}, &created); err != nil {
			return err
		}
		credential, createdKey = created.Token, created.Key.ID
		if err = installation.SaveAdmin(installation.AdminProfile{Gateway: gatewayURL, Key: key}); err != nil {
			return errors.Join(err, revokeSetupKey(ctx, admin, createdKey))
		}
	}
	if err = createNodeConfig(config, *name, gatewayURL, credential, *listen, true); err != nil {
		// Only the saved profile references the new fleet key. Once it exists,
		// a later failure leaves a usable credential for control service start.
		return errors.Join(err, revokeSetupKey(ctx, admin, createdKey))
	}
	binary, err := installation.InstallSelf(ctx)
	if err != nil {
		return err
	}
	if err = installation.Service(ctx, "start", binary, config, *mode); err != nil {
		return err
	}
	if *agent != "" {
		if err = installAgent(ctx, *agent, "", binary, config, true, true); err != nil {
			return err
		}
	}
	fmt.Printf("%s is registered and online.\n", *name)
	return nil
}

// revokeSetupKey removes a fleet key that setup created but never saved, so a
// failed setup does not leave an unreferenced credential on the gateway.
func revokeSetupKey(ctx context.Context, admin client.Admin, id string) error {
	if id == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := admin.JSON(ctx, http.MethodDelete, "/v1/fleet/keys/"+url.PathEscape(id), nil, nil); err != nil {
		return fmt.Errorf("revoke unused fleet key %[1]s; run control keys revoke %[1]s: %[2]w", id, err)
	}
	return nil
}

var machineName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

func createNodeConfig(path, name, gateway, token, listen string, host bool) error {
	return writeNodeConfig(path, name, gateway, token, listen, host, nil)
}

func sameGatewayProxy(a, b *model.GatewayProxy) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.URL == b.URL
}

func writeNodeConfig(path, name, gateway, token, listen string, host bool, proxy *model.GatewayProxy) error {
	if !machineName.MatchString(name) {
		return errors.New("invalid machine name")
	}
	base, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return err
	}
	if listen == "" {
		listen = "127.0.0.1:7331"
	}
	cfg := node.Config{Name: name, Gateway: gateway, Token: token, DataDir: filepath.Join(base, "state"), WorkDir: filepath.Join(base, "work"), Listen: listen, GatewayProxy: proxy}
	// Keep the orchestrator's administrative account inaccessible to remote
	// execution, filesystem reads, and loopback proxying from common workers.
	if host {
		cfg.Allow = map[string][]string{"*": {"node.describe", "capabilities.list"}, "@orchestrator": {"*"}}
	}
	if err = os.MkdirAll(cfg.DataDir, 0700); err != nil {
		return err
	}
	if err = os.MkdirAll(cfg.WorkDir, 0700); err != nil {
		return err
	}
	if _, err = identity.Load(cfg.DataDir); err != nil {
		return err
	}
	return store.Write(path, cfg)
}

type pendingEnrollment struct {
	URL                string                `json:"url"`
	Invitation         enrollment.Invitation `json:"invitation"`
	Credential         string                `json:"credential"`
	Config             json.RawMessage       `json:"config,omitempty"`
	IdentityID         string                `json:"identityId,omitempty"`
	PreviousIdentityID string                `json:"previousIdentityId,omitempty"`
	DataDir            string                `json:"dataDir,omitempty"`
	// GatewayProxy is the route this enrollment and its profile use. A retry of
	// the same pending enrollment always reuses it.
	GatewayProxy *model.GatewayProxy `json:"gatewayProxy,omitempty"`
}

func enrollCLI(ctx context.Context, args []string, config string) error {
	f := flag.NewFlagSet("enroll", flag.ContinueOnError)
	link := f.String("url", "", "one-time installation URL")
	requireAutoName := f.Bool("auto-name", false, "require an automatic-name invitation")
	firewall := f.Bool("firewall", false, "configure Windows firewall rules, requesting UAC elevation if needed")
	hybridSystem := f.Bool("hybrid-system", false, "require a protected Hybrid System companion invitation")
	preflight := f.Bool("preflight", false, "validate this invitation and machine without changing the installation or using the invitation")
	gatewayProxy := f.String("gateway-proxy", "", "reach the gateway through this http://HOST:PORT CONNECT proxy and save it in the profile; direct removes a saved proxy")
	mode := f.String("service", os.Getenv("CONTROL_SERVICE_MODE"), "auto, user (at login), system (at boot), or process; defaults to saved mode")
	if err := f.Parse(args); err != nil {
		return err
	}
	if *link == "" {
		return errors.New("installation URL is required")
	}
	*link = strings.TrimRight(*link, "/")
	var requested *string
	f.Visit(func(set *flag.Flag) {
		if set.Name == "gateway-proxy" {
			requested = gatewayProxy
		}
	})
	selectedMode, err := installation.ServiceMode(config, *mode)
	if err != nil {
		return err
	}
	*mode = selectedMode
	if err := installation.CheckServiceProfile(config, *mode); err != nil {
		return err
	}
	if !*hybridSystem { // Hybrid has its own, stricter check.
		if err := installation.CheckSystemStartup(config, *mode); err != nil {
			return err
		}
	}
	if _, err := enrollment.GatewayURL(*link); err != nil {
		return err
	}
	if *preflight {
		return preflightRoutedEnrollment(ctx, config, *link, *mode, *requireAutoName, requested)
	}
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		return err
	}
	lock := flock.New(config + ".install.lock")
	held, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !held {
		return errors.New("installation already running")
	}
	defer func() { _ = lock.Close() }()
	pendingPath := filepath.Join(filepath.Dir(config), "pending-enrollment.json")
	pending, err := prepareRoutedEnrollment(ctx, config, *link, *requireAutoName, requested)
	if err != nil {
		return err
	}
	if *hybridSystem != (pending.Invitation.HybridRole == "system") {
		return errors.New("hybrid system invitations require --hybrid-system and the generated protected installer")
	}
	if *hybridSystem && *mode != "system" && (runtime.GOOS != "windows" || *mode != "auto") {
		return errors.New("hybrid system enrollment requires system startup")
	}
	route, err := pending.route()
	if err != nil {
		return err
	}
	c := client.Admin{URL: strings.TrimRight(*link, "/"), Route: route}
	if _, err := os.Stat(config); os.IsNotExist(err) {
		if err = writeNodeConfig(config, pending.Invitation.Name, pending.Invitation.Gateway, pending.Credential, "", false, pending.GatewayProxy); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	cfg, err := node.LoadConfig(config)
	if err != nil {
		return err
	}
	if len(pending.Config) == 0 && (cfg.Name != pending.Invitation.Name || cfg.Gateway != pending.Invitation.Gateway || cfg.Token != pending.Credential || !sameGatewayProxy(cfg.GatewayProxy, pending.GatewayProxy)) {
		return errors.New("pending enrollment does not match local configuration")
	}
	id, err := identity.Load(cfg.DataDir)
	if err != nil {
		return err
	}
	expectedID := pending.IdentityID
	if pending.PreviousIdentityID != "" && cfg.Token != pending.Credential {
		expectedID = pending.PreviousIdentityID
	}
	if expectedID != "" && id.ID != expectedID {
		return errors.New("pending enrollment does not match local identity")
	}
	if pending.DataDir != "" {
		id, err = identity.Load(pending.DataDir)
		if err != nil {
			return err
		}
		if id.ID != pending.IdentityID {
			return errors.New("pending replacement identity has changed")
		}
	}
	ticket := (*link)[strings.LastIndex(*link, "/")+1:]
	q := enrollment.Redemption{PublicKey: id.Public, CredentialHash: enrollment.Hash(pending.Credential), GatewayProxy: pending.Invitation.ProxyURL()}
	if pending.Invitation.AutoName {
		q.Name = pending.Invitation.Name
	}
	if len(pending.Invitation.Assets) > 0 {
		q.Arch = pending.Invitation.Asset.Arch
	}
	q.Signature = ed25519.Sign(id.Private, enrollment.Message(ticket, q))
	if len(pending.Config) > 0 && cfg.Token != pending.Credential {
		// Stop the existing supervisor before replacing its executable or profile.
		// Uninstall also handles an already-stopped installation.
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		if err = installation.Service(ctx, "uninstall", binary, config, *mode); err != nil {
			return err
		}
	}
	// Keep a durable executable for recovery before consuming the ticket. The
	// shell installer deletes its temporary download even when this request fails.
	installSelf := installation.InstallSelf
	if *hybridSystem {
		installSelf = installation.InstallSystemSelf
	}
	binary, err := installSelf(ctx)
	if err != nil {
		return err
	}
	if *hybridSystem {
		if err = installation.CheckHybridSystem(ctx, binary, config, *mode); err != nil {
			return err
		}
	}
	// A busy port would otherwise surface only after the ticket is used.
	apiCfg := cfg
	if *hybridSystem && !cfg.HybridSystem {
		apiCfg.Listen = hybridSystemListen
	}
	if err = installation.CheckLocalAPI(ctx, apiCfg, id); err != nil {
		return err
	}
	if err = c.JSON(ctx, "POST", "/redeem", q, nil); err != nil {
		return fmt.Errorf("enrollment pending; resume with control enroll --url using the same link: %w", err)
	}
	if len(pending.Config) > 0 {
		if err = store.Bytes(config, pending.Config, 0600); err != nil {
			return err
		}
		cfg, err = node.LoadConfig(config)
		if err != nil {
			return err
		}
	}
	if pending.Invitation.HybridRole == "system" {
		// Never reuse User state or expose the privileged API on the User port.
		if cfg, err = configureHybridSystem(config); err != nil {
			return err
		}
	}
	if *firewall {
		if err = installation.Service(ctx, "firewall", binary, config, *mode); err != nil {
			return err
		}
	}
	if err = installation.Service(ctx, "start", binary, config, *mode); err != nil {
		return err
	}
	if err = os.Remove(pendingPath); err != nil {
		return err
	}
	fmt.Printf("%s is registered and online. Installed %s\n", cfg.Name, binary)
	return nil
}

const (
	hybridSystemListen         = "127.0.0.1:7332"
	hybridSystemMetricsSeconds = node.HybridSystemMetricsSeconds
)

func configureHybridSystem(config string) (node.Config, error) {
	data, err := os.ReadFile(config)
	if err != nil {
		return node.Config{}, err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(data, &fields); err != nil {
		return node.Config{}, err
	}
	if fields == nil {
		return node.Config{}, errors.New("hybrid system profile must be a JSON object")
	}
	if string(fields["hybridSystem"]) != "true" {
		fields["listen"] = model.JSON(hybridSystemListen)
		if _, set := fields["metricsIntervalSeconds"]; !set {
			fields["metricsIntervalSeconds"] = model.JSON(hybridSystemMetricsSeconds)
		}
	}
	fields["instructionOnly"], fields["hybridSystem"] = model.JSON(true), model.JSON(true)
	if err = store.Write(config, fields); err != nil {
		return node.Config{}, err
	}
	return node.LoadConfig(config)
}

// Preserve all profile fields, including unknown provider settings and an
// explicitly empty allow map. Only enrollment-owned fields change.
func prepareReenrollment(config string, pending *pendingEnrollment) error {
	data, err := os.ReadFile(config)
	if os.IsNotExist(err) {
		if pending.IdentityID != "" {
			return errors.New("pending enrollment's local profile is missing")
		}
		if pending.Invitation.ReplaceID != "" {
			return errors.New("this invitation replaces an existing machine; run it using that machine's profile")
		}
		return nil
	}
	if err != nil {
		return err
	}
	cfg, err := node.LoadConfig(config)
	if err != nil {
		return err
	}
	if strings.TrimRight(cfg.Gateway, "/") != pending.Invitation.Gateway {
		return errors.New("existing node belongs to another gateway; use a separate profile")
	}
	id, err := identity.Load(cfg.DataDir)
	if err != nil {
		return err
	}
	if pending.IdentityID != "" && id.ID != pending.IdentityID && (pending.DataDir == "" || id.ID != pending.PreviousIdentityID) {
		return errors.New("pending enrollment does not match local identity")
	}
	if pending.DataDir != "" {
		selected, err := identity.Load(pending.DataDir)
		if err != nil {
			return err
		}
		if selected.ID != pending.IdentityID {
			return errors.New("pending replacement identity has changed")
		}
		pending.PreviousIdentityID = ""
		if selected.ID != id.ID {
			pending.PreviousIdentityID = id.ID
		}
		id = selected
	}
	if pending.Invitation.ReplaceID != "" && pending.Invitation.ReplaceID != id.ID {
		return errors.New("invitation name belongs to another machine")
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for key, value := range map[string]string{"name": pending.Invitation.Name, "gateway": pending.Invitation.Gateway, "token": pending.Credential} {
		fields[key], _ = json.Marshal(value)
	}
	// The route is enrollment-owned: the invitation, an explicit flag, or the
	// preserved profile route selected it. Commit it with the profile, before
	// service startup, so runtime never depends on the invitation ticket.
	if pending.GatewayProxy != nil {
		if len(cfg.ProxyEndpoints) != 0 {
			return errors.New("this machine advertises proxyEndpoints and cannot itself use a gateway proxy; proxy chains are not supported")
		}
		fields["gatewayProxy"] = model.JSON(pending.GatewayProxy)
	} else {
		delete(fields, "gatewayProxy")
	}
	if pending.DataDir != "" {
		fields["dataDir"], _ = json.Marshal(pending.DataDir)
	}
	pending.Config, err = json.MarshalIndent(fields, "", "  ")
	pending.IdentityID = id.ID
	return err
}

// A removed identity stays retired. Keep its state intact and use a separate
// state directory for the new installation, retaining the existing workspace.
func replaceRetiredIdentity(ctx context.Context, config string, pending *pendingEnrollment) error {
	if len(pending.Config) == 0 || pending.DataDir != "" {
		return nil
	}
	return refreshEnrollmentIdentity(ctx, config, pending)
}

func refreshEnrollmentIdentity(ctx context.Context, config string, pending *pendingEnrollment) error {
	if len(pending.Config) == 0 {
		return nil
	}
	cfg, err := node.LoadConfig(config)
	if err != nil {
		return err
	}
	id, err := identity.Load(cfg.DataDir)
	if err != nil {
		return err
	}
	activeID := id.ID
	if pending.DataDir != "" {
		if activeID != pending.IdentityID && activeID != pending.PreviousIdentityID {
			return errors.New("pending enrollment does not match local identity")
		}
		id, err = identity.Load(pending.DataDir)
		if err != nil {
			return err
		}
	}
	if id.ID != pending.IdentityID {
		return errors.New("pending enrollment does not match local identity")
	}
	route, err := pending.route()
	if err != nil {
		return err
	}
	state, _, err := (client.Admin{URL: pending.Invitation.Gateway, Route: route}).InspectMachineState(ctx, id)
	if err != nil {
		return err
	}
	if !state.Unregistered {
		return nil
	}
	if pending.Invitation.ReplaceID != "" {
		return errors.New("invitation reserves a retired identity; create a new invitation")
	}
	dir := filepath.Join(filepath.Dir(cfg.DataDir), "state-"+identity.NewID())
	fresh, err := identity.Load(dir)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(pending.Config, &fields); err != nil {
		return err
	}
	fields["dataDir"], _ = json.Marshal(dir)
	pending.Config, err = json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}
	pending.PreviousIdentityID, pending.IdentityID, pending.DataDir = activeID, fresh.ID, dir
	return nil
}

func serviceCLI(ctx context.Context, args []string, config string) error {
	if len(args) == 0 {
		return errors.New("usage: control service start|stop|status|uninstall|firewall [--mode auto|user|process]")
	}
	f := flag.NewFlagSet("service", flag.ContinueOnError)
	mode := f.String("mode", os.Getenv("CONTROL_SERVICE_MODE"), "startup mode; defaults to the saved mode")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	if err = installation.Service(ctx, args[0], binary, config, *mode); err != nil {
		return err
	}
	fmt.Println("Service", args[0], "completed")
	return nil
}
