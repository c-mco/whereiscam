package alerts

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/SherClockHolmes/webpush-go"
	"whereis.cam/internal/storage"
)

// PushPayload is the JSON structure sent to the browser service worker.
type PushPayload struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Icon  string `json:"icon"`
	Badge string `json:"badge"`
	URL   string `json:"url"`
}

// PushService manages Web Push subscriptions and dispatch backed by SQLite.
type PushService struct {
	mu           sync.RWMutex
	db           *storage.DB
	vapidPub     string
	vapidPriv    string
	contactEmail string
	cooldown     *cooldownTracker
	now          func() time.Time
}

const (
	// pushTTL is how long a push gateway holds an alert for a phone that's
	// asleep or offline. Cam stays at the pub for a while, so an alert that
	// arrives half an hour late is still useful; at 2 minutes most phones in
	// a pocket never got it.
	pushTTL = 60 * 60
	// pushUrgency asks Android to wake the phone rather than wait for the
	// next maintenance window.
	pushUrgency = webpush.UrgencyHigh
)

// sendPushNotification is swapped out in tests.
var sendPushNotification = webpush.SendNotification

// pushOptions are the delivery options for every push this service sends.
func (ps *PushService) pushOptions() *webpush.Options {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return &webpush.Options{
		Subscriber:      "mailto:" + ps.contactEmail,
		VAPIDPublicKey:  ps.vapidPub,
		VAPIDPrivateKey: ps.vapidPriv,
		TTL:             pushTTL,
		Urgency:         pushUrgency,
	}
}

// NewPushService initializes Web Push with persistent SQLite storage and VAPID keys.
func NewPushService(db *storage.DB, contactEmail string) (*PushService, error) {
	if db == nil {
		return nil, fmt.Errorf("storage database is required")
	}

	if contactEmail == "" {
		contactEmail = "admin@whereis.cam"
	}

	ps := &PushService{
		db:           db,
		contactEmail: contactEmail,
		cooldown:     newCooldownTracker(db, "alert_cooldown_push", alertCooldown),
		now:          time.Now,
	}

	if err := ps.loadOrGenerateVAPID(); err != nil {
		return nil, fmt.Errorf("failed to init VAPID keys: %w", err)
	}

	return ps, nil
}

func (ps *PushService) loadOrGenerateVAPID() error {
	pub, pubErr := ps.db.GetSetting("vapid_public_key")
	priv, privErr := ps.db.GetSetting("vapid_private_key")
	// Only make new keys when none are stored. Replacing them because of a
	// passing read error would silently break every browser already signed up.
	for _, err := range []error{pubErr, privErr} {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading stored VAPID keys: %w", err)
		}
	}

	if pub != "" && priv != "" {
		ps.vapidPub = pub
		ps.vapidPriv = priv
		return nil
	}

	// Generate new VAPID keys
	generatedPriv, generatedPub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		return fmt.Errorf("webpush keygen error: %w", err)
	}

	if err := ps.db.SetSetting("vapid_public_key", generatedPub); err != nil {
		return err
	}
	if err := ps.db.SetSetting("vapid_private_key", generatedPriv); err != nil {
		return err
	}

	ps.vapidPub = generatedPub
	ps.vapidPriv = generatedPriv
	return nil
}

// VAPIDPublicKey returns the public key required for the browser push subscription.
func (ps *PushService) VAPIDPublicKey() string {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.vapidPub
}

// pushServiceHosts are the browser vendors' Web Push gateways. Endpoints are
// supplied by clients, so anything else is refused to avoid SSRF.
var pushServiceHosts = []string{
	"fcm.googleapis.com",
	"android.googleapis.com",
	"updates.push.services.mozilla.com",
	"push.services.mozilla.com",
	".push.apple.com",
	".notify.windows.com",
}

// ValidatePushEndpoint checks that endpoint is an https URL on a known push gateway.
func ValidatePushEndpoint(endpoint string) error {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Port() != "" || u.User != nil {
		return fmt.Errorf("invalid push endpoint")
	}
	host := strings.ToLower(u.Hostname())
	for _, allowed := range pushServiceHosts {
		if strings.HasPrefix(allowed, ".") {
			if strings.HasSuffix(host, allowed) {
				return nil
			}
		} else if host == allowed {
			return nil
		}
	}
	return fmt.Errorf("push endpoint host %q is not a recognised push service", host)
}

