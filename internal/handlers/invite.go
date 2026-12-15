package handlers

// "Shout Cam a beer": visitors invite Cam to a pub from the public page, his
// phone buzzes through Home Assistant, and he answers from the dashboard with
// one of three set replies that the visitor sees back on the page.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"whereis.cam/internal/alerts"
	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/middleware"
	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
	"whereis.cam/web"
)

const (
	maxInvitesPerIPPerHour = 2
	maxInvitesPerDay       = 10
	inviteRetention        = 7 * 24 * time.Hour
	maxInviteNameLen       = 40
	maxInviteNoteLen       = 140
	maxInvitePubLen        = 60
	inviteNotifyTimeout    = 8 * time.Second

	inviteKindInvite = "invite" // Cam's not at a pub
	inviteKindLure   = "lure"   // Cam's at a pub, come to another one

	replyOnMyWay  = "omw"
	replyNo       = "no"
	replyComeToMe = "cometome"

	inviteElsewhere = "elsewhere"
)

// InviteSettings configures beer invites. An empty NotifyService turns them off.
type InviteSettings struct {
	NotifyService string
	DashboardURL  string
}

// inviteNotifier sends the notification to Cam's phone. *homeassistant.Client
// satisfies it; tests swap in a fake.
type inviteNotifier interface {
	Notify(ctx context.Context, service string, n homeassistant.Notification) error
}

// SetInvites switches beer invites on and says where they're sent.
func (s *Server) SetInvites(cfg InviteSettings) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inviteSettings = cfg
	s.inviteSettings.DashboardURL = strings.TrimRight(cfg.DashboardURL, "/")
	if s.inviteNotifier == nil && s.hassClient != nil {
		s.inviteNotifier = s.hassClient
	}
}

func (s *Server) invitesEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inviteSettings.NotifyService != "" && s.inviteNotifier != nil && s.store != nil
}

func (s *Server) inviteRoutes() {
	s.mux.HandleFunc("POST /api/invite", s.handleInviteCreate)
	s.mux.HandleFunc("GET /api/invite/{token}", s.handleInviteStatus)
	s.mux.HandleFunc("POST /api/invite/{token}/notify", s.handleInviteNotify)
	s.mux.HandleFunc("GET /dashboard/invites", s.handleInvitesDashboard)
	s.mux.HandleFunc("GET /dashboard/invites/{id}", s.handleInvitesDashboard)
	s.mux.HandleFunc("POST /dashboard/invites/{id}/reply", s.handleInviteReply)
	s.mux.HandleFunc("POST /dashboard/invites/{id}/block", s.handleInviteBlock)
}

func parseInvitesTemplate(funcs template.FuncMap) (*template.Template, error) {
	return template.New("invites.html").Funcs(funcs).ParseFS(web.FS, "templates/invites.html")
}

// ── What the public page shows ──

type inviteView struct {
	// Configured means invites are switched on at all. The answer card then
	// renders even when the button is hidden (Home Assistant offline, cheeky
	// mode), so someone already waiting still sees Cam's answer.
	Configured bool
	Enabled    bool
	Kind       string // inviteKindInvite or inviteKindLure
	BookedOut  bool
	Pubs       []string
	// ShoutsBackAt is when this sender can invite again, after using up
	// their hourly invites. Zero when they have one left.
	ShoutsBackAt time.Time
	ShoutsBackIn string // ShoutsBackAt as "12 minutes"
}

// OutOfShouts says the sender has used their invites for this hour.
func (v inviteView) OutOfShouts() bool { return !v.ShoutsBackAt.IsZero() }

func shoutsBackIn(at, now time.Time) string {
	mins := int(math.Ceil(at.Sub(now).Minutes()))
	if mins <= 1 {
		return "a minute"
	}
	return fmt.Sprintf("%d minutes", mins)
}

