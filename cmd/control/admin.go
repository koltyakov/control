package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/enrollment"
	"github.com/koltyakov/control/internal/installation"
)

func adminClient(profile string) client.Admin {
	c, _ := gatewayClient(profile, nil)
	if c.URL == "" {
		c.URL = "http://127.0.0.1:7330"
	}
	return c
}

func gatewayClient(profile string, tokenOverride *string) (client.Admin, error) {
	cfg, err := installation.ReadConfig(profile)
	if err != nil {
		return client.Admin{}, err
	}
	saved, err := installation.ReadAdmin()
	if err != nil {
		return client.Admin{}, err
	}
	base := env("CONTROL_GATEWAY", cfg.Gateway)
	if base == "" {
		base = saved.Gateway
	}
	base = strings.TrimRight(base, "/")
	key := env("CONTROL_USER_KEY", env("CONTROL_SUPERUSER_KEY", os.Getenv("CONTROL_TOKEN")))
	if tokenOverride != nil {
		key = *tokenOverride
	} else if key == "" {
		if base == strings.TrimRight(saved.Gateway, "/") {
			key = saved.Key
		}
		if key == "" && base == strings.TrimRight(cfg.Gateway, "/") {
			key = cfg.Token
		}
	}
	admin := client.Admin{URL: base, Key: key}
	// A proxied machine reaches its own gateway only through the saved route.
	if cfg.GatewayProxy != nil && base == strings.TrimRight(cfg.Gateway, "/") {
		if admin.Route, err = cfg.Route(); err != nil {
			return client.Admin{}, err
		}
	}
	return admin, nil
}

func updateAdminClient(profile string, tokenOverride *string) (client.Admin, error) {
	if key := os.Getenv("CONTROL_SUPERUSER_KEY"); tokenOverride == nil && key != "" {
		tokenOverride = &key
	}
	c, err := gatewayClient(profile, tokenOverride)
	if err != nil {
		return client.Admin{}, err
	}
	saved, err := installation.ReadUpdateAdmin()
	if err != nil {
		return client.Admin{}, fmt.Errorf("read saved update authorization: %w", err)
	}
	if c.URL == "" {
		c.URL = strings.TrimRight(saved.Gateway, "/")
	}
	if c.URL == "" {
		return client.Admin{}, errors.New("gateway URL is not configured; set CONTROL_GATEWAY or run control login --gateway URL")
	}
	if tokenOverride == nil && c.URL == strings.TrimRight(saved.Gateway, "/") && saved.Key != "" {
		c.Key = saved.Key
	}
	return c, nil
}

func commandHelp(ctx context.Context, c client.Admin) string {
	role := c.Role(ctx)
	switch {
	case role == "superuser":
		return usage + fleetUsage + adminUsage
	case client.OwnerRole(role):
		return usage + fleetUsage
	}
	return usage
}

const adminUsage = `
Superuser gateway commands:
  users create NAME                    Register an isolated user; show its account key once
  users list                           List registered users
  users admin NAME [--off]             Let a user's browser login administer the gateway, or withdraw that
  users revoke ID                      Disable a user and its credentials
  update authorize [--key-stdin|--check] Save gateway update authorization or verify it without prompting
  update push DIR [--json]              Upload a bundle; print a summary or full deployment JSON
  update status                        Show rollout and node versions
  update check                         Fetch the latest configured GitHub release
  gateway backup create FILE [--data DIR]  On the gateway host, snapshot its live database; never overwrites
  gateway backup verify FILE           Check a backup's integrity and schema before an offline restore
Environment: CONTROL_GATEWAY, CONTROL_SUPERUSER_KEY
`

