package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"whereis.cam/internal/storage"
)

func TestSecurityHeaders(t *testing.T) {
	var seenNonce string
	handler := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenNonce = Nonce(r)
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	handler.ServeHTTP(rec, req)

	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("expected X-Frame-Options DENY, got %q", rec.Header().Get("X-Frame-Options"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("expected X-Content-Type-Options nosniff, got %q", rec.Header().Get("X-Content-Type-Options"))
	}

	csp := rec.Header().Get("Content-Security-Policy")
	if seenNonce == "" || len(seenNonce) < 20 {
		t.Fatalf("handler should see a request nonce, got %q", seenNonce)
	}
	for _, want := range []string{
		"script-src 'self' 'nonce-" + seenNonce + "'",
		"object-src 'none'",
		"base-uri 'none'",
		"frame-ancestors 'none'",
		"form-action 'self'",
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q is missing %q", csp, want)
		}
	}
	if strings.Contains(csp, "script-src 'self' 'unsafe-inline'") || strings.Contains(csp, "unsafe-eval") {
		t.Errorf("CSP must not allow inline or eval'd script: %q", csp)
	}

	// A new nonce every request.
	first := seenNonce
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if seenNonce == first {
		t.Error("nonce was reused across requests")
	}
}

func TestNonceOutsideMiddlewareIsEmpty(t *testing.T) {
	if n := Nonce(httptest.NewRequest(http.MethodGet, "/", nil)); n != "" {
		t.Errorf("expected no nonce outside SecurityHeaders, got %q", n)
	}
}

func TestLimitBody(t *testing.T) {
	handler := LimitBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			http.Error(w, "too big", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	small := httptest.NewRecorder()
	handler.ServeHTTP(small, httptest.NewRequest(http.MethodPost, "/api/push/subscribe", strings.NewReader(`{"endpoint":"x"}`)))
	if small.Code != http.StatusOK {
		t.Errorf("small body: got %d", small.Code)
	}

	big := strings.Repeat("a", MaxRequestBody+1)
	declared := httptest.NewRecorder()
	handler.ServeHTTP(declared, httptest.NewRequest(http.MethodPost, "/api/push/subscribe", strings.NewReader(big)))
	if declared.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body with Content-Length: got %d, want 413", declared.Code)
	}

	// No Content-Length (chunked): the reader itself stops at the cap.
	req := httptest.NewRequest(http.MethodPost, "/api/push/subscribe", io.NopCloser(strings.NewReader(big)))
	req.ContentLength = -1
	chunked := httptest.NewRecorder()
	handler.ServeHTTP(chunked, req)
	if chunked.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized chunked body: got %d, want 413", chunked.Code)
	}
}

func TestSameOrigin(t *testing.T) {
	handler := SameOrigin(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	cases := []struct {
		name   string
		method string
		header map[string]string
		want   int
	}{
		{"sibling subdomain POST", http.MethodPost, map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://arr.itspartyti.me"}, http.StatusForbidden},
		{"other site POST", http.MethodPost, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}, http.StatusForbidden},
		{"old browser, other Origin", http.MethodPost, map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"same-origin POST", http.MethodPost, map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://whereis.itspartyti.me"}, http.StatusOK},
		{"mail app one-click unsubscribe (no browser headers)", http.MethodPost, nil, http.StatusOK},
		{"cross-site GET is fine", http.MethodGet, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "https://whereis.itspartyti.me/api/admin/override", strings.NewReader(`{}`))
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("got %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestRecoverer(t *testing.T) {
	handler := Recoverer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("unexpected crash")
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/panic", nil)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("expected status 500, got %d", rec.Code)
	}
}

func TestHitTracker(t *testing.T) {
	tmpDir := t.TempDir()
	db, err := storage.Open(filepath.Join(tmpDir, "tracker.db"))
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	defer db.Close()

	middleware := HitTracker(db)
	handler := middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.Header.Set("User-Agent", "CamTestAgent/1.0")
	req.Header.Set("CF-Connecting-IP", "99.88.77.66")
	req.Header.Set("Referer", "https://search.example/results?q=where+is+cam")
	handler.ServeHTTP(rec, req)

	// Wait briefly for background goroutine
	time.Sleep(50 * time.Millisecond)

	stats, err := db.GetHitStats()
	if err != nil {
		t.Fatalf("failed to get hit stats: %v", err)
	}
	if stats.TotalHits != 1 {
		t.Errorf("expected 1 hit recorded, got %d", stats.TotalHits)
	}
	if len(stats.RecentHits) > 0 && stats.RecentHits[0].IP != "99.88.77.0" {
		t.Errorf("expected the address cut to its /24, got %q", stats.RecentHits[0].IP)
	}
	if len(stats.RecentHits) > 0 && stats.RecentHits[0].Referer != "https://search.example" {
		t.Errorf("expected only the referring site, got %q", stats.RecentHits[0].Referer)
	}

	// Test ignored route like /static/style.css
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/static/style.css", nil)
	handler.ServeHTTP(rec2, req2)
	time.Sleep(50 * time.Millisecond)

	statsAfter, _ := db.GetHitStats()
	if statsAfter.TotalHits != 1 {
		t.Errorf("expected still 1 hit after static asset request, got %d", statsAfter.TotalHits)
	}
}

func TestHitTrackerSkipsAPIAndErrors(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "tracker_skip.db"))
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	defer db.Close()

	handler := HitTracker(db)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/wp-login.php" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	for _, path := range []string{"/api/status", "/wp-login.php"} {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	time.Sleep(50 * time.Millisecond)

	stats, _ := db.GetHitStats()
	if stats.TotalHits != 0 {
		t.Errorf("expected API polls and 404s to be skipped, got %d hits", stats.TotalHits)
	}
}

func TestAnonymizeIP(t *testing.T) {
	cases := map[string]string{
		"203.0.113.77":             "203.0.113.0",
		" 203.0.113.77 ":           "203.0.113.0",
		"2001:db8:abcd:12:1:2:3:4": "2001:db8:abcd::",
		"::ffff:198.51.100.9":      "198.51.100.0",
		"not an address":           "",
		"":                         "",
	}
	for in, want := range cases {
		if got := anonymizeIP(in); got != want {
			t.Errorf("anonymizeIP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRefererSite(t *testing.T) {
	cases := map[string]string{
		"https://search.example/results?q=cam": "https://search.example",
		"http://friend.example/":               "http://friend.example",
		"android-app://com.example.chat":       "android-app://com.example.chat",
		"not a url":                            "",
		"":                                     "",
	}
	for in, want := range cases {
		if got := refererSite(in); got != want {
			t.Errorf("refererSite(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHitTrackerTrimsHitsAlreadyStored(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "tracker_old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RecordHit("/", "203.0.113.77", "UA", "https://friend.example/chat/123"); err != nil {
		t.Fatal(err)
	}
	HitTracker(db)
	deadline := time.Now().Add(2 * time.Second)
	for {
		stats, _ := db.GetHitStats()
		if len(stats.RecentHits) == 1 && stats.RecentHits[0].IP == "203.0.113.0" && stats.RecentHits[0].Referer == "https://friend.example" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("stored hit wasn't trimmed: %+v", stats.RecentHits)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
