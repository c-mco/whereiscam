package alerts

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SherClockHolmes/webpush-go"
	"whereis.cam/internal/storage"
)

func openTestDB(t *testing.T) *storage.DB {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// fakeResend behaves like Resend's API, including its per-second rate limit.
type fakeResend struct {
	mu        sync.Mutex
	perSecond int
	window    time.Time
	inWindow  int
	fail429   int                          // answer this many requests with 429 before accepting any
	delivered map[string]map[string]string // recipient -> headers
	idemKeys  []string
	requests  int
}

func newFakeResend(perSecond int) *fakeResend {
	return &fakeResend{perSecond: perSecond, delivered: map[string]map[string]string{}}
}

func (f *fakeResend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	f.idemKeys = append(f.idemKeys, r.Header.Get("Idempotency-Key"))

	now := time.Now()
	if now.Sub(f.window) >= time.Second {
		f.window, f.inWindow = now, 0
	}
	f.inWindow++
	if f.fail429 > 0 || f.inWindow > f.perSecond {
		if f.fail429 > 0 {
			f.fail429--
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"name":"rate_limit_exceeded"}`)
		return
	}

	body, _ := io.ReadAll(r.Body)
	var emails []resendEmailRequest
	switch r.URL.Path {
	case "/emails":
		var one resendEmailRequest
		_ = json.Unmarshal(body, &one)
		emails = []resendEmailRequest{one}
	case "/emails/batch":
		_ = json.Unmarshal(body, &emails)
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	for _, e := range emails {
		for _, to := range e.To {
			f.delivered[to] = e.Headers
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"data":[]}`)
}

func newTestService(t *testing.T, db *storage.DB, api string) *Service {
	t.Helper()
	svc, err := NewService(db, "re_test", "", "https://whereis.cam")
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.resendAPI = api
	svc.sleep = func(time.Duration) {}
	return svc
}

func TestPubAlertReachesEverySubscriberUnderRateLimit(t *testing.T) {
	db := openTestDB(t)
	fake := newFakeResend(2) // Resend rate-limits per second; keep it tight here
	srv := httptest.NewServer(fake)
	defer srv.Close()
	svc := newTestService(t, db, srv.URL)

	const n = 25
	for i := 0; i < n; i++ {
		if _, _, err := db.SubscribeEmail(fmt.Sprintf("mate%02d@example.com", i)); err != nil {
			t.Fatal(err)
		}
	}

	res := svc.SendPubAlert("The Grandview", "5:33 PM AEDT", "https://www.google.com/maps/search/?api=1&query=x")

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.delivered) != n || res.Sent != n || res.Failed != 0 {
		t.Fatalf("expected all %d subscribers to get the alert, got %d delivered (result %+v, %d requests)", n, len(fake.delivered), res, fake.requests)
	}
	for to, headers := range fake.delivered {
		if !strings.HasPrefix(headers["List-Unsubscribe"], "<https://whereis.cam/unsubscribe?token=") {
			t.Errorf("%s: missing List-Unsubscribe header, got %q", to, headers["List-Unsubscribe"])
		}
		if headers["List-Unsubscribe-Post"] != "List-Unsubscribe=One-Click" {
			t.Errorf("%s: missing one-click unsubscribe header", to)
		}
	}
}

func TestPubAlertRetriesWhenResendSaysSlowDown(t *testing.T) {
	db := openTestDB(t)
	fake := newFakeResend(100)
	fake.fail429 = 2
	srv := httptest.NewServer(fake)
	defer srv.Close()
	svc := newTestService(t, db, srv.URL)
	if _, _, err := db.SubscribeEmail("mate@example.com"); err != nil {
		t.Fatal(err)
	}

	res := svc.SendPubAlert("The Vic", "6:00 PM AEDT", "")
	if res.Sent != 1 {
		t.Fatalf("expected the alert to get through after retries, got %+v", res)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.idemKeys) != 3 {
		t.Fatalf("expected 3 attempts, got %d", len(fake.idemKeys))
	}
	for _, k := range fake.idemKeys {
		if k == "" || k != fake.idemKeys[0] {
			t.Fatalf("retries must reuse one idempotency key so Resend never sends twice, got %q", fake.idemKeys)
		}
	}
}

