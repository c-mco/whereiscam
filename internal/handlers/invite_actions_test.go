package handlers

import (
	"context"
	"strings"
	"testing"
	"time"

	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/storage"
)

func (f *fakeNotifier) last() homeassistant.Notification {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[len(f.sent)-1]
}

func waitAlerts(t *testing.T, srv *Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !srv.WaitForAlerts(ctx) {
		t.Fatal("background sends didn't finish")
	}
}

func tap(srv *Server, action string) {
	srv.handleNotificationAction(homeassistant.Event{
		Type: notificationActionEvent,
		Data: map[string]any{"action": action},
	})
}

// sendInvite posts an invite and returns it with the buttons Cam got.
func sendInvite(t *testing.T, srv *Server, fake *fakeNotifier, body map[string]interface{}) (storage.Invite, []homeassistant.Action) {
	t.Helper()
	rec, out := postInvite(t, srv, "", body)
	if rec.Code != 200 || out["token"] == nil {
		t.Fatalf("create: %d %v", rec.Code, out)
	}
	inv, err := srv.store.InviteByToken(out["token"].(string))
	if err != nil {
		t.Fatal(err)
	}
	return inv, fake.last().Actions
}

func actionFor(t *testing.T, actions []homeassistant.Action, title string) string {
	t.Helper()
	for _, a := range actions {
		if a.Title == title {
			return a.Action
		}
	}
	t.Fatalf("no %q button in %+v", title, actions)
	return ""
}

func TestInviteNotificationHasReplyButtons(t *testing.T) {
	srv, fake := inviteServer(t, "home", []string{"zone.home"})
	inv, actions := sendInvite(t, srv, fake, basicInvite())
	if len(actions) != 2 || actions[0].Title != "On my way" || actions[1].Title != "Not tonight" {
		t.Fatalf("not at a pub: want On my way and Not tonight, got %+v", actions)
	}
	for _, a := range actions {
		if !strings.HasPrefix(a.Action, inviteActionPrefix) || !strings.Contains(a.Action, "_"+itoa(inv.ID)+"_") {
			t.Errorf("action id %q doesn't name the invite", a.Action)
		}
	}

	atPub, fake2 := inviteServer(t, "The Vic", []string{"zone.the_vic"})
	_, actions = sendInvite(t, atPub, fake2, map[string]interface{}{"name": "Dave", "pub": "elsewhere", "elsewhere": "Some Bar", "when": "now"})
	if len(actions) != 3 || actions[2].Title != "Come to me" {
		t.Fatalf("at a pub: want a third Come to me button, got %+v", actions)
	}
}

func TestTapOnMyWayAnswersAndClearsButtons(t *testing.T) {
	srv, fake := inviteServer(t, "home", []string{"zone.home"})
	inv, actions := sendInvite(t, srv, fake, basicInvite())

	tap(srv, actionFor(t, actions, "On my way"))
	waitAlerts(t, srv)

	got, _ := srv.store.InviteByID(inv.ID)
	if got.Reply != replyOnMyWay {
		t.Fatalf("reply = %q, want omw", got.Reply)
	}
	n := fake.last()
	if n.Tag != inviteTag(inv.ID) || len(n.Actions) != 0 || !n.AlertOnce {
		t.Errorf("follow-up should replace the notification quietly with no buttons: %+v", n)
	}
	if !strings.Contains(n.Message, "On your way to The Vic") {
		t.Errorf("follow-up message = %q", n.Message)
	}

	// A second tap (say, the other button before the update landed) can't
	// change the answer.
	tap(srv, actionFor(t, actions, "Not tonight"))
	waitAlerts(t, srv)
	if got, _ := srv.store.InviteByID(inv.ID); got.Reply != replyOnMyWay {
		t.Errorf("a second tap changed the answer to %q", got.Reply)
	}
	if !strings.HasPrefix(fake.last().Title, "Already answered") {
		t.Errorf("second tap should say it's already answered, got %+v", fake.last())
	}
}