// shoutsBackAt says when the sender at ip gets an invite back, or the zero
// time if they still have one this hour.
func (s *Server) shoutsBackAt(ip string, now time.Time) time.Time {
	if ip == "" {
		return time.Time{}
	}
	hourAgo := now.Add(-time.Hour)
	mine, err := s.store.CountInvitesSince(hourAgo, ip)
	if err != nil || mine < maxInvitesPerIPPerHour {
		return time.Time{}
	}
	// A slot frees when enough of the older invites age past the hour.
	first, ok, err := s.store.NthInviteSince(hourAgo, ip, mine-maxInvitesPerIPPerHour)
	if err != nil || !ok {
		return time.Time{}
	}
	return first.Add(time.Hour)
}

// indexView is what index.html renders. Embedding pub.Status keeps every
// existing {{.Headline}}-style field working.
type indexView struct {
	pub.Status
	Invite inviteView
	Build  Build
	Nonce  string // CSP nonce for the page's inline script
}

// inviteMode says whether the invite button shows for this status, and which
// kind. It's hidden when Home Assistant can't be reached (we don't know where
// Cam is) and in cheeky secret-pint mode (he's busy having a secret one).
// Stealth mode shows the normal invite, because the page claims he's free.
func (s *Server) inviteMode(status pub.Status) (string, bool) {
	if status.Offline || !s.invitesEnabled() {
		return "", false
	}
	if override, err := s.store.GetOverrideState(); err == nil && override.Mode == "secret_pint_cheeky" {
		return "", false
	}
	if status.AtPub {
		return inviteKindLure, true
	}
	return inviteKindInvite, true
}

// invitePubs lists the pubs a visitor can pick: Cam's tracked locals, minus
// the one he's at when luring him elsewhere.
func invitePubs(status pub.Status, kind string) []string {
	var names []string
	for _, p := range status.TrackedPubs {
		if kind == inviteKindLure && status.Pub != nil && strings.EqualFold(p.Name, status.Pub.Name) {
			continue
		}
		names = append(names, p.Name)
	}
	return names
}

func (s *Server) inviteViewFor(r *http.Request, status pub.Status) inviteView {
	if !s.invitesEnabled() {
		return inviteView{}
	}
	kind, ok := s.inviteMode(status)
	if !ok {
		return inviteView{Configured: true}
	}
	now := s.now()
	day, _ := s.store.CountInvitesSince(now.Add(-24*time.Hour), "")
	backAt := s.shoutsBackAt(inviteSenderKey(s.trustedProxies.ClientIP(r)), now)
	backIn := ""
	if !backAt.IsZero() {
		backIn = shoutsBackIn(backAt, now)
	}
	return inviteView{
		Configured:   true,
		Enabled:      true,
		Kind:         kind,
		BookedOut:    day >= maxInvitesPerDay,
		Pubs:         invitePubs(status, kind),
		ShoutsBackAt: backAt,
		ShoutsBackIn: backIn,
	}
}

// liveStatus is Cam's real status, ignoring ?mock=pub previews, so a preview
// can't change what an invite or reply does.
func (s *Server) liveStatus(r *http.Request) (pub.Status, error) {
	clean := r.Clone(r.Context())
	u := *r.URL
	u.RawQuery = ""
	clean.URL = &u
	return s.getStatus(clean)
}

// publicPub is the pub the public page is showing Cam at right now, or "".
// Cheeky and stealth modes show no pub, so this never gives away more than
// the page already does.
func (s *Server) publicPub(r *http.Request) string {
	status, err := s.liveStatus(r)
	if err != nil || !status.AtPub || status.Pub == nil {
		return ""
	}
	return status.Pub.Name
}

// inviteSenderKey is the address invites are counted, limited and blocked
// by. An IPv6 visitor usually has a whole /64 to themselves and can use a
// fresh address from it for every request, which would get round the
// per-sender limit (and let one person use up the day's ten). So IPv6
// senders count per /64; IPv4 addresses stay as they are.
func inviteSenderKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return ip
	}
	mask := net.CIDRMask(64, 128)
	return (&net.IPNet{IP: parsed.Mask(mask), Mask: mask}).String()
}