// Subscribe stores or updates a push subscription in SQLite.
func (ps *PushService) Subscribe(endpoint, p256dh, auth string) error {
	if err := ValidatePushEndpoint(endpoint); err != nil {
		return err
	}
	return ps.db.SavePushSubscription(endpoint, p256dh, auth)
}

// Unsubscribe deactivates a push subscription in SQLite.
func (ps *PushService) Unsubscribe(endpoint string) error {
	return ps.db.DeactivatePushSubscription(endpoint)
}

// ActiveSubscriptions returns all currently active push subscriptions.
func (ps *PushService) ActiveSubscriptions() []storage.PushSubscription {
	subs, err := ps.db.ActivePushSubscriptions()
	if err != nil {
		log.Printf("[PUSH] Error fetching push subscriptions: %v", err)
		return nil
	}
	return subs
}

// Broadcast sends a push notification to all active browser subscriptions.
func (ps *PushService) Broadcast(payload PushPayload) {
	subs := ps.ActiveSubscriptions()
	if len(subs) == 0 {
		return
	}

	if payload.Icon == "" {
		payload.Icon = "/static/favicon.svg"
	}
	if payload.Badge == "" {
		payload.Badge = "/static/favicon.svg"
	}
	if payload.URL == "" {
		payload.URL = "/"
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		log.Printf("[PUSH] Payload marshal error: %v", err)
		return
	}

	opts := ps.pushOptions()

	log.Printf("[PUSH] Broadcasting notification '%s' to %d endpoints", payload.Title, len(subs))

	var wg sync.WaitGroup
	for _, sub := range subs {
		subCopy := sub
		wg.Add(1)
		go func() {
			defer wg.Done()
			wpSub := &webpush.Subscription{
				Endpoint: subCopy.Endpoint,
				Keys: webpush.Keys{
					P256dh: subCopy.P256DH,
					Auth:   subCopy.Auth,
				},
			}

			resp, err := sendPushNotification(payloadBytes, wpSub, opts)

			if err != nil {
				log.Printf("[PUSH] Error sending to endpoint: %v", err)
				return
			}
			defer resp.Body.Close()

			// 404 or 410 Gone means the user revoked permissions or closed subscription
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
				log.Printf("[PUSH] Expired subscription (HTTP %d). Removing.", resp.StatusCode)
				_ = ps.Unsubscribe(subCopy.Endpoint)
			}
		}()
	}
	wg.Wait()
}

// BroadcastPubAlert checks debounce cooldown and broadcasts pub alert.
func (ps *PushService) BroadcastPubAlert(pubName, arrivedAt, url string) {
	now := ps.now()
	if ok, last := ps.cooldown.Allow(pubName, now); !ok {
		log.Printf("[PUSH] Skipping push alert for %s (cooldown active: last sent %v ago)", pubName, now.Sub(last).Round(time.Second))
		return
	}

	ps.Broadcast(PushPayload{
		Title: fmt.Sprintf("★ Cam is at %s!", pubName),
		Body:  fmt.Sprintf("First pot poured at %s. Tap to join him!", arrivedAt),
		URL:   url,
	})
}

// SendDirect sends a targeted push notification directly to an individual subscription.
func (ps *PushService) SendDirect(endpoint, p256dh, auth string, payload PushPayload) error {
	if err := ValidatePushEndpoint(endpoint); err != nil {
		return err
	}
	if payload.Icon == "" {
		payload.Icon = "/static/favicon.svg"
	}
	if payload.Badge == "" {
		payload.Badge = "/static/favicon.svg"
	}
	if payload.URL == "" {
		payload.URL = "/"
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal push payload: %w", err)
	}

	wpSub := &webpush.Subscription{
		Endpoint: endpoint,
		Keys: webpush.Keys{
			P256dh: p256dh,
			Auth:   auth,
		},
	}

	resp, err := sendPushNotification(payloadBytes, wpSub, ps.pushOptions())
	if err != nil {
		return fmt.Errorf("push dispatch error: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("push gateway rejected with HTTP %d", resp.StatusCode)
	}

	return nil
}
