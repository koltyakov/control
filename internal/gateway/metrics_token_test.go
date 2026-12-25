package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const scrapeToken = "metrics-scrape-token-0123456789abcdef"

func TestMetricsTokenReadsOnlyMetrics(t *testing.T) {
	g, err := New(t.TempDir(), commonKey, Options{SuperuserKey: superKey, MetricsToken: scrapeToken})
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(g.Handler())
	defer func() { s.Close(); _ = g.Close() }()
	endpoint := s.URL + "/v1/admin/metrics"
	for _, key := range []string{scrapeToken, superKey} {
		if status, _, body := metricsRequest(t, endpoint+"?format=prometheus", key, ""); status != http.StatusOK || !strings.Contains(body, "control_gateway_connects_total") {
			t.Fatalf("scrape refused: HTTP %d %s", status, body)
		}
	}
	if status, contentType, _ := metricsRequest(t, endpoint, scrapeToken, ""); status != http.StatusOK || contentType != "application/json" {
		t.Fatalf("JSON refused: HTTP %d %s", status, contentType)
	}
	if n := g.counters.authFailures.Load(); n != 0 {
		t.Fatalf("valid scrapes counted as %d authentication failures", n)
	}

	// Near misses count exactly like any other unknown credential.
	for i, key := range []string{"", scrapeToken[:len(scrapeToken)-1], scrapeToken + "x"} {
		if status, _, _ := metricsRequest(t, endpoint, key, ""); status != http.StatusForbidden || g.counters.authFailures.Load() != int64(i+1) {
			t.Fatalf("token %q: HTTP %d after %d failures", key, status, g.counters.authFailures.Load())
		}
	}
	if status, _, _ := metricsRequest(t, endpoint, commonKey, ""); status != http.StatusForbidden {
		t.Fatalf("common key read metrics: HTTP %d", status)
	}

	// The token is not a credential anywhere else, including administration.
	if role, _ := g.role(scrapeToken); role != "" {
		t.Fatalf("metrics token resolves to role %q", role)
	}
	for _, route := range []string{
		"GET /v1/status", "GET /v1/nodes", "GET /v1/updates", "GET /v1/audit", "GET /v1/admin/users", "GET /v1/admin/updates",
		"GET /v1/connect", "GET /v1/client/connect", "POST /v1/admin/metrics", "POST /v1/admin/users", "POST /v1/admin/updates/check",
		"DELETE /v1/audit", "GET /console/api/admin/metrics",
	} {
		method, path, _ := strings.Cut(route, " ")
		r, err := http.NewRequestWithContext(t.Context(), method, s.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+scrapeToken)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 400 || resp.StatusCode >= 500 {
			t.Fatalf("%s admitted the metrics token: HTTP %d", route, resp.StatusCode)
		}
	}
}

func TestMetricsTokenValidation(t *testing.T) {
	const pool = "common-pool-token-longer-than-32-characters"
	for name, token := range map[string]string{"short": scrapeToken[:31], "common token": pool, "superuser key": superKey} {
		if g, err := New(t.TempDir(), pool, Options{SuperuserKey: superKey, MetricsToken: token}); err == nil {
			_ = g.Close()
			t.Errorf("%s accepted as a metrics token", name)
		} else if strings.Contains(err.Error(), token) {
			t.Errorf("%s: error exposes the token", name)
		}
	}
	// Unset means no metrics token, not an empty one.
	g, s := limitedGateway(t, DefaultLimits())
	if status, _, _ := metricsRequest(t, s.URL+"/v1/admin/metrics", "", ""); status != http.StatusForbidden || g.counters.authFailures.Load() != 1 {
		t.Fatalf("missing credential: HTTP %d", status)
	}
}
