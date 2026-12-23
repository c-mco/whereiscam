package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/netutil"
	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
)

// fakeRadar is a Home Assistant whose answer the test changes as Cam moves.
type fakeRadar struct {
	mu     sync.Mutex
	states []homeassistant.EntityState
}

func (f *fakeRadar) set(state string, since time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states = []homeassistant.EntityState{
		{EntityID: "person.cam", State: state, LastChanged: since},
		{EntityID: "zone.the_vic", State: "1", Attributes: map[string]interface{}{
			"friendly_name": "The Vic", "icon": "mdi:glass-mug-variant", "latitude": -37.7668, "longitude": 144.9589,
		}},
	}
}

func (f *fakeRadar) get() []homeassistant.EntityState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]homeassistant.EntityState(nil), f.states...)
}

// arrivalServer has Cam 2 minutes into The Vic: inside the walk-by filter.
func arrivalServer(t *testing.T, invites bool) (*Server, *fakeRadar, *fakeNotifier) {
	t.Helper()
	radar := &fakeRadar{}
	radar.set("The Vic", time.Now().Add(-2*time.Minute))
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/states" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(radar.get())
	}))
	t.Cleanup(ha.Close)
	store, err := storage.Open(t.TempDir() + "/w.db")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(homeassistant.NewClient(ha.URL, "tok", 0), pub.NewDetector("person.cam"), nil, nil, store, "cam")
	if err != nil {
		t.Fatal(err)
	}
	tp, _ := netutil.ParseTrustedProxies([]string{"192.0.2.1"})
	srv.SetTrustedProxies(tp)
	fake := &fakeNotifier{}
	if invites {
		srv.inviteNotifier = fake
		srv.SetInvites(InviteSettings{NotifyService: "notify.mobile_app_cams_phone", DashboardURL: "https://dash.example"})
	}
	return srv, radar, fake
}

// has reports whether a notification with this tag was sent (a clear, or not).
func (f *fakeNotifier) has(tag string, clear bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range f.sent {
		if n.Tag == tag && n.Clear == clear {
			return true
		}
	}
	return false
}

// poll is one run of the background poller. It waits for the phone
// notifications it started, as the real 30 s between polls does: two polls
// back to back would otherwise race their sends (a notification and its clear).
func poll(srv *Server, radar *fakeRadar) {
	states := radar.get()
	srv.checkPubTransition(srv.detector.Detect(states))
	srv.checkArrivalNotification(states)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	srv.WaitForAlerts(ctx)
}

func announced(srv *Server) (bool, string) {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.lastPubState, srv.lastPubName
}

func TestDashboardSendNowSkipsWalkByFilter(t *testing.T) {
	srv, radar, _ := arrivalServer(t, false)
	poll(srv, radar)
	if at, _ := announced(srv); at {
		t.Fatal("2 minutes in shouldn't be announced yet")
	}

	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.Header.Set("Remote-User", "cam")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if body := rec.Body.String(); !strings.Contains(body, `data-click="send-now"`) || !strings.Contains(body, "<strong>The Vic</strong>") {
		t.Fatal("the dashboard should offer to send alerts now for The Vic")
	}

	rec, out := adminPost(t, srv, "/api/admin/send-now", "{}")
	if rec.Code != 200 || out["success"] != true {
		t.Fatalf("send-now: %d %v", rec.Code, out)
	}
	if at, name := announced(srv); !at || name != "The Vic" {
		t.Fatalf("expected The Vic announced, got %v %q", at, name)
	}
	if st := get(t, srv, "/api/status").Body.String(); !strings.Contains(st, `"at_pub":true`) {
		t.Errorf("the site should show the pub now: %s", st)
	}

	// A second press has nothing left to send early.
	rec, _ = adminPost(t, srv, "/api/admin/send-now", "{}")
	if rec.Code != http.StatusConflict {
		t.Errorf("a confirmed visit has nothing left to send early, got %d", rec.Code)
	}

	// When the 5 minutes are up the poller sees the visit it already announced.
	srv.mu.Lock()
	srv.lastPubName = "The Vic"
	srv.mu.Unlock()
	radar.set("The Vic", time.Now().Add(-6*time.Minute))
	poll(srv, radar)
	if at, name := announced(srv); !at || name != "The Vic" {
		t.Errorf("still at The Vic, got %v %q", at, name)
	}
}

func TestSendNowRefusedWhenNothingWaitingOrOverrideOn(t *testing.T) {
	srv, radar, _ := arrivalServer(t, false)
	radar.set("home", time.Now().Add(-time.Hour))
	if rec, _ := adminPost(t, srv, "/api/admin/send-now", "{}"); rec.Code != http.StatusConflict {
		t.Errorf("at home: want 409, got %d", rec.Code)
	}

	radar.set("The Vic", time.Now().Add(-time.Minute))
	if err := srv.setSecretPint("secret_pint_stealth"); err != nil {
		t.Fatal(err)
	}
	rec, out := adminPost(t, srv, "/api/admin/send-now", "{}")
	if rec.Code != http.StatusConflict || !strings.Contains(out["error"].(string), "override") {
		t.Errorf("stealth on: want 409 about the override, got %d %v", rec.Code, out)
	}
	if at, _ := announced(srv); at {
		t.Error("nothing should be announced while stealth is on")
	}
}

