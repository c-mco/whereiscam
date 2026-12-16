package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"whereis.cam/internal/alerts"
	"whereis.cam/internal/config"
	"whereis.cam/internal/handlers"
	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/leader"
	"whereis.cam/internal/middleware"
	"whereis.cam/internal/netutil"
	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
)

// version is the git commit, set at build time:
// go build -ldflags "-X main.version=$(git rev-parse HEAD)" ./cmd/api
var version = "dev"

func main() {
	log.SetFlags(log.Ldate | log.Ltime | log.Lmsgprefix)
	log.SetPrefix("[whereis.cam] ")

	if len(os.Args) > 1 {
		os.Exit(runCommand(os.Args[1:]))
	}

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("Configuration error: %v", err)
	}
	prerelease := cfg.Role == config.RolePrerelease
	log.Printf("Build %s, running as %s", version, cfg.Role)
	if prerelease {
		// Belt and braces: nothing in pre-release can reach a person.
		cfg.ResendAPIKey = ""
		cfg.InviteNotifyService = ""
	}

	hassClient := homeassistant.NewClient(cfg.HassURL, cfg.HassToken, cfg.CacheTTL)
	detector := pub.NewDetector(cfg.PersonEntity)
	detector.SetMinDwellTime(cfg.MinDwellTime)
	for _, old := range []string{"PUB_ZONES", "PUB_ICON_KEYWORDS"} {
		if os.Getenv(old) != "" {
			log.Printf("%s is set but no longer used: a zone is a pub when its Home Assistant icon is a pub icon", old)
		}
	}
	detector.SetWorkZones(cfg.WorkZones)
	detector.SetBusyCalendars(cfg.BusyCalendars)
	if len(cfg.BusyCalendars) > 0 {
		log.Printf("Busy lines on: watching %s (on/off only)", strings.Join(cfg.BusyCalendars, ", "))
	}

	store, err := storage.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("Failed to initialize SQLite storage: %v", err)
	}
	defer store.Close()

	var alertsService *alerts.Service
	var pushService *alerts.PushService
	if !prerelease {
		// Auto-migrate legacy JSON files if database is freshly created
		store.ImportLegacyJSON(cfg.SubscribersPath, cfg.VAPIDKeysPath, cfg.PushSubsPath)

		alertsService, err = alerts.NewService(store, cfg.ResendAPIKey, cfg.ResendFrom, cfg.BaseURL)
		if err != nil {
			log.Printf("Warning: failed to initialize alerts service: %v", err)
		}

		pushService, err = alerts.NewPushService(store, cfg.ResendFrom)
		if err != nil {
			log.Printf("Warning: failed to initialize push service: %v", err)
		}
	}

	server, err := handlers.NewServer(hassClient, detector, alertsService, pushService, store, cfg.AdminPassword)
	if err != nil {
		log.Fatalf("Failed to initialize server: %v", err)
	}

	trustedProxies, err := netutil.ParseTrustedProxies(cfg.TrustedProxies)
	if err != nil {
		log.Fatalf("Invalid TRUSTED_PROXIES: %v", err)
	}
	server.SetTrustedProxies(trustedProxies)
	server.SetDashboardAuth(handlers.DashboardAuth{
		Host:        cfg.DashboardHost(),
		ProxySecret: cfg.ProxyAuthSecret,
	})
	server.SetAllowMockPreview(cfg.AllowMockPreview)
	if cfg.AllowMockPreview {
		log.Printf("Warning: ALLOW_MOCK_PREVIEW is on; anyone can render the ?mock=pub preview")
	}
	server.SetPubLinesToken(cfg.PubLinesToken)
	if cfg.PubLinesToken != "" && !prerelease {
		log.Printf("Pub lines API on at /api/lines")
	}
	server.SetInvites(handlers.InviteSettings{
		NotifyService: cfg.InviteNotifyService,
		DashboardURL:  cfg.DashboardURL,
	})
	if cfg.InviteNotifyService != "" {
		log.Printf("Beer invites on: notifying %s", cfg.InviteNotifyService)
	}
	server.SetBuild(handlers.Build{Version: version, Prerelease: prerelease})
	if prerelease {
		// Pre-release reads the same live Home Assistant as production, so
		// it must follow production's secret pint modes as they happen, not
		// the copy of them its own database took at deploy time. If
		// production's database can't be read, the page hides Cam.
		reader, err := storage.OpenOverrideReader(cfg.ProductionDBPath)
		if err != nil {
			log.Printf("Warning: can't open production's database for the override (%v); hiding Cam's pub", err)
			server.SetOverrideSource(func() (storage.OverrideState, error) { return storage.OverrideState{}, err })
		} else {
			defer reader.Close()
			server.SetOverrideSource(reader.Read)
		}
	}
	if cfg.AdminPassword == "" {
		log.Printf("Warning: ADMIN_PASSWORD not set; dashboard password login is disabled")
	}

	// Background work: the poller that sends email and push alerts, and the
	// listener for taps on invite notification buttons. It stops when
	// shutdown starts, so no new alert begins during a restart. During a
	// deploy two copies share the database, so only the copy holding the
	// leader lock runs it; the other takes over the moment this one stops.
	// Pre-release never runs it.
	pollCtx, stopPolling := context.WithCancel(context.Background())
	defer stopPolling()

	// The "not at a pub" lines live in the database. Every copy re-reads
	// them each minute, so a change made through another copy (two share
	// the database during a deploy) shows up here too.
	go server.RunPubLinesReload(pollCtx, time.Minute)
	if !prerelease {
		elector := leader.New(cfg.LeaderLockPath, 2*time.Second)
		server.SetLeaderCheck(elector.Leading)
		go elector.Run(pollCtx, func(ctx context.Context) {
			// Taps on the reply buttons of invite notifications arrive as
			// Home Assistant events.
			server.StartInviteActionListener(ctx)
			server.RunBackgroundPoller(ctx, 30*time.Second)
		})
	}

	// Apply middleware stack
	handler := server.Handler()
	handler = middleware.HitTracker(store)(handler)
	handler = middleware.SameOrigin(handler)
	handler = middleware.LimitBody(handler)
	handler = middleware.Recoverer(handler)
	handler = middleware.SecurityHeaders(handler)
	handler = middleware.Logging(handler)

	httpServer := &http.Server{
		Addr:         net.JoinHostPort(cfg.BindAddr, cfg.Port),
		Handler:      handler,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Background connectivity verification
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := hassClient.CheckConnectivity(ctx); err != nil {
			log.Printf("Warning: initial Home Assistant connectivity check failed: %v", err)
		} else {
			log.Printf("Connected to Home Assistant at %s", cfg.HassURL)
		}
	}()

	// Graceful shutdown listener
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	go func() {
		log.Printf("Server listening on %s (tracking %s)", httpServer.Addr, cfg.PersonEntity)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Server failed: %v", err)
		}
	}()

	<-stop
	log.Println("Shutting down gracefully...")
	// A second Ctrl-C or SIGTERM skips the wait.
	go func() {
		<-stop
		log.Println("Second stop signal: exiting now")
		os.Exit(1)
	}()

	shutdown(httpServer, server, stopPolling)
	fmt.Println("Goodbye!")
}