func TestPubAlertCooldownSurvivesRestart(t *testing.T) {
	db := openTestDB(t)
	if _, _, err := db.SubscribeEmail("mate@example.com"); err != nil {
		t.Fatal(err)
	}
	first, _ := NewService(db, "", "", "") // no API key: simulated send
	if res := first.SendPubAlert("The Grandview", "5:33 PM AEDT", ""); res.Skipped || res.Sent != 1 {
		t.Fatalf("first alert should send, got %+v", res)
	}

	// A redeploy while Cam is still at the pub starts a fresh process.
	second, _ := NewService(db, "", "", "")
	if res := second.SendPubAlert("The Grandview", "5:33 PM AEDT", ""); !res.Skipped {
		t.Fatalf("restarted service re-announced the same visit: %+v", res)
	}
}

func TestPubAlertCooldownCoversAlternatingPubs(t *testing.T) {
	db := openTestDB(t)
	if _, _, err := db.SubscribeEmail("mate@example.com"); err != nil {
		t.Fatal(err)
	}
	svc, _ := NewService(db, "", "", "")
	clock := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return clock }

	sent := 0
	for i, pubName := range []string{"Inner North", "The Vic", "Inner North", "The Vic"} {
		clock = clock.Add(time.Duration(i) * time.Minute)
		if res := svc.SendPubAlert(pubName, "6:00 PM AEDT", ""); !res.Skipped {
			sent++
		}
	}
	if sent != 2 {
		t.Fatalf("alternating between two pubs sent %d alerts, want 2", sent)
	}

	clock = clock.Add(alertCooldown)
	if res := svc.SendPubAlert("Inner North", "9:00 PM AEDT", ""); res.Skipped {
		t.Fatalf("alert after the cooldown window should send")
	}
}

func TestPushAlertsWaitForSleepingPhones(t *testing.T) {
	db := openTestDB(t)
	ps, err := NewPushService(db, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.Subscribe("https://fcm.googleapis.com/fcm/send/abc", "p256", "auth"); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var got []*webpush.Options
	orig := sendPushNotification
	sendPushNotification = func(_ []byte, _ *webpush.Subscription, o *webpush.Options) (*http.Response, error) {
		mu.Lock()
		got = append(got, o)
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	defer func() { sendPushNotification = orig }()

	ps.BroadcastPubAlert("The Vic", "6:00 PM AEDT", "https://whereis.cam")

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("expected 1 push, got %d", len(got))
	}
	if got[0].TTL < 30*60 {
		t.Errorf("push TTL is %ds; a phone asleep for longer never gets the alert", got[0].TTL)
	}
	if got[0].Urgency != webpush.UrgencyHigh {
		t.Errorf("push urgency is %q, want high so Android delivers it straight away", got[0].Urgency)
	}

	// The push cooldown survives a restart too.
	ps2, _ := NewPushService(db, "")
	ps2.BroadcastPubAlert("The Vic", "6:00 PM AEDT", "https://whereis.cam")
	if len(got) != 1 {
		t.Errorf("restarted push service re-announced the same visit")
	}
}

func TestPushKeysKeptAcrossRestarts(t *testing.T) {
	db := openTestDB(t)
	ps1, err := NewPushService(db, "")
	if err != nil {
		t.Fatal(err)
	}
	ps2, err := NewPushService(db, "")
	if err != nil {
		t.Fatal(err)
	}
	if ps1.VAPIDPublicKey() == "" || ps1.VAPIDPublicKey() != ps2.VAPIDPublicKey() {
		t.Fatalf("VAPID key changed between restarts; every browser would stop getting pushes")
	}
}

func TestSignupSendsConfirmLinkNotAlerts(t *testing.T) {
	db := openTestDB(t)
	var mu sync.Mutex
	var got []resendEmailRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e resendEmailRequest
		_ = json.NewDecoder(r.Body).Decode(&e)
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"id":"x"}`)
	}))
	defer srv.Close()
	svc := newTestService(t, db, srv.URL)

	req, err := svc.RequestSignup("mate@example.com")
	if err != nil || req.ConfirmToken == "" {
		t.Fatalf("signup failed: %+v %v", req, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0].To[0] != "mate@example.com" {
		t.Fatalf("expected one confirm email, got %+v", got)
	}
	if !strings.Contains(got[0].HTML, "https://whereis.cam/confirm?token="+req.ConfirmToken) {
		t.Errorf("confirm email has no confirm link")
	}
	if svc.CountActive() != 0 {
		t.Errorf("signup is getting alerts before confirming")
	}
}
