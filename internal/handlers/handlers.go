package handlers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"whereis.cam/internal/alerts"
	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/middleware"
	"whereis.cam/internal/netutil"
	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
	"whereis.cam/web"
)

// Server handles HTTP traffic for whereis.cam.
type Server struct {
	hassClient    *homeassistant.Client
	detector      *pub.Detector
	alertsService *alerts.Service
	pushService   *alerts.PushService
	store         *storage.DB
	adminPassword string
	staticFS      fs.FS
	staticETags   map[string]string
	tmpl          *template.Template
	apiDocsTmpl   *template.Template
	dashTmpl      *template.Template
	loginTmpl     *template.Template
	mux           *http.ServeMux

	trustedProxies *netutil.TrustedProxies
	// dashboardAuth narrows when the proxy's Remote-User header is believed.
	dashboardAuth DashboardAuth
	// allowMockPreview lets anyone see ?mock=pub (local development only).
	allowMockPreview bool
	// lastForcedRefresh rate-limits ?fresh=1 so visitors can't make every
	// request go to Home Assistant.
	lastForcedRefresh time.Time

	mu           sync.Mutex
	lastPubState bool
	lastPubName  string
	// Hysteresis for alerts: a different pub must be seen for pubSwitchHold
	// before it is announced, and Cam must be seen away from any pub for
	// pubLeaveGrace before he counts as having left. This stops GPS jitter
	// between neighbouring pubs from sending an alert every poll.
	pendingPub    string
	pendingSince  time.Time
	awaySince     time.Time
	pubSwitchHold time.Duration
	pubLeaveGrace time.Duration
	// arrivalNotified is the visit Cam's phone has an arrival notification
	// for (arrival.go); zero when there's none.
	arrivalNotified pub.PendingVisit
	now             func() time.Time
	sessions        map[string]time.Time
	loginFailures   map[string]*loginFailure
	signupCounts    map[string]*loginFailure
	signupsHour     loginFailure // every signup, from anyone, this hour
	pushSubCounts   map[string]*loginFailure

	// The private lines API (lines.go).
	pubLinesToken    string
	lineAuthFailures map[string]*loginFailure
	lineWrites       loginFailure // adds and switches this hour, site-wide

	// visitDays holds, for each pub, the days Cam was recorded there.
	visitMu   sync.Mutex
	visitDays map[string]map[string]bool

	// alertsInFlight tracks email and push sends started in the background,
	// so shutdown can let them finish instead of cutting a send off halfway.
	alertsInFlight sync.WaitGroup

	// Beer invites (invite.go).
	inviteSettings InviteSettings
	inviteNotifier inviteNotifier
	eventSource    eventListener // nil means hassClient; tests swap it
	inviteKeyMu    sync.Mutex
	inviteKey      []byte
	invitesTmpl    *template.Template
	inviteMu       sync.Mutex

	// overrideSource, when set, is where the public page reads the
	// override from (override.go). Pre-release points it at production.
	overrideSource OverrideSource

	// Which build this is, and whether it runs the background work
	// (release.go).
	build   Build
	leading func() bool
}

const (
	defaultPubSwitchHold = 10 * time.Minute
	defaultPubLeaveGrace = 10 * time.Minute

	maxLoginFailures   = 5
	loginFailureWindow = 15 * time.Minute
	maxSignupsPerIP    = 5
	signupWindow       = 10 * time.Minute
	// maxSignupsPerHour caps confirm emails site-wide, so a spread of
	// addresses can't burn through the mail quota or the sender's reputation.
	maxSignupsPerHour = 60
	// Push subscriptions: one browser makes one, so a handful per address is
	// plenty, and the caps stop junk rows piling up.
	maxPushSubsPerIP = 10
	// maxPushSubsPerHour is the site-wide backstop, and the only limit while
	// every visitor shows up with the proxy's private address (see
	// visitorAddress).
	maxPushSubsPerHour = 200
	pushSubWindow      = time.Hour
	maxPushKeyLen      = 200
	maxPushAuthLen     = 100
	maxPushEndpoint    = 1024
	// forcedRefreshGap is the least time between Home Assistant fetches that
	// skip the cache (the "check again" button sends ?fresh=1).
	forcedRefreshGap   = 5 * time.Second
	sessionTTL         = 7 * 24 * time.Hour
	subscribersPerPage = 100
)

type loginFailure struct {
	count int
	first time.Time
}

// NewServer initializes templates, routes, and dependencies.
func NewServer(hassClient *homeassistant.Client, detector *pub.Detector, alertsService *alerts.Service, pushService *alerts.PushService, store *storage.DB, adminPassword string) (*Server, error) {
	staticSubFS, err := fs.Sub(web.FS, "static")
	if err != nil {
		return nil, err
	}
	etags := staticETags(staticSubFS)
	funcs := template.FuncMap{"asset": assetURLFunc(etags), "longestWord": longestWordLen}

	tmpl, err := template.New("index.html").Funcs(funcs).ParseFS(web.FS, "templates/index.html", "templates/invite.html")
	if err != nil {
		return nil, err
	}

	dashTmpl, err := template.New("dashboard.html").Funcs(funcs).ParseFS(web.FS, "templates/dashboard.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse dashboard template: %w", err)
	}

	invitesTmpl, err := parseInvitesTemplate(funcs)
	if err != nil {
		return nil, fmt.Errorf("failed to parse invites template: %w", err)
	}

	apiDocsTmpl, err := template.New("api.html").Funcs(funcs).ParseFS(web.FS, "templates/api.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse API docs template: %w", err)
	}

	loginTmpl, err := template.New("login.html").Funcs(funcs).ParseFS(web.FS, "templates/login.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse login template: %w", err)
	}

	s := &Server{
		hassClient:    hassClient,
		detector:      detector,
		alertsService: alertsService,
		pushService:   pushService,
		store:         store,
		adminPassword: adminPassword,
		staticFS:      staticSubFS,
		staticETags:   etags,
		tmpl:          tmpl,
		apiDocsTmpl:   apiDocsTmpl,
		dashTmpl:      dashTmpl,
		loginTmpl:     loginTmpl,
		invitesTmpl:   invitesTmpl,
		mux:           http.NewServeMux(),
		sessions:      make(map[string]time.Time),
		loginFailures: make(map[string]*loginFailure),
		signupCounts:  make(map[string]*loginFailure),
		pushSubCounts: make(map[string]*loginFailure),
		pubSwitchHold: defaultPubSwitchHold,
		pubLeaveGrace: defaultPubLeaveGrace,
		now:           time.Now,
	}
	s.loadVisits()
	s.ReloadPubLines()

	s.routes()
	return s, nil
}

