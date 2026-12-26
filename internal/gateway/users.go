package gateway

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"github.com/koltyakov/control/internal/identity"
)

type User struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"createdAt"`
	Disabled  bool      `json:"disabled"`
	// Admin lets this account's browser sessions administer the gateway. Its
	// CLI keys keep their fleet scope.
	Admin bool `json:"admin,omitempty"`
	// Avatar is the seed of a generated console picture; empty shows the
	// account's initial.
	Avatar string `json:"avatar,omitempty"`
}

type principal struct {
	Role, KeyID, UserID string
	// Admin is set only for a browser session of an administrator account.
	Admin bool
	// Username is an account key's browser username, published with the
	// credential index so /v1/auth need not wait on g.mu.
	Username string
	// Installation is the g.installations key of an installation credential,
	// so registration finds its invitation without scanning them all.
	Installation string
	target       *keyTime // Set only for a recognized gateway access key.
}

// administers reports gateway-wide authority: the superuser credential, or a
// browser session of an account that was made an administrator.
func (p principal) administers() bool { return p.Role == roleSuperuser || p.Admin }

// accountAdministersLocked reports whether user's browser sessions administer
// the gateway. Like the operator login, that needs a configured superuser key.
// Caller holds g.mu.
func (g *Gateway) accountAdministersLocked(user string) bool {
	u := g.users[user]
	return u.Admin && !u.Disabled && g.superuser != ""
}

// administersLocked rechecks the caller while holding g.mu: a sign-out or a
// withdrawn administrator role may have committed after middleware admitted the
// request but before its mutation.
func (g *Gateway) administersLocked(r *http.Request) bool {
	p := g.requestPrincipal(r)
	if _, browser := r.Context().Value(consoleContextKey{}).(consoleContext); !browser {
		return p.Role == roleSuperuser
	}
	return g.consolePolicySessionLiveLocked(r) && (p.Role == roleSuperuser || g.accountAdministersLocked(p.UserID))
}

func newCredential() (string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	return "ctl_" + base64.RawURLEncoding.EncodeToString(secret[:]), nil
}

func (g *Gateway) fleetAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := g.requestPrincipal(r)
		if !managesFleet(p.Role) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (g *Gateway) userRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/admin/users", g.admin(g.createUser))
	mux.HandleFunc("GET /v1/admin/users", g.admin(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		users := []User{}
		for _, u := range g.users {
			// The superuser key's own fleet record anchors that key and cannot be
			// managed as an account, so it is listed only while it has machines.
			if u.ID == legacyUser {
				if !g.fleetHasMachinesLocked(u.ID) {
					continue
				}
				u.Name = g.adminLoginLocked()
			}
			users = append(users, u)
		}
		g.mu.Unlock()
		sort.Slice(users, func(i, j int) bool { return users[i].Name < users[j].Name })
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(users)
	}))
	mux.HandleFunc("PATCH /v1/admin/users/{id}", g.admin(g.setUserAdmin))
	mux.HandleFunc("DELETE /v1/admin/users/{id}", g.admin(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		if !g.administersLocked(r) {
			g.mu.Unlock()
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		u, ok := g.users[r.PathValue("id")]
		if !ok {
			g.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		if u.ID == legacyUser {
			g.mu.Unlock()
			http.Error(w, "the superuser key's own fleet cannot be disabled", http.StatusConflict)
			return
		}
		if u.ID == g.requestPrincipal(r).UserID {
			g.mu.Unlock()
			http.Error(w, "you cannot disable your own account; ask another administrator", http.StatusConflict)
			return
		}
		old := u
		u.Disabled = true
		g.users[u.ID] = u
		err := g.commit(change{users: []string{u.ID}, audit: []AuditEvent{g.auditEventLocked(r, u.ID, "account.disable", u.Name, u.ID, "")}})
		if err != nil {
			g.users[u.ID] = old
		}
		peers := []*connection{}
		for _, p := range g.peers {
			if p.userID == u.ID {
				peers = append(peers, p)
			}
		}
		g.mu.Unlock()
		if err != nil {
			http.Error(w, "could not persist user revocation", 500)
			return
		}
		for _, p := range peers {
			_ = p.ws.CloseNow()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}

func (g *Gateway) createUser(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var q struct {
		Name string `json:"name"`
	}
	if json.NewDecoder(r.Body).Decode(&q) != nil || !validName.MatchString(q.Name) {
		http.Error(w, "valid user name required", 400)
		return
	}
	token, err := newCredential()
	if err != nil {
		http.Error(w, "key generation failed", 500)
		return
	}
	u := User{ID: identity.NewID(), Name: q.Name, CreatedAt: time.Now().UTC()}
	k := keyRecord{APIKey: APIKey{ID: identity.NewID(), UserID: u.ID, Name: "account", Role: "user", CreatedAt: u.CreatedAt}, Hash: tokenHash(token)}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.administersLocked(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if q.Name == adminLogin {
		http.Error(w, "admin is the superuser key's login; choose another name", http.StatusConflict)
		return
	}
	for _, existing := range g.users {
		if existing.Name == q.Name {
			http.Error(w, "user name already registered", http.StatusConflict)
			return
		}
	}
	if len(g.users) >= 4096 {
		http.Error(w, "user limit reached", http.StatusConflict)
		return
	}
	g.users[u.ID] = u
	g.keys[k.ID] = k
	if err = g.commit(change{users: []string{u.ID}, keys: []string{k.ID}, audit: []AuditEvent{g.auditEventLocked(r, u.ID, "account.create", u.Name, u.ID, "")}}); err != nil {
		delete(g.users, u.ID)
		delete(g.keys, k.ID)
		http.Error(w, "could not persist user", 500)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"user": u, "token": token})
}

// fleetHasMachinesLocked reports whether user has a registered machine. Caller
// holds g.mu.
func (g *Gateway) fleetHasMachinesLocked(user string) bool {
	for _, n := range g.nodes {
		if n.UserID == user {
			return true
		}
	}
	return false
}

// setUserAdmin makes an account a gateway administrator or withdraws that.
// Existing sessions follow the change with their next request.
func (g *Gateway) setUserAdmin(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Admin *bool `json:"admin"`
	}
	if !decodeStrict(w, r, 4096, &q) || q.Admin == nil {
		http.Error(w, "admin must be true or false", http.StatusBadRequest)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.administersLocked(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	u, ok := g.users[r.PathValue("id")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, browser := r.Context().Value(consoleContextKey{}).(consoleContext)
	switch {
	case u.ID == legacyUser:
		http.Error(w, "the superuser key already administers the gateway", http.StatusConflict)
		return
	case *q.Admin && u.Disabled:
		http.Error(w, "this account is disabled", http.StatusConflict)
		return
	case !*q.Admin && browser && u.ID == g.requestPrincipal(r).UserID:
		http.Error(w, "you cannot remove your own administrator role; ask another administrator", http.StatusConflict)
		return
	// An administrator's browser login can change every lock. As with a
	// password reset, a bearer key must not obtain one while a lock is on.
	case *q.Admin && !u.Admin && !browser && g.anyVaultConfiguredLocked():
		http.Error(w, "a fleet or gateway lock is configured; turn it off first, or do this from an administrator's browser session", http.StatusForbidden)
		return
	}
	if u.Admin != *q.Admin {
		old := u
		u.Admin = *q.Admin
		g.users[u.ID] = u
		event := g.auditEventLocked(r, u.ID, actionVerb(u.Admin, "account.admin", "account.admin_remove"), u.Name, u.ID, "")
		if err := g.commit(change{users: []string{u.ID}, audit: []AuditEvent{event}}); err != nil {
			g.users[u.ID] = old
			http.Error(w, "could not persist the administrator role", http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(u)
}
