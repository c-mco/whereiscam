package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"whereis.cam/internal/alerts"
	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/netutil"
	"whereis.cam/internal/storage"
)

type fakeNotifier struct {
	mu      sync.Mutex
	sent    []homeassistant.Notification
	service string
	err     error
}

func (f *fakeNotifier) Notify(_ context.Context, service string, n homeassistant.Notification) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.service = service
	f.sent = append(f.sent, n)
	return f.err
}

func (f *fakeNotifier) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// inviteServer is a test server with invites on and requests from
// 192.0.2.1 (httptest's default) trusted to carry Authelia's Remote-User.
func inviteServer(t *testing.T, camState string, zones []string) (*Server, *fakeNotifier) {
	t.Helper()
	mockHA, srv, err := createMockServer(camState, zones)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mockHA.Close)
	tp, err := netutil.ParseTrustedProxies([]string{"192.0.2.1"})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetTrustedProxies(tp)
	fake := &fakeNotifier{}
	srv.inviteNotifier = fake
	srv.SetInvites(InviteSettings{NotifyService: "notify.mobile_app_cams_phone", DashboardURL: "https://dash.example/"})
	return srv, fake
}

func postInvite(t *testing.T, srv *Server, ip string, body map[string]interface{}) (*httptest.ResponseRecorder, map[string]interface{}) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/invite", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	if ip != "" {
		req.RemoteAddr = ip + ":5555"
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func adminPost(t *testing.T, srv *Server, path string, body string) (*httptest.ResponseRecorder, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Remote-User", "cam")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func basicInvite() map[string]interface{} {
	return map[string]interface{}{"name": "Dave", "pub": "The Vic", "when": "now", "note": "first round's on me"}
}

func TestIndexShowsInviteButtonWhenNotAtPub(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	body := get(t, srv, "/").Body.String()
	if !strings.Contains(body, "Invite Cam to the pub") {
		t.Fatal("expected the invite button on the not-at-a-pub page")
	}
	if !strings.Contains(body, `<option value="The Vic">`) {
		t.Error("expected tracked pubs in the invite form")
	}
	if !strings.Contains(body, "invite.js") {
		t.Error("expected invite.js to be loaded")
	}
}

func TestIndexOffersLureWhenAtPub(t *testing.T) {
	srv, _ := inviteServer(t, "The Vic", []string{"zone.the_vic"})
	body := get(t, srv, "/").Body.String()
	if !strings.Contains(body, "Lure Cam to another pub") {
		t.Fatal("expected the lure button while Cam is at a pub")
	}
	if strings.Contains(body, `<option value="The Vic">`) {
		t.Error("the pub Cam is already at shouldn't be offered")
	}
}

func TestIndexHidesInviteWhenOff(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	if strings.Contains(get(t, srv, "/").Body.String(), "invite-section") {
		t.Fatal("invite section should not render without INVITE_NOTIFY_SERVICE")
	}
	rec, _ := postInvite(t, srv, "", basicInvite())
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("expected 503 with invites off, got %d", rec.Code)
	}
}

func TestInviteHiddenInCheekyModeShownInStealth(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})

	_ = srv.store.SetOverrideState(storage.OverrideState{Mode: "secret_pint_cheeky"})
	cheeky := get(t, srv, "/").Body.String()
	if strings.Contains(cheeky, `id="invite-open"`) || strings.Contains(cheeky, `id="invite-form"`) {
		t.Error("the invite button and form should be hidden in cheeky mode")
	}
	if !strings.Contains(cheeky, `id="invite-result"`) || !strings.Contains(cheeky, "invite.js") {
		t.Error("someone already waiting should still get the answer card in cheeky mode")
	}
	if rec, _ := postInvite(t, srv, "", basicInvite()); rec.Code != http.StatusConflict {
		t.Errorf("expected 409 in cheeky mode, got %d", rec.Code)
	}

	_ = srv.store.SetOverrideState(storage.OverrideState{Mode: "secret_pint_stealth"})
	if !strings.Contains(get(t, srv, "/").Body.String(), "Invite Cam to the pub") {
		t.Error("invite should show in stealth mode, which claims Cam's free")
	}
}