// SetTrustedProxies configures which reverse proxies may authenticate users via
// the Remote-User header and report client IPs. By default none are trusted.
func (s *Server) SetTrustedProxies(tp *netutil.TrustedProxies) {
	s.trustedProxies = tp
}

// DashboardAuth narrows when the reverse proxy's Remote-User header counts as
// Cam being signed in, on top of the request coming from a trusted proxy.
type DashboardAuth struct {
	// Host is the dashboard's host name (from DASHBOARD_URL). When set,
	// Remote-User only counts on requests for that host, so the public
	// site's vhost can never sign anyone in even if it forwarded the header.
	Host string
	// ProxySecret, when set, must arrive in the X-Proxy-Auth header. nginx
	// adds it on the dashboard vhost only. Without it, anything that can
	// reach the app from a trusted address (another container calling
	// host.docker.internal, say) could claim to be Cam.
	ProxySecret string
}

// SetDashboardAuth configures the checks on Remote-User sign-ins.
func (s *Server) SetDashboardAuth(a DashboardAuth) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a.Host = strings.ToLower(strings.TrimSuffix(a.Host, "."))
	s.dashboardAuth = a
}

// SetAllowMockPreview lets anyone render ?mock=pub. Leave it off in
// production: the preview is a convincing "Cam is at the pub" page on the
// real domain. Signed-in requests can always preview.
func (s *Server) SetAllowMockPreview(allow bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.allowMockPreview = allow
}

// Handler returns the HTTP handler for the server.
func (s *Server) Handler() http.Handler {
	h := hideFromSearch(s.mux)
	if s.build.Prerelease {
		return prereleaseGuard(h)
	}
	return h
}

func (s *Server) routes() {
	// Static assets from embedded FS
	fsServer := http.FileServer(http.FS(s.staticFS))
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", staticCacheControl(r.URL.Path, r.URL.Query().Get("v"), s.staticETags))
		if tag, ok := s.staticETags[r.URL.Path]; ok {
			w.Header().Set("ETag", tag)
		}
		fsServer.ServeHTTP(w, r)
	})))

	// Service Worker & PWA Manifest from root
	s.mux.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Service-Worker-Allowed", "/")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		data, err := fs.ReadFile(web.FS, "static/sw.js")
		if err != nil {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	})

	s.mux.HandleFunc("GET /manifest.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/manifest+json")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		data, err := fs.ReadFile(web.FS, "static/manifest.json")
		if err != nil {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	})

	// Favicon shortcut
	s.mux.HandleFunc("GET /favicon.svg", func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/static/favicon.svg"
		http.Redirect(w, r, "/static/favicon.svg", http.StatusMovedPermanently)
	})
	s.mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/static/favicon.svg"
		http.Redirect(w, r, "/static/favicon.svg", http.StatusMovedPermanently)
	})

	// Main web page
	s.mux.HandleFunc("GET /{$}", s.handleIndex)

	// JSON API
	s.mux.HandleFunc("GET /api/status", s.handleStatusAPI)
	s.mux.HandleFunc("GET /api", s.handleAPIDocs)
	s.mux.HandleFunc("GET /api/{$}", s.handleAPIDocs)

	// Email Alerts API
	s.mux.HandleFunc("POST /api/alerts/subscribe", s.handleSubscribeAPI)
	s.mux.HandleFunc("GET /unsubscribe", s.handleUnsubscribePage)
	s.mux.HandleFunc("POST /unsubscribe", s.handleUnsubscribe)
	s.mux.HandleFunc("GET /confirm", s.handleConfirmPage)
	s.mux.HandleFunc("POST /confirm", s.handleConfirm)

	// Web Push API
	s.mux.HandleFunc("GET /api/push/vapid-public-key", s.handlePushVapidKey)
	s.mux.HandleFunc("POST /api/push/subscribe", s.handlePushSubscribe)
	s.mux.HandleFunc("POST /api/push/unsubscribe", s.handlePushUnsubscribe)

	// Cam's Dashboard & Admin API
	s.mux.HandleFunc("GET /dashboard", s.handleDashboard)
	s.mux.HandleFunc("POST /dashboard/login", s.handleDashboardLogin)
	s.mux.HandleFunc("POST /dashboard/logout", s.handleDashboardLogout)
	s.mux.HandleFunc("POST /api/admin/override", s.handleAdminOverride)
	s.mux.HandleFunc("POST /api/admin/send-now", s.handleAdminSendNow)
	s.mux.HandleFunc("POST /api/admin/test-alert", s.handleAdminTestAlert)
	s.mux.HandleFunc("POST /api/admin/test-push", s.handleAdminTestPush)
	s.mux.HandleFunc("POST /api/admin/subscribers/unsubscribe", s.handleAdminDeactivateSub)

	// Health check
	s.routesPubLines()

	s.mux.HandleFunc("GET /health", s.handleHealth)

	// Beer invites
	s.inviteRoutes()
}

// immutableCache lets browsers and Cloudflare keep a file for a year without
// asking again. Only safe for URLs that change whenever the file does.
const immutableCache = "public, max-age=31536000, immutable"

// staticCacheControl picks the caching policy for a static file.
//
//   - A URL carrying ?v=<hash> that matches the file's current content hash
//     (as written by the asset template func) never changes, so it is cached
//     for a year. A stale or unknown v falls back to revalidating.
//   - Fonts are referenced from CSS and preload tags by fixed URL, and the
//     files never change in practice: cache them for a year too. To change a
//     font, give the file a new name.
//   - Everything else revalidates on every use (cheap 304s via the ETag).
func staticCacheControl(path, version string, etags map[string]string) string {
	if version != "" {
		if tag, ok := etags[path]; ok && version == strings.Trim(tag, `"`) {
			return immutableCache
		}
		return "no-cache"
	}
	if strings.HasPrefix(path, "fonts/") {
		return immutableCache
	}
	return "no-cache"
}

