package alerts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"time"

	"whereis.cam/internal/storage"
)

// Service coordinates subscriber email alerts via the Resend API backed by SQLite.
type Service struct {
	db           *storage.DB
	resendAPIKey string
	resendAPI    string // Resend API root, overridable in tests
	fromEmail    string
	baseURL      string
	cooldown     *cooldownTracker
	httpClient   *http.Client
	now          func() time.Time
	sleep        func(time.Duration)
}

const (
	defaultResendAPI = "https://api.resend.com"
	// alertCooldown stops the same pub being announced twice in this window.
	alertCooldown = 3 * time.Hour
	// resendBatchSize is the most emails Resend accepts in one batch call.
	resendBatchSize = 100
	// resendAttempts is how many times a batch is tried before giving up.
	resendAttempts = 4
)

// NewService initializes the alerts service with SQLite database and Resend API.
func NewService(db *storage.DB, resendAPIKey, fromEmail, baseURL string) (*Service, error) {
	if db == nil {
		return nil, fmt.Errorf("storage database is required")
	}

	if fromEmail == "" {
		fromEmail = "Cam's Pub Radar <alerts@whereis.cam>"
	}
	if baseURL == "" {
		baseURL = "https://whereis.cam"
	}

	s := &Service{
		db:           db,
		resendAPIKey: resendAPIKey,
		resendAPI:    defaultResendAPI,
		fromEmail:    fromEmail,
		baseURL:      baseURL,
		cooldown:     newCooldownTracker(db, "alert_cooldown_email", alertCooldown),
		httpClient:   &http.Client{Timeout: 15 * time.Second},
		now:          time.Now,
		sleep:        time.Sleep,
	}

	return s, nil
}

// Subscribe adds an email address straight away, with no confirm step. The
// website's signup form uses RequestSignup instead.
func (s *Service) Subscribe(email string) (storage.Subscriber, bool, error) {
	return s.db.SubscribeEmail(email)
}

// RequestSignup records a signup from the website and emails a confirm link.
// The address gets no alerts until that link is clicked.
func (s *Service) RequestSignup(email string) (storage.SignupRequest, error) {
	req, err := s.db.RequestSubscription(email, s.now())
	if err != nil {
		return req, err
	}
	if req.ConfirmToken != "" {
		s.SendConfirmEmail(req.Subscriber, req.ConfirmToken)
	}
	return req, nil
}

// PendingSignup finds the signup a confirm link belongs to.
func (s *Service) PendingSignup(confirmToken string) (storage.Subscriber, bool) {
	return s.db.PendingByConfirmToken(confirmToken, s.now())
}

// ConfirmSignup activates the signup a confirm link belongs to.
func (s *Service) ConfirmSignup(confirmToken string) (storage.Subscriber, bool) {
	return s.db.ConfirmSubscription(confirmToken, s.now())
}

// ConfirmURL is the link that turns a signup into an active subscription.
func (s *Service) ConfirmURL(confirmToken string) string {
	return fmt.Sprintf("%s/confirm?token=%s", s.baseURL, confirmToken)
}

// Unsubscribe deactivates a subscription using their token.
func (s *Service) Unsubscribe(token string) bool {
	return s.db.UnsubscribeEmail(token)
}

// SubscriberByToken finds a subscriber, active or not, by unsubscribe token.
func (s *Service) SubscriberByToken(token string) (storage.Subscriber, bool) {
	return s.db.SubscriberByToken(token)
}

// CountActive returns the number of active email subscribers.
func (s *Service) CountActive() int {
	return len(s.ActiveSubscribers())
}

func (s *Service) ActiveSubscribers() []storage.Subscriber {
	subs, err := s.db.ActiveSubscribers()
	if err != nil {
		log.Printf("[ALERTS] Error fetching subscribers: %v", err)
		return nil
	}
	return subs
}

// UnsubscribeURL is the one-click unsubscribe link for a subscriber.
func (s *Service) UnsubscribeURL(sub storage.Subscriber) string {
	return fmt.Sprintf("%s/unsubscribe?token=%s", s.baseURL, sub.Token)
}

// unsubscribeHeaders lets mail apps show their own unsubscribe button and
// unsubscribe with one POST (RFC 8058), which Gmail and Yahoo look for.
func (s *Service) unsubscribeHeaders(sub storage.Subscriber) map[string]string {
	return map[string]string{
		"List-Unsubscribe":      "<" + s.UnsubscribeURL(sub) + ">",
		"List-Unsubscribe-Post": "List-Unsubscribe=One-Click",
	}
}

