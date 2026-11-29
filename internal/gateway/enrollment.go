package gateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/koltyakov/control/internal/enrollment"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/update"
)

type installation struct {
	enrollment.Invitation
	CredentialHash string `json:"credentialHash,omitempty"`
	// Cleared hides invitation history while retaining machine credentials or
	// incomplete Hybrid records needed for timeout retirement.
	Cleared bool `json:"cleared,omitempty"`
	// HybridComplete survives later independent lifecycle changes to either context.
	HybridComplete bool `json:"hybridComplete,omitempty"`
}

// Called under g.mu. Never overwrite another fleet's ticket or a retained
// redemption record, including the derived companion of a Hybrid invitation.
func (g *Gateway) newInstallationTicket(source io.Reader, hybrid bool) (string, error) {
	for range 8 {
		var secret [6]byte
		if _, err := io.ReadFull(source, secret[:]); err != nil {
			return "", err
		}
		ticket := base64.RawURLEncoding.EncodeToString(secret[:])
		if _, exists := g.installations[enrollment.Hash(ticket)]; exists {
			continue
		}
		if hybrid {
			if _, exists := g.installations[enrollment.Hash(enrollment.SystemTicket(ticket))]; exists {
				continue
			}
		}
		return ticket, nil
	}
	return "", errors.New("installation ticket collision limit reached")
}

func validInstallationTicket(ticket string) bool {
	// Keep legacy invitations and derived Hybrid companion tickets usable.
	return len(ticket) == 8 || len(ticket) == 43
}

func (g *Gateway) installationRoutes(mux *http.ServeMux) {
	list := func(w http.ResponseWriter, r *http.Request) {
		p := g.requestPrincipal(r)
		g.mu.Lock()
		list := []enrollment.Invitation{}
		for _, i := range g.installations {
			if i.UserID == p.UserID && !i.Cleared {
				list = append(list, i.Invitation)
			}
		}
		g.mu.Unlock()
		sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(list)
	}
	for _, prefix := range []string{"/v1/admin/installations", "/v1/fleet/installations"} {
		guard := g.fleetAdmin
		if prefix == "/v1/admin/installations" {
			guard = g.admin
		}
		mux.HandleFunc("POST "+prefix, guard(g.createInstallation))
		mux.HandleFunc("GET "+prefix, guard(list))
		mux.HandleFunc("DELETE "+prefix, guard(g.clearInstallations))
		mux.HandleFunc("DELETE "+prefix+"/{id}", guard(g.revokeInstallation))
	}
	mux.HandleFunc("DELETE /v1/admin/nodes/{id}", g.admin(g.forgetMachine))
	mux.HandleFunc("DELETE /v1/fleet/nodes/{id}", g.fleetAdmin(g.forgetMachine))
	mux.HandleFunc("GET /install/{ticket}", g.installScript)
	mux.HandleFunc("GET /install/{ticket}/info", g.installInfo)
	mux.HandleFunc("GET /install/{ticket}/binary", g.installBinary)
	mux.HandleFunc("POST /install/{ticket}/redeem", g.redeemInstallation)
	mux.HandleFunc("POST /install/{ticket}/check", g.checkInstallation)
}

// installationAsset selects an installer binary. A non-nil release means the
// asset is already pinned and verified, so the caller need not hash it again.
func (g *Gateway) installationAsset(r *http.Request, osName, arch string) (update.Asset, string, func(), error) {
	if d := g.updates.Current(); d != nil {
		if a, ok := d.Manifest.Asset(osName, arch); ok {
			if release, err := g.updates.VerifyPinned([]update.Asset{a}); err == nil {
				return a, d.Manifest.Version, release, nil
			}
		}
	}
	info := g.options.Software
	if info.OS == osName && info.Arch == arch && update.ValidDigest(info.SHA256) {
		path, err := os.Executable()
		if err != nil {
			return update.Asset{}, "", nil, err
		}
		f, err := os.Open(path)
		if err != nil {
			return update.Asset{}, "", nil, err
		}
		defer func() { _ = f.Close() }()
		stat, err := f.Stat()
		if err != nil {
			return update.Asset{}, "", nil, err
		}
		a := update.Asset{OS: osName, Arch: arch, File: update.AssetName(osName, arch), Size: stat.Size(), SHA256: info.SHA256}
		if release, err := g.updates.VerifyPinned([]update.Asset{a}); err == nil {
			return a, info.Version, release, nil
		}
		if err = g.updates.Upload(f, a); err != nil {
			return a, "", nil, err
		}
		return a, info.Version, nil, nil
	}
	if g.options.ReleaseRepo != "" && g.requestPrincipal(r).Role == "superuser" {
		if d, err := g.fetchRelease(r.Context()); err == nil && d != nil {
			if a, ok := d.Manifest.Asset(osName, arch); ok {
				return a, d.Manifest.Version, nil, nil
			}
		}
	}
	return update.Asset{}, "", nil, fmt.Errorf("no %s/%s installer binary available; publish a bundle with make update or configure a release containing that platform", osName, arch)
}