// assetURLFunc returns the "asset" template func: asset "style.css" gives
// "/static/style.css?v=<content hash>", so a deploy that changes the file
// changes its URL and returning visitors never get a stale copy.
func assetURLFunc(etags map[string]string) func(string) string {
	return func(name string) string {
		u := "/static/" + name
		if tag, ok := etags[name]; ok {
			u += "?v=" + strings.Trim(tag, `"`)
		}
		return u
	}
}

// longestWordLen counts the letters in the longest word of s. The page uses
// it to size a pub's name so its longest word fits on one line on a phone.
func longestWordLen(s string) int {
	longest := 0
	for _, w := range strings.Fields(s) {
		if n := utf8.RuneCountInString(w); n > longest {
			longest = n
		}
	}
	return longest
}

// staticETags hashes every embedded static file so responses can be revalidated.
func staticETags(fsys fs.FS) map[string]string {
	etags := make(map[string]string)
	_ = fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, path)
		if err != nil {
			return nil
		}
		sum := sha256.Sum256(data)
		etags[path] = `"` + hex.EncodeToString(sum[:8]) + `"`
		return nil
	})
	return etags
}

// mockAllowed says whether this request may see the ?mock=pub preview.
func (s *Server) mockAllowed(r *http.Request) bool {
	s.mu.Lock()
	allow := s.allowMockPreview
	s.mu.Unlock()
	return allow || s.isAuthenticated(r)
}

// takeForcedRefresh reports whether this request may skip the Home Assistant
// cache. At most one does per forcedRefreshGap; the rest get the cached
// state, which is at most a few seconds old anyway.
func (s *Server) takeForcedRefresh() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !s.lastForcedRefresh.IsZero() && now.Sub(s.lastForcedRefresh) < forcedRefreshGap {
		return false
	}
	s.lastForcedRefresh = now
	return true
}

func (s *Server) getStatus(r *http.Request) (pub.Status, error) {
	if r.URL.Query().Get("mock") == "pub" && s.mockAllowed(r) {
		status := pub.Status{
			AtPub:    true,
			Headline: "Cam is at the pub!",
			Subtext:  "Pints are flowing at The Grandview. Come pull up a stool!",
			Pub: &pub.Pub{
				Name:      "The Grandview",
				EntityID:  "zone.the_grandview",
				Latitude:  -37.766332,
				Longitude: 144.948903,
				Address:   "47 Pearson St, Brunswick West",
				Duration:  "42 mins",
				ArrivedAt: "6:42 PM AEDT",
			},
			Directions: pub.BuildDirections("The Grandview", -37.766332, 144.948903),
			TrackedPubs: []pub.PubSummary{
				{Name: "CoConspirators", Address: "377 Victoria St, Brunswick", Latitude: -37.766072, Longitude: 144.956689, MapURL: "https://www.google.com/maps/search/?api=1&query=-37.766072,144.956689"},
				{Name: "Foreigner", Address: "102-104 Victoria St, Brunswick", Latitude: -37.764280, Longitude: 144.954560, MapURL: "https://www.google.com/maps/search/?api=1&query=-37.764280,144.954560"},
				{Name: "The Grandview", Address: "47 Pearson St, Brunswick West", Latitude: -37.766332, Longitude: 144.948903, MapURL: "https://www.google.com/maps/search/?api=1&query=-37.766332,144.948903"},
				{Name: "The Union", Address: "109 Union St, Brunswick", Latitude: -37.773434, Longitude: 144.953131, MapURL: "https://www.google.com/maps/search/?api=1&query=-37.773434,144.953131"},
				{Name: "The Vic", Address: "380 Victoria St, Brunswick", Latitude: -37.766832, Longitude: 144.958952, MapURL: "https://www.google.com/maps/search/?api=1&query=-37.766832,144.958952"},
			},
			CheckedAt: time.Now(),
		}
		return status, nil
	}

	forceRefresh := (r.URL.Query().Get("fresh") == "1" || r.URL.Query().Get("force") == "true") && s.takeForcedRefresh()
	states, err := s.hassClient.FetchAllStates(r.Context(), forceRefresh)
	var trackedPubs []pub.PubSummary
	if err == nil && s.detector != nil {
		normalStatus := s.detector.Detect(states)
		trackedPubs = normalStatus.TrackedPubs
	}

	// Check manual override or secret pint mode
	{
		override, oErr := s.overrideState()
		if oErr == nil && override.Mode != "" && override.Mode != "none" {
			now := time.Now()
			switch override.Mode {
			case "secret_pint_stealth":
				// Stealth has to look exactly like an ordinary evening off:
				// the same "can't see Cam" page when Home Assistant is down,
				// and a line from the same pool the page normally picks from.
				// A line of its own would give the secret pint away.
				if err != nil {
					return pub.Status{}, err
				}
				subtext := "Cam's not at a pub. Weird."
				if s.detector != nil {
					subtext = s.detector.OffDutyLine(trackedPubs)
				}
				return pub.Status{
					AtPub:       false,
					Headline:    "Cam's not at a pub. Weird.",
					Subtext:     subtext,
					TrackedPubs: trackedPubs,
					CheckedAt:   now,
				}, nil
			case "secret_pint_cheeky":
				return pub.Status{
					AtPub:       false,
					Headline:    "Cam's having a secret pint! 🤫",
					Subtext:     "He's definitely at a pub, but he's sworn us to secrecy. No coordinates for you today, mate. Pull up a stool... if you can find him!",
					TrackedPubs: trackedPubs,
					CheckedAt:   now,
				}, nil
			case "manual_pub":
				arrivedAt := override.ArrivedAt
				if arrivedAt == "" {
					arrivedAt = pub.FormatClockTime(now)
				}
				addr := override.PubAddress
				if addr == "" {
					addr = pub.ResolvePubAddress(override.PubName)
				}
				var lat, lon float64
				directions := pub.BuildDirectionsByAddress(override.PubName, addr)
				if known, ok := findTrackedPub(trackedPubs, override.PubName); ok && known.Latitude != 0 && known.Longitude != 0 {
					lat, lon = known.Latitude, known.Longitude
					directions = pub.BuildDirections(override.PubName, lat, lon)
				}
				return pub.Status{
					AtPub: true,
					Pub: &pub.Pub{
						Name:      override.PubName,
						Address:   addr,
						Latitude:  lat,
						Longitude: lon,
						ArrivedAt: arrivedAt,
						Duration:  "visiting now",
					},
					Headline:    "Cam is at the pub!",
					Subtext:     fmt.Sprintf("Pints are pouring at %s. Pull up a stool and join him!", override.PubName),
					Directions:  directions,
					TrackedPubs: trackedPubs,
					CheckedAt:   now,
				}, nil
			}
		}
	}

	if err != nil {
		return pub.Status{}, err
	}
	return s.detector.Detect(states), nil
}