const fleetUsage = `
Your fleet:
  console password [USER] [--password-stdin] Account key required; the superuser key may select a user
  machines add [NAME|auto] --platform macos|windows|linux  Create install command; default uses target hostname
    --service user|system|hybrid         Choose User, System, or paired contexts
    --extend-system NAME_OR_ID           Keep an installed Linux or macOS System worker and add a named Hybrid User
    --linger                             Linux Hybrid: keep User running without a login
    --force                              Retract a pending invitation for that name
  machines add ... --via WORKER [--proxy-url URL]  Install a machine that reaches the gateway through a worker's proxy
  machines proxies                     List workers advertising gateway proxy endpoints and their readiness
  machines proxies release CHILD_ID    Stop waiting for an unregistered child to acknowledge retirement
  machines proxies inspect NAME        Inspect native interfaces and applied proxy settings
  machines proxies enable NAME --interface NIC --address IP --port PORT --sources CIDR[,CIDR]
  machines proxies disable NAME        Disable the owner-managed proxy when no dependents need it
  machines invites [clear]             List installation status, or remove revoked and expired ones
  machines revoke ID                   Revoke an invitation and its machine key
  machines enable|disable NAME          Enable or disable new work on a machine
  machines rename NAME NEW_NAME [--force] Change alias; force retracts a pending invitation
  machines label NAME [KEY=VALUE|KEY-]... [--reset KEY]  Set or remove owner labels; no change shows origins
  machines unregister NAME              Unregister a machine and request node uninstall
  keys create NAME                     Issue a key, shown once; the default grants enrollment and discovery
    --role common|orchestrator|orchestrator-enroll    Use orchestrator-enroll to enroll, discover and run work with one key
  keys list                            List fleet keys and their roles
  keys rename ID NAME                  Rename a key
  keys revoke ID                       Revoke a key and close its sessions
  keys remove ID                       Remove a revoked key from inventory; keep its audit history
  audit list [N]                       Show recent sign-ins and management changes
  audit clear [DAYS]                   Remove events, or only those older than DAYS
Environment: CONTROL_GATEWAY, CONTROL_USER_KEY
`

const keysCreateUsage = "usage: control keys create NAME [--role common|orchestrator|orchestrator-enroll]"

