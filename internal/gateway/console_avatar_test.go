package gateway

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

func TestConsoleAvatar(t *testing.T) {
	t.Parallel()
	const path, seed = "/console/api/session/avatar", "00ff17a2b3c4d5e6"
	const portrait = "p1:" + seed
	const bald = "p2:08123456789abcde"
	dir := t.TempDir()
	open := func() (*Gateway, *httptest.Server) {
		t.Helper()
		g, err := New(dir, commonKey, Options{SuperuserKey: superKey})
		if err != nil {
			t.Fatal(err)
		}
		return g, httptest.NewServer(g.Handler())
	}
	g, s := open()
	defer func() {
		s.Close()
		_ = g.Close()
	}()
	_, a := createTestUser(t, s, "alice")
	_, b := createTestUser(t, s, "bob")
	provisionBrowser(t, a, "")
	provisionBrowser(t, b, "")
	provisionBrowser(t, testAdmin{URL: s.URL, Key: superKey}, "")
	alice := browserLogin(t, s.URL, "alice", browserPassword)
	bob := browserLogin(t, s.URL, "bob", browserPassword)
	operator := browserLogin(t, s.URL, "@operator", browserPassword)
	shows := func(browser testBrowser, want string) {
		t.Helper()
		var session struct{ Avatar *string }
		data, _ := browser.request(t, "GET", "/console/api/session", nil, 200)
		if err := json.Unmarshal(data, &session); err != nil || session.Avatar == nil || *session.Avatar != want {
			t.Fatalf("session avatar: %s, want %q: %v", data, want, err)
		}
	}

	events := func() (count int) {
		t.Helper()
		if err := g.db.QueryRow(`SELECT count(*) FROM audit_events`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}

	shows(alice, "")
	before := events()
	alice.request(t, "PUT", path, map[string]string{"avatar": seed}, 204)
	operator.request(t, "PUT", path, map[string]string{"avatar": portrait}, 204)
	if after := events(); before == 0 || after != before {
		t.Fatal("a picture must not displace management history", before, after)
	}
	shows(alice, seed)
	shows(bob, "")
	shows(operator, portrait)
	bob.request(t, "PUT", path, map[string]string{"avatar": bald}, 204)
	shows(bob, bald)
	// Another browser receives it with the sign-in reply.
	var session struct{ Avatar string }
	data, _ := testBrowser{URL: s.URL}.request(t, "POST", "/console/api/login", map[string]string{"username": "alice", "password": browserPassword}, 200)
	if err := json.Unmarshal(data, &session); err != nil || session.Avatar != seed {
		t.Fatalf("sign-in avatar: %s: %v", data, err)
	}

	for _, body := range []any{
		map[string]string{},
		map[string]any{"avatar": nil},
		map[string]string{"avatar": "00FF17A2B3C4D5E6"},
		map[string]string{"avatar": seed + "0"},
		map[string]string{"avatar": seed + "\n"},
		map[string]string{"avatar": "p1:"},
		map[string]string{"avatar": "p1:00FF17A2B3C4D5E6"},
		map[string]string{"avatar": "p2:" + seed[1:]},
		map[string]string{"avatar": "p3:" + seed},
		map[string]string{"avatar": portrait + "0"},
		map[string]string{"avatar": "<svg onload=x>..."},
		map[string]string{"avatar": seed, "username": "bob"},
	} {
		alice.request(t, "PUT", path, body, 400)
	}
	forged := alice
	forged.CSRF = "wrong"
	forged.request(t, "PUT", path, map[string]string{"avatar": ""}, 403)
	if status, _ := vaultHTTP(t, s.URL, a.Key, "PUT", path, map[string]string{"avatar": ""}); status != 401 {
		t.Fatal("an account key changed the console picture", status)
	}

	// A failed write leaves the acknowledged picture in place.
	if _, err := g.db.Exec(`PRAGMA query_only=ON`); err != nil {
		t.Fatal(err)
	}
	alice.request(t, "PUT", path, map[string]string{"avatar": ""}, 500)
	shows(alice, seed)
	if _, err := g.db.Exec(`PRAGMA query_only=OFF`); err != nil {
		t.Fatal(err)
	}

	// Restarting and changing the administrator role both keep it.
	s.Close()
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g, s = open()
	alice.URL = s.URL
	bob.URL = s.URL
	operator.URL = s.URL
	shows(bob, bald)
	shows(operator, portrait)
	setAdmin(t, s.URL, superKey, userID(t, s, "alice"), true, 200)
	shows(alice, seed)
	alice.request(t, "PUT", path, map[string]string{"avatar": ""}, 204)
	shows(alice, "")
}
