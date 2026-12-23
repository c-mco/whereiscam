package handlers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"strconv"
	"strings"

	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/storage"
)

// "Resume auto radar" from the phone.
//
// While an override is on (stealth or cheeky secret pint, or a manual pub),
// Cam's phone shows a notification saying what the site is showing, with a
// button that turns the override off, the same as the dashboard's "Resume
// Auto Radar". It's sent through the same Home Assistant notify service and
// button listener as invites (invite_actions.go), and cleared when the
// override ends, wherever it was ended.
//
// The button is signed for the override it was made for (its UpdatedAt), so
// an old notification can't end a newer override.

const (
	resumeActionPrefix = "WHEREISCAM_RESUME_"
	resumeTag          = "whereis-override"
)

// overrideNotice is the title and text of the notification for an override.
func overrideNotice(o storage.OverrideState) (title, message string) {
	switch o.Mode {
	case "secret_pint_stealth":
		return "Stealth is on", "whereis.cam says you're not at a pub, and no alerts go out."
	case "secret_pint_cheeky":
		return "Cheeky secret pint is on", "whereis.cam says you're on a secret pint, without saying where, and no alerts go out."
	case "manual_pub":
		return fmt.Sprintf("Manual pub: %s", o.PubName), fmt.Sprintf("whereis.cam shows you at %s whatever the radar sees.", o.PubName)
	}
	return "", ""
}

// notifyOverrideOn puts the resume notification on Cam's phone, replacing any
// earlier one.
func (s *Server) notifyOverrideOn(o storage.OverrideState) {
	if !s.invitesEnabled() {
		return
	}
	title, message := overrideNotice(o)
	key := s.inviteActionKey()
	if title == "" || key == nil {
		return
	}
	s.mu.Lock()
	cfg, notifier := s.inviteSettings, s.inviteNotifier
	s.mu.Unlock()
	n := homeassistant.Notification{
		Title:     title,
		Message:   message,
		URL:       cfg.DashboardURL + "/dashboard",
		Tag:       resumeTag,
		AlertOnce: true,
		Actions:   []homeassistant.Action{{Action: resumeActionID(key, o.UpdatedAt.Unix()), Title: "Resume auto radar"}},
	}
	s.goAlert(func() {
		ctx, cancel := context.WithTimeout(context.Background(), inviteNotifyTimeout)
		defer cancel()
		if err := notifier.Notify(ctx, cfg.NotifyService, n); err != nil {
			log.Printf("override notification failed: %v", err)
		}
	})
}

// clearOverrideNotification takes the resume notification off Cam's phone.
func (s *Server) clearOverrideNotification() {
	if !s.invitesEnabled() {
		return
	}
	s.mu.Lock()
	cfg, notifier := s.inviteSettings, s.inviteNotifier
	s.mu.Unlock()
	s.goAlert(func() {
		ctx, cancel := context.WithTimeout(context.Background(), inviteNotifyTimeout)
		defer cancel()
		if err := notifier.Notify(ctx, cfg.NotifyService, homeassistant.Notification{Tag: resumeTag, Clear: true}); err != nil {
			log.Printf("clearing the override notification failed: %v", err)
		}
	})
}

// resumeAutoRadar ends any override and goes back to the radar, without
// re-announcing a visit that's still going on.
func (s *Server) resumeAutoRadar(ctx context.Context) error {
	if err := s.store.ClearOverrideState(); err != nil {
		return err
	}
	s.resyncPubState(ctx)
	s.clearOverrideNotification()
	return nil
}

func resumeActionID(key []byte, updated int64) string {
	return fmt.Sprintf("%s%d_%s", resumeActionPrefix, updated, resumeActionSig(key, updated))
}

func resumeActionSig(key []byte, updated int64) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "resume:%d", updated)
	return hex.EncodeToString(mac.Sum(nil))[:inviteActionSigLen]
}

func parseResumeAction(key []byte, action string) (int64, bool) {
	rest, found := strings.CutPrefix(action, resumeActionPrefix)
	if !found {
		return 0, false
	}
	parts := strings.Split(rest, "_")
	if len(parts) != 2 {
		return 0, false
	}
	updated, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || updated <= 0 {
		return 0, false
	}
	if !hmac.Equal([]byte(parts[1]), []byte(resumeActionSig(key, updated))) {
		return 0, false
	}
	return updated, true
}

// handleResumeAction acts on a tap on "Resume auto radar".
func (s *Server) handleResumeAction(action string) {
	key := s.inviteActionKey()
	if key == nil || s.store == nil {
		return
	}
	updated, ok := parseResumeAction(key, action)
	if !ok {
		log.Printf("resume button: ignoring an action that doesn't check out")
		return
	}
	o, err := s.store.GetOverrideState()
	if err != nil {
		log.Printf("resume button: reading the override failed: %v", err)
		return
	}
	if o.Mode == "" || o.Mode == "none" {
		// Already resumed (from the dashboard, say): just tidy the phone.
		s.clearOverrideNotification()
		return
	}
	if o.UpdatedAt.Unix() != updated {
		// A button from an earlier override; the current one has its own.
		log.Printf("resume button: ignoring a tap for an earlier override")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), inviteNotifyTimeout)
	defer cancel()
	if err := s.resumeAutoRadar(ctx); err != nil {
		log.Printf("resume button: clearing the override failed: %v", err)
		return
	}
	log.Printf("auto radar resumed from the phone (was %s)", o.Mode)
}