// parseKeyCreate accepts NAME and an optional --role in either order. The
// default common role stays implicit so older gateways accept the request.
func parseKeyCreate(args []string) (map[string]string, error) {
	flags := flag.NewFlagSet("keys create", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	role, roleSet := "", false
	flags.Func("role", "key role: common, orchestrator or orchestrator-enroll", func(value string) error {
		if roleSet {
			return errors.New("--role is repeated")
		}
		switch value {
		case "common", "orchestrator", "orchestrator-enroll":
			role, roleSet = value, true
			return nil
		}
		return fmt.Errorf("unknown key role %q; use common, orchestrator or orchestrator-enroll", value)
	})
	if err := flags.Parse(args); err != nil {
		return nil, fmt.Errorf("%w; %s", err, keysCreateUsage)
	}
	if flags.NArg() == 0 {
		return nil, errors.New(keysCreateUsage)
	}
	name := flags.Arg(0)
	// Flags may also follow NAME.
	if err := flags.Parse(flags.Args()[1:]); err != nil {
		return nil, fmt.Errorf("%w; %s", err, keysCreateUsage)
	}
	if flags.NArg() != 0 || strings.HasPrefix(name, "-") {
		return nil, errors.New(keysCreateUsage)
	}
	request := map[string]string{"name": name}
	if role != "" && role != "common" {
		request["role"] = role
	}
	return request, nil
}

// setUserAdmin changes one account's gateway administrator role by name or ID.
func setUserAdmin(ctx context.Context, c client.Admin, name string, admin bool) error {
	type user struct {
		ID, Name string
		Admin    bool
	}
	var users []user
	if err := c.JSON(ctx, http.MethodGet, "/v1/admin/users", nil, &users); err != nil {
		return err
	}
	i := slices.IndexFunc(users, func(u user) bool { return u.Name == name || u.ID == name })
	if i < 0 {
		return fmt.Errorf("no user named %q; see control users list", name)
	}
	var updated user
	if err := c.JSON(ctx, http.MethodPatch, "/v1/admin/users/"+url.PathEscape(users[i].ID), map[string]bool{"admin": admin}, &updated); err != nil {
		if strings.Contains(err.Error(), "405 ") {
			return errors.New("this gateway does not support administrator accounts; update the gateway first")
		}
		return err
	}
	if updated.Admin {
		fmt.Printf("%s now administers the gateway. Reload the web console at %s.\n", updated.Name, c.URL)
	} else {
		fmt.Printf("%s no longer administers the gateway.\n", updated.Name)
	}
	return nil
}

func adminCLI(ctx context.Context, c client.Admin, args []string) error {
	help := len(args) < 2 || args[1] == "--help" || args[1] == "help"
	role, authErr := c.AuthRole(ctx)
	if authErr != nil && !help {
		return authErr
	}
	fleet := args[0] == "keys" || args[0] == "audit"
	if role != "superuser" && (!client.OwnerRole(role) || !fleet) {
		if !help && args[0] == "update" {
			return errUpdatePermission
		}
		return fmt.Errorf("unknown command %q", args[0])
	}
	if help {
		if fleet {
			fmt.Print(fleetUsage)
		} else {
			fmt.Print(adminUsage)
		}
		return nil
	}
	if args[0] == "update" && args[1] == "push" {
		return pushUpdateCLI(ctx, c, args[2:])
	}
	var result json.RawMessage
	var err error
	switch args[0] + " " + args[1] {
	case "users create":
		if len(args) != 3 {
			return errors.New("usage: control users create NAME")
		}
		err = c.JSON(ctx, http.MethodPost, "/v1/admin/users", map[string]string{"name": args[2]}, &result)
	case "users list":
		err = c.JSON(ctx, http.MethodGet, "/v1/admin/users", nil, &result)
	case "users admin":
		flags := flag.NewFlagSet("users admin", flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		off := flags.Bool("off", false, "withdraw the administrator role")
		if len(args) < 3 || strings.HasPrefix(args[2], "-") || flags.Parse(args[3:]) != nil || flags.NArg() != 0 {
			return errors.New("usage: control users admin NAME [--off]")
		}
		return setUserAdmin(ctx, c, args[2], !*off)
	case "users revoke":
		if len(args) != 3 {
			return errors.New("usage: control users revoke ID")
		}
		return c.JSON(ctx, http.MethodDelete, "/v1/admin/users/"+url.PathEscape(args[2]), nil, nil)
	case "update status":
		if len(args) != 2 {
			return errors.New("usage: control update status")
		}
		err = c.JSON(ctx, http.MethodGet, "/v1/admin/updates", nil, &result)
	case "update check":
		if len(args) != 2 {
			return errors.New("usage: control update check")
		}
		err = c.JSON(ctx, http.MethodPost, "/v1/admin/updates/check", nil, &result)
	case "keys list":
		err = c.JSON(ctx, http.MethodGet, "/v1/fleet/keys", nil, &result)
	case "keys create":
		request, parseErr := parseKeyCreate(args[2:])
		if parseErr != nil {
			return parseErr
		}
		if role := request["role"]; role != "" {
			// Checks gateway support before sending and verifies the issued role.
			result, err = c.CreateExecutionKey(ctx, request["name"], role)
			break
		}
		err = c.JSON(ctx, http.MethodPost, "/v1/fleet/keys", request, &result)
	case "keys rename":
		if len(args) != 4 {
			return errors.New("usage: control keys rename ID NAME")
		}
		err = c.JSON(ctx, http.MethodPatch, "/v1/fleet/keys/"+url.PathEscape(args[2]), map[string]string{"name": args[3]}, &result)
	case "audit list":
		path := "/v1/audit"
		if len(args) == 3 {
			n, err := strconv.Atoi(args[2])
			if err != nil || n < 1 || n > 200 {
				return errors.New("usage: control audit list [1..200]")
			}
			path += "?limit=" + strconv.Itoa(n)
		} else if len(args) != 2 {
			return errors.New("usage: control audit list [1..200]")
		}
		err = c.JSON(ctx, http.MethodGet, path, nil, &result)
	case "audit clear":
		path := "/v1/audit"
		if len(args) == 3 {
			days, err := strconv.Atoi(args[2])
			if err != nil || days < 1 {
				return errors.New("usage: control audit clear [DAYS]")
			}
			path += "?before=" + url.QueryEscape(time.Now().AddDate(0, 0, -days).UTC().Format(time.RFC3339))
		} else if len(args) != 2 {
			return errors.New("usage: control audit clear [DAYS]")
		}
		err = c.JSON(ctx, http.MethodDelete, path, nil, &result)
	case "keys revoke":
		if len(args) != 3 {
			return errors.New("usage: control keys revoke ID")
		}
		return c.JSON(ctx, http.MethodDelete, "/v1/fleet/keys/"+url.PathEscape(args[2]), nil, nil)
	case "keys remove":
		if len(args) != 3 {
			return errors.New("usage: control keys remove ID")
		}
		return c.JSON(ctx, http.MethodDelete, "/v1/fleet/keys/"+url.PathEscape(args[2])+"/record", nil, nil)
	default:
		return errors.New("unknown administrative command")
	}
	if err != nil {
		return err
	}
	printJSON(result)
	return nil
}

func machineCLI(ctx context.Context, c client.Admin, args []string) error {
	role, err := c.AuthRole(ctx)
	if err != nil {
		return err
	}
	if !client.OwnerRole(role) {
		return errors.New("machine management requires a fleet management credential; run control login and use a key with fleet management access")
	}
	if args[0] == "invites" && len(args) == 2 && args[1] == "clear" {
		var result any
		if err := c.JSON(ctx, "DELETE", "/v1/fleet/installations", nil, &result); err != nil {
			return err
		}
		printJSON(result)
		return nil
	}
	if args[0] == "invites" {
		var list any
		if err := c.JSON(ctx, "GET", "/v1/fleet/installations", nil, &list); err != nil {
			return err
		}
		printJSON(list)
		return nil
	}
	if args[0] == "proxies" && len(args) == 3 && args[1] == "release" {
		return c.ReleaseProxyDependency(ctx, args[2])
	}
	if args[0] == "proxies" && len(args) == 1 {
		workers, err := c.ProxyWorkers(ctx)
		if err != nil {
			return err
		}
		printJSON(workers)
		return nil
	}
	if args[0] == "proxies" {
		return machineProxySettings(ctx, c, args[1:])
	}
	if args[0] == "revoke" && len(args) == 2 {
		return c.JSON(ctx, "DELETE", "/v1/fleet/installations/"+url.PathEscape(args[1]), nil, nil)
	}
	if args[0] == "rename" {
		if len(args) < 3 {
			return errors.New("usage: control machines rename NAME NEW_NAME [--force]")
		}
		f := flag.NewFlagSet("machines rename", flag.ContinueOnError)
		force := f.Bool("force", false, "retract pending invitations for the new name immediately")
		if err := f.Parse(args[3:]); err != nil {
			return err
		}
		if f.NArg() != 0 {
			return errors.New("usage: control machines rename NAME NEW_NAME [--force]")
		}
		n, err := c.ResolveMachine(ctx, args[1])
		if err != nil {
			return err
		}
		if *force {
			return c.ForceRenameMachine(ctx, n.ID, args[2])
		}
		return c.RenameMachine(ctx, n.ID, args[2])
	}
	if args[0] == "label" {
		return machineLabelCLI(ctx, c, args[1:])
	}
	if (args[0] == "forget" || args[0] == "unregister" || args[0] == "enable" || args[0] == "disable") && len(args) == 2 {
		n, err := c.ResolveMachine(ctx, args[1])
		if err != nil {
			return err
		}
		action := args[0]
		if action == "forget" {
			return c.JSON(ctx, "DELETE", "/v1/fleet/nodes/"+url.PathEscape(n.ID), nil, nil)
		}
		return c.ManageMachine(ctx, n.ID, action)
	}
	if args[0] != "add" {
		return errors.New("usage: control machines add [NAME|auto] --platform macos|windows|linux")
	}
	name, options := "auto", args[1:]
	if len(options) > 0 && !strings.HasPrefix(options[0], "-") {
		name, options = options[0], options[1:]
	}
	f := flag.NewFlagSet("machines add", flag.ContinueOnError)
	platform := f.String("platform", "", "macos, windows, or linux; architecture is detected by the installer")
	service := f.String("service", "", "user (login session), system (boot-time service), or hybrid (isolated User and System profiles)")
	extend := f.String("extend-system", "", "extend this existing Linux or macOS System worker with a new named Hybrid User profile")
	linger := f.Bool("linger", false, "Linux Hybrid only: keep the User context running without a login")
	ttl := f.Duration("ttl", 15*time.Minute, "installation link lifetime")
	asJSON := f.Bool("json", false, "print installation JSON")
	force := f.Bool("force", false, "retract pending invitations for this name immediately")
	via := f.String("via", "", "reach the gateway through this worker's advertised proxy endpoint")
	proxyURL := f.String("proxy-url", "", "select one of the --via worker's advertised endpoints")
	if err := f.Parse(options); err != nil {
		return err
	}
	if *proxyURL != "" && *via == "" {
		return errors.New("--proxy-url requires --via WORKER")
	}
	if f.NArg() != 0 {
		return errors.New("usage: control machines add [NAME|auto] --platform macos|windows|linux")
	}
	if *service != "" && *service != "user" && *service != "system" && *service != "hybrid" {
		return errors.New("service must be user, system, or hybrid")
	}
	if *linger && *service != "hybrid" {
		return errors.New("--linger requires --service hybrid")
	}
	parts := strings.Split(strings.ToLower(*platform), "/")
	if len(parts) > 2 || *ttl < time.Minute || *ttl > 24*time.Hour {
		return errors.New("provide --platform macos|windows|linux and a TTL between 1m and 24h")
	}
	if parts[0] == "macos" {
		parts[0] = "darwin"
	}
	if parts[0] != "darwin" && parts[0] != "windows" && parts[0] != "linux" {
		return errors.New("platform must be macos, windows, or linux")
	}
	if *linger && parts[0] != "linux" {
		return errors.New("--linger applies only to Linux")
	}
	arch := ""
	if len(parts) == 2 {
		arch = parts[1]
	}
	request := enrollment.Request{Name: name, OS: parts[0], Arch: arch, ServiceMode: *service, Linger: *linger, TTLSeconds: int(ttl.Seconds()), Force: *force}
	if *extend != "" {
		if *service != "hybrid" || name == "auto" || parts[0] == "windows" {
			return errors.New("--extend-system requires a new User name, --service hybrid, and --platform linux or macos")
		}
		n, err := c.ResolveMachine(ctx, *extend)
		if err != nil {
			return err
		}
		request.ExtendSystem = n.ID
	}
	var proxyName string
	if *via != "" {
		supported, err := c.SupportsGatewayProxy(ctx)
		if err != nil {
			return err
		}
		if !supported {
			return client.ErrProxyUnsupported
		}
		workers, err := c.ProxyWorkers(ctx)
		if err != nil {
			return err
		}
		worker, endpoint, err := client.SelectProxy(workers, *via, *proxyURL)
		if err != nil {
			return err
		}
		// Send the stable ID: a later rename must not change the selection.
		request.ProxyWorker, request.ProxyURL, proxyName = worker.ID, endpoint, worker.Name
	}
	link, err := c.Invite(ctx, request)
	if err != nil {
		return err
	}
	if *asJSON {
		printJSON(link)
	} else {
		displayName := link.Name
		if link.AutoName {
			displayName = "using the target machine's hostname"
		}
		fmt.Fprintf(os.Stderr, "Install %s. Link expires %s; redeemable by one machine.\n", displayName, link.ExpiresAt.Local().Format(time.RFC3339))
		if link.GatewayProxy != nil {
			fmt.Fprintf(os.Stderr, "Reaches the gateway through %s at %s. The target must be able to reach that address.\n", proxyName, link.GatewayProxy.URL)
		}
		if link.ProxyActivation == enrollment.ProxyActivationPending {
			// Observe only: the invitation already exists and is never recreated.
			waitCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
			_, waitErr := c.WaitProxyActivation(waitCtx, link.GatewayProxy.Worker, link.GatewayProxy.URL, link.CreatedAt, 3*time.Second)
			cancel()
			if waitErr != nil {
				fmt.Fprintln(os.Stderr, "Warning: "+waitErr.Error()+".")
			} else {
				fmt.Fprintln(os.Stderr, "Managed proxy listener is active.")
			}
		}
		fmt.Println(link.Command)
	}
	return nil
}
