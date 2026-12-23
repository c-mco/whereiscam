package handlers

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"whereis.cam/internal/alerts"
	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/storage"
)

// Answering an invite straight from the buttons on Cam's phone notification.
//
// Each button's action id carries the invite, the answer and an HMAC, like
// WHEREISCAM_INVITE_omw_42_<sig>. A tap fires Home Assistant's
// mobile_app_notification_action event, which the app hears on HA's
// websocket API (logged in with the HA token it already has). Nothing new
// listens on the network, and the HMAC means an event can only answer the
// invite and with the answer that button was made for.

const (
	notificationActionEvent = "mobile_app_notification_action"
	inviteActionPrefix      = "WHEREISCAM_INVITE_"
	inviteActionKeySetting  = "invite_action_key"
	inviteActionSigLen      = 20 // hex characters, so 80 bits
)

var (
	errUnknownReply    = errors.New("unknown reply")
	errNotAtPub        = errors.New("not at a pub the site shows")
	errAlreadyAnswered = errors.New("already answered")
)

func inviteTag(id int64) string { return fmt.Sprintf("whereis-invite-%d", id) }

// answerInvite records Cam's answer, tells the visitor (push, if they gave a
// subscription) and swaps the phone notification for one without buttons.
// replyPub is the pub the site is showing Cam at, needed for "come to me".
func (s *Server) answerInvite(inv storage.Invite, reply, replyPub string) (string, error) {
	switch reply {
	case replyOnMyWay, replyNo:
		replyPub = ""
	case replyComeToMe:
		if replyPub == "" {
			return "", errNotAtPub
		}
	default:
		return "", errUnknownReply
	}

	answered, err := s.store.ReplyToInvite(inv.ID, reply, replyPub, s.now())
	if err != nil {
		log.Printf("invite %d: saving reply failed: %v", inv.ID, err)
		return "", err
	}
	if !answered {
		return "", errAlreadyAnswered
	}
	inv.Reply, inv.ReplyPub = reply, replyPub
	text := replyText(inv)

	if inv.PushEndpoint != "" && s.pushService != nil {
		endpoint, p256dh, auth := inv.PushEndpoint, inv.PushP256DH, inv.PushAuth
		s.goAlert(func() {
			if err := s.pushService.SendDirect(endpoint, p256dh, auth, alerts.PushPayload{
				Title: "Cam answered your beer invite",
				Body:  text,
				URL:   "/",
			}); err != nil {
				log.Printf("invite %d: reply push failed: %v", inv.ID, err)
			}
		})
	}
	s.updateInviteNotification(inv, fmt.Sprintf("You answered %s", inv.Name), camSideReply(inv)+" They'll see it on the page.", nil)
	return text, nil
}

// camSideReply is the answer in Cam's words, for his own notification.
func camSideReply(inv storage.Invite) string {
	switch inv.Reply {
	case replyOnMyWay:
		if inv.When == "later" {
			return fmt.Sprintf("You're in for %s later.", inv.PubName)
		}
		return fmt.Sprintf("On your way to %s.", inv.PubName)
	case replyNo:
		return "Not tonight."
	case replyComeToMe:
		return fmt.Sprintf("You asked them to come to %s.", inv.ReplyPub)
	}
	return ""
}

// updateInviteNotification replaces the invite's notification in place (same
// tag) without buzzing the phone again. It runs in the background so neither
// the dashboard nor the event listener waits on Home Assistant.
func (s *Server) updateInviteNotification(inv storage.Invite, title, message string, actions []homeassistant.Action) {
	s.mu.Lock()
	cfg, notifier := s.inviteSettings, s.inviteNotifier
	s.mu.Unlock()
	if cfg.NotifyService == "" || notifier == nil {
		return
	}
	s.goAlert(func() {
		ctx, cancel := context.WithTimeout(context.Background(), inviteNotifyTimeout)
		defer cancel()
		if err := notifier.Notify(ctx, cfg.NotifyService, homeassistant.Notification{
			Title:     title,
			Message:   message,
			URL:       fmt.Sprintf("%s/dashboard/invites/%d", cfg.DashboardURL, inv.ID),
			Tag:       inviteTag(inv.ID),
			Actions:   actions,
			AlertOnce: true,
		}); err != nil {
			log.Printf("invite %d: updating Cam's notification failed: %v", inv.ID, err)
		}
	})
}

// inviteActions are the buttons for an invite. "Come to me" only appears
// while the site is showing Cam at a pub, same as on the dashboard.
func (s *Server) inviteActions(id int64, currentPub string) []homeassistant.Action {
	key := s.inviteActionKey()
	if key == nil {
		return nil
	}
	actions := []homeassistant.Action{
		{Action: inviteActionID(key, id, replyOnMyWay), Title: "On my way"},
		{Action: inviteActionID(key, id, replyNo), Title: "Not tonight"},
	}
	if currentPub != "" {
		actions = append(actions, homeassistant.Action{Action: inviteActionID(key, id, replyComeToMe), Title: "Come to me"})
	}
	return actions
}

