package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"whereis.cam/internal/alerts"
	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/middleware"
	"whereis.cam/internal/netutil"
	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
)

func statusOf(t *testing.T, rec *httptest.ResponseRecorder) pub.Status {
	t.Helper()
	var st pub.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatalf("bad status JSON %q: %v", rec.Body.String(), err)
	}
	return st
}

func TestMockPreviewNeedsSignIn(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()

	// A visitor gets the real status, not a fake "Cam is at The Grandview".
	if st := statusOf(t, get(t, srv, "/api/status?mock=pub")); st.AtPub {
		t.Errorf("public ?mock=pub should be ignored, got %+v", st.Pub)
	}
	if body := get(t, srv, "/?mock=pub").Body.String(); strings.Contains(body, "The Grandview!") {
		t.Error("public page rendered the mock pub")
	}

	// Cam, signed in, can still preview.
	req := httptest.NewRequest(http.MethodGet, "/api/status?mock=pub", nil)
	req.AddCookie(loginAdmin(t, srv))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if st := statusOf(t, rec); !st.AtPub || st.Pub.Name != "The Grandview" {
		t.Errorf("signed-in preview should show the mock pub, got %+v", st)
	}

	// Local development switches it on for everyone.
	srv.SetAllowMockPreview(true)
	if st := statusOf(t, get(t, srv, "/api/status?mock=pub")); !st.AtPub {
		t.Error("ALLOW_MOCK_PREVIEW should let anyone preview")
	}
}

func TestForcedRefreshIsRateLimited(t *testing.T) {
	var fetches atomic.Int32
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		_ = json.NewEncoder(w).Encode([]homeassistant.EntityState{{EntityID: "person.cam", State: "home"}})
	}))
	defer ha.Close()

	store, err := storage.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv, err := NewServer(homeassistant.NewClient(ha.URL, "x", time.Minute), pub.NewDetector("person.cam", nil, nil), nil, nil, store, "")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	srv.now = func() time.Time { return now }

	for i := 0; i < 20; i++ {
		get(t, srv, "/api/status?fresh=1")
	}
	if n := fetches.Load(); n != 1 {
		t.Fatalf("20 quick ?fresh=1 requests reached Home Assistant %d times, want 1", n)
	}

	now = now.Add(forcedRefreshGap)
	get(t, srv, "/api/status?fresh=1")
	if n := fetches.Load(); n != 2 {
		t.Errorf("after the gap a forced refresh should go through, got %d fetches", n)
	}
}

func TestStatusErrorHidesDetails(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv, err := NewServer(homeassistant.NewClient("http://127.0.0.1:1", "x", time.Second), pub.NewDetector("person.cam", nil, nil), nil, nil, store, "")
	if err != nil {
		t.Fatal(err)
	}
	rec := get(t, srv, "/api/status")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want 503", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "127.0.0.1") || strings.Contains(body, "details") || strings.Contains(body, "dial") {
		t.Errorf("error response leaks internals: %s", body)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("error response should still be readable cross-origin")
	}
}

func TestStatusAPIIsReadableCrossOrigin(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	rec := get(t, srv, "/api/status")
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
	}
	if rec.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Error("the status API must never allow credentials cross-origin")
	}
}

func TestAdminAPIRequiresJSON(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	cookie := loginAdmin(t, srv)

	// A cross-site form or no-cors fetch can only send text/plain or form
	// bodies; those must be refused even with Cam's cookie.
	for _, path := range []string{"/api/admin/override", "/api/admin/test-alert", "/api/admin/test-push", "/api/admin/subscribers/unsubscribe"} {
		for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", ""} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"mode":"secret_pint_cheeky"}`))
			if ct != "" {
				req.Header.Set("Content-Type", ct)
			}
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Errorf("%s with %q: got %d, want 415", path, ct, rec.Code)
			}
		}
	}
	if o, _ := srv.store.GetOverrideState(); o.Mode == "secret_pint_cheeky" {
		t.Error("a non-JSON request changed the override")
	}
}