// ── Cleaning what visitors type ──

var linkPattern = regexp.MustCompile(`(?i)(https?://|www\.|[a-z0-9-]+\.(com|net|org|io|me|au|ly|co|xyz|app|link|info|biz|ru|cam)\b)`)

var errInviteHasLink = errors.New("no links, sorry")

// cleanInviteText trims, drops control characters and template braces, folds
// runs of whitespace, and caps the length. Braces go because Home Assistant
// renders notification text as a template.
func cleanInviteText(raw string, max int) (string, error) {
	var b strings.Builder
	lastSpace := false
	for _, r := range raw {
		switch {
		case r == '{' || r == '}':
			continue
		case unicode.IsSpace(r):
			if !lastSpace {
				b.WriteRune(' ')
			}
			lastSpace = true
			continue
		case unicode.IsControl(r) || r == utf8.RuneError:
			continue
		}
		lastSpace = false
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(out) > max {
		out = strings.TrimSpace(string([]rune(out)[:max]))
	}
	if linkPattern.MatchString(out) {
		return "", errInviteHasLink
	}
	return out, nil
}

// ── Visitor API ──

type invitePushKeys struct {
	P256DH string `json:"p256dh"`
	Auth   string `json:"auth"`
}

type inviteCreateReq struct {
	Name      string `json:"name"`
	Pub       string `json:"pub"`
	Elsewhere string `json:"elsewhere"`
	When      string `json:"when"`
	Note      string `json:"note"`
	Website   string `json:"website"` // honeypot: people never see it, bots fill it in
}

// inviteNotifyReq is a browser's push subscription, sent when the person who
// invited Cam asks to hear about his answer.
type inviteNotifyReq struct {
	Endpoint string         `json:"endpoint"`
	Keys     invitePushKeys `json:"keys"`
}

func writeJSON(w http.ResponseWriter, status int, body map[string]interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]interface{}{"success": false, "error": msg})
}

func isJSON(r *http.Request) bool {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return mediaType == "application/json"
}