func inviteActionID(key []byte, id int64, reply string) string {
	return fmt.Sprintf("%s%s_%d_%s", inviteActionPrefix, reply, id, inviteActionSig(key, id, reply))
}

func inviteActionSig(key []byte, id int64, reply string) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "invite:%d:%s", id, reply)
	return hex.EncodeToString(mac.Sum(nil))[:inviteActionSigLen]
}

// parseInviteAction checks an action id and returns what it answers.
func parseInviteAction(key []byte, action string) (id int64, reply string, ok bool) {
	rest, found := strings.CutPrefix(action, inviteActionPrefix)
	if !found {
		return 0, "", false
	}
	parts := strings.Split(rest, "_")
	if len(parts) != 3 {
		return 0, "", false
	}
	reply = parts[0]
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id <= 0 {
		return 0, "", false
	}
	want := inviteActionSig(key, id, reply)
	if !hmac.Equal([]byte(parts[2]), []byte(want)) {
		return 0, "", false
	}
	return id, reply, true
}

// inviteActionKey is the HMAC key for button ids. It's made once and kept in
// the database, so buttons on a notification still work after a restart.
func (s *Server) inviteActionKey() []byte {
	s.inviteKeyMu.Lock()
	defer s.inviteKeyMu.Unlock()
	if s.inviteKey != nil || s.store == nil {
		return s.inviteKey
	}
	if stored, err := s.store.GetSetting(inviteActionKeySetting); err == nil && stored != "" {
		if key, err := hex.DecodeString(stored); err == nil && len(key) >= 32 {
			s.inviteKey = key
			return key
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		log.Printf("invite buttons: making a key failed: %v", err)
		return nil
	}
	if err := s.store.SetSetting(inviteActionKeySetting, hex.EncodeToString(key)); err != nil {
		log.Printf("invite buttons: saving the key failed: %v", err)
		return nil
	}
	s.inviteKey = key
	return key
}

// eventListener is the part of the Home Assistant client that streams events.
type eventListener interface {
	ListenForEvents(ctx context.Context, eventType string, handle func(homeassistant.Event))
}

// StartInviteActionListener listens for taps on invite notification buttons
// until ctx ends. It does nothing when invites are off.
func (s *Server) StartInviteActionListener(ctx context.Context) {
	if !s.invitesEnabled() {
		return
	}
	var listener eventListener = s.eventSource
	if listener == nil {
		if s.hassClient == nil {
			return
		}
		listener = s.hassClient
	}
	go listener.ListenForEvents(ctx, notificationActionEvent, s.handleNotificationAction)
}

// handleNotificationAction answers an invite, an arrival notification
// (arrival.go) or the resume notification (resume.go), from a button tap. Taps on any other notification's buttons,
// and ids that don't check out, are ignored.
func (s *Server) handleNotificationAction(ev homeassistant.Event) {
	action, _ := ev.Data["action"].(string)
	if action == "" {
		action, _ = ev.Data["actionName"].(string) // older iOS app
	}
	if strings.HasPrefix(action, arrivalActionPrefix) {
		s.handleArrivalAction(action)
		return
	}
	if strings.HasPrefix(action, resumeActionPrefix) {
		s.handleResumeAction(action)
		return
	}
	if !strings.HasPrefix(action, inviteActionPrefix) || s.store == nil {
		return
	}
	key := s.inviteActionKey()
	if key == nil {
		return
	}
	id, reply, ok := parseInviteAction(key, action)
	if !ok {
		log.Printf("invite buttons: ignoring an action that doesn't check out")
		return
	}
	inv, err := s.store.InviteByID(id)
	if err != nil || s.now().Sub(inv.CreatedAt) > inviteRetention {
		return
	}

	replyPub := ""
	if reply == replyComeToMe {
		replyPub = s.publicPubNow()
	}
	_, err = s.answerInvite(inv, reply, replyPub)
	switch {
	case err == nil:
		log.Printf("invite %d: answered %q from the phone notification", inv.ID, reply)
	case errors.Is(err, errAlreadyAnswered):
		if fresh, ferr := s.store.InviteByID(id); ferr == nil {
			s.updateInviteNotification(fresh, fmt.Sprintf("Already answered %s", fresh.Name), camSideReply(fresh), nil)
		}
	case errors.Is(err, errNotAtPub):
		// He's left the pub (or gone stealth) since the invite came in. Put
		// the other two buttons back so he can still answer.
		s.updateInviteNotification(inv, fmt.Sprintf("Beer invite from %s", inv.Name),
			"The site isn't showing you at a pub any more, so \"Come to me\" can't work. Pick another answer.",
			s.inviteActions(inv.ID, ""))
	default:
		log.Printf("invite %d: answering from the phone failed: %v", inv.ID, err)
	}
}

// publicPubNow is publicPub for code that has no request to hand.
func (s *Server) publicPubNow() string {
	req, err := http.NewRequest(http.MethodGet, "/", nil)
	if err != nil {
		return ""
	}
	return s.publicPub(req)
}