// findTrackedPub looks up a known pub zone by name, case-insensitively.
func findTrackedPub(pubs []pub.PubSummary, name string) (pub.PubSummary, bool) {
	name = strings.TrimSpace(name)
	for _, p := range pubs {
		if strings.EqualFold(strings.TrimSpace(p.Name), name) {
			return p, true
		}
	}
	return pub.PubSummary{}, false
}

// resyncPubState aligns the alert transition state with what the detector
// currently sees, so ending an override doesn't re-announce an ongoing visit.
func (s *Server) resyncPubState(ctx context.Context) {
	if s.hassClient == nil || s.detector == nil {
		return
	}
	states, err := s.hassClient.FetchAllStates(ctx, false)
	if err != nil {
		log.Printf("could not re-sync pub state after override change: %v", err)
		return
	}
	status := s.detector.Detect(states)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingPub = ""
	s.awaySince = time.Time{}
	if status.AtPub && status.Pub != nil {
		s.lastPubState = true
		s.lastPubName = status.Pub.Name
	} else {
		s.lastPubState = false
		s.lastPubName = ""
	}
}

func (s *Server) checkPubTransition(status pub.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Suppress alerts if override is active
	if s.store != nil {
		override, err := s.store.GetOverrideState()
		if err == nil && override.Mode != "" && override.Mode != "none" {
			return
		}
	}

	now := s.now()

	if status.AtPub && status.Pub != nil {
		s.awaySince = time.Time{}
		name := status.Pub.Name

		switch {
		case s.lastPubState && s.lastPubName == name:
			// Still at the same pub.
			s.pendingPub = ""
			return
		case s.lastPubState:
			// Looks like a different pub. Only believe it once it has held
			// steady for pubSwitchHold, so flapping between neighbours is ignored.
			if s.pendingPub != name {
				s.pendingPub = name
				s.pendingSince = now
				return
			}
			if now.Sub(s.pendingSince) < s.pubSwitchHold {
				return
			}
		}

		// New arrival at a pub, or a confirmed move to a different one.
		s.announceLocked(status, now)
		return
	}

	s.pendingPub = ""
	if !s.lastPubState {
		return
	}
	// A brief drop-out (zone flip resetting dwell, a bad GPS fix) shouldn't
	// count as leaving, or the next poll re-announces the same visit.
	if s.awaySince.IsZero() {
		s.awaySince = now
		return
	}
	if now.Sub(s.awaySince) >= s.pubLeaveGrace {
		s.lastPubState = false
		s.lastPubName = ""
		s.awaySince = time.Time{}
	}
}

// announceLocked records Cam's arrival at status.Pub and sends the email and
// push alerts. s.mu must be held.
func (s *Server) announceLocked(status pub.Status, now time.Time) {
	name := status.Pub.Name
	s.pendingPub = ""
	s.awaySince = time.Time{}
	s.lastPubState = true
	s.lastPubName = name
	s.recordVisit(name, now)
	mapURL := ""
	if status.Directions != nil {
		mapURL = status.Directions.GoogleMaps
	}

	arrivedAt := status.Pub.ArrivedAt
	if arrivedAt == "" {
		arrivedAt = pub.FormatClockTime(now)
	}

	// 1. Dispatch Email Alerts
	if s.alertsService != nil {
		s.goAlert(func() { s.alertsService.SendPubAlert(name, arrivedAt, mapURL) })
	}

	// 2. Dispatch Web Push Alerts (Debounced with 3-hour cooldown)
	if s.pushService != nil {
		s.goAlert(func() { s.pushService.BroadcastPubAlert(name, arrivedAt, "https://whereis.cam") })
	}
}

// goAlert runs an alert send in the background and tracks it, so
// WaitForAlerts can hold shutdown until it's done.
func (s *Server) goAlert(send func()) {
	s.alertsInFlight.Add(1)
	go func() {
		defer s.alertsInFlight.Done()
		send()
	}()
}