// resendEmailRequest represents the JSON payload expected by Resend's REST API.
type resendEmailRequest struct {
	From    string            `json:"from"`
	To      []string          `json:"to"`
	Subject string            `json:"subject"`
	HTML    string            `json:"html"`
	Text    string            `json:"text,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// SendEmail dispatches an HTML email via the Resend API.
func (s *Service) SendEmail(to, subject, htmlBody string) error {
	return s.sendOne(resendEmailRequest{
		From:    s.fromEmail,
		To:      []string{to},
		Subject: subject,
		HTML:    htmlBody,
	})
}

func (s *Service) sendOne(email resendEmailRequest) error {
	if s.resendAPIKey == "" {
		log.Printf("[ALERTS] RESEND_API_KEY not configured. Simulated dispatch to %v: %s", email.To, email.Subject)
		return nil
	}
	return s.postWithRetry("/emails", email, "")
}

// sendBatch sends up to resendBatchSize emails in one Resend call. The
// idempotency key makes a retried batch safe: Resend won't send it twice.
func (s *Service) sendBatch(emails []resendEmailRequest, idempotencyKey string) error {
	if len(emails) == 0 {
		return nil
	}
	if s.resendAPIKey == "" {
		for _, e := range emails {
			log.Printf("[ALERTS] RESEND_API_KEY not configured. Simulated dispatch to %v: %s", e.To, e.Subject)
		}
		return nil
	}
	return s.postWithRetry("/emails/batch", emails, idempotencyKey)
}

// postWithRetry POSTs a JSON body to Resend, retrying when Resend says to slow
// down (429) or has a server error, so a busy moment doesn't lose an alert.
func (s *Service) postWithRetry(path string, body interface{}, idempotencyKey string) error {
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return err
	}

	var lastErr error
	for attempt := 1; attempt <= resendAttempts; attempt++ {
		if attempt > 1 {
			s.sleep(time.Duration(attempt-1) * time.Second)
		}

		req, err := http.NewRequest("POST", s.resendAPI+path, bytes.NewReader(bodyBytes))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+s.resendAPIKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "whereis.cam/1.0")
		if idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", idempotencyKey)
		}

		resp, err := s.httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("resend API error (%d): %s", resp.StatusCode, string(respBody))
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return lastErr // a bad request won't get better by retrying
		}
	}
	return lastErr
}

// SendConfirmEmail sends the link that starts alerts for a new signup.
func (s *Service) SendConfirmEmail(sub storage.Subscriber, confirmToken string) {
	confirmURL := html.EscapeString(s.ConfirmURL(confirmToken))
	subject := "Confirm your whereis.cam pub alerts"

	htmlBody := fmt.Sprintf(`<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif; background: #faf4eb; color: #231309; padding: 24px; margin: 0; }
  .card { max-width: 480px; margin: 0 auto; background: #faf4eb; border: 4px solid #231309; border-radius: 18px; padding: 28px 24px; text-align: center; box-shadow: 0 10px 24px rgba(35,19,9,0.15); }
  .crest { font-size: 13px; font-weight: bold; letter-spacing: 0.15em; text-transform: uppercase; color: #543420; margin-bottom: 16px; }
  .title { font-family: Georgia, serif; font-size: 26px; color: #231309; margin: 0 0 14px; font-weight: bold; }
  .desc { font-size: 15px; line-height: 1.5; color: #3c2214; margin-bottom: 22px; }
  .btn { display: inline-block; background: #e5a823; color: #231309; font-weight: bold; padding: 12px 22px; border-radius: 24px; font-size: 15px; border: 2px solid #231309; text-decoration: none; }
  .footer { margin-top: 24px; font-size: 12px; color: #754c30; }
</style>
</head>
<body>
  <div class="card">
    <div class="crest">★ whereis.cam ★</div>
    <div class="title">One click and you're on the list</div>
    <p class="desc">Confirm this address and you'll hear the moment Cam drops in for a pint, so you can pull up a stool and say g'day.</p>
    <a class="btn" href="%s">CONFIRM MY EMAIL</a>
    <div class="footer">
      <p>Didn't sign up? Ignore this email and you won't hear from us again. The link works for 7 days.</p>
    </div>
  </div>
</body>
</html>`, confirmURL)

	email := resendEmailRequest{
		From:    s.fromEmail,
		To:      []string{sub.Email},
		Subject: subject,
		HTML:    htmlBody,
	}
	go func() {
		if err := s.sendOne(email); err != nil {
			log.Printf("[ALERTS] Failed to send confirm email to %s: %v", sub.Email, err)
		} else {
			log.Printf("[ALERTS] Sent confirm email to %s", sub.Email)
		}
	}()
}

// AlertResult reports what SendPubAlert did.
type AlertResult struct {
	Skipped bool // cooldown was active, nothing sent
	Sent    int
	Failed  int
}

// SendPubAlert checks the per-pub cooldown and emails every active subscriber.
// It sends through Resend's batch API so a growing list doesn't trip Resend's
// per-second rate limit (one request per subscriber all at once did, and the
// extra subscribers silently missed the alert). It blocks until done, so
// callers that don't want to wait should run it in a goroutine.
func (s *Service) SendPubAlert(pubName, arrivedAtTime, mapURL string) AlertResult {
	now := s.now()
	if ok, last := s.cooldown.Allow(pubName, now); !ok {
		log.Printf("[ALERTS] Skipping alert for %s (cooldown active: last sent %v ago)", pubName, now.Sub(last).Round(time.Second))
		return AlertResult{Skipped: true}
	}

	subscribers := s.ActiveSubscribers()
	if len(subscribers) == 0 {
		log.Printf("[ALERTS] No active subscribers to alert for %s", pubName)
		return AlertResult{}
	}

	log.Printf("[ALERTS] Broadcasting pub alert for '%s' to %d subscribers", pubName, len(subscribers))

	escapedPub := html.EscapeString(pubName)
	subject := fmt.Sprintf("★ Cam is at %s!", pubName)

	emails := make([]resendEmailRequest, 0, len(subscribers))
	for _, sub := range subscribers {
		unsubURL := s.UnsubscribeURL(sub)
		htmlBody := fmt.Sprintf(`<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Helvetica, Arial, sans-serif; background: #faf4eb; color: #231309; padding: 24px; margin: 0; }
  .card { max-width: 480px; margin: 0 auto; background: #faf4eb; border: 4px solid #231309; border-radius: 18px; padding: 28px 24px; text-align: center; box-shadow: 0 10px 24px rgba(35,19,9,0.15); }
  .crest { font-size: 13px; font-weight: bold; letter-spacing: 0.15em; text-transform: uppercase; color: #543420; margin-bottom: 12px; }
  .badge { display: inline-block; background: #1c532b; color: #faf4eb; font-weight: bold; padding: 6px 14px; border-radius: 20px; font-size: 12px; border: 2px solid #231309; margin-bottom: 16px; }
  .headline { font-family: Georgia, serif; font-size: 32px; color: #ba3f0c; margin: 0 0 10px; font-weight: bold; }
  .timer { font-size: 14px; color: #543420; margin-bottom: 20px; }
  .btn { display: inline-block; background: #ba3f0c; color: #faf4eb !important; font-weight: bold; text-decoration: none; padding: 14px 28px; border-radius: 28px; font-size: 16px; border: 3px solid #231309; margin-bottom: 18px; }
  .footer { margin-top: 24px; font-size: 12px; color: #754c30; border-top: 1px dashed #754c30; padding-top: 16px; }
  .footer a { color: #ba3f0c; text-decoration: underline; }
</style>
</head>
<body>
  <div class="card">
    <div class="crest">★ whereis.cam ★</div>
    <div class="badge">CAM IS AT THE PUB</div>
    <div style="font-size: 16px; color: #3c2214; margin-bottom: 4px;">Cam is having a pint at</div>
    <div class="headline">%s</div>
    <div class="timer">First pot poured at %s</div>
    <div>
      <a href="%s" class="btn">JOIN CAM AT %s &rarr;</a>
    </div>
    <div class="footer">
      <p>Live alert from <a href="https://whereis.cam">whereis.cam</a> &bull; <a href="%s">Unsubscribe</a></p>
    </div>
  </div>
</body>
</html>`, escapedPub, html.EscapeString(arrivedAtTime), html.EscapeString(mapURL), escapedPub, unsubURL)
		emails = append(emails, resendEmailRequest{
			From:    s.fromEmail,
			To:      []string{sub.Email},
			Subject: subject,
			HTML:    htmlBody,
			Headers: s.unsubscribeHeaders(sub),
		})
	}

	keySum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d", cooldownKey(pubName), now.Unix())))
	keyBase := "pub-alert-" + hex.EncodeToString(keySum[:8])

	var result AlertResult
	for i := 0; i < len(emails); i += resendBatchSize {
		end := i + resendBatchSize
		if end > len(emails) {
			end = len(emails)
		}
		chunk := emails[i:end]
		if err := s.sendBatch(chunk, fmt.Sprintf("%s-%d", keyBase, i/resendBatchSize)); err != nil {
			result.Failed += len(chunk)
			log.Printf("[ALERTS] Failed to send alert batch %d (%d emails): %v", i/resendBatchSize, len(chunk), err)
			continue
		}
		result.Sent += len(chunk)
	}
	return result
}