func TestRemoteUserChecks(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	tp, _ := netutil.ParseTrustedProxies([]string{"127.0.0.1"})
	srv.SetTrustedProxies(tp)

	authed := func(host, peer, secret string) bool {
		req := httptest.NewRequest(http.MethodGet, "http://"+host+"/dashboard", nil)
		req.RemoteAddr = peer + ":40000"
		req.Header.Set("Remote-User", "cam")
		if secret != "" {
			req.Header.Set("X-Proxy-Auth", secret)
		}
		return srv.isAuthenticated(req)
	}

	// No host or secret configured: the old behaviour (trusted proxy only).
	if !authed("whereis.cam", "127.0.0.1", "") {
		t.Error("trusted proxy with Remote-User should sign in when no extra checks are set")
	}
	if authed("whereis.itspartyti.me", "203.0.113.5", "") {
		t.Error("Remote-User from an untrusted peer must never count")
	}

	srv.SetDashboardAuth(DashboardAuth{Host: "whereis.itspartyti.me"})
	if authed("whereis.cam", "127.0.0.1", "") {
		t.Error("Remote-User on the public host must not sign in once the dashboard host is set")
	}
	if !authed("whereis.itspartyti.me", "127.0.0.1", "") || !authed("WHEREIS.ITSPARTYTI.ME:443", "127.0.0.1", "") {
		t.Error("Remote-User on the dashboard host should sign in")
	}

	srv.SetDashboardAuth(DashboardAuth{Host: "whereis.itspartyti.me", ProxySecret: "s3cret-from-nginx"})
	if authed("whereis.itspartyti.me", "127.0.0.1", "") || authed("whereis.itspartyti.me", "127.0.0.1", "wrong") {
		t.Error("Remote-User without the proxy secret must not sign in")
	}
	if !authed("whereis.itspartyti.me", "127.0.0.1", "s3cret-from-nginx") {
		t.Error("Remote-User with the proxy secret should sign in")
	}
}

func newPushTestServer(t *testing.T) *Server {
	t.Helper()
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mockHA.Close)
	pushSvc, err := alerts.NewPushService(srv.store, "cam@whereis.cam")
	if err != nil {
		t.Fatal(err)
	}
	srv.pushService = pushSvc
	return srv
}