func (s *Server) handleInviteCreate(w http.ResponseWriter, r *http.Request) {
	if !s.invitesEnabled() {
		jsonError(w, http.StatusServiceUnavailable, "Invites are switched off right now.")
		return
	}
	if !isJSON(r) {
		jsonError(w, http.StatusUnsupportedMediaType, "Send JSON.")
		return
	}
	var req inviteCreateReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "That didn't come through properly. Try again.")
		return
	}

	// Bots and blocked senders get the same answer as everyone else, so
	// they can't tell they're being ignored.
	sentAnyway := map[string]interface{}{"success": true, "notified": true, "message": "Sent! Cam's phone just buzzed."}
	if strings.TrimSpace(req.Website) != "" {
		writeJSON(w, http.StatusOK, sentAnyway)
		return
	}
	rawIP := s.trustedProxies.ClientIP(r)
	ip := inviteSenderKey(rawIP)
	// Blocks made before senders were counted per /64 hold the full address.
	if s.store.InviteIPBlocked(ip) || (rawIP != ip && s.store.InviteIPBlocked(rawIP)) {
		writeJSON(w, http.StatusOK, sentAnyway)
		return
	}

	status, err := s.liveStatus(r)
	if err != nil {
		status.Offline = true
	}
	kind, ok := s.inviteMode(status)
	if !ok {
		jsonError(w, http.StatusConflict, "Cam can't take invites right now.")
		return
	}

	name, err := cleanInviteText(req.Name, maxInviteNameLen)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "No links in your name, sorry.")
		return
	}
	if name == "" {
		jsonError(w, http.StatusBadRequest, "Tell Cam who's shouting.")
		return
	}
	note, err := cleanInviteText(req.Note, maxInviteNoteLen)
	if err != nil {
		jsonError(w, http.StatusBadRequest, "No links in the note, sorry.")
		return
	}

	var pubName string
	onList := false
	if req.Pub == inviteElsewhere || req.Pub == "" {
		pubName, err = cleanInviteText(req.Elsewhere, maxInvitePubLen)
		if err != nil {
			jsonError(w, http.StatusBadRequest, "Just the pub's name, no links.")
			return
		}
		if pubName == "" {
			jsonError(w, http.StatusBadRequest, "Which pub?")
			return
		}
	} else {
		for _, p := range invitePubs(status, kind) {
			if p == req.Pub {
				pubName = p
				onList = true
				break
			}
		}
		if pubName == "" {
			jsonError(w, http.StatusBadRequest, "Pick one of the pubs on the list, or somewhere else.")
			return
		}
	}

	when := req.When
	if when != "now" && when != "later" {
		jsonError(w, http.StatusBadRequest, "Now, or later today?")
		return
	}

	inv := storage.Invite{Kind: kind, Name: name, PubName: pubName, When: when, Note: note, IP: ip, OnList: onList}

	// The limit checks and the insert go together, so two quick taps can't
	// both slip under the limit.
	s.inviteMu.Lock()
	now := s.now()
	if _, err := s.store.PruneInvites(now.Add(-inviteRetention)); err != nil {
		log.Printf("invite pruning failed: %v", err)
	}
	day, _ := s.store.CountInvitesSince(now.Add(-24*time.Hour), "")
	if day >= maxInvitesPerDay {
		s.inviteMu.Unlock()
		jsonError(w, http.StatusTooManyRequests, "Cam's booked out for today. Try again tomorrow.")
		return
	}
	if back := s.shoutsBackAt(ip, now); !back.IsZero() {
		s.inviteMu.Unlock()
		jsonError(w, http.StatusTooManyRequests, outOfShoutsMsg(shoutsBackIn(back, now)))
		return
	}
	inv.CreatedAt = now
	inv, err = s.store.CreateInvite(inv)
	backAt := s.shoutsBackAt(ip, now)
	s.inviteMu.Unlock()
	if err != nil {
		log.Printf("saving invite failed: %v", err)
		jsonError(w, http.StatusInternalServerError, "Couldn't save that. Try again in a minute.")
		return
	}

	notified := s.notifyCamOfInvite(r.Context(), inv, s.publicPub(r))
	msg := "Sent! Cam's phone just buzzed."
	if !notified {
		msg = "Saved, but Cam's phone didn't buzz. He'll see it next time he checks."
	}
	resp := map[string]interface{}{
		"success":  true,
		"token":    inv.Token,
		"notified": notified,
		"message":  msg,
	}
	if !backAt.IsZero() {
		resp["shouts_back_at"] = backAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, resp)
}

// outOfShoutsMsg is what a sender sees once they've used their hourly invites.
func outOfShoutsMsg(in string) string {
	return "That's your two shouts this hour. Give Cam a chance to answer, then try again in " + in + "."
}

func inviteWhen(when string) string {
	if when == "later" {
		return "later today"
	}
	return "now-ish"
}