func TestInviteRoundTrip(t *testing.T) {
	srv, fake := inviteServer(t, "home", []string{"zone.home"})

	rec, out := postInvite(t, srv, "", basicInvite())
	if rec.Code != http.StatusOK || out["success"] != true {
		t.Fatalf("create: %d %v", rec.Code, out)
	}
	token, _ := out["token"].(string)
	if token == "" || out["notified"] != true {
		t.Fatalf("expected a token and notified=true, got %v", out)
	}
	if fake.count() != 1 {
		t.Fatalf("expected one notification, got %d", fake.count())
	}
	n := fake.sent[0]
	if fake.service != "notify.mobile_app_cams_phone" {
		t.Errorf("service = %q", fake.service)
	}
	if n.Title != "Beer invite from \u201cDave\u201d" || !strings.Contains(n.Message, "The Vic, now-ish.") || !strings.Contains(n.Message, "first round's on me") {
		t.Errorf("notification = %+v", n)
	}
	if !strings.HasPrefix(n.URL, "https://dash.example/dashboard/invites/") {
		t.Errorf("reply link = %q", n.URL)
	}

	statusRec := get(t, srv, "/api/invite/"+token)
	if !strings.Contains(statusRec.Body.String(), `"status":"waiting"`) {
		t.Fatalf("expected waiting, got %s", statusRec.Body.String())
	}

	id := strings.TrimPrefix(n.URL, "https://dash.example/dashboard/invites/")
	page := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/dashboard/invites/"+id, nil)
	req.Header.Set("Remote-User", "cam")
	srv.Handler().ServeHTTP(page, req)
	if !strings.Contains(page.Body.String(), "Dave") || !strings.Contains(page.Body.String(), "On my way") {
		t.Errorf("reply page missing the invite: %s", page.Body.String())
	}
	if strings.Contains(page.Body.String(), "Come to me") {
		t.Error("come-to-me shouldn't be offered when the site doesn't show Cam at a pub")
	}

	r1, o1 := adminPost(t, srv, "/dashboard/invites/"+id+"/reply", `{"reply":"omw"}`)
	if r1.Code != http.StatusOK {
		t.Fatalf("reply: %d %v", r1.Code, o1)
	}
	if r2, _ := adminPost(t, srv, "/dashboard/invites/"+id+"/reply", `{"reply":"no"}`); r2.Code != http.StatusConflict {
		t.Errorf("a second answer should be refused, got %d", r2.Code)
	}

	statusRec = get(t, srv, "/api/invite/"+token)
	if !strings.Contains(statusRec.Body.String(), `"status":"replied"`) || !strings.Contains(statusRec.Body.String(), "on his way to The Vic") {
		t.Fatalf("expected Cam's reply, got %s", statusRec.Body.String())
	}
}

func TestInviteComeToMeOnlyWhenSiteShowsPub(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	_, out := postInvite(t, srv, "", basicInvite())
	inv, _ := srv.store.InviteByToken(out["token"].(string))
	path := "/dashboard/invites/" + itoa(inv.ID) + "/reply"
	if rec, _ := adminPost(t, srv, path, `{"reply":"cometome"}`); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when the site shows no pub, got %d", rec.Code)
	}

	atPub, _ := inviteServer(t, "The Vic", []string{"zone.the_vic"})
	_, out = postInvite(t, atPub, "", map[string]interface{}{"name": "Sam", "pub": "elsewhere", "elsewhere": "The Retreat", "when": "later"})
	inv, err := atPub.store.InviteByToken(out["token"].(string))
	if err != nil {
		t.Fatalf("lure invite not saved: %v %v", err, out)
	}
	if inv.Kind != "lure" || inv.PubName != "The Retreat" {
		t.Errorf("invite = %+v", inv)
	}
	rec, o := adminPost(t, atPub, "/dashboard/invites/"+itoa(inv.ID)+"/reply", `{"reply":"cometome"}`)
	if rec.Code != http.StatusOK || !strings.Contains(o["reply_text"].(string), "The Vic") {
		t.Fatalf("come-to-me reply: %d %v", rec.Code, o)
	}
}

