package handlers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
)

// Skipping the walk-by filter.
//
// Alerts normally go out once Cam has been in a pub zone for the minimum
// dwell time (5 minutes), so walking past a pub doesn't announce anything.
// While a visit is waiting on that filter, Cam can decide early:
//
//   - "Send now" confirms the visit at once: the site shows the pub and the
//     email and push alerts go out, through the same path the poller uses,
//     so they aren't sent again when the 5 minutes are up.
//   - "Stealth" / "Cheeky" turn on a secret pint mode instead, so nothing
//     is sent at all.
//
// The choice is offered on the dashboard and, when beer invites are on, as
// buttons on a phone notification sent through the same Home Assistant
// notify service and button listener as invites (invite_actions.go). The
// notification is cleared once the visit is decided either way, including
// when the filter confirms it by itself or Cam walks on.

const (
	arrivalActionPrefix = "WHEREISCAM_ARRIVAL_"
	arrivalTag          = "whereis-arrival"

	arrivalSendNow = "send"
	arrivalStealth = "stealth"
	arrivalCheeky  = "cheeky"

	// A secret pint button older than this is ignored: it belongs to an
	// evening that's long over.
	arrivalActionMaxAge = 12 * time.Hour
)

var (
	errNoPendingVisit   = errors.New("no visit is waiting on the walk-by filter")
	errOverrideOn       = errors.New("an override is on")
	errAlreadyAnnounced = errors.New("this visit was already announced")
	errNoRadar          = errors.New("home assistant isn't configured")
)

// pendingVisitView is what the dashboard shows about a waiting visit.
type pendingVisitView struct {
	Name        string
	ArrivedAt   string
	MinutesLeft int
}

func newPendingVisitView(v pub.PendingVisit, now time.Time) *pendingVisitView {
	left := int(math.Ceil(v.ConfirmsAt.Sub(now).Minutes()))
	if left < 1 {
		left = 1
	}
	return &pendingVisitView{Name: v.Name, ArrivedAt: pub.FormatClockTime(v.Since), MinutesLeft: left}
}

// overrideOn reports whether a secret pint or manual pub override holds the
// alerts. A failed read counts as on, so nothing is sent by mistake.
func (s *Server) overrideOn() bool {
	if s.store == nil {
		return false
	}
	o, err := s.store.GetOverrideState()
	if err != nil {
		return true
	}
	return o.Mode != "" && o.Mode != "none"
}

// sendAlertsNow confirms the visit waiting on the walk-by filter and sends its
// alerts. With want set, it only acts on that visit (same arrival time).
func (s *Server) sendAlertsNow(ctx context.Context, want *pub.PendingVisit) (pub.PendingVisit, error) {
	if s.hassClient == nil || s.detector == nil {
		return pub.PendingVisit{}, errNoRadar
	}
	states, err := s.hassClient.FetchAllStates(ctx, true)
	if err != nil {
		return pub.PendingVisit{}, err
	}
	v, ok := s.detector.PendingVisit(states)
	if !ok || (want != nil && v.Since.Unix() != want.Since.Unix()) {
		return pub.PendingVisit{}, errNoPendingVisit
	}
	if s.overrideOn() {
		return v, errOverrideOn
	}

	s.detector.ConfirmNow(v)
	status := s.detector.Detect(states)
	if !status.AtPub || status.Pub == nil {
		return v, errNoPendingVisit
	}

	s.mu.Lock()
	already := s.lastPubState && s.lastPubName == status.Pub.Name
	if !already {
		s.announceLocked(status, s.now())
	}
	s.mu.Unlock()
	s.clearArrivalNotification()

	if already {
		return v, errAlreadyAnnounced
	}
	log.Printf("alerts for %s sent early, before the walk-by filter", v.Name)
	return v, nil
}