// notifyCamOfInvite buzzes Cam's phone. The invite is already saved, so a
// failure here only means he finds it on the dashboard instead.
func (s *Server) notifyCamOfInvite(ctx context.Context, inv storage.Invite, currentPub string) bool {
	s.mu.Lock()
	cfg, notifier := s.inviteSettings, s.inviteNotifier
	s.mu.Unlock()

	// The name is whatever the sender typed, so it's shown in quotes: anyone
	// can sign an invite as one of Cam's mates.
	title := fmt.Sprintf("Beer invite from \u201c%s\u201d", inv.Name)
	if inv.Kind == inviteKindLure {
		title = fmt.Sprintf("\u201c%s\u201d wants you at another pub", inv.Name)
	}
	msg := fmt.Sprintf("%s, %s.", inv.PubName, inviteWhen(inv.When))
	if !inv.OnList {
		// A place the sender typed, not one of his locals: the kind of
		// invite someone would use to get him somewhere of their choosing.
		msg += " Not one of your locals, and the name isn't checked."
	}
	if inv.Note != "" {
		msg += fmt.Sprintf("\n\"%s\"", inv.Note)
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inviteNotifyTimeout)
	defer cancel()
	err := notifier.Notify(ctx, cfg.NotifyService, homeassistant.Notification{
		Title:   title,
		Message: msg,
		URL:     fmt.Sprintf("%s/dashboard/invites/%d", cfg.DashboardURL, inv.ID),
		Tag:     inviteTag(inv.ID),
		Actions: s.inviteActions(inv.ID, currentPub),
	})
	if err != nil {
		log.Printf("invite %d: notifying Cam failed: %v", inv.ID, err)
		return false
	}
	return true
}

// replyText is what the visitor sees once Cam answers.
func replyText(inv storage.Invite) string {
	switch inv.Reply {
	case replyOnMyWay:
		if inv.When == "later" {
			return fmt.Sprintf("Cam's in. He'll see you at %s later.", inv.PubName)
		}
		return fmt.Sprintf("Cam's on his way to %s. Get one in for him.", inv.PubName)
	case replyNo:
		return "Cam can't make it this time. Cheers for the shout though!"
	case replyComeToMe:
		return fmt.Sprintf("Cam's staying put. Come join him at %s instead.", inv.ReplyPub)
	}
	return ""
}

// inviteNightEndsHour is when a night at the pub is over, in Melbourne time.
// An invite and its answer are about that night, so the visitor's card goes
// once it's over, whatever the answer was.
const inviteNightEndsHour = 5

// inviteNightEnds is 5 AM Melbourne time after the invite was sent: the end
// of the night it was for. "Later today" runs out then too.
func inviteNightEnds(sent time.Time) time.Time {
	local := sent.In(visitZone)
	end := time.Date(local.Year(), local.Month(), local.Day(), inviteNightEndsHour, 0, 0, 0, visitZone)
	if !end.After(local) {
		end = end.AddDate(0, 0, 1)
	}
	return end
}

// camIsAt says whether Cam is at the named pub right now. Once he's turned up
// where he said he was heading, his "on my way" answer has done its job: the
// page's own hero says where he is, so the visitor's card can go.
func (s *Server) camIsAt(r *http.Request, pubName string) bool {
	status, err := s.liveStatus(r)
	return err == nil && status.AtPub && status.Pub != nil && strings.EqualFold(status.Pub.Name, pubName)
}

// camHasLeft says whether Cam's "come join me at pubName" answer has stopped
// being true. It goes by what the public page shows, so it never says more
// than the page does:
//   - Home Assistant can't be reached: we can't tell, so the answer stands.
//   - The page shows him at that pub: it stands.
//   - The page shows him at another pub, or a secret pint mode is on: it's
//     over, because the card would otherwise tell this visitor where he is
//     when the page won't.
//   - The page shows him at no pub: it's over once he's been gone for the
//     leave grace the arrival alerts use (pubLeaveGrace), so a GPS blip
//     doesn't wipe it.
func (s *Server) camHasLeft(r *http.Request, pubName string) bool {
	if strings.TrimSpace(pubName) == "" {
		return true
	}
	status, err := s.liveStatus(r)
	if err != nil || status.Offline {
		return false
	}
	if status.AtPub {
		return status.Pub == nil || !strings.EqualFold(status.Pub.Name, pubName)
	}
	if override, err := s.store.GetOverrideState(); err == nil && override.Mode != "" && override.Mode != "none" {
		return true
	}
	// The background poller holds him at the pub until he's been away for
	// pubLeaveGrace.
	s.mu.Lock()
	defer s.mu.Unlock()
	return !(s.lastPubState && strings.EqualFold(s.lastPubName, pubName))
}

