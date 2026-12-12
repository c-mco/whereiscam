package main

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

type fakeAlerts struct{ wait time.Duration }

func (f fakeAlerts) WaitForAlerts(ctx context.Context) bool {
	select {
	case <-time.After(f.wait):
		return true
	case <-ctx.Done():
		return false
	}
}

func startTestServer(t *testing.T, h http.Handler) (*http.Server, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	return srv, "http://" + ln.Addr().String()
}

func TestShutdownFitsInsideSupervisorTimeout(t *testing.T) {
	// A page request stuck on a slow Home Assistant, and an alert send that
	// never finishes: shutdown must still return well before launchd's
	// roughly 10 second force-stop.
	srv, url := startTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(30 * time.Second)
	}))
	go func() { _, _ = http.Get(url) }()
	time.Sleep(100 * time.Millisecond)

	var polled atomic.Bool
	start := time.Now()
	shutdown(srv, fakeAlerts{wait: time.Hour}, func() { polled.Store(true) })
	took := time.Since(start)

	if !polled.Load() {
		t.Errorf("shutdown didn't stop the background poller")
	}
	if took > shutdownBudget+500*time.Millisecond || took >= 10*time.Second {
		t.Fatalf("shutdown took %s, over the %s budget", took, shutdownBudget)
	}
}

func TestShutdownWaitsForAlertSends(t *testing.T) {
	srv, _ := startTestServer(t, http.NotFoundHandler())
	start := time.Now()
	shutdown(srv, fakeAlerts{wait: 1500 * time.Millisecond}, func() {})
	if took := time.Since(start); took < 1500*time.Millisecond {
		t.Fatalf("shutdown returned after %s, before the alert send finished", took)
	}
}