func TestInviteLimits(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	for i := 0; i < maxInvitesPerIPPerHour; i++ {
		if rec, out := postInvite(t, srv, "203.0.113.5", basicInvite()); rec.Code != http.StatusOK {
			t.Fatalf("invite %d: %d %v", i, rec.Code, out)
		}
	}
	if rec, _ := postInvite(t, srv, "203.0.113.5", basicInvite()); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected the per-person limit, got %d", rec.Code)
	}

	for i := 0; i < maxInvitesPerDay-maxInvitesPerIPPerHour; i++ {
		ip := "198.51.100." + itoa(int64(i+1))
		if rec, out := postInvite(t, srv, ip, basicInvite()); rec.Code != http.StatusOK {
			t.Fatalf("invite from %s: %d %v", ip, rec.Code, out)
		}
	}
	rec, out := postInvite(t, srv, "198.51.100.200", basicInvite())
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(out["error"].(string), "booked out") {
		t.Fatalf("expected the daily limit, got %d %v", rec.Code, out)
	}
	if !strings.Contains(get(t, srv, "/").Body.String(), "booked out") {
		t.Error("the page should say Cam's booked out")
	}
}

func TestInviteHoneypotAndBlockAreSilent(t *testing.T) {
	srv, fake := inviteServer(t, "home", []string{"zone.home"})

	bot := basicInvite()
	bot["website"] = "http://spam.example"
	rec, out := postInvite(t, srv, "", bot)
	if rec.Code != http.StatusOK || out["success"] != true || out["token"] != nil {
		t.Fatalf("honeypot should look like success with no token: %d %v", rec.Code, out)
	}
	if fake.count() != 0 {
		t.Error("honeypot invites must not buzz Cam")
	}

	_, out = postInvite(t, srv, "203.0.113.9", basicInvite())
	inv, _ := srv.store.InviteByToken(out["token"].(string))
	if r, _ := adminPost(t, srv, "/dashboard/invites/"+itoa(inv.ID)+"/block", `{}`); r.Code != http.StatusOK {
		t.Fatalf("block failed: %d", r.Code)
	}
	before := fake.count()
	rec, out = postInvite(t, srv, "203.0.113.9", basicInvite())
	if rec.Code != http.StatusOK || out["token"] != nil || fake.count() != before {
		t.Fatalf("blocked sender should be quietly ignored: %d %v", rec.Code, out)
	}
}

func TestInviteValidation(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	cases := []struct {
		name string
		body map[string]interface{}
	}{
		{"no name", map[string]interface{}{"name": "  ", "pub": "The Vic", "when": "now"}},
		{"link in note", map[string]interface{}{"name": "Dave", "pub": "The Vic", "when": "now", "note": "see https://spam.example"}},
		{"link in name", map[string]interface{}{"name": "www.spam.com", "pub": "The Vic", "when": "now"}},
		{"unknown pub", map[string]interface{}{"name": "Dave", "pub": "The Moon", "when": "now"}},
		{"elsewhere empty", map[string]interface{}{"name": "Dave", "pub": "elsewhere", "when": "now"}},
		{"bad when", map[string]interface{}{"name": "Dave", "pub": "The Vic", "when": "tuesday"}},
	}
	for _, c := range cases {
		if rec, _ := postInvite(t, srv, "", c.body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", c.name, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/invite", strings.NewReader("name=Dave"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("form posts should be refused, got %d", rec.Code)
	}
}

func TestCleanInviteTextStripsTemplatesAndCaps(t *testing.T) {
	got, err := cleanInviteText("  hi {{ now() }}\n\tthere {% if x %}  ", 140)
	if err != nil {
		t.Fatal(err)
	}
	if got != "hi now() there % if x %" {
		t.Errorf("got %q", got)
	}
	long, _ := cleanInviteText(strings.Repeat("é", 200), 40)
	if n := len([]rune(long)); n != 40 {
		t.Errorf("expected 40 runes, got %d", n)
	}
	if _, err := cleanInviteText("Cam's shout, 50% off at the Vic", 140); err != nil {
		t.Errorf("plain text rejected: %v", err)
	}
}

func TestInviteStillSavedWhenNotifyFails(t *testing.T) {
	srv, fake := inviteServer(t, "home", []string{"zone.home"})
	fake.err = errors.New("HA down")
	rec, out := postInvite(t, srv, "", basicInvite())
	if rec.Code != http.StatusOK || out["notified"] != false || out["token"] == nil {
		t.Fatalf("expected saved-but-not-notified, got %d %v", rec.Code, out)
	}
}

func TestInviteAdminNeedsLoginAndJSON(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	_, out := postInvite(t, srv, "", basicInvite())
	inv, _ := srv.store.InviteByToken(out["token"].(string))
	path := "/dashboard/invites/" + itoa(inv.ID) + "/reply"

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"reply":"omw"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.50:1" // not a trusted proxy, so Remote-User is ignored
	req.Header.Set("Remote-User", "cam")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for an untrusted Remote-User, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`reply=omw`))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Remote-User", "cam")
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("expected 415 for a form post, got %d", rec.Code)
	}
}