type alertWaiter interface {
	WaitForAlerts(ctx context.Context) bool
}

// runCommand handles the deploy script's helper commands.
func runCommand(args []string) int {
	switch args[0] {
	case "version":
		fmt.Println(version)
		return 0
	case "prerelease-db":
		// prerelease-db FROM TO: copy production's database for
		// pr.whereis.cam, apply this build's migrations, remove subscribers,
		// push devices, invites and visitor logs.
		if len(args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: whereiscam prerelease-db PRODUCTION.db PRERELEASE.db")
			return 2
		}
		if err := storage.CopyForPrerelease(args[1], args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "prerelease-db: %v\n", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (commands: version, prerelease-db)\n", args[0])
		return 2
	}
}

// Shutdown budget. launchd (and most supervisors) force-stop a process that
// hasn't exited about 10 seconds after SIGTERM, so all of this has to fit
// well inside that.
const (
	httpDrainTimeout = 4 * time.Second
	shutdownBudget   = 8 * time.Second
)

// shutdown stops new work, lets in-flight page requests and alert sends
// finish within shutdownBudget, and logs how long each step took so a slow
// restart shows where the time went.
func shutdown(httpServer *http.Server, server alertWaiter, stopPolling context.CancelFunc) {
	start := time.Now()
	deadline, cancel := context.WithTimeout(context.Background(), shutdownBudget)
	defer cancel()

	stopPolling()

	httpCtx, cancelHTTP := context.WithTimeout(deadline, httpDrainTimeout)
	defer cancelHTTP()
	if err := httpServer.Shutdown(httpCtx); err != nil {
		log.Printf("HTTP shutdown: %v after %s; closing remaining connections", err, time.Since(start).Round(time.Millisecond))
		_ = httpServer.Close()
	} else {
		log.Printf("HTTP server stopped after %s", time.Since(start).Round(time.Millisecond))
	}

	if server.WaitForAlerts(deadline) {
		log.Printf("Alert sends finished after %s", time.Since(start).Round(time.Millisecond))
	} else {
		log.Printf("Alert sends still running after %s; exiting anyway", time.Since(start).Round(time.Millisecond))
	}
}
