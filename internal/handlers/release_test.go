package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthReportsBuildAndLeader(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	srv.SetBuild(Build{Version: "0123456789abcdef"})
	leading := true
	srv.SetLeaderCheck(func() bool { return leading })

	get := func() healthResponse {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("health: %d", rec.Code)
		}
		var h healthResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &h); err != nil {
			t.Fatalf("health body %q: %v", rec.Body.String(), err)
		}
		return h
	}
	h := get()
	if h.Status != "ok" || h.Version != "0123456789abcdef" || h.Role != "production" || !h.Background {
		t.Fatalf("unexpected health: %+v", h)
	}
	leading = false
	if get().Background {
		t.Fatal("health says background work runs here after the lock moved")
	}
}

func TestPrereleaseRefusesWritesAndHidesFromSearch(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	srv.SetBuild(Build{Version: "abcdef0123", Prerelease: true})
	h := srv.Handler()

	for _, path := range []string{"/api/alerts/subscribe", "/api/push/subscribe", "/api/invite", "/api/admin/test-alert", "/api/admin/test-push", "/unsubscribe", "/confirm"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"email":"a@example.com"}`)))
		if rec.Code != http.StatusForbidden {
			t.Errorf("POST %s on pre-release: want 403, got %d", path, rec.Code)
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
	if !strings.Contains(rec.Body.String(), "Disallow: /") {
		t.Errorf("robots.txt: %q", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / on pre-release: %d", rec.Code)
	}
	if rec.Header().Get("X-Robots-Tag") != "noindex, nofollow" {
		t.Errorf("X-Robots-Tag: %q", rec.Header().Get("X-Robots-Tag"))
	}
	for _, want := range []string{`class="prerelease-banner"`, "Build abcdef0", `<meta name="robots" content="noindex, nofollow">`, "Alerts are off on pre-release", "[Pre-release]"} {
		if !strings.Contains(body, want) {
			t.Errorf("pre-release page is missing %q", want)
		}
	}
	if strings.Contains(body, `id="subscribe-form"`) {
		t.Error("pre-release page still shows the email sign-up form")
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if !strings.Contains(rec.Body.String(), `"role":"prerelease"`) {
		t.Errorf("health on pre-release: %s", rec.Body.String())
	}
}

func TestProductionHasNoPrereleaseMarks(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	for _, bad := range []string{"prerelease-banner", "noindex", "Pre-release"} {
		if strings.Contains(body, bad) {
			t.Errorf("production page contains %q", bad)
		}
	}
	if rec.Header().Get("X-Robots-Tag") != "" {
		t.Error("production sends X-Robots-Tag")
	}
	if !strings.Contains(body, `id="subscribe-form"`) {
		t.Error("production lost the sign-up form")
	}
}
