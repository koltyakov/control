package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/enrollment"
	"github.com/koltyakov/control/internal/gatewayroute"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/installation"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/node"
	"github.com/koltyakov/control/internal/store"
	"github.com/koltyakov/control/internal/update"
)

// The caller holds the profile's installation lock. Validate a new invitation
// before atomically replacing pending recovery state or stopping the node.
func prepareEnrollment(ctx context.Context, config, link string, requireAutoName bool) (pendingEnrollment, error) {
	return prepareRoutedEnrollment(ctx, config, link, requireAutoName, nil)
}

// prepareRoutedEnrollment applies an explicit --gateway-proxy selection. nil
// keeps a pending enrollment's saved route or the existing profile's route.
func prepareRoutedEnrollment(ctx context.Context, config, link string, requireAutoName bool, requested *string) (pendingEnrollment, error) {
	link = strings.TrimRight(link, "/")
	path := filepath.Join(filepath.Dir(config), "pending-enrollment.json")
	var previous pendingEnrollment
	err := store.Read(path, &previous)
	if err != nil && !os.IsNotExist(err) {
		return pendingEnrollment{}, err
	}
	if err == nil && strings.TrimRight(previous.URL, "/") == link {
		// A retry keeps the saved route and identity, even if the network changed.
		if err = sameRequestedRoute(previous.GatewayProxy, requested); err != nil {
			return pendingEnrollment{}, err
		}
		if err = checkHybridUserInvitation(previous.Invitation); err != nil {
			return pendingEnrollment{}, err
		}
		if requireAutoName && !previous.Invitation.AutoName {
			return pendingEnrollment{}, errors.New("pending enrollment does not use automatic naming")
		}
		if err = replaceRetiredIdentity(ctx, config, &previous); err != nil {
			return pendingEnrollment{}, err
		}
		return previous, store.Write(path, previous)
	}
	selected, err := enrollmentRoute(config, requested)
	if err != nil {
		return pendingEnrollment{}, err
	}
	pending, err := inspectInvitation(ctx, config, link, requireAutoName, previous, selected)
	if err != nil {
		return pending, err
	}
	if err = refreshEnrollmentIdentity(ctx, config, &pending); err != nil {
		return pending, err
	}
	return pending, store.Write(path, pending)
}

// inspectInvitation validates a new invitation against this machine and profile
// without writing recovery state or a new identity.
func inspectInvitation(ctx context.Context, config, link string, requireAutoName bool, previous pendingEnrollment, selected *model.GatewayProxy) (pendingEnrollment, error) {
	var pending pendingEnrollment
	route, err := gatewayroute.FromConfig(selected)
	if err != nil {
		return pending, err
	}
	if err = route.CheckGateway(link); err != nil {
		return pending, err
	}
	c := client.Admin{URL: link, Route: route}
	err = c.JSON(ctx, "GET", "/info?arch="+runtime.GOARCH, nil, &pending.Invitation)
	if err != nil {
		return pending, err
	}
	if pending.GatewayProxy, err = invitationRoute(pending.Invitation, selected); err != nil {
		return pending, err
	}
	if err = checkHybridUserInvitation(pending.Invitation); err != nil {
		return pending, err
	}
	if pending.Invitation.ExtendSystem != "" {
		if err = checkFreshExtensionProfile(config, previous); err != nil {
			return pending, err
		}
	}
	if requireAutoName && !pending.Invitation.AutoName {
		return pending, errors.New("this installation command requires an automatic-name invitation")
	}
	if !strings.HasPrefix(link, pending.Invitation.Gateway+"/install/") {
		return pending, errors.New("invitation gateway mismatch")
	}
	a := pending.Invitation.Asset
	if a.OS != runtime.GOOS || a.Arch != runtime.GOARCH {
		return pending, errors.New("invitation platform does not match this machine")
	}
	if !update.Matches(buildinfo.Current(), a) {
		return pending, errors.New("enrollment must use the executable pinned by the invitation")
	}
	if previous.URL != "" {
		if previous.Invitation.Gateway != pending.Invitation.Gateway {
			return pending, errors.New("pending enrollment belongs to another gateway; use a separate profile")
		}
		if previous.Invitation.UserID != "" && pending.Invitation.UserID != previous.Invitation.UserID {
			return pending, errors.New("pending enrollment belongs to another fleet; use a separate profile")
		}
		// A lost redemption response may already have enrolled this replacement
		// identity. Reuse it so a new ticket cannot create a second machine.
		pending.IdentityID = previous.IdentityID
		pending.PreviousIdentityID = previous.PreviousIdentityID
		pending.DataDir = previous.DataDir
	}
	hostname := ""
	if pending.Invitation.AutoName {
		hostname, err = os.Hostname()
		if err != nil {
			return pending, fmt.Errorf("read target machine hostname: %w", err)
		}
	}
	pending.Invitation.Name, err = pending.Invitation.ResolveName(hostname)
	if err != nil {
		return pending, err
	}
	pending.Credential, err = randomCredential()
	if err != nil {
		return pending, err
	}
	pending.URL = link
	return pending, prepareReenrollment(config, &pending)
}