// inviteCardDone says whether what the visitor's card says has stopped being
// true, so the page should drop it and offer the invite button again.
//   - Waiting, or "can't make it": at the end of the night.
//   - On my way: once he's at that pub, or at the end of the night.
//   - Come join me: once he's left that pub, or at the end of the night.
func (s *Server) inviteCardDone(r *http.Request, inv storage.Invite) bool {
	if !s.now().Before(inviteNightEnds(inv.CreatedAt)) {
		return true
	}
	switch inv.Reply {
	case replyOnMyWay:
		return s.camIsAt(r, inv.PubName)
	case replyComeToMe:
		return s.camHasLeft(r, inv.ReplyPub)
	}
	return false
}

func (s *Server) handleInviteStatus(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		jsonError(w, http.StatusServiceUnavailable, "Invites are switched off right now.")
		return
	}
	inv, err := s.store.InviteByToken(r.PathValue("token"))
	if err != nil || s.now().Sub(inv.CreatedAt) > inviteRetention {
		jsonError(w, http.StatusNotFound, "That invite has expired.")
		return
	}
	// done: the card has stopped being true (see inviteCardDone), so the page
	// drops it. Nothing else is sent then, so a stale answer can't leak where
	// Cam is.
	if s.inviteCardDone(r, inv) {
		writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "status": "done", "done": true})
		return
	}
	body := map[string]interface{}{"success": true, "status": "waiting", "pub": inv.PubName,
		"notify": inv.PushEndpoint != "", "done": false}
	if inv.Replied() {
		body["status"] = "replied"
		body["reply"] = inv.Reply
		body["reply_text"] = replyText(inv)
		body["replied_at"] = pub.FormatClockTime(inv.RepliedAt)
	}
	writeJSON(w, http.StatusOK, body)
}

