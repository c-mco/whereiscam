package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"whereis.cam/internal/alerts"
	"whereis.cam/internal/netutil"
)

// On stewart, after nginx was recreated, every request through Cloudflare's
// tunnel reached the app with one outside address (160.79.104.10) from a
// trusted proxy. Each per-visitor limit must still count each visitor by
// Cloudflare's CF-Connecting-IP, or one person would lock everyone out.
func viaTunnel(srv *Server, method, path, contentType, body, visitor string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	req.RemoteAddr = "172.18.0.1:5555"
	req.Header.Set("X-Real-IP", "160.79.104.10")
	req.Header.Set("X-Forwarded-For", "160.79.104.10")
	req.Header.Set("CF-Connecting-IP", visitor)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func trustDockerProxy(t *testing.T, srv *Server) {
	t.Helper()
	tp, err := netutil.ParseTrustedProxies([]string{"172.18.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetTrustedProxies(tp)
}

func TestSignupLimitCountsEachTunnelVisitor(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	trustDockerProxy(t, srv)
	srv.alertsService, _ = alerts.NewService(srv.store, "", "", "https://whereis.cam")
	signup := func(i int, visitor string) int {
		return viaTunnel(srv, http.MethodPost, "/api/alerts/subscribe", "application/json",
			fmt.Sprintf(`{"email":"v%d@example.com"}`, i), visitor).Code
	}
	for i := 0; i < maxSignupsPerIP; i++ {
		if code := signup(i, "203.0.113.9"); code != http.StatusOK {
			t.Fatalf("signup %d: got %d", i, code)
		}
	}
	if code := signup(99, "203.0.113.9"); code != http.StatusTooManyRequests {
		t.Errorf("the same visitor past the limit: got %d, want 429", code)
	}
	if code := signup(100, "2001:db8::7"); code != http.StatusOK {
		t.Errorf("another visitor through the same proxy address should still sign up, got %d", code)
	}
}

func TestPushSubscribeLimitCountsEachTunnelVisitor(t *testing.T) {
	srv := newPushTestServer(t)
	trustDockerProxy(t, srv)
	sub := func(n, visitor string) int {
		body := fmt.Sprintf(`{"endpoint":"https://fcm.googleapis.com/fcm/send/%s","keys":{"p256dh":"key","auth":"auth"}}`, n)
		return viaTunnel(srv, http.MethodPost, "/api/push/subscribe", "application/json", body, visitor).Code
	}
	for i := 0; i < maxPushSubsPerIP; i++ {
		if code := sub(fmt.Sprint(i), "203.0.113.9"); code != http.StatusOK {
			t.Fatalf("subscription %d: got %d", i, code)
		}
	}
	if code := sub("over", "203.0.113.9"); code != http.StatusTooManyRequests {
		t.Errorf("the same visitor past the limit: got %d, want 429", code)
	}
	if code := sub("other", "198.51.100.20"); code != http.StatusOK {
		t.Errorf("another visitor through the same proxy address should still subscribe, got %d", code)
	}
}

func TestLoginLockoutCountsEachTunnelVisitor(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	trustDockerProxy(t, srv)
	login := func(pass, visitor string) int {
		return viaTunnel(srv, http.MethodPost, "/dashboard/login", "application/x-www-form-urlencoded", "password="+pass, visitor).Code
	}
	for i := 0; i < maxLoginFailures; i++ {
		if code := login("nope", "203.0.113.66"); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d", i+1, code)
		}
	}
	if code := login("cam", "203.0.113.66"); code != http.StatusTooManyRequests {
		t.Errorf("the guesser should be locked out, got %d", code)
	}
	if code := login("cam", "198.51.100.4"); code != http.StatusSeeOther {
		t.Errorf("someone else through the same proxy address should still sign in, got %d", code)
	}
}
