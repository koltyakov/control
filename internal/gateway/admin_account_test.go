package gateway

import (
	"encoding/json"
	"strings"
	"testing"
)

func setAdmin(t *testing.T, base, key, id string, admin bool, want int) {
	t.Helper()
	if status, data := vaultHTTP(t, base, key, "PATCH", "/v1/admin/users/"+id, map[string]bool{"admin": admin}); status != want {
		t.Fatalf("set administrator %t: status %d, want %d: %s", admin, status, want, data)
	}
}

func TestAdministratorAccount(t *testing.T) {
	t.Parallel()
	g, s := installationFixture(t)
	aliceUser, a := createTestUser(t, s, "alice")
	bobUser, b := createTestUser(t, s, "bob")
	provisionBrowser(t, a, "")
	provisionBrowser(t, b, "")
	alice, bob := browserLogin(t, s.URL, "alice", browserPassword), browserLogin(t, s.URL, "bob", browserPassword)
	reads := []string{"/console/api/admin/users", "/console/api/admin/updates", "/console/api/admin/vault", "/console/api/admin/metrics"}
	for _, path := range reads {
		alice.request(t, "GET", path, nil, 403)
	}

	// Only existing administrators appoint others.
	setAdmin(t, s.URL, a.Key, aliceUser.ID, true, 403)
	alice.request(t, "PATCH", "/console/api/admin/users/"+aliceUser.ID, map[string]bool{"admin": true}, 403)
	setAdmin(t, s.URL, superKey, legacyUser, true, 409)
	setAdmin(t, s.URL, superKey, "missing", true, 404)
	setAdmin(t, s.URL, superKey, aliceUser.ID, true, 200)

	// The open session gains the role; the account keeps its own fleet.
	for _, path := range reads {
		alice.request(t, "GET", path, nil, 200)
		bob.request(t, "GET", path, nil, 403)
	}
	var session struct {
		Role, UserID string
		Admin        bool
	}
	data, _ := alice.request(t, "GET", "/console/api/session", nil, 200)
	if err := json.Unmarshal(data, &session); err != nil || !session.Admin || session.Role != roleUser || session.UserID != aliceUser.ID {
		t.Fatalf("administrator session: %s: %v", data, err)
	}
	if data, _ = alice.request(t, "GET", "/console/api/audit?category=account", nil, 200); !strings.Contains(string(data), "account.admin") || !strings.Contains(string(data), `"fleet":"bob"`) {
		t.Fatalf("administrator activity is not gateway-wide: %s", data)
	}
	if data, _ = bob.request(t, "GET", "/console/api/audit", nil, 200); strings.Contains(string(data), "alice") {
		t.Fatalf("another fleet's activity leaked: %s", data)
	}

	// The role stays in the browser. Copied CLI keys gain nothing, and cannot
	// reach the role by resetting the password.
	for _, path := range []string{"/v1/admin/users", "/v1/admin/updates", "/v1/admin/metrics"} {
		if status, _ := vaultHTTP(t, s.URL, a.Key, "GET", path, nil); status != 403 {
			t.Fatalf("account key read %s: %d", path, status)
		}
	}
	if status, data := vaultHTTP(t, s.URL, a.Key, "PUT", "/v1/console/password", map[string]string{"password": "copied key password"}); status != 403 || !strings.Contains(string(data), "administers the gateway") {
		t.Fatalf("account key reset an administrator password: %d %s", status, data)
	}
	// Publishing executables needs the superuser key, not a browser.
	alice.request(t, "POST", "/console/api/admin/updates", map[string]string{}, 405)

	// Administrators manage other accounts, but cannot lock themselves out or
	// take over the operator login.
	alice.request(t, "PUT", "/console/api/console/password", map[string]string{"username": "bob", "password": "set by administrator"}, 204)
	bob.request(t, "GET", "/console/api/status", nil, 401)
	bob = browserLogin(t, s.URL, "bob", "set by administrator")
	alice.request(t, "PUT", "/console/api/console/password", map[string]string{"username": "@operator", "password": "set by administrator"}, 404)
	alice.request(t, "PUT", "/console/api/console/password", map[string]string{"username": "alice", "password": "without the current one"}, 403)
	alice.request(t, "DELETE", "/console/api/admin/users/"+aliceUser.ID, nil, 409)
	alice.request(t, "PATCH", "/console/api/admin/users/"+aliceUser.ID, map[string]bool{"admin": false}, 409)

	// Administrators appoint and remove each other, effective immediately.
	alice.request(t, "PATCH", "/console/api/admin/users/"+bobUser.ID, map[string]bool{"admin": true}, 200)
	bob.request(t, "GET", "/console/api/admin/users", nil, 200)
	alice.request(t, "PATCH", "/console/api/admin/users/"+bobUser.ID, map[string]bool{"admin": false}, 200)
	bob.request(t, "GET", "/console/api/admin/users", nil, 403)
	bob.request(t, "PUT", "/console/api/admin/vault", map[string]any{"revision": 0, "enabled": true}, 403)
	if countAudit(t, g, "account.admin") != 2 || countAudit(t, g, "account.admin_remove") != 1 {
		t.Fatal("administrator changes must be audited once each")
	}
}

// A bearer key must not obtain a browser login that can turn off a lock.
func TestAdministratorAccountFollowsLocks(t *testing.T) {
	t.Parallel()
	_, s := installationFixture(t)
	aliceUser, a := createTestUser(t, s, "alice")
	bobUser, b := createTestUser(t, s, "bob")
	provisionBrowser(t, a, "")
	provisionBrowser(t, b, "")
	setAdmin(t, s.URL, superKey, aliceUser.ID, true, 200)
	bob := browserLogin(t, s.URL, "bob", browserPassword)
	bob.request(t, "PUT", "/console/api/fleet/vault", map[string]any{"revision": 0, "enabled": true}, 200)

	setAdmin(t, s.URL, superKey, bobUser.ID, true, 403)
	if status, _ := vaultHTTP(t, s.URL, superKey, "PUT", "/v1/console/password", map[string]string{"username": "alice", "password": "another password"}); status != 403 {
		t.Fatal("a bearer key took over an administrator login while a lock was on", status)
	}
	alice := browserLogin(t, s.URL, "alice", browserPassword)
	alice.request(t, "PATCH", "/console/api/admin/users/"+bobUser.ID, map[string]bool{"admin": true}, 200)
	// Withdrawing the role never waits for a lock.
	setAdmin(t, s.URL, superKey, aliceUser.ID, false, 200)
	alice.request(t, "GET", "/console/api/admin/users", nil, 403)
}

func TestAdministratorAccountSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	open := func(key string) *Gateway {
		t.Helper()
		g, err := New(dir, commonKey, Options{SuperuserKey: key})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := open(superKey)
	u := User{ID: "alice-id", Name: "alice", Admin: true}
	g.mu.Lock()
	g.users[u.ID] = u
	err := g.commit(change{users: []string{u.ID}})
	g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err = g.Close(); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]bool{superKey: true, "": false} {
		g = open(key)
		g.mu.Lock()
		got := g.accountAdministersLocked(u.ID)
		g.mu.Unlock()
		if got != want {
			t.Errorf("superuser configured %t: administers = %t", key != "", got)
		}
		if err = g.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