func TestInviteStatusExpires(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	_, out := postInvite(t, srv, "", basicInvite())
	token := out["token"].(string)
	srv.now = func() time.Time { return time.Now().Add(inviteRetention + time.Hour) }
	if rec := get(t, srv, "/api/invite/"+token); rec.Code != http.StatusNotFound {
		t.Errorf("expected an expired invite to 404, got %d", rec.Code)
	}
	if rec := get(t, srv, "/api/invite/not-a-token"); rec.Code != http.StatusNotFound {
		t.Errorf("expected unknown token to 404, got %d", rec.Code)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// heroOf is the hero panel's markup, up to the side column.
func heroOf(t *testing.T, body string) string {
	t.Helper()
	start := strings.Index(body, `<section class="panel hero`)
	end := strings.Index(body, `<div class="side-column">`)
	if start < 0 || end < start {
		t.Fatal("couldn't find the hero and side column")
	}
	return body[start:end]
}

func TestInviteIsTheHerosMainAction(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	body := get(t, srv, "/").Body.String()
	hero := heroOf(t, body)
	if !strings.Contains(hero, "Invite Cam to the pub") || !strings.Contains(hero, `id="invite-form"`) {
		t.Fatal("the invite button and form should be in the hero")
	}
	if strings.Count(body, `id="invite-open"`) != 1 {
		t.Error("the invite should appear once, not in the side column too")
	}
	if strings.Contains(body, "Sweep Taps") {
		t.Error("the Sweep Taps button should be gone")
	}
	invite, check := strings.Index(hero, `id="invite-open"`), strings.Index(hero, `id="sweep-btn"`)
	if check < 0 || check < invite || !strings.Contains(hero, ">Check again<") {
		t.Error("a small Check again link should sit under the invite")
	}
}

func TestLureSitsUnderDirectionsAtPub(t *testing.T) {
	srv, _ := inviteServer(t, "The Vic", []string{"zone.the_vic"})
	hero := heroOf(t, get(t, srv, "/").Body.String())
	directions, lure := strings.Index(hero, "Get directions"), strings.Index(hero, "Lure Cam to another pub")
	if directions < 0 || lure < directions {
		t.Fatal("at a pub, Get directions should stay first with the lure under it")
	}
	if !strings.Contains(hero, "btn-invite-lure") {
		t.Error("the lure should use the quieter button style")
	}
}

func TestCheckAgainStaysWhenInvitesAreOff(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	hero := heroOf(t, get(t, srv, "/").Body.String())
	if !strings.Contains(hero, ">Check again<") {
		t.Error("Check again should still be there with invites off")
	}
}

func postNotify(t *testing.T, srv *Server, token, body string) (*httptest.ResponseRecorder, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/invite/"+token+"/notify", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

const testPushSub = `{"endpoint":"https://fcm.googleapis.com/fcm/send/abc123","keys":{"p256dh":"BPkey","auth":"authkey"}}`

func TestInviteNotifyIsOptInAndTiedToOneInvite(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	pushSvc, _ := alerts.NewPushService(srv.store, "cam@whereis.cam")
	srv.pushService = pushSvc

	// A subscription sent with the invite itself is ignored: hearing back is
	// something people ask for, not something that happens to them.
	body := basicInvite()
	body["push"] = map[string]interface{}{"endpoint": "https://fcm.googleapis.com/fcm/send/old", "keys": map[string]string{"p256dh": "k", "auth": "a"}}
	_, out := postInvite(t, srv, "", body)
	token, _ := out["token"].(string)
	inv, err := srv.store.InviteByToken(token)
	if err != nil {
		t.Fatal(err)
	}
	if inv.PushEndpoint != "" {
		t.Fatal("a push subscription sent with the invite shouldn't be saved")
	}
	var status map[string]interface{}
	_ = json.Unmarshal(get(t, srv, "/api/invite/"+token).Body.Bytes(), &status)
	if status["notify"] != false {
		t.Errorf("notify should start off, got %v", status["notify"])
	}

	rec, _ := postNotify(t, srv, token, testPushSub)
	if rec.Code != http.StatusOK {
		t.Fatalf("opting in: got %d %s", rec.Code, rec.Body.String())
	}
	inv, _ = srv.store.InviteByToken(token)
	if inv.PushEndpoint != "https://fcm.googleapis.com/fcm/send/abc123" || inv.PushP256DH != "BPkey" || inv.PushAuth != "authkey" {
		t.Errorf("subscription not saved on the invite: %+v", inv)
	}
	_ = json.Unmarshal(get(t, srv, "/api/invite/"+token).Body.Bytes(), &status)
	if status["notify"] != true {
		t.Errorf("status should say notify is on, got %v", status["notify"])
	}
	if n := len(pushSvc.ActiveSubscriptions()); n != 0 {
		t.Errorf("opting in to one answer must not join pub alerts, got %d alert subscriptions", n)
	}
}

func TestInviteNotifyRejectsBadRequests(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	pushSvc, _ := alerts.NewPushService(srv.store, "cam@whereis.cam")
	srv.pushService = pushSvc
	_, out := postInvite(t, srv, "", basicInvite())
	token, _ := out["token"].(string)

	if rec, _ := postNotify(t, srv, "nope", testPushSub); rec.Code != http.StatusNotFound {
		t.Errorf("unknown token: got %d", rec.Code)
	}
	if rec, _ := postNotify(t, srv, token, `{"endpoint":"https://evil.example/push","keys":{"p256dh":"k","auth":"a"}}`); rec.Code != http.StatusBadRequest {
		t.Errorf("endpoint off the push gateways: got %d", rec.Code)
	}
	if rec, _ := postNotify(t, srv, token, `{"endpoint":"https://fcm.googleapis.com/fcm/send/x"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("missing keys: got %d", rec.Code)
	}

	inv, _ := srv.store.InviteByToken(token)
	if rec, _ := adminPost(t, srv, "/dashboard/invites/"+strconv.FormatInt(inv.ID, 10)+"/reply", `{"reply":"no"}`); rec.Code != http.StatusOK {
		t.Fatalf("reply: got %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := postNotify(t, srv, token, testPushSub); rec.Code != http.StatusConflict {
		t.Errorf("opting in after Cam answered: got %d", rec.Code)
	}
	inv, _ = srv.store.InviteByToken(token)
	if inv.PushEndpoint != "" {
		t.Error("an answered invite shouldn't take a subscription")
	}

	srv.pushService = nil
	if rec, _ := postNotify(t, srv, token, testPushSub); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("without push set up: got %d", rec.Code)
	}
}

func TestInviteHintHidesWhileFormIsOpen(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	js := get(t, srv, "/static/invite.js").Body.String()
	for _, want := range []string{
		`document.getElementById("invite-blurb")`,
		`if (blurb) blurb.hidden = open;`,
		// Back at rest, the hint returns with the button, unless the
		// sender's out of shouts and the out-of-shouts line shows instead.
		`if (blurb) blurb.hidden = out;`,
		`if (openBtn) openBtn.hidden = out;`,
		`if (limitEl) limitEl.hidden = !out;`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("invite.js should hide the hint while the form is open: missing %q", want)
		}
	}
}

func TestAnswerCardSurvivesHomeAssistantGoingOffline(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	srv.hassClient = homeassistant.NewClient("http://127.0.0.1:1", "token", 200*time.Millisecond)
	body := get(t, srv, "/").Body.String()
	if strings.Contains(body, `id="invite-open"`) {
		t.Error("no invite button while Cam's whereabouts are unknown")
	}
	if !strings.Contains(body, `id="invite-result"`) {
		t.Error("the answer card should still render so a waiting visitor sees Cam's reply")
	}
}

func getFrom(t *testing.T, srv *Server, ip string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = ip + ":5555"
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "private") {
		t.Errorf("the page varies by visitor, so no shared cache should keep it; got %q", cc)
	}
	return rec.Body.String()
}

func TestOutOfShoutsShowsBeforeTheForm(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	start := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	clock := start
	srv.now = func() time.Time { return clock }

	if strings.Contains(heroOf(t, getFrom(t, srv, "203.0.113.5")), `data-until=`) {
		t.Fatal("a fresh sender shouldn't see the out-of-shouts line")
	}

	_, out := postInvite(t, srv, "203.0.113.5", basicInvite())
	if _, ok := out["shouts_back_at"]; ok {
		t.Error("one shout left after the first invite, so no wait yet")
	}
	clock = start.Add(10 * time.Minute)
	_, out = postInvite(t, srv, "203.0.113.5", basicInvite())
	if out["shouts_back_at"] != start.Add(time.Hour).Format(time.RFC3339) {
		t.Errorf("the reply should say when the first shout comes back, got %v", out["shouts_back_at"])
	}

	clock = start.Add(25 * time.Minute)
	page := getFrom(t, srv, "203.0.113.5")
	if !strings.Contains(page, "try again in <span class=\"invite-limit-in\">35 minutes</span>") {
		t.Error("the page should say the sender's out of shouts for 35 more minutes")
	}
	if !strings.Contains(page, `id="invite-open" hidden`) {
		t.Error("the invite button should start hidden while the sender's out of shouts")
	}
	if strings.Contains(getFrom(t, srv, "198.51.100.7"), `data-until=`) {
		t.Error("another sender still gets the button")
	}

	rec, out := postInvite(t, srv, "203.0.113.5", basicInvite())
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(out["error"].(string), "35 minutes") {
		t.Errorf("a direct third try should be refused with the wait, got %d %v", rec.Code, out)
	}

	clock = start.Add(time.Hour + time.Second)
	if strings.Contains(getFrom(t, srv, "203.0.113.5"), `data-until=`) {
		t.Error("the button should come back once the first shout is an hour old")
	}
	if rec, _ := postInvite(t, srv, "203.0.113.5", basicInvite()); rec.Code != http.StatusOK {
		t.Errorf("one shout should be back after the hour, got %d", rec.Code)
	}
}

func TestShoutsBackIn(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		in   time.Duration
		want string
	}{{30 * time.Second, "a minute"}, {61 * time.Second, "2 minutes"}, {59 * time.Minute, "59 minutes"}} {
		if got := shoutsBackIn(now.Add(c.in), now); got != c.want {
			t.Errorf("%v: got %q, want %q", c.in, got, c.want)
		}
	}
}

// On stewart every visitor reaches the app from the Docker gateway. One
// visitor using up their invites mustn't lock everyone else out.
func TestInviteLimitIsPerVisitorBehindDocker(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	send := func(cf string) int {
		raw, _ := json.Marshal(basicInvite())
		req := httptest.NewRequest(http.MethodPost, "/api/invite", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "172.18.0.1:5555"
		if cf != "" {
			req.Header.Set("CF-Connecting-IP", cf)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	page := func(cf string) string {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "172.18.0.1:5555"
		if cf != "" {
			req.Header.Set("CF-Connecting-IP", cf)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Body.String()
	}

	for i := 0; i < maxInvitesPerIPPerHour; i++ {
		if code := send("203.0.113.9"); code != http.StatusOK {
			t.Fatalf("invite %d: %d", i, code)
		}
	}
	if code := send("203.0.113.9"); code != http.StatusTooManyRequests {
		t.Errorf("the same visitor's third invite should be refused, got %d", code)
	}
	if !strings.Contains(page("203.0.113.9"), "data-until=") {
		t.Error("that visitor should see the out-of-shouts line")
	}
	if strings.Contains(page("198.51.100.20"), "data-until=") {
		t.Error("another visitor coming through the same proxy should still get the button")
	}
	if code := send("198.51.100.20"); code != http.StatusOK {
		t.Errorf("another visitor should be able to invite, got %d", code)
	}
	if strings.Contains(page(""), "data-until=") {
		t.Error("someone on the home wifi (no Cloudflare header) has their own count")
	}
}

func TestInviteCountsByCloudflareVisitorEvenBehindAPublicProxyAddress(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	// nginx is trusted and reports one outside address for all tunnel traffic,
	// as it did on stewart after the container was recreated.
	tp, err := netutil.ParseTrustedProxies([]string{"172.18.0.0/16"})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetTrustedProxies(tp)
	send := func(cf string) int {
		raw, _ := json.Marshal(basicInvite())
		req := httptest.NewRequest(http.MethodPost, "/api/invite", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "172.18.0.1:5555"
		req.Header.Set("X-Real-IP", "160.79.104.10")
		req.Header.Set("CF-Connecting-IP", cf)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < maxInvitesPerIPPerHour; i++ {
		if code := send("203.0.113.9"); code != http.StatusOK {
			t.Fatalf("invite %d: %d", i, code)
		}
	}
	if code := send("203.0.113.9"); code != http.StatusTooManyRequests {
		t.Errorf("the same visitor's third invite should be refused, got %d", code)
	}
	if code := send("2001:db8::7"); code != http.StatusOK {
		t.Errorf("a different visitor behind the same proxy address should still get to invite, got %d", code)
	}
}

func TestOnMyWayAnswerDropsOnceCamArrives(t *testing.T) {
	srv, fake := inviteServer(t, "home", []string{"zone.home"})
	_, out := postInvite(t, srv, "", basicInvite())
	token, _ := out["token"].(string)
	id := strings.TrimPrefix(fake.sent[0].URL, "https://dash.example/dashboard/invites/")
	if r, o := adminPost(t, srv, "/dashboard/invites/"+id+"/reply", `{"reply":"omw"}`); r.Code != http.StatusOK {
		t.Fatalf("reply: %d %v", r.Code, o)
	}
	status := func() map[string]interface{} {
		var body map[string]interface{}
		_ = json.Unmarshal(get(t, srv, "/api/invite/"+token).Body.Bytes(), &body)
		return body
	}
	if body := status(); body["status"] != "replied" || body["done"] != false {
		t.Errorf("while he's still on his way the answer should stand, got %v", body)
	}

	mockHA, atVic, err := createMockServer("The Vic", []string{"zone.the_vic"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mockHA.Close)
	srv.hassClient = atVic.hassClient
	if body := status(); body["done"] != true {
		t.Errorf("once Cam's at The Vic the on-my-way answer is done, got %v", body)
	}

	js := get(t, srv, "/static/invite.js").Body.String()
	if !strings.Contains(js, "if (data.done) {") || !strings.Contains(js, "resetAll();") {
		t.Error("the page should drop the answer card when Cam has arrived")
	}
}

// A name typed into the form isn't checked, so the notification quotes it and
// says so when the place isn't one of Cam's tracked pubs.
func TestInviteToAnUnlistedPlaceIsFlagged(t *testing.T) {
	srv, fake := inviteServer(t, "home", []string{"zone.home"})
	_, out := postInvite(t, srv, "", map[string]interface{}{"name": "Dave", "pub": "elsewhere", "elsewhere": "Some laneway bar", "when": "now"})
	if out["success"] != true || fake.count() != 1 {
		t.Fatalf("create: %v (sent %d)", out, fake.count())
	}
	if msg := fake.sent[0].Message; !strings.Contains(msg, "Not one of your locals, and the name isn't checked.") {
		t.Errorf("an off-list invite should carry the warning, got %q", msg)
	}

	listed, fake2 := inviteServer(t, "home", []string{"zone.home"})
	postInvite(t, listed, "", basicInvite())
	if fake2.count() != 1 || strings.Contains(fake2.sent[0].Message, "Not one of your locals") {
		t.Errorf("a tracked pub shouldn't carry the warning: %+v", fake2.sent)
	}
}

// Anyone on IPv6 gets a whole /64 to pick addresses from, so the hourly limit
// counts the /64, not the single address.
func TestInviteLimitCountsAnIPv6NetworkAsOneVisitor(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	for i := 0; i < maxInvitesPerIPPerHour; i++ {
		ip := fmt.Sprintf("[2001:db8:1:2::%x]", i+1)
		if rec, out := postInvite(t, srv, ip, basicInvite()); rec.Code != http.StatusOK {
			t.Fatalf("invite %d: %d %v", i, rec.Code, out)
		}
	}
	if rec, _ := postInvite(t, srv, "[2001:db8:1:2::99]", basicInvite()); rec.Code != http.StatusTooManyRequests {
		t.Errorf("a fresh address in the same /64 should share the limit, got %d", rec.Code)
	}
	if rec, _ := postInvite(t, srv, "[2001:db8:1:3::1]", basicInvite()); rec.Code != http.StatusOK {
		t.Errorf("a different /64 is a different visitor, got %d", rec.Code)
	}
}

func TestInviteSenderKey(t *testing.T) {
	cases := map[string]string{
		"203.0.113.5":        "203.0.113.5",
		"2001:db8:1:2::abcd": "2001:db8:1:2::/64",
		"not an ip":          "not an ip",
	}
	for in, want := range cases {
		if got := inviteSenderKey(in); got != want {
			t.Errorf("inviteSenderKey(%q) = %q, want %q", in, got, want)
		}
	}
}