// WaitForAlerts blocks until every alert send started so far has finished,
// or ctx ends. It reports whether all of them finished.
//
// The cooldown is recorded when a send starts, so a send that's killed
// halfway (by a redeploy, say) is never retried: subscribers it hadn't
// reached yet would simply miss that alert.
func (s *Server) WaitForAlerts(ctx context.Context) bool {
	done := make(chan struct{})
	go func() {
		s.alertsInFlight.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

// StartBackgroundPoller periodically checks status to trigger email & push alerts autonomously.
func (s *Server) StartBackgroundPoller(ctx context.Context, interval time.Duration) {
	go s.RunBackgroundPoller(ctx, interval)
}

// RunBackgroundPoller is StartBackgroundPoller without the goroutine: it
// returns once ctx has ended and no check is half done, so the copy taking
// over the background work never overlaps with this one.
func (s *Server) RunBackgroundPoller(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			states, err := s.hassClient.FetchAllStates(ctx, false)
			if err != nil || ctx.Err() != nil {
				continue
			}
			status := s.detector.Detect(states)
			s.checkPubTransition(status)
			s.checkArrivalNotification(states)
		}
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	status, err := s.getStatus(r)
	if err != nil {
		log.Printf("error getting status: %v", err)
		// Don't claim he's not at a pub when we simply can't tell: a visitor
		// might skip the trip on the strength of it.
		status = pub.Status{
			AtPub:     false,
			Offline:   true,
			Headline:  "Can't see Cam right now.",
			Subtext:   "His tracker isn't answering, so he could be anywhere. Check back in a minute.",
			CheckedAt: time.Now(),
		}
	}

	status.TrackedPubs = s.orderByVisits(status.TrackedPubs)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// The invite part of the page is per visitor (their shouts left), so no
	// shared cache may keep it.
	w.Header().Set("Cache-Control", "private, no-cache")
	view := indexView{Status: status, Invite: s.inviteViewFor(r, status), Build: s.build, Nonce: middleware.Nonce(r)}
	if err := s.tmpl.Execute(w, view); err != nil {
		log.Printf("template execution error: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

// handleAPIDocs serves the public API documentation that the footer's
// "JSON API" link opens.
func (s *Server) handleAPIDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	if err := s.apiDocsTmpl.Execute(w, struct{ Build Build }{s.build}); err != nil {
		log.Printf("API docs template error: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

func (s *Server) handleStatusAPI(w http.ResponseWriter, r *http.Request) {
	status, err := s.getStatus(r)
	if err != nil {
		// The reason stays in the log: it can name internal hosts.
		log.Printf("API status error: %v", err)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": "pub beacon temporarily unavailable",
		})
		return
	}

	status.TrackedPubs = s.orderByVisits(status.TrackedPubs)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	// Public, read-only and sent without cookies' help, so any site may read it.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if err := json.NewEncoder(w).Encode(status); err != nil {
		log.Printf("JSON encode error: %v", err)
	}
}

type subscribeReq struct {
	Email string `json:"email"`
}

func (s *Server) handleSubscribeAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if s.alertsService == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Alerts service is not configured.",
		})
		return
	}

	var req subscribeReq
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType == "application/json" {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "Invalid JSON payload.",
			})
			return
		}
	} else {
		req.Email = r.FormValue("email")
	}

	if !s.allowSignup(s.trustedProxies.ClientIP(r)) {
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Too many signups from here. Try again in a few minutes.",
		})
		return
	}

	if _, err := s.alertsService.RequestSignup(req.Email); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   err.Error(),
		})
		return
	}

	// Same answer whether the address is new, pending or already on the
	// list, so the form can't be used to find out who's subscribed.
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Check your inbox. Click the link in the email to start getting alerts.",
	})
}

// allowSignup caps signups per IP and across the whole site, so the form
// can't be used to send confirm emails to a long list of addresses.
func (s *Server) allowSignup(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Sub(s.signupsHour.first) > time.Hour {
		s.signupsHour = loginFailure{first: now}
	}
	if s.signupsHour.count >= maxSignupsPerHour {
		return false
	}
	if visitor, ok := visitorAddress(ip); ok && !allowFromIP(s.signupCounts, visitor, now, signupWindow, maxSignupsPerIP) {
		return false
	}
	s.signupsHour.count++
	return true
}

// allowFromIP counts one more request from ip in a fixed window and reports
// whether it is within max. The caller holds s.mu.
// visitorAddress returns ip when it can tell visitors apart. A private or
// loopback address means the proxy in front didn't pass the visitor's own
// address through, so everyone would share it and a per-address limit would
// become a site-wide one.
func visitorAddress(ip string) (string, bool) {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.IsPrivate() || parsed.IsLoopback() || parsed.IsLinkLocalUnicast() {
		return "", false
	}
	return ip, true
}

func allowFromIP(counts map[string]*loginFailure, ip string, now time.Time, window time.Duration, max int) bool {
	for k, c := range counts {
		if now.Sub(c.first) > window {
			delete(counts, k)
		}
	}
	c, ok := counts[ip]
	if !ok {
		c = &loginFailure{first: now}
		counts[ip] = c
	}
	if c.count >= max {
		return false
	}
	c.count++
	return true
}

// handleConfirmPage shows a button rather than confirming on a plain GET, for
// the same reason as unsubscribe: mail scanners open every link in an email,
// and a GET that confirmed would let them sign up any address they scan.
func (s *Server) handleConfirmPage(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	var sub storage.Subscriber
	found := false
	if s.alertsService != nil && token != "" {
		sub, found = s.alertsService.PendingSignup(token)
	}
	if !found {
		renderAlertsPage(w, http.StatusNotFound, "Confirm", "That link has expired or was already used.", "If you're already getting alerts, you're all set. If not, sign up again on the home page.", "")
		return
	}
	form := fmt.Sprintf(`<form method="post" action="/confirm">
        <input type="hidden" name="token" value="%s">
        <button type="submit" class="btn-subscribe unsub-btn">YES, SEND ME ALERTS</button>
      </form>`, html.EscapeString(token))
	renderAlertsPage(w, http.StatusOK, "Confirm", "Start Cam's pub alerts?", fmt.Sprintf("Press the button and %s will get an email whenever Cam turns up at a pub.", sub.Email), form)
}

// handleConfirm activates the signup that a confirm link belongs to.
func (s *Server) handleConfirm(w http.ResponseWriter, r *http.Request) {
	token := r.FormValue("token")
	if s.alertsService == nil || token == "" {
		renderAlertsPage(w, http.StatusBadRequest, "Confirm", "That link has expired or was already used.", "If you're already getting alerts, you're all set. If not, sign up again on the home page.", "")
		return
	}
	if _, ok := s.alertsService.ConfirmSignup(token); !ok {
		renderAlertsPage(w, http.StatusNotFound, "Confirm", "That link has expired or was already used.", "If you're already getting alerts, you're all set. If not, sign up again on the home page.", "")
		return
	}
	renderAlertsPage(w, http.StatusOK, "Confirm", "You're on the list!", "We'll email you the second Cam sits down for a pint. Every alert has an unsubscribe link.", "")
}

// handleUnsubscribePage shows a confirm button rather than unsubscribing on a
// plain GET. Mail security scanners and link previews open every link in an
// email, and with a GET that unsubscribed, they could quietly take a person
// off the list without them ever clicking.
func (s *Server) handleUnsubscribePage(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	var sub storage.Subscriber
	found := false
	if s.alertsService != nil && token != "" {
		sub, found = s.alertsService.SubscriberByToken(token)
	}

	switch {
	case !found:
		renderUnsubscribePage(w, http.StatusNotFound, "We couldn't find that subscription.", "The link may be incomplete. You can sign up again on the home page any time.", "")
	case !sub.Active:
		renderUnsubscribePage(w, http.StatusOK, "You're already unsubscribed.", "You won't get any more pub alerts. You can resubscribe any time.", "")
	default:
		form := fmt.Sprintf(`<form method="post" action="/unsubscribe">
        <input type="hidden" name="token" value="%s">
        <button type="submit" class="btn-subscribe unsub-btn">YES, UNSUBSCRIBE</button>
      </form>`, html.EscapeString(sub.Token))
		renderUnsubscribePage(w, http.StatusOK, "Stop Cam's pub alerts?", fmt.Sprintf("Press the button and %s won't get any more emails.", sub.Email), form)
	}
}