// preflightEnrollment finds problems that would otherwise surface only after a
// Hybrid System companion is installed. It writes nothing and keeps the ticket.
func preflightEnrollment(ctx context.Context, config, link, mode string, requireAutoName bool) error {
	return preflightRoutedEnrollment(ctx, config, link, mode, requireAutoName, nil)
}

func preflightRoutedEnrollment(ctx context.Context, config, link, mode string, requireAutoName bool, requested *string) error {
	path := filepath.Join(filepath.Dir(config), "pending-enrollment.json")
	var previous pendingEnrollment
	err := store.Read(path, &previous)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	pending := previous
	if err != nil || strings.TrimRight(previous.URL, "/") != link {
		selected, err := enrollmentRoute(config, requested)
		if err != nil {
			return err
		}
		if pending, err = inspectInvitation(ctx, config, link, requireAutoName, previous, selected); err != nil {
			return err
		}
	} else if err = sameRequestedRoute(previous.GatewayProxy, requested); err != nil {
		return err
	} else if requireAutoName && !previous.Invitation.AutoName {
		return errors.New("pending enrollment does not use automatic naming")
	}
	if err = checkHybridUserInvitation(pending.Invitation); err != nil {
		return err
	}
	if err = installation.CheckUserStartup(ctx, mode); err != nil {
		return err
	}
	if warning := installation.UserStartupWarning(); warning != "" {
		fmt.Fprintln(os.Stderr, "Warning:", warning)
	}
	cfg, err := node.LoadConfig(config)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	id, err := preflightIdentity(ctx, cfg, pending)
	if err != nil {
		return err
	}
	// Extension moves the System API off the default User port. Enrollment
	// checks the port again after that move, before redeeming the User ticket.
	if pending.Invitation.ExtendSystem == "" {
		if err = installation.CheckLocalAPI(ctx, cfg, id); err != nil {
			return err
		}
	}
	return checkRedemption(ctx, link, pending, id)
}

// A System extension enrolls a new User identity. It never adopts or replaces
// an existing User profile, including a retired one.
func checkFreshExtensionProfile(config string, previous pendingEnrollment) error {
	const workaround = `Rerun the same command with CONTROL_CONFIG set to an unused absolute path, for example export CONTROL_CONFIG="$HOME/control-user/node.json". Each login has one User startup registration, so first unregister any User worker still installed for this login`
	if _, err := os.Lstat(config); err == nil {
		return fmt.Errorf("extending a System worker needs a fresh User profile, but %s already exists. %s", config, workaround)
	} else if !os.IsNotExist(err) {
		return err
	}
	if previous.URL != "" {
		return fmt.Errorf("extending a System worker needs a fresh User profile, but %s has a pending installation from another invitation. %s", filepath.Dir(config), workaround)
	}
	return nil
}

func checkHybridUserInvitation(invitation enrollment.Invitation) error {
	if invitation.HybridRole == "user" {
		return installation.CheckHybridUser()
	}
	return nil
}

