package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"whereis.cam/internal/storage"
)

func melbourne(t *testing.T, y int, m time.Month, d, h, min int) time.Time {
	t.Helper()
	return time.Date(y, m, d, h, min, 0, 0, visitZone)
}

func TestInviteNightEndsAtFiveInTheMorning(t *testing.T) {
	cases := []struct {
		sent, want time.Time
	}{
		{melbourne(t, 2026, 12, 12, 17, 5), melbourne(t, 2026, 12, 13, 5, 0)},
		{melbourne(t, 2026, 12, 12, 23, 59), melbourne(t, 2026, 12, 13, 5, 0)},
		{melbourne(t, 2026, 12, 13, 1, 30), melbourne(t, 2026, 12, 13, 5, 0)},
		{melbourne(t, 2026, 12, 13, 5, 0), melbourne(t, 2026, 12, 14, 5, 0)},
		{melbourne(t, 2026, 12, 13, 9, 0), melbourne(t, 2026, 12, 14, 5, 0)},
	}
	for _, c := range cases {
		if got := inviteNightEnds(c.sent.UTC()); !got.Equal(c.want) {
			t.Errorf("sent %v: night ends %v, want %v", c.sent, got, c.want)
		}
	}
}

func inviteStatusOf(t *testing.T, srv *Server, token string) map[string]interface{} {
	t.Helper()
	var body map[string]interface{}
	rec := get(t, srv, "/api/invite/"+token)
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	return body
}

// comeToMeInvite has Cam at The Vic answer "come join me" to a lure invite,
// at 5:05 PM Melbourne time, and returns the visitor's token.
func comeToMeInvite(t *testing.T) (*Server, string) {
	t.Helper()
	srv, _ := inviteServer(t, "The Vic", []string{"zone.the_vic"})
	clock := melbourne(t, 2026, 12, 12, 17, 0)
	srv.now = func() time.Time { return clock }
	_, out := postInvite(t, srv, "", map[string]interface{}{"name": "Sam", "pub": "elsewhere", "elsewhere": "Foreigner", "when": "now"})
	token, _ := out["token"].(string)
	inv, err := srv.store.InviteByToken(token)
	if err != nil {
		t.Fatalf("invite not saved: %v %v", err, out)
	}
	clock = clock.Add(5 * time.Minute)
	if rec, o := adminPost(t, srv, "/dashboard/invites/"+itoa(inv.ID)+"/reply", `{"reply":"cometome"}`); rec.Code != http.StatusOK {
		t.Fatalf("reply: %d %v", rec.Code, o)
	}
	clock = clock.Add(time.Hour)
	return srv, token
}

// camGoesHome points the server at a Home Assistant that has Cam at home.
func camGoesHome(t *testing.T, srv *Server) {
	t.Helper()
	mockHA, home, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mockHA.Close)
	srv.hassClient = home.hassClient
}

func TestComeJoinMeAnswerStandsWhileCamIsThere(t *testing.T) {
	srv, token := comeToMeInvite(t)
	body := inviteStatusOf(t, srv, token)
	if body["status"] != "replied" || body["done"] != false || !strings.Contains(body["reply_text"].(string), "The Vic") {
		t.Errorf("while Cam's still at The Vic the answer should stand, got %v", body)
	}
}

func TestComeJoinMeAnswerClearsOnceCamLeaves(t *testing.T) {
	srv, token := comeToMeInvite(t)
	camGoesHome(t, srv)

	// Just gone: the alert poller still has him there for the leave grace,
	// so a GPS blip doesn't wipe the answer.
	srv.mu.Lock()
	srv.lastPubState, srv.lastPubName = true, "The Vic"
	srv.mu.Unlock()
	if body := inviteStatusOf(t, srv, token); body["done"] != false {
		t.Errorf("within the leave grace the answer should stand, got %v", body)
	}

	// The poller agrees he's left.
	srv.mu.Lock()
	srv.lastPubState, srv.lastPubName = false, ""
	srv.mu.Unlock()
	body := inviteStatusOf(t, srv, token)
	if body["done"] != true {
		t.Fatalf("once Cam's left The Vic the answer should go, got %v", body)
	}
	if _, ok := body["reply_text"]; ok {
		t.Errorf("a finished answer shouldn't send its text, got %v", body)
	}
}