// handleUnsubscribe does the unsubscribe. It serves the confirm button and
// mail apps' one-click unsubscribe (RFC 8058), which POSTs to the same URL
// with the token in the query string.
func (s *Server) handleUnsubscribe(w http.ResponseWriter, r *http.Request) {
	token := r.FormValue("token")
	if s.alertsService == nil || token == "" {
		renderUnsubscribePage(w, http.StatusBadRequest, "We couldn't find that subscription.", "The link may be incomplete. You can sign up again on the home page any time.", "")
		return
	}

	if !s.alertsService.Unsubscribe(token) {
		if sub, ok := s.alertsService.SubscriberByToken(token); ok && !sub.Active {
			renderUnsubscribePage(w, http.StatusOK, "You're already unsubscribed.", "You won't get any more pub alerts. You can resubscribe any time.", "")
			return
		}
		renderUnsubscribePage(w, http.StatusNotFound, "We couldn't find that subscription.", "The link may be incomplete. You can sign up again on the home page any time.", "")
		return
	}
	renderUnsubscribePage(w, http.StatusOK, "You've been unsubscribed from Cam's pub alerts.", "No hard feelings. You can resubscribe any time if you change your mind.", "")
}

func renderUnsubscribePage(w http.ResponseWriter, status int, headline, subtext, extra string) {
	renderAlertsPage(w, status, "Unsubscribe", headline, subtext, extra)
}