func (g *Gateway) createInstallation(w http.ResponseWriter, r *http.Request) {
	p := g.requestPrincipal(r)
	if !enrollmentRole(p.Role) {
		http.Error(w, "this key cannot enroll machines", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	var q enrollment.Request
	if json.NewDecoder(r.Body).Decode(&q) != nil || (q.AutoName && q.Name != "") || (!q.AutoName && !validName.MatchString(q.Name)) || (q.OS != "linux" && q.OS != "darwin" && q.OS != "windows") || (q.Arch != "" && q.Arch != "amd64" && q.Arch != "arm64") {
		http.Error(w, "name or autoName with an empty name and supported OS are required; arch may be amd64, arm64, or omitted", 400)
		return
	}
	if q.TTLSeconds == 0 {
		q.TTLSeconds = 900
	}
	if q.ServiceMode != "" && q.ServiceMode != "user" && q.ServiceMode != "system" && q.ServiceMode != "hybrid" {
		http.Error(w, "serviceMode must be user, system, hybrid, or omitted", http.StatusBadRequest)
		return
	}
	if q.Linger && (q.ServiceMode != "hybrid" || q.OS != "linux") {
		http.Error(w, "linger requires a Linux Hybrid invitation", http.StatusBadRequest)
		return
	}
	if q.ExtendSystem != "" && (q.ServiceMode != "hybrid" || q.AutoName || q.OS == "windows" || !update.ValidDigest(q.ExtendSystem)) {
		http.Error(w, "extendSystem requires a named Linux or macOS Hybrid invitation and a stable System ID", http.StatusBadRequest)
		return
	}
	if q.ServiceMode == "hybrid" && q.ExtendSystem == "" && !q.AutoName && len(enrollment.SystemName(q.Name)) > 63 {
		http.Error(w, "hybrid names must be at most 56 characters to leave room for -system", http.StatusBadRequest)
		return
	}
	if q.TTLSeconds < 60 || q.TTLSeconds > 86400 {
		http.Error(w, "ttlSeconds must be 60..86400", 400)
		return
	}
	// Only a same-fleet worker's advertised endpoint can be selected; this API
	// never accepts an arbitrary proxy URL on its own.
	if q.ProxyURL != "" && q.ProxyWorker == "" {
		http.Error(w, "proxyUrl requires proxyWorker", http.StatusBadRequest)
		return
	}
	if q.ProxyWorker != "" && len(q.ProxyWorker) != 64 {
		http.Error(w, "proxyWorker must be a stable machine ID", http.StatusBadRequest)
		return
	}
	if q.ProxyURL != "" {
		normalized, err := model.NormalizeProxyURL(q.ProxyURL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		q.ProxyURL = normalized
	}
	base := g.options.PublicURL
	if base == "" {
		base = q.Gateway
	}
	base, err := enrollment.GatewayURL(base)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if q.ProxyWorker != "" && !strings.HasPrefix(base, "https://") {
		http.Error(w, "proxied invitations require an https:// gateway URL; TLS verification is mandatory", http.StatusBadRequest)
		return
	}
	var asset update.Asset
	var assets []update.Asset
	var version string
	var pinned func()
	if q.Arch == "" {
		// Pin both architectures from one manifest, never a moving release target.
		deployment := g.updates.Current()
		for _, arch := range []string{"amd64", "arm64"} {
			var candidate update.Asset
			var found bool
			if deployment != nil {
				candidate, found = deployment.Manifest.Asset(q.OS, arch)
			}
			if !found {
				http.Error(w, "publish a bundle containing both amd64 and arm64 installers for "+q.OS, http.StatusConflict)
				return
			}
			assets = append(assets, candidate)
		}
		asset, version = assets[0], deployment.Manifest.Version
	} else {
		asset, version, pinned, err = g.installationAsset(r, q.OS, q.Arch)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	// Pin before verification so cleanup cannot remove selected assets while
	// they are hashed outside g.mu or before the invitation commits.
	release := pinned
	if release == nil {
		release, err = g.updates.VerifyPinned(append([]update.Asset{asset}, assets...))
	}
	if err != nil {
		http.Error(w, "installer binary changed; create a new invitation", http.StatusConflict)
		return
	}
	defer release()
	if err := g.cleanupHybridInstallations(time.Now()); err != nil {
		http.Error(w, "could not clean up expired hybrid installations", http.StatusInternalServerError)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var proxy *model.GatewayProxy
	proxyState := ""
	if q.ExtendSystem != "" {
		if !managesFleet(p.Role) {
			http.Error(w, "extending an installed machine requires fleet management", http.StatusForbidden)
			return
		}
		n, ok := g.nodes[q.ExtendSystem]
		if !ok || n.UserID != p.UserID {
			http.Error(w, "unknown System worker", http.StatusNotFound)
			return
		}
		if g.vaultBearerDeniedLocked(r, p, n.ID) {
			http.Error(w, fleetVaultBearerDenied, http.StatusForbidden)
			return
		}
		if n.OS != q.OS || n.RunAs != "system" || n.HybridID != "" || n.Disabled || g.machinePending(n.ID) || g.systemEnrollment(n) == "" {
			http.Error(w, "extension requires an enabled standalone System worker enrolled by invitation", http.StatusConflict)
			return
		}
		for _, other := range g.installations {
			if other.ExtendSystem == n.ID && other.pendingHybrid() && !other.Revoked && time.Now().Before(other.ExpiresAt) {
				http.Error(w, "a System extension is already pending", http.StatusConflict)
				return
			}
		}
		if _, ok := g.proxyDependencies[n.ID]; ok && q.ProxyWorker == "" {
			http.Error(w, "select the existing System worker's gateway proxy with --via for the User installation", http.StatusConflict)
			return
		}
	}
	if q.ProxyWorker != "" {
		var status int
		if proxy, proxyState, status = g.proxySelectionLocked(p.UserID, q.ProxyWorker, q.ProxyURL, time.Now()); proxy == nil {
			http.Error(w, proxyState, status)
			return
		}
	}
	ticket, err := g.newInstallationTicket(rand.Reader, q.ServiceMode == "hybrid")
	if err != nil {
		http.Error(w, "could not create ticket", 500)
		return
	}
	now := time.Now().UTC()
	i := installation{Invitation: enrollment.Invitation{UserID: p.UserID, ID: identity.NewID(), Name: q.Name, AutoName: q.AutoName, ServiceMode: q.ServiceMode, Linger: q.Linger, Gateway: base, Asset: asset, Assets: assets, Version: version, CreatedAt: now, ExpiresAt: now.Add(time.Duration(q.TTLSeconds) * time.Second), GatewayProxy: proxy}}
	var companion installation
	companionHash := ""
	if q.ServiceMode == "hybrid" {
		i.HybridID, i.HybridRole = i.ID, "user"
		i.ExtendSystem = q.ExtendSystem
	}
	if q.ServiceMode == "hybrid" && q.ExtendSystem == "" {
		companion = i
		companion.ID, companion.ServiceMode, companion.HybridRole = identity.NewID(), "system", "system"
		if !q.AutoName {
			companion.Name = enrollment.SystemName(q.Name)
		}
		companionHash = enrollment.Hash(enrollment.SystemTicket(ticket))
	}
	if g.clientNameReserved(p.UserID, q.Name) {
		http.Error(w, "name is reserved for a client identity", http.StatusConflict)
		return
	}
	for _, n := range g.nodes {
		if n.UserID == p.UserID && n.Name == q.Name {
			i.ReplaceID = n.ID
		}
		if companionHash != "" && !q.AutoName && n.UserID == p.UserID && n.Name == companion.Name {
			http.Error(w, "hybrid companion name is already registered; manage that context separately", http.StatusConflict)
			return
		}
	}
	count := 0
	expired := map[string]installation{}
	retracted := map[string]installation{}
	for hash, old := range g.installations {
		if old.UserID != p.UserID {
			continue
		}
		if old.RedeemedID == "" && now.After(old.ExpiresAt) && !old.pendingHybrid() {
			expired[hash] = old
			continue
		}
		if companionHash != "" && !q.AutoName && g.installationName(old) == companion.Name && !old.Revoked {
			if old.RedeemedID != "" {
				http.Error(w, "hybrid companion name is already enrolled; manage that context separately", http.StatusConflict)
				return
			}
			if !q.Force {
				http.Error(w, enrollment.ErrPendingInvitation.Error(), http.StatusConflict)
				return
			}
			retracted[hash] = old
		}
		if !q.AutoName && g.installationName(old) == q.Name && !old.Revoked && old.RedeemedID == "" {
			if !q.Force {
				http.Error(w, enrollment.ErrPendingInvitation.Error(), http.StatusConflict)
				return
			}
			retracted[hash] = old
		}
		if !q.AutoName && g.installationName(old) == q.Name && !old.Revoked && old.RedeemedID != "" {
			i.ReplaceID = old.RedeemedID
		}
		count++
	}
	if i.ExtendSystem != "" && i.ReplaceID != "" {
		http.Error(w, "choose an unused routing name for the new User worker; System keeps its name", http.StatusConflict)
		return
	}
	// Replacing a pending Hybrid invitation also retracts its pending companion.
	for _, previous := range retracted {
		if previous.HybridRole != "user" {
			continue
		}
		for h, candidate := range g.installations {
			if candidate.UserID == p.UserID && candidate.HybridID == previous.HybridID && !candidate.Revoked && candidate.RedeemedID == "" {
				retracted[h] = candidate
			}
		}
	}
	if count >= 4096 || (companionHash != "" && count >= 4095) {
		http.Error(w, "installation registry limit reached", http.StatusConflict)
		return
	}
	hash := enrollment.Hash(ticket)
	g.installations[hash] = i
	if companionHash != "" {
		if !q.AutoName && g.clientNameReserved(p.UserID, companion.Name) {
			delete(g.installations, hash)
			http.Error(w, "hybrid companion name is reserved for a client identity", http.StatusConflict)
			return
		}
		g.installations[companionHash] = companion
	}
	target, detail := i.Name, osName(q.OS)
	if i.AutoName {
		target = "target hostname"
	}
	if q.ServiceMode != "" {
		detail += ", " + q.ServiceMode + " context"
	}
	if len(retracted) > 0 {
		detail += ", replaced a pending invitation"
	}
	if proxy != nil {
		detail += ", via " + g.nodes[proxy.Worker].Name + " " + proxy.URL
	}
	persisted := change{invitations: []string{hash}, audit: []AuditEvent{g.auditEventLocked(r, "", "invitation.create", target, i.ID, detail)}}
	if companionHash != "" {
		persisted.invitations = append(persisted.invitations, companionHash)
	}
	for h, old := range retracted {
		old.Revoked = true
		g.installations[h] = old
		persisted.invitations = append(persisted.invitations, h)
	}
	for h := range expired {
		delete(g.installations, h)
		persisted.invitations = append(persisted.invitations, h)
	}
	if err = g.commit(persisted); err != nil {
		delete(g.installations, hash)
		delete(g.installations, companionHash)
		maps.Copy(g.installations, expired)
		maps.Copy(g.installations, retracted)
		http.Error(w, "could not persist invitation", 500)
		return
	}
	response := enrollment.Link{Invitation: i.Invitation, URL: base + "/install/" + ticket}
	response.Command = enrollment.InstallCommand(response.URL, q.OS == "windows", q.ServiceMode, i.ProxyURL())
	if proxy != nil && proxy.Managed {
		// The committed invitation is now a durable dependency. Activation is
		// reported only after the worker's own listener check succeeds.
		response.ProxyActivation = enrollment.ProxyActivationPending
		if proxyState == model.ProxyReady {
			response.ProxyActivation = enrollment.ProxyActivationActive
		}
		g.notifyProxyWorkers(proxy.Worker)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func (g *Gateway) pendingInstallation(w http.ResponseWriter, r *http.Request) (installation, bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	ticket := r.PathValue("ticket")
	if !validInstallationTicket(ticket) {
		http.NotFound(w, r)
		return installation{}, false
	}
	g.mu.Lock()
	i, ok := g.installations[enrollment.Hash(ticket)]
	u, userOK := g.users[i.UserID]
	g.mu.Unlock()
	// An incomplete Hybrid pair stays downloadable until its deadline, so the
	// original command can finish a context that failed after redemption.
	if !ok || !userOK || u.Disabled || i.Revoked || (i.RedeemedID != "" && !i.pendingHybrid()) || !time.Now().Before(i.ExpiresAt) {
		http.Error(w, "invitation expired, revoked, or already redeemed", http.StatusGone)
		return i, false
	}
	return i, true
}

func (g *Gateway) installScript(w http.ResponseWriter, r *http.Request) {
	i, ok := g.pendingInstallation(w, r)
	if !ok {
		return
	}
	script, err := enrollment.Script(i.Invitation, i.Gateway+"/install/"+r.PathValue("ticket"))
	if err != nil {
		http.Error(w, "script generation failed", 500)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(script))
}
func (g *Gateway) installInfo(w http.ResponseWriter, r *http.Request) {
	i, ok := g.pendingInstallation(w, r)
	if !ok {
		return
	}
	if arch := r.URL.Query().Get("arch"); arch != "" {
		asset, found := i.Select(arch)
		if !found {
			http.Error(w, "unsupported invitation architecture", http.StatusBadRequest)
			return
		}
		i.Asset = asset
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(i.Invitation)
}
func (g *Gateway) installBinary(w http.ResponseWriter, r *http.Request) {
	i, ok := g.pendingInstallation(w, r)
	if !ok {
		return
	}
	arch := r.URL.Query().Get("arch")
	if arch != "" || len(i.Assets) > 0 {
		asset, found := i.Select(arch)
		if !found {
			http.Error(w, "select a supported architecture with ?arch=amd64 or ?arch=arm64", http.StatusBadRequest)
			return
		}
		i.Asset = asset
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, g.updates.Blob(i.Asset.SHA256))
}

// checkInstallation reports whether redemption would be accepted now, without
// consuming the ticket or reserving a name. An omitted key describes a new
// identity; a supplied key must prove possession so a ticket holder cannot probe
// other identities.
func (g *Gateway) checkInstallation(w http.ResponseWriter, r *http.Request) {
	defer g.trimIdentityCache()
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	ticket := r.PathValue("ticket")
	var q enrollment.Redemption
	if !validInstallationTicket(ticket) || json.NewDecoder(r.Body).Decode(&q) != nil {
		http.Error(w, "invalid enrollment check", http.StatusBadRequest)
		return
	}
	id := ""
	if len(q.PublicKey) != 0 {
		if len(q.PublicKey) != ed25519.PublicKeySize || !ed25519.Verify(q.PublicKey, enrollment.CheckMessage(ticket, q), q.Signature) {
			http.Error(w, "invalid enrollment check", http.StatusBadRequest)
			return
		}
		id = identity.ID(q.PublicKey)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	i, ok := g.installations[enrollment.Hash(ticket)]
	u, userOK := g.users[i.UserID]
	if !ok || !userOK || u.Disabled || i.Revoked || !time.Now().Before(i.ExpiresAt) {
		http.Error(w, "invitation expired or revoked", http.StatusGone)
		return
	}
	if i.RedeemedID != "" {
		if i.RedeemedID != id {
			http.Error(w, "invitation already redeemed", http.StatusGone)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if text, status := g.redemptionConflict(i, id, q); text != "" {
		http.Error(w, text, status)
		return
	}
	// Names of automatic pairs are unreserved until redemption, so report a
	// taken companion name before the System context is installed.
	if i.AutoName && i.HybridRole == "user" && g.companionNameTaken(i, enrollment.SystemName(q.Name)) {
		http.Error(w, "hybrid companion name has an existing invitation or enrollment", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Called under g.mu.
func (g *Gateway) companionNameTaken(i installation, name string) bool {
	if g.clientNameReserved(i.UserID, name) {
		return true
	}
	for _, n := range g.nodes {
		if n.UserID == i.UserID && n.Name == name && n.HybridID != i.HybridID {
			return true
		}
	}
	for _, other := range g.installations {
		if other.UserID == i.UserID && other.HybridID != i.HybridID && g.installationName(other) == name && !other.Revoked && (other.RedeemedID != "" || time.Now().Before(other.ExpiresAt)) {
			return true
		}
	}
	return false
}

// Called under g.mu. Redemption and its preflight share these identity and name
// rules. The empty id is a new identity, which no enrollment can already own.
func (g *Gateway) redemptionConflict(i installation, id string, q enrollment.Redemption) (string, int) {
	if id != "" {
		if err := g.loadIdentityLocked(id); err != nil {
			return "could not verify identity", http.StatusInternalServerError
		}
		if owner := g.owners[id]; owner != "" && owner != i.UserID {
			return "identity cannot be enrolled", http.StatusConflict
		}
		if i.ExtendSystem != "" && g.owners[id] != "" {
			return "the extension needs a separate, new User profile", http.StatusConflict
		}
		if g.clientOwners[id] || g.clientTransports[id] != "" || g.machineStates[id].Unregistered {
			return "invitation requires an eligible local identity", http.StatusConflict
		}
	}
	if i.ReplaceID != "" && i.ReplaceID != id {
		return "invitation requires an eligible local identity", http.StatusConflict
	}
	// An older installer cannot persist the route and would enroll directly.
	if i.ProxyURL() != q.GatewayProxy {
		return "invitation requires an installer that supports its selected gateway proxy; use the generated installation command", http.StatusConflict
	}
	name := i.Name
	if i.AutoName {
		if !validName.MatchString(q.Name) {
			return "auto-name invitation requires a valid signed target hostname", http.StatusBadRequest
		}
		name = q.Name
		for _, previous := range g.installations {
			sameIdentity := id != "" && (previous.RedeemedID == id || previous.ReplaceID == id)
			if previous.ID != i.ID && previous.UserID == i.UserID && g.installationName(previous) == name && !previous.Revoked && !sameIdentity && (previous.RedeemedID != "" || time.Now().Before(previous.ExpiresAt)) {
				return "name has an existing invitation or enrollment", http.StatusConflict
			}
		}
	} else if q.Name != "" {
		return "named invitation does not accept a target-selected name", http.StatusBadRequest
	}
	if g.clientNameReserved(i.UserID, name) {
		return "name is reserved for a client identity", http.StatusConflict
	}
	for _, n := range g.nodes {
		if n.UserID == i.UserID && n.Name == name && n.ID != id {
			return "name is already registered", http.StatusConflict
		}
	}
	return "", 0
}

func (g *Gateway) redeemInstallation(w http.ResponseWriter, r *http.Request) {
	defer g.trimIdentityCache()
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	ticket := r.PathValue("ticket")
	var q enrollment.Redemption
	if !validInstallationTicket(ticket) || json.NewDecoder(r.Body).Decode(&q) != nil || len(q.PublicKey) != ed25519.PublicKeySize || !update.ValidDigest(q.CredentialHash) || !ed25519.Verify(q.PublicKey, enrollment.Message(ticket, q), q.Signature) {
		http.Error(w, "invalid enrollment proof", 400)
		return
	}
	hash, id := enrollment.Hash(ticket), identity.ID(q.PublicKey)
	g.mu.Lock()
	defer g.mu.Unlock()
	i, ok := g.installations[hash]
	u, userOK := g.users[i.UserID]
	if !ok || !userOK || u.Disabled || i.Revoked {
		http.Error(w, "invitation unavailable", http.StatusGone)
		return
	}
	if i.pendingHybrid() && !time.Now().Before(i.ExpiresAt) {
		http.Error(w, "hybrid installation expired", http.StatusGone)
		return
	}
	if i.RedeemedID != "" {
		if i.RedeemedID != id || i.CredentialHash != q.CredentialHash || (q.Arch != "" && q.Arch != i.Asset.Arch) || (len(i.Assets) > 0 && q.Arch == "") || (i.AutoName && q.Name != i.Name) || (!i.AutoName && q.Name != "") {
			http.Error(w, "invitation already redeemed", http.StatusGone)
			return
		}
		// The same locally persisted identity can recover a lost HTTP response.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !time.Now().Before(i.ExpiresAt) {
		http.Error(w, "invitation expired", http.StatusGone)
		return
	}
	if text, status := g.redemptionConflict(i, id, q); text != "" {
		http.Error(w, text, status)
		return
	}
	old := i
	if i.AutoName {
		i.Name = q.Name
	}
	if q.Arch != "" || len(i.Assets) > 0 {
		asset, found := i.Select(q.Arch)
		if !found {
			http.Error(w, "unsupported invitation architecture", http.StatusBadRequest)
			return
		}
		i.Asset = asset
	}
	oldOwner := g.owners[id]
	// A signed redemption replaces this identity's previous installation, even
	// when its name changes. Commit the rename and credential revocation together.
	previousNode, registered := g.nodes[id]
	previousState, hadState := g.machineStates[id]
	if previousState.Name != "" {
		state := previousState
		state.Name = ""
		g.machineStates[id] = state
	}
	if registered {
		n := previousNode
		n.Name = i.Name
		g.nodes[id] = n
	}
	previousInstallations := map[string]installation{}
	for h, previous := range g.installations {
		if h != hash && previous.RedeemedID == id && !previous.Revoked {
			previousInstallations[h] = previous
			previous.Revoked = true
			g.installations[h] = previous
		}
	}
	g.owners[id] = i.UserID
	i.RedeemedID, i.CredentialHash = id, q.CredentialHash
	g.installations[hash] = i
	// The signed redemption selects this identity's gateway route. A managed
	// selection becomes a durable child dependency; any other route replaces
	// a previous managed dependency of the same identity.
	previousDependency, hadDependency := g.proxyDependencies[id]
	if i.GatewayProxy != nil && i.GatewayProxy.Managed {
		g.proxyDependencies[id] = proxyDependency{UserID: i.UserID, Worker: i.GatewayProxy.Worker, URL: i.GatewayProxy.URL, Invitation: i.ID, CreatedAt: time.Now().UTC()}
	} else {
		delete(g.proxyDependencies, id)
	}
	// The installer is the actor; the invitation names who authorized it.
	enrolled := AuditEvent{At: time.Now().UTC(), UserID: i.UserID, Actor: "installer", Via: "invitation", Action: "machine.enroll", Target: clip(g.installationName(i), 128), TargetID: id, Detail: "invitation " + i.ID, SourceIP: sourceIP(r)}
	persisted := change{identities: []string{id}, invitations: []string{hash}, machineStates: []string{id}, proxyDependencies: []string{id}, audit: []AuditEvent{enrolled}}
	if registered {
		persisted.nodes = []string{id}
	}
	for h := range previousInstallations {
		persisted.invitations = append(persisted.invitations, h)
	}
	if err := g.commit(persisted); err != nil {
		if hadState {
			g.machineStates[id] = previousState
		} else {
			delete(g.machineStates, id)
		}
		if registered {
			g.nodes[id] = previousNode
		}
		for h, previous := range previousInstallations {
			g.installations[h] = previous
		}
		if oldOwner == "" {
			delete(g.owners, id)
		}
		g.installations[hash] = old
		if hadDependency {
			g.proxyDependencies[id] = previousDependency
		} else {
			delete(g.proxyDependencies, id)
		}
		http.Error(w, "could not persist enrollment", 500)
		return
	}
	if hadDependency {
		g.notifyProxyWorkers(previousDependency.Worker)
	}
	if i.GatewayProxy != nil && i.GatewayProxy.Managed {
		g.notifyProxyWorkers(i.GatewayProxy.Worker)
	}
	if peer := g.peers[id]; peer != nil {
		_ = peer.ws.CloseNow()
	}
	w.WriteHeader(http.StatusNoContent)
}

func (g *Gateway) revokeInstallation(w http.ResponseWriter, r *http.Request) {
	p := g.requestPrincipal(r)
	g.mu.Lock()
	var hash string
	var old installation
	for h, i := range g.installations {
		if i.UserID == p.UserID && i.ID == r.PathValue("id") {
			hash, old = h, i
			break
		}
	}
	if hash == "" {
		g.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	previous := map[string]installation{hash: old}
	if old.HybridRole == "user" {
		for h, candidate := range g.installations {
			if candidate.UserID == p.UserID && candidate.HybridID == old.HybridID {
				previous[h] = candidate
			}
		}
	}
	// Revoking a redeemed invitation revokes its registered machines'
	// credentials and stops them; unredeemed invitations affect no worker.
	affected := []string{}
	for _, candidate := range previous {
		if n, ok := g.nodes[candidate.RedeemedID]; ok && n.UserID == p.UserID {
			affected = append(affected, n.ID)
		}
	}
	if len(affected) != 0 && g.vaultBearerDeniedLocked(r, p, affected...) {
		g.mu.Unlock()
		http.Error(w, fleetVaultBearerDenied, http.StatusForbidden)
		return
	}
	persisted := change{audit: []AuditEvent{g.auditEventLocked(r, "", "invitation.revoke", g.installationName(old), old.ID, "")}}
	peers := []*connection{}
	for h, candidate := range previous {
		candidate.Revoked = true
		g.installations[h] = candidate
		persisted.invitations = append(persisted.invitations, h)
		if peer := g.peers[candidate.RedeemedID]; peer != nil {
			peers = append(peers, peer)
		}
	}
	err := g.commit(persisted)
	if err != nil {
		maps.Copy(g.installations, previous)
	}
	g.mu.Unlock()
	if err != nil {
		http.Error(w, "could not persist revocation", 500)
		return
	}
	for _, peer := range peers {
		_ = peer.ws.CloseNow()
	}
	// Revoking an unused managed invitation releases its dependency.
	g.mu.Lock()
	for _, candidate := range previous {
		if candidate.GatewayProxy != nil && candidate.GatewayProxy.Managed {
			g.notifyProxyWorkers(candidate.GatewayProxy.Worker)
		}
	}
	g.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// clearInstallations tidies the invitation list. Revoked invitations and
// unredeemed ones past expiry are deleted. Redeemed, unrevoked invitations hold
// their machine's credential, so they are hidden instead and the machine keeps
// working. Revoked incomplete Hybrid records are also hidden until timeout
// retirement. Pending invitations still work and stay listed.
func (g *Gateway) clearInstallations(w http.ResponseWriter, r *http.Request) {
	p := g.requestPrincipal(r)
	now := time.Now()
	if err := g.cleanupHybridInstallations(now); err != nil {
		http.Error(w, "could not clean up expired hybrid installations", http.StatusInternalServerError)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	previous := map[string]installation{}
	persisted := change{}
	removed, hidden := 0, 0
	for hash, i := range g.installations {
		if i.UserID != p.UserID {
			continue
		}
		old := i
		switch {
		case i.pendingHybrid() && i.Revoked && !i.Cleared:
			// Remove revoked history without losing the pair's retirement records.
			i.Cleared = true
			g.installations[hash] = i
			hidden++
		case i.pendingHybrid():
			// Keep the whole pair until timeout cleanup can retire redeemed contexts.
			continue
		case i.Revoked || (i.RedeemedID == "" && !now.Before(i.ExpiresAt)):
			delete(g.installations, hash)
			removed++
		case i.RedeemedID != "" && !i.Cleared:
			i.Cleared = true
			g.installations[hash] = i
			hidden++
		default:
			continue
		}
		previous[hash] = old
		persisted.invitations = append(persisted.invitations, hash)
	}
	if len(previous) > 0 {
		persisted.audit = []AuditEvent{g.auditEventLocked(r, "", "invitation.clear", "", "", fmt.Sprintf("removed %d revoked or expired, hid %d redeemed", removed, hidden))}
		if err := g.commit(persisted); err != nil {
			maps.Copy(g.installations, previous)
			http.Error(w, "could not clear invitations", 500)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"removed": removed, "hidden": hidden})
}

// Called under g.mu. Keep the original signed invitation name unchanged while
// applying owner-selected names to enrollment reservations and authorization.
func (g *Gateway) installationName(i installation) string {
	if name := g.machineStates[i.RedeemedID].Name; i.RedeemedID != "" && name != "" {
		return name
	}
	return i.Name
}

// Called under g.mu after checking the registration signature.
func (g *Gateway) allowInstallation(keyID string, n model.Node) bool {
	bound := strings.HasPrefix(keyID, "install:")
	allowed := !bound
	for _, i := range g.installations {
		if i.UserID != n.UserID {
			continue
		}
		if keyID == "install:"+i.ID {
			if i.Revoked || (i.pendingHybrid() && !time.Now().Before(i.ExpiresAt)) || i.RedeemedID != n.ID || g.installationName(i) != n.Name || i.Asset.OS != n.OS || i.Asset.Arch != n.Software.Arch {
				return false
			}
			if i.HybridRole == "system" && (!n.InstructionOnly || n.RunAs != "system") {
				return false
			}
			allowed = true
			continue
		}
		if !i.Revoked && i.RedeemedID == n.ID {
			return false
		}
		if g.installationName(i) == n.Name && !i.Revoked && i.ReplaceID != n.ID && (i.RedeemedID != "" || time.Now().Before(i.ExpiresAt)) {
			return false
		}
	}
	return allowed
}

func (g *Gateway) forgetMachine(w http.ResponseWriter, r *http.Request) {
	p := g.requestPrincipal(r)
	g.mu.Lock()
	id := r.PathValue("id")
	n, ok := g.nodes[id]
	if !ok || n.UserID != p.UserID {
		g.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	// Unregistering revokes the machine's credential and may stop it now.
	if g.vaultBearerDeniedLocked(r, p, id) {
		g.mu.Unlock()
		http.Error(w, fleetVaultBearerDenied, http.StatusForbidden)
		return
	}
	peer := g.peers[id]
	if peer != nil && r.URL.Query().Get("stop") != "true" {
		g.mu.Unlock()
		http.Error(w, "stop the machine before forgetting its registration", http.StatusConflict)
		return
	}
	old := map[string]installation{}
	for hash, i := range g.installations {
		if i.RedeemedID == id {
			old[hash] = i
			i.Revoked = true
			g.installations[hash] = i
		}
	}
	delete(g.nodes, id)
	previous := g.machineStates[id]
	g.machineStates[id] = model.MachineState{Revision: previous.Revision + 1, Disabled: true, Unregistered: true}
	labels, hadLabels := g.labelOverlays[id]
	delete(g.labelOverlays, id)
	persisted := change{nodes: []string{id}, machineStates: []string{id}, labels: []string{id}, audit: []AuditEvent{g.auditEventLocked(r, "", "machine.unregister", n.Name, id, "")}}
	for hash := range old {
		persisted.invitations = append(persisted.invitations, hash)
	}
	if err := g.commit(persisted); err != nil {
		g.machineStates[id] = previous
		g.nodes[id] = n
		if hadLabels {
			g.labelOverlays[id] = labels
		}
		for hash, i := range old {
			g.installations[hash] = i
		}
		g.mu.Unlock()
		http.Error(w, "could not remove registration", 500)
		return
	}
	delete(g.updateStatus, id)
	// A managed proxy dependency stays until the child acknowledges retirement.
	if d, ok := g.proxyDependencies[id]; ok {
		g.notifyProxyWorkers(d.Worker)
	}
	g.mu.Unlock()
	if peer != nil {
		_ = peer.ws.CloseNow()
	}
	w.WriteHeader(http.StatusNoContent)
}