// handleInviteNotify saves a push subscription on one invite, when the person
// who sent it asks to be told Cam's answer. It's used once, for that answer,
// and never joins the pub alerts list.
func (s *Server) handleInviteNotify(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.pushService == nil {
		jsonError(w, http.StatusServiceUnavailable, "Notifications aren't available right now.")
		return
	}
	if !isJSON(r) {
		jsonError(w, http.StatusUnsupportedMediaType, "Send JSON.")
		return
	}
	inv, err := s.store.InviteByToken(r.PathValue("token"))
	if err != nil || s.now().Sub(inv.CreatedAt) > inviteRetention {
		jsonError(w, http.StatusNotFound, "That invite has expired.")
		return
	}
	var req inviteNotifyReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "That didn't come through properly. Try again.")
		return
	}
	if req.Endpoint == "" || req.Keys.P256DH == "" || req.Keys.Auth == "" ||
		len(req.Keys.P256DH) > 200 || len(req.Keys.Auth) > 100 || alerts.ValidatePushEndpoint(req.Endpoint) != nil {
		jsonError(w, http.StatusBadRequest, "Your browser sent a subscription we can't use.")
		return
	}
	saved, err := s.store.SetInvitePush(inv.ID, req.Endpoint, req.Keys.P256DH, req.Keys.Auth)
	if err != nil {
		log.Printf("invite %d: saving push subscription failed: %v", inv.ID, err)
		jsonError(w, http.StatusInternalServerError, "Couldn't save that. Try again in a minute.")
		return
	}
	if !saved {
		jsonError(w, http.StatusConflict, "Cam's already answered. It's on the page.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}

// ── Cam's side ──

type inviteRow struct {
	storage.Invite
	WhenText  string
	SentAt    string
	ReplyText string
	Blocked   bool
	Focused   bool
}

type invitesViewData struct {
	Invites    []inviteRow
	CurrentPub string
	Enabled    bool
	Nonce      string
}

func (s *Server) handleInvitesDashboard(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = s.loginTmpl.Execute(w, map[string]interface{}{"Error": ""})
		return
	}
	if s.store == nil {
		http.Error(w, "Storage unavailable", http.StatusServiceUnavailable)
		return
	}
	focus, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)

	list, err := s.store.RecentInvites(50)
	if err != nil {
		log.Printf("listing invites failed: %v", err)
	}
	data := invitesViewData{CurrentPub: s.publicPub(r), Enabled: s.invitesEnabled(), Nonce: middleware.Nonce(r)}
	for _, inv := range list {
		if s.now().Sub(inv.CreatedAt) > inviteRetention {
			continue
		}
		row := inviteRow{
			Invite:    inv,
			WhenText:  inviteWhen(inv.When),
			SentAt:    pub.FormatClockTime(inv.CreatedAt),
			ReplyText: replyText(inv),
			Blocked:   s.store.InviteIPBlocked(inv.IP),
			Focused:   inv.ID == focus,
		}
		// Put the invite the notification pointed at first.
		if row.Focused {
			data.Invites = append([]inviteRow{row}, data.Invites...)
		} else {
			data.Invites = append(data.Invites, row)
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.invitesTmpl.Execute(w, data); err != nil {
		log.Printf("invites template execution error: %v", err)
	}
}

// inviteForAdmin checks the request is Cam's and finds the invite it names.
func (s *Server) inviteForAdmin(w http.ResponseWriter, r *http.Request) (storage.Invite, bool) {
	if !s.isAuthenticated(r) {
		jsonError(w, http.StatusUnauthorized, "Unauthorized")
		return storage.Invite{}, false
	}
	// Only same-site scripts can send JSON here; a form on another site can't.
	if !isJSON(r) {
		jsonError(w, http.StatusUnsupportedMediaType, "Send JSON.")
		return storage.Invite{}, false
	}
	if s.store == nil {
		jsonError(w, http.StatusServiceUnavailable, "Storage unavailable")
		return storage.Invite{}, false
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	inv, err := s.store.InviteByID(id)
	if err != nil {
		jsonError(w, http.StatusNotFound, "That invite has gone (they're kept for a week).")
		return storage.Invite{}, false
	}
	return inv, true
}

func (s *Server) handleInviteReply(w http.ResponseWriter, r *http.Request) {
	inv, ok := s.inviteForAdmin(w, r)
	if !ok {
		return
	}
	var req struct {
		Reply string `json:"reply"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&req); err != nil {
		jsonError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	replyPub := ""
	if req.Reply == replyComeToMe {
		replyPub = s.publicPub(r)
	}
	text, err := s.answerInvite(inv, req.Reply, replyPub)
	switch {
	case errors.Is(err, errUnknownReply):
		jsonError(w, http.StatusBadRequest, "Unknown reply")
		return
	case errors.Is(err, errNotAtPub):
		jsonError(w, http.StatusConflict, "The site isn't showing you at a pub, so there's nowhere to send them.")
		return
	case errors.Is(err, errAlreadyAnswered):
		jsonError(w, http.StatusConflict, "You've already answered this one.")
		return
	case err != nil:
		jsonError(w, http.StatusInternalServerError, "Couldn't save the reply.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true, "reply_text": text})
}

func (s *Server) handleInviteBlock(w http.ResponseWriter, r *http.Request) {
	inv, ok := s.inviteForAdmin(w, r)
	if !ok {
		return
	}
	if inv.IP == "" {
		jsonError(w, http.StatusConflict, "No address saved for this one, so there's nothing to block.")
		return
	}
	if err := s.store.BlockInviteIP(inv.IP, s.now()); err != nil {
		log.Printf("invite %d: block failed: %v", inv.ID, err)
		jsonError(w, http.StatusInternalServerError, "Couldn't block them.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"success": true})
}