func renderAlertsPage(w http.ResponseWriter, status int, title, headline, subtext, extra string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	page := fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <meta name="robots" content="noindex, nofollow, noarchive">
  <title>%s - whereis.cam</title>
  <link rel="stylesheet" href="/static/style.css">
  <style>
    body { display: flex; align-items: center; justify-content: center; min-height: 100vh; padding: 20px; box-sizing: border-box; }
    .unsub-box { max-width: 440px; margin: 0 auto; }
    .unsub-link { display: inline-block; margin-top: 20px; font-weight: bold; color: var(--burnt-orange); text-decoration: underline; }
    .unsub-btn { margin-top: 16px; cursor: pointer; }
  </style>
</head>
<body>
  <div class="saloon-container unsub-box">
    <div class="card">
      <div class="saloon-crest">
        <div class="crest-ornament top-ornament" aria-hidden="true"></div>
        <div class="crest-title-group">
          <span class="crest-star">&starf;</span>
          <span class="crest-title">whereis.cam</span>
          <span class="crest-star">&starf;</span>
        </div>
        <div class="crest-ornament bottom-ornament" aria-hidden="true"></div>
      </div>
      <div class="status-intro" style="margin-top: 15px;">PUB RADAR ALERTS</div>
      <h1 class="pub-hero-name" style="font-size: 1.8rem; margin: 10px 0;">%s</h1>
      <p class="pub-subtext">%s</p>
      %s
      <a href="/" class="unsub-link">&larr; Back to whereis.cam</a>
    </div>
  </div>
</body>
</html>`, html.EscapeString(title), html.EscapeString(headline), html.EscapeString(subtext), extra)
	_, _ = w.Write([]byte(page))
}

func (s *Server) handlePushVapidKey(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	pubKey := ""
	if s.pushService != nil {
		pubKey = s.pushService.VAPIDPublicKey()
	}
	_ = json.NewEncoder(w).Encode(map[string]string{
		"public_key": pubKey,
	})
}

type pushSubPayload struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256DH string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

func (s *Server) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if s.pushService == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Push notifications not configured",
		})
		return
	}

	var payload pushSubPayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&payload); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Invalid push subscription JSON",
		})
		return
	}
	if payload.Endpoint == "" || payload.Keys.P256DH == "" || payload.Keys.Auth == "" ||
		len(payload.Endpoint) > maxPushEndpoint || len(payload.Keys.P256DH) > maxPushKeyLen || len(payload.Keys.Auth) > maxPushAuthLen {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Your browser sent a subscription we can't use.",
		})
		return
	}

	s.mu.Lock()
	allowed := allowFromIP(s.pushSubCounts, "*", s.now(), pushSubWindow, maxPushSubsPerHour)
	if ip, ok := visitorAddress(s.trustedProxies.ClientIP(r)); ok && allowed {
		allowed = allowFromIP(s.pushSubCounts, ip, s.now(), pushSubWindow, maxPushSubsPerIP)
	}
	s.mu.Unlock()
	if !allowed {
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   "Too many subscriptions from here. Try again later.",
		})
		return
	}

	if err := s.pushService.Subscribe(payload.Endpoint, payload.Keys.P256DH, payload.Keys.Auth); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"success": false,
			"error":   err.Error(),
		})
		return
	}

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"message": "Push notifications enabled on this device!",
	})
}

type pushUnsubPayload struct {
	Endpoint string `json:"endpoint"`
}

func (s *Server) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if s.pushService == nil {
		w.WriteHeader(http.StatusOK)
		return
	}

	var payload pushUnsubPayload
	_ = json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&payload)
	_ = s.pushService.Unsubscribe(payload.Endpoint)

	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

// ── Cam's Dashboard & Admin Control Handlers ──

type dashboardViewData struct {
	HitStats               storage.HitStats
	Override               storage.OverrideState
	Subscribers            []storage.Subscriber
	ActiveSubscribersCount int
	TotalSubscribersCount  int
	SubscribersPage        int
	SubscribersPrevPage    int // 0 when on the first page
	SubscribersNextPage    int // 0 when on the last page
	PushSubscribersCount   int
	TrackedPubs            []pub.PubSummary
	PersonEntity           string
	RawPersonState         string
	// PendingVisit is set while Cam is in a pub zone the walk-by filter
	// hasn't confirmed yet, so the dashboard can offer to send alerts now.
	PendingVisit *pendingVisitView
	DwellMinutes int
	Nonce        string
}

func (s *Server) isAuthenticated(r *http.Request) bool {
	if s.proxyAuthenticated(r) {
		return true
	}

	cookie, err := r.Cookie("cam_session")
	if err != nil || cookie.Value == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	expiry, ok := s.sessions[cookie.Value]
	if !ok || time.Now().After(expiry) {
		return false
	}
	return true
}

// proxyAuthenticated reports whether Authelia, through nginx, vouches for the
// request. Remote-User is only believable when the request came from a
// trusted proxy (anyone else could just send it), for the dashboard's host
// when one is configured, and with the proxy's shared secret when one is set.
func (s *Server) proxyAuthenticated(r *http.Request) bool {
	if r.Header.Get("Remote-User") == "" || !s.trustedProxies.Trusts(r) {
		return false
	}
	s.mu.Lock()
	auth := s.dashboardAuth
	s.mu.Unlock()
	if auth.Host != "" && requestHost(r) != auth.Host {
		return false
	}
	if auth.ProxySecret != "" &&
		subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Proxy-Auth")), []byte(auth.ProxySecret)) != 1 {
		return false
	}
	return true
}

// requestHost is the request's host name, lower case, without port or a
// trailing dot.
func requestHost(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// requestIsHTTPS says whether the visitor's connection is HTTPS: directly, or
// as reported by a trusted proxy.
func (s *Server) requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return s.trustedProxies.Trusts(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// requireAdminJSON checks an admin API request is Cam's and is JSON. Browsers
// only send a JSON body from another page after a CORS preflight, which this
// app never grants, so requiring it closes off cross-site form posts.
func (s *Server) requireAdminJSON(w http.ResponseWriter, r *http.Request) bool {
	if !s.isAuthenticated(r) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Unauthorized"})
		return false
	}
	if !isJSON(r) {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Send JSON."})
		return false
	}
	return true
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if !s.isAuthenticated(r) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = s.loginTmpl.Execute(w, map[string]interface{}{"Error": ""})
		return
	}

	var hitStats storage.HitStats
	var override storage.OverrideState
	var subs []storage.Subscriber
	activeSubsCount := 0
	totalSubsCount := 0
	pushSubsCount := 0

	page, _ := strconv.Atoi(r.URL.Query().Get("subs_page"))
	if page < 1 {
		page = 1
	}

	if s.store != nil {
		hitStats, _ = s.store.GetHitStats()
		override, _ = s.store.GetOverrideState()
		totalSubsCount, _ = s.store.CountSubscribers()
		subs, _ = s.store.AllSubscribers(subscribersPerPage, (page-1)*subscribersPerPage)
		activeList, _ := s.store.ActiveSubscribers()
		activeSubsCount = len(activeList)
		pushList, _ := s.store.ActivePushSubscriptions()
		pushSubsCount = len(pushList)
	}

	rawState := "unknown"
	var trackedPubs []pub.PubSummary
	personEntity := "person.cam"
	var pendingView *pendingVisitView
	dwellMinutes := 5
	if s.detector != nil {
		dwellMinutes = int(s.detector.MinDwellTime().Minutes())
		personEntity = s.detector.PersonEntity()
	}

	if s.hassClient != nil {
		states, err := s.hassClient.FetchAllStates(r.Context(), false)
		if err == nil && s.detector != nil {
			detStatus := s.detector.Detect(states)
			trackedPubs = detStatus.TrackedPubs
			if v, ok := s.detector.PendingVisit(states); ok {
				pendingView = newPendingVisitView(v, s.now())
			}
			for _, st := range states {
				if strings.EqualFold(st.EntityID, personEntity) {
					rawState = st.State
					break
				}
			}
		}
	}

	data := dashboardViewData{
		HitStats:               hitStats,
		Override:               override,
		Subscribers:            subs,
		ActiveSubscribersCount: activeSubsCount,
		TotalSubscribersCount:  totalSubsCount,
		SubscribersPage:        page,
		SubscribersPrevPage:    page - 1,
		SubscribersNextPage:    nextPage(page, totalSubsCount),
		PushSubscribersCount:   pushSubsCount,
		TrackedPubs:            trackedPubs,
		PersonEntity:           personEntity,
		RawPersonState:         rawState,
		PendingVisit:           pendingView,
		DwellMinutes:           dwellMinutes,
		Nonce:                  middleware.Nonce(r),
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.dashTmpl.Execute(w, data); err != nil {
		log.Printf("dashboard template execution error: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
	}
}

func nextPage(page, total int) int {
	if page*subscribersPerPage < total {
		return page + 1
	}
	return 0
}

// loginLocked reports whether ip has used up its failed login attempts.
func (s *Server) loginLocked(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.loginFailures[ip]
	if !ok {
		return false
	}
	if time.Since(f.first) > loginFailureWindow {
		delete(s.loginFailures, ip)
		return false
	}
	return f.count >= maxLoginFailures
}

func (s *Server) recordLoginFailure(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for k, f := range s.loginFailures {
		if now.Sub(f.first) > loginFailureWindow {
			delete(s.loginFailures, k)
		}
	}
	f, ok := s.loginFailures[ip]
	if !ok {
		f = &loginFailure{first: now}
		s.loginFailures[ip] = f
	}
	f.count++
}

func (s *Server) renderLoginError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = s.loginTmpl.Execute(w, map[string]interface{}{"Error": msg})
}

func (s *Server) handleDashboardLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
		return
	}

	if s.adminPassword == "" {
		s.renderLoginError(w, http.StatusForbidden, "Password login is disabled (ADMIN_PASSWORD not set)")
		return
	}

	ip := s.trustedProxies.ClientIP(r)
	if s.loginLocked(ip) {
		s.renderLoginError(w, http.StatusTooManyRequests, "Too many attempts. Try again in a few minutes.")
		return
	}

	pass := r.FormValue("password")
	if subtle.ConstantTimeCompare([]byte(pass), []byte(s.adminPassword)) != 1 {
		s.recordLoginFailure(ip)
		s.renderLoginError(w, http.StatusUnauthorized, "Incorrect saloon passcode")
		return
	}

	s.mu.Lock()
	delete(s.loginFailures, ip)
	s.mu.Unlock()

	tokenBytes := make([]byte, 16)
	_, _ = rand.Read(tokenBytes)
	token := hex.EncodeToString(tokenBytes)

	s.mu.Lock()
	now := time.Now()
	for t, expiry := range s.sessions {
		if now.After(expiry) {
			delete(s.sessions, t)
		}
	}
	s.sessions[token] = now.Add(sessionTTL)
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     "cam_session",
		Value:    token,
		Path:     "/",
		MaxAge:   int(sessionTTL / time.Second),
		HttpOnly: true,
		Secure:   s.requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})

	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}

func (s *Server) handleDashboardLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie("cam_session"); err == nil {
		s.mu.Lock()
		delete(s.sessions, cookie.Value)
		s.mu.Unlock()
	}

	http.SetCookie(w, &http.Cookie{
		Name:     "cam_session",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   s.requestIsHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})

	http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
}

type adminOverrideReq struct {
	Mode       string `json:"mode"`
	PubName    string `json:"pub_name"`
	PubAddress string `json:"pub_address"`
	ArrivedAt  string `json:"arrived_at"`
	Notify     bool   `json:"notify"`
}

func (s *Server) handleAdminOverride(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !s.requireAdminJSON(w, r) {
		return
	}

	var req adminOverrideReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Invalid request body"})
		return
	}

	if s.store == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Storage unavailable"})
		return
	}

	if req.Mode == "clear" || req.Mode == "none" {
		if err := s.resumeAutoRadar(r.Context()); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": "Override cleared"})
		return
	}

	if req.Mode == "secret_pint_stealth" || req.Mode == "secret_pint_cheeky" {
		if err := s.setSecretPint(req.Mode); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
			return
		}

		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": "Secret pint mode activated"})
		return
	}

	if req.Mode == "manual_pub" {
		if req.PubName == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Pub name is required"})
			return
		}
		// Typed times ("4:35pm", "18:30") are tidied into the same "4:35 PM AEDT"
		// form the radar uses, so alerts and the site read the same either way.
		arrivedAt := pub.NormalizeClockText(req.ArrivedAt, time.Now())
		if arrivedAt == "" {
			arrivedAt = pub.FormatClockTime(time.Now())
		}
		addr := req.PubAddress
		if addr == "" {
			addr = pub.ResolvePubAddress(req.PubName)
		}

		manual := storage.OverrideState{
			Mode:       "manual_pub",
			PubName:    req.PubName,
			PubAddress: addr,
			ArrivedAt:  arrivedAt,
			UpdatedAt:  time.Now().UTC(),
		}
		if err := s.store.SetOverrideState(manual); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
			return
		}
		s.notifyOverrideOn(manual)
		s.recordVisit(req.PubName, time.Now())

		if req.Notify {
			mapURL := fmt.Sprintf("https://www.google.com/maps/search/?api=1&query=%s", url.QueryEscape(req.PubName+" Brunswick"))
			if s.alertsService != nil {
				s.goAlert(func() { s.alertsService.SendPubAlert(req.PubName, arrivedAt, mapURL) })
			}
			if s.pushService != nil {
				s.goAlert(func() { s.pushService.BroadcastPubAlert(req.PubName, arrivedAt, "https://whereis.cam") })
			}
		}

		s.mu.Lock()
		s.lastPubState = true
		s.lastPubName = req.PubName
		s.mu.Unlock()

		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": "Manual pub override activated"})
		return
	}

	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Unknown mode"})
}

type adminTestAlertReq struct {
	To  string `json:"to"`
	Pub string `json:"pub"`
}

func (s *Server) handleAdminTestAlert(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !s.requireAdminJSON(w, r) {
		return
	}

	var req adminTestAlertReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Invalid request body"})
		return
	}

	if req.To == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Recipient email required"})
		return
	}

	pubName := req.Pub
	if pubName == "" {
		pubName = "The Grandview (Test Alert)"
	}

	if s.alertsService == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Alerts service not configured"})
		return
	}

	subject := fmt.Sprintf("★ [TEST] Cam is at %s!", pubName)
	htmlBody := fmt.Sprintf(`<p>This is a safe test alert sent to %s from Cam's Dashboard.</p>`, html.EscapeString(req.To))
	if err := s.alertsService.SendEmail(req.To, subject, htmlBody); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": "Test email sent"})
}