func TestForgedActionsAreIgnored(t *testing.T) {
	srv, fake := inviteServer(t, "home", []string{"zone.home"})
	inv, actions := sendInvite(t, srv, fake, basicInvite())

	omw := actionFor(t, actions, "On my way")
	sig := omw[strings.LastIndex(omw, "_")+1:]
	other, _ := sendInvite(t, srv, fake, map[string]interface{}{"name": "Sam", "pub": "The Vic", "when": "later"})
	before := fake.count()

	forged := []string{
		inviteActionPrefix + "omw_" + itoa(inv.ID) + "_" + strings.Repeat("0", inviteActionSigLen), // made-up signature
		inviteActionPrefix + "no_" + itoa(inv.ID) + "_" + sig,                                      // another answer, same signature
		inviteActionPrefix + "omw_" + itoa(other.ID) + "_" + sig,                                   // another invite, same signature
		inviteActionPrefix + "omw_" + itoa(inv.ID),                                                 // no signature
		"SOME_OTHER_AUTOMATION",
	}
	for _, a := range forged {
		tap(srv, a)
	}
	waitAlerts(t, srv)
	for _, id := range []int64{inv.ID, other.ID} {
		if got, _ := srv.store.InviteByID(id); got.Replied() {
			t.Errorf("invite %d was answered by a forged action: %q", id, got.Reply)
		}
	}
	if fake.count() != before {
		t.Error("forged actions shouldn't touch the notification")
	}
}

func TestTapComeToMe(t *testing.T) {
	srv, fake := inviteServer(t, "The Vic", []string{"zone.the_vic"})
	inv, actions := sendInvite(t, srv, fake, map[string]interface{}{"name": "Dave", "pub": "elsewhere", "elsewhere": "Some Bar", "when": "now"})

	tap(srv, actionFor(t, actions, "Come to me"))
	waitAlerts(t, srv)
	got, _ := srv.store.InviteByID(inv.ID)
	if got.Reply != replyComeToMe || got.ReplyPub != "The Vic" {
		t.Fatalf("got reply %q at %q, want cometome at The Vic", got.Reply, got.ReplyPub)
	}
	if !strings.Contains(fake.last().Message, "come to The Vic") {
		t.Errorf("follow-up message = %q", fake.last().Message)
	}
}

func TestTapComeToMeAfterLeavingThePub(t *testing.T) {
	// Cam got the invite at a pub (so Come to me was offered) but the site
	// no longer shows him at one when he taps it.
	atPub, fake := inviteServer(t, "The Vic", []string{"zone.the_vic"})
	_, actions := sendInvite(t, atPub, fake, map[string]interface{}{"name": "Dave", "pub": "elsewhere", "elsewhere": "Some Bar", "when": "now"})
	come := actionFor(t, actions, "Come to me")

	home, fakeHome := inviteServer(t, "home", []string{"zone.home"})
	home.store = atPub.store // same database, Cam now at home

	tap(home, come)
	waitAlerts(t, home)
	invites, _ := home.store.RecentInvites(10)
	if invites[0].Replied() {
		t.Fatalf("come to me shouldn't be sent when the site shows no pub, got %q", invites[0].Reply)
	}
	n := fakeHome.last()
	if len(n.Actions) != 2 || !n.AlertOnce || !strings.Contains(n.Message, "can't work") {
		t.Errorf("should put back the other two buttons and explain: %+v", n)
	}
}

func TestDashboardReplyAlsoUpdatesNotification(t *testing.T) {
	srv, fake := inviteServer(t, "home", []string{"zone.home"})
	inv, _ := sendInvite(t, srv, fake, basicInvite())
	if r, o := adminPost(t, srv, "/dashboard/invites/"+itoa(inv.ID)+"/reply", `{"reply":"no"}`); r.Code != 200 {
		t.Fatalf("reply: %d %v", r.Code, o)
	}
	waitAlerts(t, srv)
	n := fake.last()
	if n.Tag != inviteTag(inv.ID) || len(n.Actions) != 0 || n.Message != "Not tonight. They'll see it on the page." {
		t.Errorf("notification after a dashboard reply = %+v", n)
	}
}

func TestInviteActionKeySurvivesRestart(t *testing.T) {
	srv, fake := inviteServer(t, "home", []string{"zone.home"})
	inv, actions := sendInvite(t, srv, fake, basicInvite())

	restarted, _ := inviteServer(t, "home", []string{"zone.home"})
	restarted.store = srv.store
	tap(restarted, actionFor(t, actions, "Not tonight"))
	waitAlerts(t, restarted)
	if got, _ := restarted.store.InviteByID(inv.ID); got.Reply != replyNo {
		t.Errorf("a button from before a restart should still work, reply = %q", got.Reply)
	}
}
