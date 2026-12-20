package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func get(t *testing.T, handler http.Handler, target string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.RemoteAddr = "127.0.0.1:50000"
	for name, value := range header {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestServerBasicRoutes(t *testing.T) {
	handler, upstream := testServer(t, nil)

	cases := []struct {
		target string
		status int
	}{
		{"/api/healthz", http.StatusOK},
		{"/api/version", http.StatusOK},
		{"/api/metadata/get", http.StatusBadRequest},
		{"/api/metadata/get?track_name=Nothing&artist_name=Nobody", http.StatusNotFound},
		{"/api/metadata/search?q=nothing", http.StatusOK},
		{"/api/metadata/search?q=nothing&limit=999", http.StatusBadRequest},
		{"/api/lyrics/get", http.StatusBadRequest},
		{"/api/lyrics/get?track_name=Nothing&artist_name=Nobody&duration=-1", http.StatusBadRequest},
		{"/api/lyrics/get?track_name=Nothing&artist_name=Nobody", http.StatusNotFound},
		{"/api/lyrics/search?q=nothing", http.StatusOK},
		{"/api/cover/artist?artist_name=Nobody", http.StatusNotFound},
		{"/api/does-not-exist", http.StatusNotFound},
	}
	for _, tc := range cases {
		rec := get(t, handler, tc.target, nil)
		if rec.Code != tc.status {
			t.Errorf("GET %s = %d, want %d (body %s)", tc.target, rec.Code, tc.status, rec.Body.String())
		}
	}
	if hits := upstream.hits.Load(); hits != 0 {
		t.Errorf("upstream received %d requests with every provider disabled", hits)
	}
}

func TestServerCORSPreflight(t *testing.T) {
	handler, _ := testServer(t, nil)
	req := httptest.NewRequest(http.MethodOptions, "/api/lyrics/get", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("preflight = %d %v", rec.Code, rec.Header())
	}
}

func TestServerRateLimitHonorsTrustedProxy(t *testing.T) {
	handler, _ := testServer(t, map[string]string{
		"TRUST_PROXY":        "true",
		"RATE_LIMIT_PER_SEC": "1000",
		"RATE_LIMIT_PER_MIN": "2",
	})
	// Distinct queries so the short-lived replay cache cannot answer.
	target := func(i int) string { return "/api/metadata/search?q=song" + string(rune('a'+i)) }
	client := map[string]string{"X-Forwarded-For": "203.0.113.7"}
	for i := range 2 {
		if rec := get(t, handler, target(i), client); rec.Code != http.StatusOK {
			t.Fatalf("request %d = %d, want 200", i, rec.Code)
		}
	}
	if rec := get(t, handler, target(2), client); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third request = %d, want 429", rec.Code)
	}
	// Prepending a forged address must not move the client to a fresh bucket.
	spoofed := map[string]string{"X-Forwarded-For": "198.51.100.1, 203.0.113.7"}
	if rec := get(t, handler, target(3), spoofed); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed request = %d, want 429", rec.Code)
	}
	// A genuinely different client is unaffected.
	other := map[string]string{"X-Forwarded-For": "203.0.113.8"}
	if rec := get(t, handler, target(4), other); rec.Code != http.StatusOK {
		t.Fatalf("other client = %d, want 200", rec.Code)
	}
}

// The upstream budget behind a proxy used to be charged to the proxy's own
// address, so one client's misses used up every other client's budget.
func TestServerLyricsUpstreamBudgetIsPerClientBehindProxy(t *testing.T) {
	handler, upstream := testServer(t, map[string]string{
		"TRUST_PROXY":             "true",
		"LRCLIB_FALLBACK_ENABLED": "true",
		"FALLBACK_PER_MIN":        "1",
	})
	miss := func(track, ip string) int {
		rec := get(t, handler, "/api/lyrics/get?track_name="+track+"&artist_name=Nobody",
			map[string]string{"X-Forwarded-For": ip})
		return rec.Code
	}
	if code := miss("First", "203.0.113.7"); code != http.StatusNotFound {
		t.Fatalf("first client miss = %d, want 404", code)
	}
	if upstream.hits.Load() == 0 {
		t.Fatal("a lyrics miss with LRCLIB enabled should reach the upstream")
	}
	if code := miss("Second", "203.0.113.7"); code != http.StatusTooManyRequests {
		t.Fatalf("first client over budget = %d, want 429", code)
	}
	if code := miss("Third", "203.0.113.8"); code != http.StatusNotFound {
		t.Fatalf("second client = %d, want 404 (its own budget)", code)
	}
}

func TestServerHealthzBody(t *testing.T) {
	handler, _ := testServer(t, nil)
	rec := get(t, handler, "/api/healthz", nil)
	var body struct{ Status string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Status != "ok" {
		t.Fatalf("healthz body %q: %v", rec.Body.String(), err)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q", ct)
	}
}