func TestComeJoinMeAnswerClearsWhenCamMovesPub(t *testing.T) {
	srv, token := comeToMeInvite(t)
	if err := srv.store.SetOverrideState(storage.OverrideState{Mode: "manual_pub", PubName: "Foreigner"}); err != nil {
		t.Fatal(err)
	}
	if body := inviteStatusOf(t, srv, token); body["done"] != true {
		t.Errorf("the page shows him at Foreigner now, so 'come to The Vic' should go, got %v", body)
	}
}

func TestComeJoinMeAnswerFollowsSecretPintModes(t *testing.T) {
	for _, mode := range []string{"secret_pint_stealth", "secret_pint_cheeky"} {
		t.Run(mode, func(t *testing.T) {
			srv, token := comeToMeInvite(t)
			// He's still at The Vic, and the poller knows it, but the page
			// is hiding that. The card mustn't keep saying where he is.
			srv.mu.Lock()
			srv.lastPubState, srv.lastPubName = true, "The Vic"
			srv.mu.Unlock()
			if err := srv.store.SetOverrideState(storage.OverrideState{Mode: mode}); err != nil {
				t.Fatal(err)
			}
			rec := get(t, srv, "/api/invite/"+token)
			if !strings.Contains(rec.Body.String(), `"done":true`) || strings.Contains(rec.Body.String(), "The Vic") {
				t.Errorf("in %s the answer should go without naming the pub, got %s", mode, rec.Body.String())
			}
		})
	}
}

func TestComeJoinMeAnswerStandsWhenWeCantTell(t *testing.T) {
	srv, token := comeToMeInvite(t)
	mockHA, offline, err := createMockServer("home", nil)
	if err != nil {
		t.Fatal(err)
	}
	mockHA.Close()
	srv.hassClient = offline.hassClient
	if body := inviteStatusOf(t, srv, token); body["status"] != "replied" || body["done"] != false {
		t.Errorf("with Home Assistant out of reach the answer should stand, got %v", body)
	}
}

func TestEveryInviteCardClearsWhenTheNightEnds(t *testing.T) {
	for _, reply := range []string{"", "no", "omw", "cometome"} {
		name := reply
		if name == "" {
			name = "waiting"
		}
		t.Run(name, func(t *testing.T) {
			srv, _ := inviteServer(t, "The Vic", []string{"zone.the_vic"})
			clock := melbourne(t, 2026, 12, 12, 23, 0)
			srv.now = func() time.Time { return clock }
			_, out := postInvite(t, srv, "", map[string]interface{}{"name": "Sam", "pub": "elsewhere", "elsewhere": "Foreigner", "when": "later"})
			token, _ := out["token"].(string)
			if reply != "" {
				inv, _ := srv.store.InviteByToken(token)
				if rec, o := adminPost(t, srv, "/dashboard/invites/"+itoa(inv.ID)+"/reply", `{"reply":"`+reply+`"}`); rec.Code != http.StatusOK {
					t.Fatalf("reply: %d %v", rec.Code, o)
				}
			}
			// Cam stays at The Vic all night, so only the clock can end it.
			srv.mu.Lock()
			srv.lastPubState, srv.lastPubName = true, "The Vic"
			srv.mu.Unlock()

			clock = melbourne(t, 2026, 12, 13, 4, 59)
			if body := inviteStatusOf(t, srv, token); body["done"] != false {
				t.Errorf("at 4:59 AM the card should still stand, got %v", body)
			}
			clock = melbourne(t, 2026, 12, 13, 5, 0)
			if body := inviteStatusOf(t, srv, token); body["done"] != true {
				t.Errorf("at 5 AM the night's over and the card should go, got %v", body)
			}
		})
	}
}

func TestInvitePageDropsFinishedCardsAndKeepsChecking(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	js := get(t, srv, "/static/invite.js").Body.String()
	if !strings.Contains(js, "if (data.done) {") {
		t.Error("the page should drop the card when the server says it's done")
	}
	replied := js[strings.Index(js, `} else if (data.status === "replied") {`):]
	replied = replied[:strings.Index(replied, "} else if (!notifyBtn")]
	if strings.Contains(replied, "stopPolling()") {
		t.Error("the page should keep checking after an answer, so a stale one can still go")
	}
}