// setSecretPint turns on a secret pint mode, which holds all alerts, and puts
// the "Resume auto radar" notification on Cam's phone (resume.go).
func (s *Server) setSecretPint(mode string) error {
	if s.store == nil {
		return errors.New("storage unavailable")
	}
	state := storage.OverrideState{Mode: mode, UpdatedAt: time.Now().UTC()}
	if err := s.store.SetOverrideState(state); err != nil {
		return err
	}
	s.mu.Lock()
	s.lastPubState = false
	s.lastPubName = ""
	s.mu.Unlock()
	s.notifyOverrideOn(state)
	return nil
}

func (s *Server) handleAdminSendNow(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !s.requireAdminJSON(w, r) {
		return
	}
	v, err := s.sendAlertsNow(r.Context(), nil)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "message": fmt.Sprintf("Alerts sent for %s", v.Name)})
	case errors.Is(err, errAlreadyAnnounced):
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "message": fmt.Sprintf("Subscribers were already told about %s this visit; the site shows it now", v.Name)})
	case errors.Is(err, errNoPendingVisit):
		jsonError(w, http.StatusConflict, "The radar doesn't have you waiting at a pub right now, so there's nothing to send early.")
	case errors.Is(err, errOverrideOn):
		jsonError(w, http.StatusConflict, "An override is on, so alerts are held. Resume the auto radar first.")
	case errors.Is(err, errNoRadar):
		jsonError(w, http.StatusServiceUnavailable, "Home Assistant isn't configured")
	default:
		log.Printf("send alerts now: %v", err)
		jsonError(w, http.StatusBadGateway, "Couldn't reach Home Assistant")
	}
}

// checkArrivalNotification runs after each poll. It sends the phone
// notification when a new visit starts waiting on the walk-by filter, and
// clears it once that visit has been decided.
func (s *Server) checkArrivalNotification(states []homeassistant.EntityState) {
	if s.detector == nil || !s.invitesEnabled() {
		return
	}
	v, pending := s.detector.PendingVisit(states)
	overrideOn := pending && s.overrideOn()

	s.mu.Lock()
	notified := s.arrivalNotified
	if pending {
		if notified.EntityID == v.EntityID && notified.Since.Equal(v.Since) {
			s.mu.Unlock()
			return
		}
		// Nothing to decide: alerts are held by an override, or this is the
		// pub he was already announced at (back after a GPS drop-out).
		if overrideOn || (s.lastPubState && s.lastPubName == v.Name) {
			s.mu.Unlock()
			return
		}
		s.arrivalNotified = v
		s.mu.Unlock()
		s.sendArrivalNotification(v)
		return
	}
	s.mu.Unlock()
	if notified.EntityID != "" {
		s.clearArrivalNotification()
	}
}

func (s *Server) sendArrivalNotification(v pub.PendingVisit) {
	key := s.inviteActionKey()
	s.mu.Lock()
	cfg, notifier := s.inviteSettings, s.inviteNotifier
	s.mu.Unlock()
	if key == nil || cfg.NotifyService == "" || notifier == nil {
		return
	}
	n := homeassistant.Notification{
		Title: fmt.Sprintf("At %s?", v.Name),
		Message: fmt.Sprintf("Subscribers get told at %s. Send it now, or keep it secret: Stealth hides you, Cheeky says you're on a secret pint.",
			pub.FormatClockTime(v.ConfirmsAt)),
		URL: cfg.DashboardURL + "/dashboard",
		Tag: arrivalTag,
		Actions: []homeassistant.Action{
			{Action: arrivalActionID(key, arrivalSendNow, v.Since), Title: "Send now"},
			{Action: arrivalActionID(key, arrivalStealth, v.Since), Title: "Stealth"},
			{Action: arrivalActionID(key, arrivalCheeky, v.Since), Title: "Cheeky"},
		},
	}
	s.goAlert(func() {
		ctx, cancel := context.WithTimeout(context.Background(), inviteNotifyTimeout)
		defer cancel()
		if err := notifier.Notify(ctx, cfg.NotifyService, n); err != nil {
			log.Printf("arrival notification for %s failed: %v", v.Name, err)
		}
	})
}

