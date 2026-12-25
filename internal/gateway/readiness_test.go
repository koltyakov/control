package gateway

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func probe(h http.Handler, path string) (int, string) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w.Code, w.Body.String()
}

func TestReadinessReportsUnusableDatabase(t *testing.T) {
	g, _ := limitedGateway(t, DefaultLimits())
	h := g.Handler()
	synctest.Test(t, func(t *testing.T) {
		if code, body := probe(h, "/readyz"); code != http.StatusOK || body != "ok\n" {
			t.Fatalf("healthy gateway: HTTP %d %q", code, body)
		}
		// A hung commit holds both the only connection and the mutation lock.
		held, err := g.db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		g.mu.Lock()
		if code, _ := probe(h, "/readyz"); code != http.StatusOK {
			t.Fatalf("cached check was not reused: HTTP %d", code)
		}
		time.Sleep(readinessTTL)
		waits := g.db.Stats().WaitCount
		started := time.Now()
		var probes sync.WaitGroup
		for range 50 {
			probes.Go(func() {
				if code, body := probe(h, "/readyz"); code != http.StatusServiceUnavailable || body != "unavailable\n" {
					t.Errorf("stuck database: HTTP %d %q", code, body)
				}
			})
		}
		probes.Wait()
		if elapsed := time.Since(started); elapsed > readinessTimeout {
			t.Errorf("probes waited %s on a stuck database", elapsed)
		}
		synctest.Wait()
		if n := g.db.Stats().WaitCount - waits; n != 1 {
			t.Errorf("anonymous probes started %d database checks, want 1", n)
		}
		// Proxy readiness depends on liveness, which says nothing about storage.
		if code, body := probe(h, "/healthz"); code != http.StatusOK || body != "ok\n" {
			t.Errorf("liveness changed: HTTP %d %q", code, body)
		}
		g.mu.Unlock()
		if err := held.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(readinessTTL)
		if code, _ := probe(h, "/readyz"); code != http.StatusOK {
			t.Fatalf("recovered gateway: HTTP %d", code)
		}
	})
}

func TestReadinessEndsWithGateway(t *testing.T) {
	g, _ := limitedGateway(t, DefaultLimits())
	h := g.Handler()
	if code, _ := probe(h, "/readyz"); code != http.StatusOK {
		t.Fatalf("running gateway: HTTP %d", code)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	// The cached success is still fresh and must not outlive the gateway.
	if code, body := probe(h, "/readyz"); code != http.StatusServiceUnavailable || body != "unavailable\n" {
		t.Fatalf("closed gateway: HTTP %d %q", code, body)
	}
}

func TestCommitFailuresAreCountedAndLogged(t *testing.T) {
	g, s := limitedGateway(t, DefaultLimits())
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(previous)
	admin := testAdmin{URL: s.URL, Key: superKey}
	if _, err := g.db.Exec(`PRAGMA query_only=ON`); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := admin.JSON(t.Context(), "POST", "/v1/admin/users", map[string]string{"name": "private-account"}, nil); err == nil {
			t.Fatal("mutation succeeded on a read-only database")
		}
	}
	if _, err := g.db.Exec(`PRAGMA query_only=OFF`); err != nil {
		t.Fatal(err)
	}
	if err := admin.JSON(t.Context(), "POST", "/v1/admin/users", map[string]string{"name": "private-account"}, nil); err != nil {
		t.Fatal(err)
	}
	// Three failures in one burst are all counted but logged once.
	if n := strings.Count(logged.String(), "level=ERROR"); n != 1 || !strings.Contains(logged.String(), "readonly") {
		t.Fatalf("logged %d errors: %s", n, logged.String())
	}
	if strings.Contains(logged.String(), "private-account") || strings.Contains(logged.String(), "INSERT") {
		t.Fatalf("log exposes the failed change: %s", logged.String())
	}
	var metrics map[string]any
	if err := admin.JSON(t.Context(), "GET", "/v1/admin/metrics", nil, &metrics); err != nil || metrics["databaseCommitFailures"] != 3.0 {
		t.Fatalf("JSON metrics report %v failures: %v", metrics["databaseCommitFailures"], err)
	}
	if _, _, text := metricsRequest(t, s.URL+"/v1/admin/metrics?format=prometheus", superKey, ""); !strings.Contains(text, "\ncontrol_gateway_database_commit_failures_total 3\n") {
		t.Fatalf("text metrics omit the failures: %s", text)
	}
}