func postPushSub(srv *Server, ip, endpoint, p256dh, auth string) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"endpoint":%q,"keys":{"p256dh":%q,"auth":%q}}`, endpoint, p256dh, auth)
	req := httptest.NewRequest(http.MethodPost, "/api/push/subscribe", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = ip + ":1234"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestPushSubscribeLimits(t *testing.T) {
	srv := newPushTestServer(t)

	if rec := postPushSub(srv, "198.51.100.1", "https://fcm.googleapis.com/fcm/send/a", strings.Repeat("k", maxPushKeyLen+1), "auth"); rec.Code != http.StatusBadRequest {
		t.Errorf("oversized key: got %d, want 400", rec.Code)
	}
	if rec := postPushSub(srv, "198.51.100.1", "https://fcm.googleapis.com/fcm/send/a", "", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("missing keys: got %d, want 400", rec.Code)
	}
	long := "https://fcm.googleapis.com/fcm/send/" + strings.Repeat("x", maxPushEndpoint)
	if rec := postPushSub(srv, "198.51.100.1", long, "key", "auth"); rec.Code != http.StatusBadRequest {
		t.Errorf("oversized endpoint: got %d, want 400", rec.Code)
	}

	for i := 0; i < maxPushSubsPerIP; i++ {
		if rec := postPushSub(srv, "198.51.100.2", fmt.Sprintf("https://fcm.googleapis.com/fcm/send/%d", i), "key", "auth"); rec.Code != http.StatusOK {
			t.Fatalf("subscription %d: got %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := postPushSub(srv, "198.51.100.2", "https://fcm.googleapis.com/fcm/send/over", "key", "auth"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("past the per-address limit: got %d, want 429", rec.Code)
	}
	if rec := postPushSub(srv, "198.51.100.3", "https://fcm.googleapis.com/fcm/send/other", "key", "auth"); rec.Code != http.StatusOK {
		t.Errorf("another address should still subscribe, got %d", rec.Code)
	}
	if subs, _ := srv.store.ActivePushSubscriptions(); len(subs) != maxPushSubsPerIP+1 {
		t.Errorf("expected %d stored subscriptions, got %d", maxPushSubsPerIP+1, len(subs))
	}
}

// Behind a proxy that doesn't pass visitors' addresses on, everyone arrives
// from the same private address. That mustn't turn the per-address limit into
// a site-wide one; the site-wide cap still applies.
func TestPushSubscribeLimitIgnoresSharedProxyAddress(t *testing.T) {
	srv := newPushTestServer(t)
	for i := 0; i < maxPushSubsPerIP+5; i++ {
		if rec := postPushSub(srv, "172.18.0.1", fmt.Sprintf("https://fcm.googleapis.com/fcm/send/p%d", i), "key", "auth"); rec.Code != http.StatusOK {
			t.Fatalf("subscription %d from the proxy address: got %d", i, rec.Code)
		}
	}
	srv.mu.Lock()
	srv.pushSubCounts["*"].count = maxPushSubsPerHour
	srv.mu.Unlock()
	if rec := postPushSub(srv, "198.51.100.9", "https://fcm.googleapis.com/fcm/send/cap", "key", "auth"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("past the site-wide cap: got %d, want 429", rec.Code)
	}
}

func TestSignupSiteWideCap(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	srv.alertsService, _ = alerts.NewService(srv.store, "", "", "https://whereis.cam")

	signup := func(i int) int {
		req := httptest.NewRequest(http.MethodPost, "/api/alerts/subscribe", strings.NewReader(fmt.Sprintf(`{"email":"p%d@example.com"}`, i)))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:1234", i%250+1) // spread over many addresses
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < maxSignupsPerHour; i++ {
		if code := signup(i); code != http.StatusOK {
			t.Fatalf("signup %d: got %d", i, code)
		}
	}
	if code := signup(maxSignupsPerHour); code != http.StatusTooManyRequests {
		t.Errorf("signup past the hourly cap: got %d, want 429", code)
	}

	srv.now = func() time.Time { return time.Now().Add(61 * time.Minute) }
	if code := signup(maxSignupsPerHour + 1); code != http.StatusOK {
		t.Errorf("signups should reopen the next hour, got %d", code)
	}
}

func TestSessionCookieIsSecureBehindHTTPS(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	tp, _ := netutil.ParseTrustedProxies([]string{"127.0.0.1"})
	srv.SetTrustedProxies(tp)

	login := func(peer, proto string) *http.Cookie {
		req := httptest.NewRequest(http.MethodPost, "/dashboard/login", strings.NewReader("password=cam"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-Proto", proto)
		req.RemoteAddr = peer + ":5000"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		for _, c := range rec.Result().Cookies() {
			if c.Name == "cam_session" {
				return c
			}
		}
		t.Fatal("no session cookie")
		return nil
	}
	if c := login("127.0.0.1", "https"); !c.Secure {
		t.Error("cookie over HTTPS (via trusted proxy) should be Secure")
	}
	if c := login("198.51.100.7", "https"); c.Secure {
		t.Error("an untrusted peer's X-Forwarded-Proto shouldn't be believed")
	}
}

// Every page's inline script must carry the nonce from the same response's
// Content-Security-Policy, and no page may use inline event handlers (the
// policy blocks them, so they'd silently stop working).
func TestPagesWorkUnderContentSecurityPolicy(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.the_vic"})
	if err != nil {
		t.Fatalf("createMockServer failed: %v", err)
	}
	defer mockHA.Close()
	cookie := loginAdmin(t, srv)
	handler := middleware.SecurityHeaders(srv.Handler())

	inlineHandler := regexp.MustCompile(`(?i)<[^>]*\son[a-z]+\s*=`)
	scriptTag := regexp.MustCompile(`<script\b[^>]*>`)
	nonceInCSP := regexp.MustCompile(`'nonce-([^']+)'`)

	for _, path := range []string{"/", "/dashboard", "/dashboard/invites"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, rec.Code)
		}
		m := nonceInCSP.FindStringSubmatch(rec.Header().Get("Content-Security-Policy"))
		if m == nil {
			t.Fatalf("%s: no nonce in CSP %q", path, rec.Header().Get("Content-Security-Policy"))
		}
		body := rec.Body.String()
		if loc := inlineHandler.FindString(body); loc != "" {
			t.Errorf("%s: inline event handler the CSP would block: %s", path, loc)
		}
		tags := scriptTag.FindAllString(body, -1)
		if len(tags) == 0 {
			t.Errorf("%s: expected at least one script", path)
		}
		for _, tag := range tags {
			if strings.Contains(tag, "src=") {
				continue
			}
			if !strings.Contains(tag, `nonce="`+m[1]+`"`) {
				t.Errorf("%s: inline script without the response's nonce: %s", path, tag)
			}
		}
	}
}
