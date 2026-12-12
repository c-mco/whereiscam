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
	"syscall"
	"time"

	"whereis.cam/internal/alerts"
	"whereis.cam/internal/config"
	"whereis.cam/internal/handlers"
	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/middleware"
	"whereis.cam/internal/netutil"
	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
)

func main() {
	log.SetFlags(log.Ldate | log.Ltime | log.Lmsgprefix)
	log.SetPrefix("[whereis.cam] ")

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	hassClient := homeassistant.NewClient(cfg.HassURL, cfg.HassToken, cfg.CacheTTL)
	detector := pub.NewDetector(cfg.PersonEntity, cfg.PubZones, cfg.PubIconKeywords)
	detector.SetMinDwellTime(cfg.MinDwellTime)

	store, err := storage.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("Failed to initialize SQLite storage: %v", err)
	}
	defer store.Close()

	// Auto-migrate legacy JSON files if database is freshly created
	store.ImportLegacyJSON(cfg.SubscribersPath, cfg.VAPIDKeysPath, cfg.PushSubsPath)

	alertsService, err := alerts.NewService(store, cfg.ResendAPIKey, cfg.ResendFrom, cfg.BaseURL)
	if err != nil {
		log.Printf("Warning: failed to initialize alerts service: %v", err)
	}

	pushService, err := alerts.NewPushService(store, cfg.ResendFrom)
	if err != nil {
		log.Printf("Warning: failed to initialize push service: %v", err)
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
	server.SetInvites(handlers.InviteSettings{
		NotifyService: cfg.InviteNotifyService,
		DashboardURL:  cfg.DashboardURL,
	})
	if cfg.InviteNotifyService != "" {
		log.Printf("Beer invites on: notifying %s", cfg.InviteNotifyService)
	}
	if cfg.AdminPassword == "" {
		log.Printf("Warning: ADMIN_PASSWORD not set; dashboard password login is disabled")
	}

	// Start background watcher to broadcast email alerts autonomously. It
	// stops when shutdown starts, so no new alert begins during a restart.
	pollCtx, stopPolling := context.WithCancel(context.Background())
	defer stopPolling()
	server.StartBackgroundPoller(pollCtx, 30*time.Second)
	// Taps on the reply buttons of invite notifications arrive as Home
	// Assistant events.
	server.StartInviteActionListener(pollCtx)

	// Apply middleware stack
	handler := server.Handler()
	handler = middleware.HitTracker(store)(handler)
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
