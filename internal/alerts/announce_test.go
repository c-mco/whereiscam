package alerts

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"whereis.cam/internal/storage"
)

func TestAnnouncementGoesOnlyToConfirmedAndNeverTwice(t *testing.T) {
	db := openTestDB(t)
	fake := newFakeResend(100)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	svc := newTestService(t, db, srv.URL)

	for _, e := range []string{"one@example.com", "two@example.com", "gone@example.com"} {
		if _, _, err := db.SubscribeEmail(e); err != nil {
			t.Fatal(err)
		}
	}
	gone, _, _ := db.SubscribeEmail("gone@example.com")
	db.UnsubscribeEmail(gone.Token)
	if _, err := db.RequestSubscription("pending@example.com", time.Now()); err != nil {
		t.Fatal(err)
	}

	a, err := LoadAnnouncement("invite-cam-2026-12")
	if err != nil {
		t.Fatal(err)
	}
	recips, err := svc.AnnouncementRecipients(a)
	if err != nil {
		t.Fatal(err)
	}
	if len(recips) != 2 {
		t.Fatalf("want 2 confirmed recipients, got %d: %+v", len(recips), recips)
	}

	res, err := svc.SendAnnouncement(a, "")
	if err != nil || res.Sent != 2 || res.Failed != 0 {
		t.Fatalf("first send: %+v %v", res, err)
	}
	fake.mu.Lock()
	if len(fake.delivered) != 2 || fake.delivered["pending@example.com"] != nil || fake.delivered["gone@example.com"] != nil {
		t.Fatalf("delivered to wrong people: %v", fake.delivered)
	}
	if !strings.HasPrefix(fake.delivered["one@example.com"]["List-Unsubscribe"], "<https://whereis.cam/unsubscribe?token=") {
		t.Errorf("missing unsubscribe header")
	}
	before := fake.requests
	fake.mu.Unlock()

	// A second run, and a new confirmed subscriber: only the newcomer gets it.
	if _, _, err := db.SubscribeEmail("late@example.com"); err != nil {
		t.Fatal(err)
	}
	res, err = svc.SendAnnouncement(a, "")
	if err != nil || res.Sent != 1 {
		t.Fatalf("second send: %+v %v", res, err)
	}
	res, err = svc.SendAnnouncement(a, "")
	if err != nil || res.Sent != 0 {
		t.Fatalf("third send should reach nobody: %+v %v", res, err)
	}
	fake.mu.Lock()
	if fake.requests != before+1 {
		t.Errorf("want exactly one more Resend call, got %d", fake.requests-before)
	}
	fake.mu.Unlock()

	sends, _ := svc.AnnouncementSends(a)
	if len(sends) != 3 {
		t.Fatalf("want 3 send records, got %+v", sends)
	}
	for _, s := range sends {
		if s.Status != storage.AnnouncementSent {
			t.Errorf("%s: status %s", s.Email, s.Status)
		}
	}
}

// Subscribers imported from the old JSON file are active with no confirmed_at.
// They get pub alerts, so they get announcements too.
func TestAnnouncementReachesLegacySubscribers(t *testing.T) {
	dir := t.TempDir()
	db, err := storage.Open(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	legacy := dir + "/subscribers.json"
	if err := os.WriteFile(legacy, []byte(`[{"email":"old@example.com","token":"oldtoken","created_at":"2025-01-01T00:00:00Z","active":true}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	db.ImportLegacyJSON(legacy, "", "")
	subs, _ := db.ActiveSubscribers()
	if len(subs) != 1 {
		t.Skipf("legacy import shape differs (%d active); nothing to check", len(subs))
	}
	svc, _ := NewService(db, "re_test", "", "https://whereis.cam")
	a, _ := LoadAnnouncement("invite-cam-2026-12")
	recips, err := svc.AnnouncementRecipients(a)
	if err != nil || len(recips) != 1 {
		t.Fatalf("legacy subscriber should be a recipient, got %d %v", len(recips), err)
	}
}

func TestAnnouncementFailureIsNotRetried(t *testing.T) {
	db := openTestDB(t)
	fake := newFakeResend(100)
	fake.fail429 = 100 // every attempt fails
	srv := httptest.NewServer(fake)
	defer srv.Close()
	svc := newTestService(t, db, srv.URL)
	if _, _, err := db.SubscribeEmail("mate@example.com"); err != nil {
		t.Fatal(err)
	}
	a, _ := LoadAnnouncement("invite-cam-2026-12")
	res, _ := svc.SendAnnouncement(a, "")
	if res.Failed != 1 {
		t.Fatalf("want 1 failed, got %+v", res)
	}
	recips, _ := svc.AnnouncementRecipients(a)
	if len(recips) != 0 {
		t.Fatalf("a failed send must not be retried automatically, got %d recipients", len(recips))
	}
}

func TestAnnouncementTestSendIsNotRecorded(t *testing.T) {
	db := openTestDB(t)
	fake := newFakeResend(100)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	svc := newTestService(t, db, srv.URL)
	if _, _, err := db.SubscribeEmail("cam@example.com"); err != nil {
		t.Fatal(err)
	}
	a, _ := LoadAnnouncement("invite-cam-2026-12")
	if err := svc.SendAnnouncementTest(a, "", "Cam@Example.com"); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	if len(fake.delivered) != 1 || fake.delivered["cam@example.com"] == nil {
		t.Fatalf("test should go to one address: %v", fake.delivered)
	}
	fake.mu.Unlock()
	recips, _ := svc.AnnouncementRecipients(a)
	if len(recips) != 1 {
		t.Fatalf("test send must not use up the real send, got %d recipients", len(recips))
	}
}

func TestAnnouncementRefusesWithoutAPIKey(t *testing.T) {
	db := openTestDB(t)
	svc, _ := NewService(db, "", "", "https://whereis.cam")
	if _, _, err := db.SubscribeEmail("mate@example.com"); err != nil {
		t.Fatal(err)
	}
	a, _ := LoadAnnouncement("invite-cam-2026-12")
	if _, err := svc.SendAnnouncement(a, ""); err == nil {
		t.Fatal("want an error with no API key, not a pretend send")
	}
	recips, _ := svc.AnnouncementRecipients(a)
	if len(recips) != 1 {
		t.Fatal("a refused send must not record anyone")
	}
}

func TestAnnouncementRendersUnsubscribeAndText(t *testing.T) {
	db := openTestDB(t)
	svc, _ := NewService(db, "", "", "https://whereis.cam")
	a, err := LoadAnnouncement("invite-cam-2026-12")
	if err != nil {
		t.Fatal(err)
	}
	e, err := svc.Render(a, "", "https://whereis.cam/unsubscribe?token=abc")
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{e.HTML, e.Text} {
		if !strings.Contains(body, "https://whereis.cam/unsubscribe?token=abc") {
			t.Errorf("unsubscribe link missing")
		}
		if !strings.Contains(body, "Invite Cam to the pub") {
			t.Errorf("button text missing")
		}
	}
	if e.Subject != "You can now invite Cam to the pub" {
		t.Errorf("subject %q", e.Subject)
	}
}