// clearArrivalNotification takes the arrival notification off Cam's phone, if
// one was sent. always clears it even when this copy didn't send it (a tap on
// a notification sent before a restart).
func (s *Server) clearArrivalNotification(always ...bool) {
	s.mu.Lock()
	had := s.arrivalNotified.EntityID != "" || (len(always) > 0 && always[0])
	s.arrivalNotified = pub.PendingVisit{}
	cfg, notifier := s.inviteSettings, s.inviteNotifier
	s.mu.Unlock()
	if !had || cfg.NotifyService == "" || notifier == nil {
		return
	}
	s.goAlert(func() {
		ctx, cancel := context.WithTimeout(context.Background(), inviteNotifyTimeout)
		defer cancel()
		if err := notifier.Notify(ctx, cfg.NotifyService, homeassistant.Notification{Tag: arrivalTag, Clear: true}); err != nil {
			log.Printf("clearing the arrival notification failed: %v", err)
		}
	})
}

func arrivalActionID(key []byte, choice string, since time.Time) string {
	unix := since.Unix()
	return fmt.Sprintf("%s%s_%d_%s", arrivalActionPrefix, choice, unix, arrivalActionSig(key, choice, unix))
}

func arrivalActionSig(key []byte, choice string, unix int64) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "arrival:%s:%d", choice, unix)
	return hex.EncodeToString(mac.Sum(nil))[:inviteActionSigLen]
}

// parseArrivalAction checks an action id and returns the choice and the
// arrival time of the visit it was made for.
func parseArrivalAction(key []byte, action string) (choice string, since time.Time, ok bool) {
	rest, found := strings.CutPrefix(action, arrivalActionPrefix)
	if !found {
		return "", time.Time{}, false
	}
	parts := strings.Split(rest, "_")
	if len(parts) != 3 {
		return "", time.Time{}, false
	}
	choice = parts[0]
	switch choice {
	case arrivalSendNow, arrivalStealth, arrivalCheeky:
	default:
		return "", time.Time{}, false
	}
	unix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || unix <= 0 {
		return "", time.Time{}, false
	}
	if !hmac.Equal([]byte(parts[2]), []byte(arrivalActionSig(key, choice, unix))) {
		return "", time.Time{}, false
	}
	return choice, time.Unix(unix, 0), true
}

// handleArrivalAction acts on a tap on the arrival notification's buttons.
func (s *Server) handleArrivalAction(action string) {
	key := s.inviteActionKey()
	if key == nil {
		return
	}
	choice, since, ok := parseArrivalAction(key, action)
	if !ok {
		log.Printf("arrival buttons: ignoring an action that doesn't check out")
		return
	}

	switch choice {
	case arrivalSendNow:
		ctx, cancel := context.WithTimeout(context.Background(), inviteNotifyTimeout)
		defer cancel()
		v, err := s.sendAlertsNow(ctx, &pub.PendingVisit{Since: since})
		switch {
		case err == nil, errors.Is(err, errAlreadyAnnounced):
		case errors.Is(err, errNoPendingVisit):
			// Already sent by the filter, or he's walked on: nothing to do.
			log.Printf("arrival buttons: Send now tapped, but that visit isn't waiting any more")
			s.clearArrivalNotification(true)
		case errors.Is(err, errOverrideOn):
			log.Printf("arrival buttons: Send now tapped for %s, but an override is on", v.Name)
			s.clearArrivalNotification(true)
		default:
			log.Printf("arrival buttons: sending alerts now failed: %v", err)
		}
	case arrivalStealth, arrivalCheeky:
		if s.now().Sub(since) > arrivalActionMaxAge {
			return
		}
		mode := "secret_pint_stealth"
		if choice == arrivalCheeky {
			mode = "secret_pint_cheeky"
		}
		if err := s.setSecretPint(mode); err != nil {
			log.Printf("arrival buttons: turning on %s failed: %v", mode, err)
			return
		}
		log.Printf("arrival buttons: %s turned on from the phone", mode)
		s.clearArrivalNotification(true)
	}
}
