package node

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/koltyakov/control/internal/model"
)

// hostServer records the Host of each request and redirects to ?to=.
func hostServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var hosts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hosts = append(hosts, r.Host)
		mu.Unlock()
		if to := r.URL.Query().Get("to"); to != "" {
			// http.Redirect would rewrite the location under test.
			w.Header().Set("Location", to)
			w.WriteHeader(http.StatusFound)
		}
	}))
	t.Cleanup(server.Close)
	return server, func() []string {
		mu.Lock()
		defer mu.Unlock()
		seen := hosts
		hosts = nil
		return seen
	}
}

func httpProviders(n *Node) map[string]func(context.Context, json.RawMessage, Execution) (any, error) {
	return map[string]func(context.Context, json.RawMessage, Execution) (any, error){"http.request": n.httpRequest, "http.download": n.httpDownload}
}

func TestHTTPHostHeader(t *testing.T) {
	t.Parallel()
	n := localNode(t, nil)
	setTestSecret(t, n, "api.token", "private-api-token")
	server, seen := hostServer(t)
	urlHost := hostOf(t, server.URL)
	secret := map[string]any{"Authorization": map[string]any{"secret": "api.token"}}
	for name, run := range httpProviders(n) {
		t.Run(name, func(t *testing.T) {
			request := func(params map[string]any) error {
				params["url"] = server.URL
				_, err := run(t.Context(), model.JSON(params), Execution{Log: io.Discard, Owner: "owner"})
				return err
			}
			for _, tc := range []struct{ header, value, want string }{
				{"Host", "virtual.example", "virtual.example"},
				{"hOST", "virtual.example:8443", "virtual.example:8443"},
				{"Host", "[2001:db8::1]:80", "[2001:db8::1]:80"},
				{"X-Host", "other.example", urlHost},
			} {
				if err := request(map[string]any{"headers": map[string]string{tc.header: tc.value}}); err != nil {
					t.Fatal(tc, err)
				}
				if got := seen(); len(got) != 1 || got[0] != tc.want {
					t.Fatal("server saw another Host", tc, got)
				}
			}
			// Naming the URL's own host changes nothing, also with a secret.
			if err := request(map[string]any{"headers": map[string]string{"Host": urlHost}, "headerSecrets": secret}); err != nil {
				t.Fatal(err)
			}
			if got := seen(); len(got) != 1 || got[0] != urlHost {
				t.Fatal("redundant Host", got)
			}
			refused := map[string]map[string]any{
				"override with a secret": {"headers": map[string]string{"host": "virtual.example"}, "headerSecrets": secret},
				"secret as host":         {"headerSecrets": map[string]any{"host": map[string]any{"secret": "api.token"}}},
				"given twice":            {"headers": map[string]string{"Host": "a.example", "host": "b.example"}},
			}
			for _, value := range []string{"", ":80", "a.example/path", "user@a.example", "a.example b", "a.example:port", "a.example\r\nX: y", "a<b", "http://a.example"} {
				refused["value "+value] = map[string]any{"headers": map[string]string{"Host": value}}
			}
			for name, params := range refused {
				if err := request(params); err == nil || !strings.Contains(err.Error(), "Host header") {
					t.Errorf("%s: %v", name, err)
				}
				if got := seen(); len(got) != 0 {
					t.Errorf("%s: a request was sent to %v", name, got)
				}
			}
		})
	}
}

func TestHTTPHostHeaderStaysWithItsServer(t *testing.T) {
	t.Parallel()
	n := localNode(t, nil)
	server, seen := hostServer(t)
	other, otherSeen := hostServer(t)
	otherHost := hostOf(t, other.URL)
	for name, run := range httpProviders(n) {
		get := func(location string) {
			t.Helper()
			params := map[string]any{"url": server.URL + "/?to=" + location, "headers": map[string]string{"Host": "virtual.example"}}
			if _, err := run(t.Context(), model.JSON(params), Execution{Log: io.Discard, Owner: "owner"}); err != nil {
				t.Fatal(name, location, err)
			}
		}
		get("/next")
		if got := seen(); len(got) != 2 || got[0] != "virtual.example" || got[1] != "virtual.example" {
			t.Fatal(name, "relative redirect lost the Host", got)
		}
		// Go treats a location without a scheme as relative to this server.
		for _, location := range []string{other.URL + "/next", "//" + otherHost + "/next"} {
			get(location)
			if got := otherSeen(); len(got) != 1 || got[0] != otherHost {
				t.Fatal(name, "another server received the Host", location, got)
			}
			_ = seen()
		}
	}
	// The default redirect limit still applies.
	if _, err := n.httpRequest(t.Context(), model.JSON(map[string]any{"url": server.URL + "/?to=%3Fto%3D%252F"}), Execution{Log: io.Discard}); err != nil {
		t.Fatal(err)
	}
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/", http.StatusFound) }))
	defer loop.Close()
	if _, err := n.httpRequest(t.Context(), model.JSON(map[string]any{"url": loop.URL}), Execution{Log: io.Discard}); err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
		t.Fatal("redirect loop", err)
	}
}

// A stored secret must not change responses it does not appear in.
func TestHTTPResponseKeepsBytesWithoutSecrets(t *testing.T) {
	t.Parallel()
	const body = "{\n  \"z\": 1.50,\n  \"a\": \"<caf\\u00e9>\",\n  \"a\": 1e3\n}\n"
	n := localNode(t, nil)
	setTestSecret(t, n, "api.token", "private-api-token")
	response := body
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, response) }))
	defer server.Close()
	get := func() string {
		t.Helper()
		value, err := n.httpRequest(t.Context(), model.JSON(map[string]any{"url": server.URL, "encoding": "text"}), Execution{Log: io.Discard})
		if err != nil {
			t.Fatal(err)
		}
		return value.(map[string]any)["body"].(string)
	}
	if got := get(); got != body {
		t.Fatalf("body changed:\n%s", got)
	}
	// The first value of a duplicate key is invisible to most decoders.
	response = `{"token": "\u0070rivate-api-token", "token": "none"}`
	if got := get(); strings.Contains(got, "rivate-api-token") {
		t.Fatalf("shadowed secret returned: %s", got)
	}
}