type adminDeactivateSubReq struct {
	ID int64 `json:"id"`
}

func (s *Server) handleAdminDeactivateSub(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !s.requireAdminJSON(w, r) {
		return
	}

	var req adminDeactivateSubReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Invalid request body"})
		return
	}

	if s.store == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Storage unavailable"})
		return
	}

	if err := s.store.DeactivateEmailSubscriber(req.ID); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true})
}

type adminTestPushReq struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256DH string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
	Pub string `json:"pub"`
}

func (s *Server) handleAdminTestPush(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if !s.requireAdminJSON(w, r) {
		return
	}

	var req adminTestPushReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Invalid request body"})
		return
	}

	if s.pushService == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Push notifications not configured"})
		return
	}

	if req.Endpoint == "" || req.Keys.P256DH == "" || req.Keys.Auth == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Missing push subscription endpoint or keys"})
		return
	}

	pubName := req.Pub
	if pubName == "" {
		pubName = "The Grandview (Test Push)"
	}

	payload := alerts.PushPayload{
		Title: fmt.Sprintf("★ [TEST] Cam is at %s!", pubName),
		Body:  fmt.Sprintf("First pot poured at %s. Push notification test successful!", pub.FormatClockTime(time.Now())),
		URL:   "https://whereis.cam",
	}

	if err := alerts.ValidatePushEndpoint(req.Endpoint); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": err.Error()})
		return
	}

	if err := s.pushService.SendDirect(req.Endpoint, req.Keys.P256DH, req.Keys.Auth, payload); err != nil {
		// Don't echo gateway/dial errors back; log them for the operator instead.
		log.Printf("test push failed: %v", err)
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": false, "error": "Push gateway rejected the test notification (see server logs)"})
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "message": "Test push sent to this device!"})
}