func TestSendNowNeedsAdmin(t *testing.T) {
	srv, _, _ := arrivalServer(t, false)
	req := httptest.NewRequest(http.MethodPost, "/api/admin/send-now", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.9:4444"
	req.Header.Set("Remote-User", "cam")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusOK {
		t.Fatal("an untrusted request must not send alerts")
	}
	if at, _ := announced(srv); at {
		t.Error("nothing should be announced")
	}
}

func TestArrivalNotificationOnceWithThreeButtons(t *testing.T) {
	srv, radar, fake := arrivalServer(t, true)
	poll(srv, radar)
	poll(srv, radar)
	waitAlerts(t, srv)
	if fake.count() != 1 {
		t.Fatalf("want one arrival notification, got %d", fake.count())
	}
	n := fake.last()
	if n.Tag != arrivalTag || !strings.Contains(n.Title, "The Vic") || n.URL != "https://dash.example/dashboard" {
		t.Errorf("notification = %+v", n)
	}
	if len(n.Actions) != 3 || n.Actions[0].Title != "Send now" || n.Actions[1].Title != "Stealth" || n.Actions[2].Title != "Cheeky" {
		t.Fatalf("buttons = %+v", n.Actions)
	}
	for _, a := range n.Actions {
		if !strings.HasPrefix(a.Action, arrivalActionPrefix) {
			t.Errorf("action %q", a.Action)
		}
	}
}

func TestArrivalTapSendNow(t *testing.T) {
	srv, radar, fake := arrivalServer(t, true)
	poll(srv, radar)
	waitAlerts(t, srv)
	tap(srv, actionFor(t, fake.last().Actions, "Send now"))
	waitAlerts(t, srv)
	if at, name := announced(srv); !at || name != "The Vic" {
		t.Fatalf("expected The Vic announced, got %v %q", at, name)
	}
	if last := fake.last(); !last.Clear || last.Tag != arrivalTag {
		t.Errorf("the arrival notification should be cleared, last = %+v", last)
	}
	before := fake.count()
	poll(srv, radar)
	waitAlerts(t, srv)
	if fake.count() != before {
		t.Error("no new notification for a visit that's been sent")
	}
}

func TestArrivalTapSecretModes(t *testing.T) {
	for title, mode := range map[string]string{"Stealth": "secret_pint_stealth", "Cheeky": "secret_pint_cheeky"} {
		t.Run(title, func(t *testing.T) {
			srv, radar, fake := arrivalServer(t, true)
			poll(srv, radar)
			waitAlerts(t, srv)
			tap(srv, actionFor(t, fake.last().Actions, title))
			waitAlerts(t, srv)
			o, err := srv.store.GetOverrideState()
			if err != nil || o.Mode != mode {
				t.Fatalf("override = %+v %v, want %s", o, err, mode)
			}
			if !fake.has(arrivalTag, true) {
				t.Error("the arrival notification should be cleared")
			}
			if !fake.has(resumeTag, false) {
				t.Error("the phone should get the resume notification")
			}
			// When the 5 minutes are up, nothing goes out.
			radar.set("The Vic", time.Now().Add(-10*time.Minute))
			poll(srv, radar)
			if at, _ := announced(srv); at {
				t.Error("a secret pint must not be announced")
			}
		})
	}
}

func TestArrivalNotificationClearedWhenDecidedByItself(t *testing.T) {
	srv, radar, fake := arrivalServer(t, true)
	poll(srv, radar)
	// He walked on before the filter passed.
	radar.set("away", time.Now())
	poll(srv, radar)
	waitAlerts(t, srv)
	if fake.count() != 2 || !fake.last().Clear {
		t.Fatalf("walk-by: want the notification cleared, got %+v", fake.sent)
	}

	// Next time he stays: the filter sends the alerts and the notification goes.
	radar.set("The Vic", time.Now().Add(-time.Minute))
	poll(srv, radar)
	radar.set("The Vic", time.Now().Add(-6*time.Minute))
	poll(srv, radar)
	waitAlerts(t, srv)
	if fake.count() != 4 || !fake.last().Clear {
		t.Fatalf("filter passed: want a new notification then a clear, got %d", fake.count())
	}
	if at, _ := announced(srv); !at {
		t.Error("the filter should have announced the visit")
	}
}

func TestArrivalTapForgedOrStaleIgnored(t *testing.T) {
	srv, radar, fake := arrivalServer(t, true)
	poll(srv, radar)
	waitAlerts(t, srv)
	good := actionFor(t, fake.last().Actions, "Stealth")
	// Change the signature's last character to a different one (a fixed "0" would
	// be no change at all whenever the real signature already ends in 0).
	last := "0"
	if strings.HasSuffix(good, "0") {
		last = "1"
	}
	tap(srv, good[:len(good)-1]+last)
	tap(srv, strings.Replace(actionFor(t, fake.last().Actions, "Send now"), "_send_", "_stealth_", 1))
	tap(srv, arrivalActionPrefix+"stealth_1_abc")
	if o, _ := srv.store.GetOverrideState(); o.Mode != "" && o.Mode != "none" {
		t.Fatalf("a forged tap changed the mode to %q", o.Mode)
	}

	// A Send now for a visit that's over does nothing.
	old := actionFor(t, fake.last().Actions, "Send now")
	radar.set("The Vic", time.Now().Add(-30*time.Second)) // a new stay
	tap(srv, old)
	if at, _ := announced(srv); at {
		t.Error("a button for an earlier stay must not announce this one")
	}
}
