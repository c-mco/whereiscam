package handlers

import (
	"testing"
	"time"

	"whereis.cam/internal/homeassistant"
)

// lastWithTag is the newest notification sent with this tag.
func (f *fakeNotifier) lastWithTag(tag string) (homeassistant.Notification, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.sent) - 1; i >= 0; i-- {
		if f.sent[i].Tag == tag {
			return f.sent[i], true
		}
	}
	return homeassistant.Notification{}, false
}

func overrideMode(t *testing.T, srv *Server) string {
	t.Helper()
	o, err := srv.store.GetOverrideState()
	if err != nil {
		t.Fatal(err)
	}
	return o.Mode
}

func resumeButton(t *testing.T, fake *fakeNotifier) homeassistant.Notification {
	t.Helper()
	n, ok := fake.lastWithTag(resumeTag)
	if !ok || n.Clear {
		t.Fatalf("no resume notification on the phone: %+v", fake.sent)
	}
	if len(n.Actions) != 1 || n.Actions[0].Title != "Resume auto radar" {
		t.Fatalf("buttons = %+v", n.Actions)
	}
	return n
}

func TestSecretPintFromDashboardSendsResumeNotification(t *testing.T) {
	for mode, title := range map[string]string{"secret_pint_stealth": "Stealth is on", "secret_pint_cheeky": "Cheeky secret pint is on"} {
		t.Run(mode, func(t *testing.T) {
			srv, _, fake := arrivalServer(t, true)
			if rec, out := adminPost(t, srv, "/api/admin/override", `{"mode":"`+mode+`"}`); rec.Code != 200 {
				t.Fatalf("override: %d %v", rec.Code, out)
			}
			waitAlerts(t, srv)
			n := resumeButton(t, fake)
			if n.Title != title || n.URL != "https://dash.example/dashboard" || !n.AlertOnce {
				t.Errorf("notification = %+v", n)
			}
		})
	}
}

func TestManualPubSendsResumeNotification(t *testing.T) {
	srv, _, fake := arrivalServer(t, true)
	if rec, out := adminPost(t, srv, "/api/admin/override", `{"mode":"manual_pub","pub_name":"The Retreat"}`); rec.Code != 200 {
		t.Fatalf("override: %d %v", rec.Code, out)
	}
	waitAlerts(t, srv)
	if n := resumeButton(t, fake); n.Title != "Manual pub: The Retreat" {
		t.Errorf("title = %q", n.Title)
	}
}

func TestTapResumeEndsOverride(t *testing.T) {
	srv, radar, fake := arrivalServer(t, true)
	// At the pub long enough that the radar would announce it.
	radar.set("The Vic", time.Now().Add(-20*time.Minute))
	adminPost(t, srv, "/api/admin/override", `{"mode":"secret_pint_cheeky"}`)
	waitAlerts(t, srv)
	tap(srv, resumeButton(t, fake).Actions[0].Action)
	waitAlerts(t, srv)
	if m := overrideMode(t, srv); m != "none" && m != "" {
		t.Fatalf("override still %q", m)
	}
	if n, _ := fake.lastWithTag(resumeTag); !n.Clear {
		t.Error("the resume notification should be cleared")
	}
	// Resuming doesn't announce the visit that was kept secret.
	if at, name := announced(srv); !at || name != "The Vic" {
		t.Errorf("the radar should take the visit as already known, got %v %q", at, name)
	}
	before := len(fake.sent)
	poll(srv, radar)
	waitAlerts(t, srv)
	if len(fake.sent) != before {
		t.Errorf("nothing new should go to the phone, got %+v", fake.sent[before:])
	}
}

func TestDashboardResumeClearsPhoneNotification(t *testing.T) {
	srv, _, fake := arrivalServer(t, true)
	adminPost(t, srv, "/api/admin/override", `{"mode":"secret_pint_stealth"}`)
	waitAlerts(t, srv) // the phone gets the notification before Cam can resume
	if rec, out := adminPost(t, srv, "/api/admin/override", `{"mode":"clear"}`); rec.Code != 200 {
		t.Fatalf("clear: %d %v", rec.Code, out)
	}
	waitAlerts(t, srv)
	if n, _ := fake.lastWithTag(resumeTag); !n.Clear {
		t.Errorf("the resume notification should be cleared, sent %+v", fake.sent)
	}
}

func TestResumeTapForgedOrStaleIgnored(t *testing.T) {
	srv, _, fake := arrivalServer(t, true)
	adminPost(t, srv, "/api/admin/override", `{"mode":"secret_pint_stealth"}`)
	waitAlerts(t, srv)
	good := resumeButton(t, fake).Actions[0].Action
	last := "0"
	if good[len(good)-1] == '0' {
		last = "1"
	}
	tap(srv, good[:len(good)-1]+last)
	tap(srv, resumeActionPrefix+"1_abc")
	o, _ := srv.store.GetOverrideState()
	// A properly signed button, but for an earlier override.
	tap(srv, resumeActionID(srv.inviteActionKey(), o.UpdatedAt.Unix()-60))
	if m := overrideMode(t, srv); m != "secret_pint_stealth" {
		t.Fatalf("a forged or stale tap changed the override to %q", m)
	}
	tap(srv, good)
	if m := overrideMode(t, srv); m == "secret_pint_stealth" {
		t.Fatal("the real button should resume")
	}
}

func TestNoResumeNotificationWhenInvitesOff(t *testing.T) {
	srv, _, fake := arrivalServer(t, false)
	adminPost(t, srv, "/api/admin/override", `{"mode":"secret_pint_stealth"}`)
	adminPost(t, srv, "/api/admin/override", `{"mode":"clear"}`)
	waitAlerts(t, srv)
	if fake.count() != 0 {
		t.Errorf("invites off: nothing should go to the phone, got %+v", fake.sent)
	}
}