// A retired identity is replaced during real enrollment, so it counts as new.
func preflightIdentity(ctx context.Context, cfg node.Config, pending pendingEnrollment) (*identity.Identity, error) {
	if cfg.DataDir == "" {
		return nil, nil
	}
	dir := cfg.DataDir
	if pending.DataDir != "" {
		dir = pending.DataDir
	}
	id, err := identity.Load(dir)
	if err != nil {
		return nil, err
	}
	route, err := pending.route()
	if err != nil {
		return nil, err
	}
	state, _, err := (client.Admin{URL: pending.Invitation.Gateway, Route: route}).InspectMachineState(ctx, id)
	if err != nil {
		return nil, err
	}
	if state.Unregistered {
		if pending.Invitation.ReplaceID != "" {
			return nil, errors.New("invitation reserves a retired identity; create a new invitation")
		}
		return nil, nil
	}
	return id, nil
}

func checkRedemption(ctx context.Context, link string, pending pendingEnrollment, id *identity.Identity) error {
	ticket := link[strings.LastIndex(link, "/")+1:]
	q := enrollment.Redemption{GatewayProxy: pending.Invitation.ProxyURL()}
	if pending.Invitation.AutoName {
		q.Name = pending.Invitation.Name
	}
	if id != nil {
		q.PublicKey = id.Public
		q.Signature = ed25519.Sign(id.Private, enrollment.CheckMessage(ticket, q))
	}
	route, err := pending.route()
	if err != nil {
		return err
	}
	err = (client.Admin{URL: link, Route: route}).JSON(ctx, "POST", "/check", q, nil)
	// Older gateways have no check route; redemption still enforces the rules.
	if err != nil && strings.HasPrefix(err.Error(), "gateway 404 ") {
		return nil
	}
	return err
}

// route returns the gateway route saved with this pending enrollment.
func (p pendingEnrollment) route() (gatewayroute.Route, error) {
	return gatewayroute.FromConfig(p.GatewayProxy)
}

// enrollmentRoute selects the route for a new invitation: an explicit flag
// ("direct" removes a saved proxy), otherwise the existing profile's route.
// Inherited proxy environment variables are never consulted.
func enrollmentRoute(config string, requested *string) (*model.GatewayProxy, error) {
	if requested != nil {
		if *requested == "direct" {
			return nil, nil
		}
		route, err := gatewayroute.New(*requested)
		if err != nil {
			return nil, fmt.Errorf("--gateway-proxy: %w", err)
		}
		if !route.Proxied() {
			return nil, errors.New("--gateway-proxy requires http://HOST:PORT or direct")
		}
		return &model.GatewayProxy{URL: route.Proxy()}, nil
	}
	cfg, err := installation.ReadConfig(config)
	if err != nil {
		return nil, err
	}
	if cfg.GatewayProxy == nil {
		return nil, nil
	}
	route, err := gatewayroute.FromConfig(cfg.GatewayProxy)
	if err != nil {
		return nil, fmt.Errorf("saved gatewayProxy: %w", err)
	}
	return &model.GatewayProxy{URL: route.Proxy(), Worker: cfg.GatewayProxy.Worker}, nil
}

// invitationRoute requires a proxied invitation's exact endpoint, so a stale or
// edited command cannot silently enroll directly or through another proxy.
func invitationRoute(invitation enrollment.Invitation, selected *model.GatewayProxy) (*model.GatewayProxy, error) {
	if invitation.GatewayProxy == nil {
		return selected, nil
	}
	want, err := gatewayroute.New(invitation.GatewayProxy.URL)
	if err != nil || !want.Proxied() {
		return nil, errors.New("invitation contains an invalid gateway proxy")
	}
	if selected == nil || selected.URL != want.Proxy() {
		return nil, fmt.Errorf("this invitation reaches the gateway through %s; rerun with --gateway-proxy %s", want.Proxy(), want.Proxy())
	}
	return &model.GatewayProxy{URL: want.Proxy(), Worker: invitation.GatewayProxy.Worker}, nil
}

func sameRequestedRoute(saved *model.GatewayProxy, requested *string) error {
	if requested == nil {
		return nil
	}
	want := ""
	if *requested != "direct" {
		route, err := gatewayroute.New(*requested)
		if err != nil {
			return fmt.Errorf("--gateway-proxy: %w", err)
		}
		want = route.Proxy()
	}
	have := ""
	if saved != nil {
		have = saved.URL
	}
	if want != have {
		if have == "" {
			have = "direct"
		}
		return fmt.Errorf("pending enrollment uses gateway route %s; finish it with the same route or remove pending-enrollment.json after revoking the invitation", have)
	}
	return nil
}
