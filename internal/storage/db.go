package storage

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

// Subscriber represents an email subscriber.
type Subscriber struct {
	ID        int64     `json:"id"`
	Email     string    `json:"email"`
	Token     string    `json:"token"`
	CreatedAt time.Time `json:"created_at"`
	Active    bool      `json:"active"`
	// Pending is true for a signup that hasn't clicked its confirm link yet.
	Pending bool `json:"pending"`
}

// PushSubscription represents a Web Push device registration.
type PushSubscription struct {
	ID        int64     `json:"id"`
	Endpoint  string    `json:"endpoint"`
	P256DH    string    `json:"p256dh"`
	Auth      string    `json:"auth"`
	CreatedAt time.Time `json:"created_at"`
	Active    bool      `json:"active"`
}

// DB wraps the SQLite connection and queries.
type DB struct {
	conn *sql.DB
}

// Open creates the directory if needed, opens SQLite, and applies schema migrations.
func Open(dbPath string) (*DB, error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create db directory: %w", err)
	}

	conn, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite database: %w", err)
	}

	// Recommended SQLite pragmas for concurrent reliability & performance
	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA foreign_keys = ON;",
	}
	for _, p := range pragmas {
		if _, err := conn.Exec(p); err != nil {
			conn.Close()
			return nil, fmt.Errorf("failed to execute pragma: %w", err)
		}
	}

	db := &DB{conn: conn}
	if err := db.migrate(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("migration failed: %w", err)
	}

	return db, nil
}

// Close closes the underlying SQLite connection.
func (db *DB) Close() error {
	return db.conn.Close()
}

func (db *DB) migrate() error {
	schema := `
	CREATE TABLE IF NOT EXISTS subscribers (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		email TEXT UNIQUE NOT NULL,
		token TEXT UNIQUE NOT NULL,
		created_at DATETIME NOT NULL,
		active BOOLEAN NOT NULL DEFAULT 1,
		unsubscribed_at DATETIME
	);

	CREATE INDEX IF NOT EXISTS idx_subscribers_token ON subscribers(token);
	CREATE INDEX IF NOT EXISTS idx_subscribers_active ON subscribers(active);

	CREATE TABLE IF NOT EXISTS push_subscriptions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		endpoint TEXT UNIQUE NOT NULL,
		p256dh TEXT NOT NULL,
		auth TEXT NOT NULL,
		created_at DATETIME NOT NULL,
		active BOOLEAN NOT NULL DEFAULT 1
	);

	CREATE INDEX IF NOT EXISTS idx_push_active ON push_subscriptions(active);

	CREATE TABLE IF NOT EXISTS app_settings (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	);

	CREATE TABLE IF NOT EXISTS pub_visits (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		pub_name TEXT NOT NULL,
		arrived_at DATETIME NOT NULL,
		departed_at DATETIME,
		duration_minutes INTEGER
	);

	CREATE TABLE IF NOT EXISTS page_hits (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		path TEXT NOT NULL,
		ip TEXT NOT NULL DEFAULT '',
		user_agent TEXT NOT NULL DEFAULT '',
		referer TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_page_hits_created_at ON page_hits(created_at);
	CREATE INDEX IF NOT EXISTS idx_page_hits_path ON page_hits(path);
	`
	if _, err := db.conn.Exec(schema); err != nil {
		return err
	}

	if err := db.migrateConfirmColumns(); err != nil {
		return err
	}

	if err := db.migrateInvites(); err != nil {
		return err
	}

	if err := db.migrateAnnouncements(); err != nil {
		return err
	}

	if err := db.migratePubLines(); err != nil {
		return err
	}

	// Auto-normalize legacy timestamp formats in subscribers table
	rows, err := db.conn.Query("SELECT id, CAST(created_at AS TEXT) FROM subscribers")
	if err == nil {
		type fixItem struct {
			id int64
			t  time.Time
		}
		var toFix []fixItem
		for rows.Next() {
			var id int64
			var raw string
			if err := rows.Scan(&id, &raw); err == nil {
				if parsed, pErr := parseFlexibleTime(raw); pErr == nil {
					toFix = append(toFix, fixItem{id: id, t: parsed})
				}
			}
		}
		rows.Close()
		for _, item := range toFix {
			_, _ = db.conn.Exec("UPDATE subscribers SET created_at = ? WHERE id = ?", item.t.Format(time.RFC3339), item.id)
		}
	}

	return nil
}

// migrateConfirmColumns adds the columns for confirm-by-email signups. When
// they're first added, everyone already active counts as confirmed, so
// existing subscribers keep getting alerts without being asked again.
func (db *DB) migrateConfirmColumns() error {
	rows, err := db.conn.Query("PRAGMA table_info(subscribers)")
	if err != nil {
		return err
	}
	has := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		has[name] = true
	}
	rows.Close()
	if has["confirmed_at"] {
		return nil
	}

	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		"ALTER TABLE subscribers ADD COLUMN confirmed_at DATETIME",
		"ALTER TABLE subscribers ADD COLUMN confirm_token TEXT",
		"ALTER TABLE subscribers ADD COLUMN confirm_sent_at DATETIME",
		"UPDATE subscribers SET confirmed_at = created_at WHERE active = 1",
		"CREATE UNIQUE INDEX IF NOT EXISTS idx_subscribers_confirm_token ON subscribers(confirm_token)",
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("migrate confirm columns: %w", err)
		}
	}
	return tx.Commit()
}

// parseFlexibleTime parses various legacy and standard datetime formats.
func parseFlexibleTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("empty time string")
	}
	if idx := strings.Index(raw, " m="); idx != -1 {
		raw = raw[:idx]
	}
	formats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999 -0700 MST",
		"2006-01-02 15:04:05.999 -0700 MST",
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	// Layouts go-sqlite3 itself writes when a time.Time is bound directly,
	// e.g. "2026-10-20 18:30:00.123456789+11:00".
	formats = append(formats, sqlite3.SQLiteTimestampFormats...)
	for _, f := range formats {
		if t, err := time.Parse(f, raw); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unable to parse time: %s", raw)
}

// ── Email Subscriber Methods ──

// NormalizeEmail cleans and normalizes email strings.
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func generateToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ValidEmail reports whether email (already normalised) is a plain address
// that mail can actually be delivered to, e.g. not "cam@" or "Cam <cam@x.com>".
func ValidEmail(email string) bool {
	if email == "" || len(email) > 254 || strings.ContainsAny(email, " <>,;\"\r\n") {
		return false
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Name != "" || !strings.EqualFold(addr.Address, email) {
		return false
	}
	at := strings.LastIndex(email, "@")
	if at < 1 {
		return false
	}
	domain := email[at+1:]
	return strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".") && !strings.Contains(domain, "..")
}

// SubscribeEmail adds or re-activates an email subscriber straight away,
// with no confirm step. Signups from the website go through
// RequestSubscription and ConfirmSubscription instead; this is for imports,
// admin use and tests.
// Returns subscriber, isNew flag, and error.
func (db *DB) SubscribeEmail(rawEmail string) (Subscriber, bool, error) {
	email := NormalizeEmail(rawEmail)
	if !ValidEmail(email) {
		return Subscriber{}, false, fmt.Errorf("invalid email address")
	}

	var sub Subscriber
	var unsubscribedAt sql.NullTime
	var rawCreated string
	row := db.conn.QueryRow("SELECT id, email, token, CAST(created_at AS TEXT), active, unsubscribed_at FROM subscribers WHERE email = ?", email)
	err := row.Scan(&sub.ID, &sub.Email, &sub.Token, &rawCreated, &sub.Active, &unsubscribedAt)
	if err == nil {
		sub.CreatedAt, _ = parseFlexibleTime(rawCreated)
	}

	if err == sql.ErrNoRows {
		// New subscriber
		token := generateToken()
		now := time.Now()
		res, err := db.conn.Exec(
			"INSERT INTO subscribers (email, token, created_at, active, confirmed_at) VALUES (?, ?, ?, 1, ?)",
			email, token, now.Format(time.RFC3339), now.Format(time.RFC3339),
		)
		if err != nil {
			return Subscriber{}, false, err
		}
		id, _ := res.LastInsertId()
		return Subscriber{
			ID:        id,
			Email:     email,
			Token:     token,
			CreatedAt: now,
			Active:    true,
		}, true, nil
	} else if err != nil {
		return Subscriber{}, false, err
	}

	// Existing subscriber
	if !sub.Active {
		_, err := db.conn.Exec("UPDATE subscribers SET active = 1, unsubscribed_at = NULL, confirmed_at = ?, confirm_token = NULL WHERE id = ?", time.Now().Format(time.RFC3339), sub.ID)
		if err != nil {
			return Subscriber{}, false, err
		}
		sub.Active = true
		return sub, true, nil
	}

	return sub, false, nil
}

// ConfirmLinkTTL is how long a confirm link works after it's sent.
const ConfirmLinkTTL = 7 * 24 * time.Hour

// ConfirmResendGap is the shortest gap between two confirm emails to the same
// address, so the signup form can't be used to flood someone's inbox.
const ConfirmResendGap = 10 * time.Minute

// SignupRequest says what RequestSubscription did.
type SignupRequest struct {
	Subscriber    Subscriber
	ConfirmToken  string // set when a confirm email should go out
	AlreadyActive bool   // the address is already confirmed and getting alerts
}

// RequestSubscription records a signup from the website. The address doesn't
// get alerts until someone clicks the confirm link sent to it, so nobody can
// sign up an address that isn't theirs. ConfirmToken is empty when no email
// should be sent: the address is already active, or a confirm email went to
// it less than ConfirmResendGap ago.
func (db *DB) RequestSubscription(rawEmail string, now time.Time) (SignupRequest, error) {
	email := NormalizeEmail(rawEmail)
	if !ValidEmail(email) {
		return SignupRequest{}, fmt.Errorf("invalid email address")
	}

	var sub Subscriber
	var rawCreated string
	var sentAt sql.NullString
	err := db.conn.QueryRow(
		"SELECT id, email, token, CAST(created_at AS TEXT), active, CAST(confirm_sent_at AS TEXT) FROM subscribers WHERE email = ?", email,
	).Scan(&sub.ID, &sub.Email, &sub.Token, &rawCreated, &sub.Active, &sentAt)
	confirmToken := generateToken()
	stamp := now.Format(time.RFC3339)

	if err == sql.ErrNoRows {
		token := generateToken()
		res, err := db.conn.Exec(
			"INSERT INTO subscribers (email, token, created_at, active, confirm_token, confirm_sent_at) VALUES (?, ?, ?, 0, ?, ?)",
			email, token, stamp, confirmToken, stamp,
		)
		if err != nil {
			return SignupRequest{}, err
		}
		id, _ := res.LastInsertId()
		return SignupRequest{
			Subscriber:   Subscriber{ID: id, Email: email, Token: token, CreatedAt: now, Pending: true},
			ConfirmToken: confirmToken,
		}, nil
	} else if err != nil {
		return SignupRequest{}, err
	}
	sub.CreatedAt, _ = parseFlexibleTime(rawCreated)

	if sub.Active {
		return SignupRequest{Subscriber: sub, AlreadyActive: true}, nil
	}
	sub.Pending = true
	if sentAt.Valid {
		if last, err := parseFlexibleTime(sentAt.String); err == nil && now.Sub(last) < ConfirmResendGap {
			return SignupRequest{Subscriber: sub}, nil
		}
	}
	// A new link replaces any earlier one. confirmed_at is cleared so a
	// person who unsubscribed has to confirm again before alerts restart.
	if _, err := db.conn.Exec(
		"UPDATE subscribers SET confirm_token = ?, confirm_sent_at = ?, confirmed_at = NULL WHERE id = ?",
		confirmToken, stamp, sub.ID,
	); err != nil {
		return SignupRequest{}, err
	}
	return SignupRequest{Subscriber: sub, ConfirmToken: confirmToken}, nil
}

// PendingByConfirmToken finds the signup a confirm link belongs to, if the
// link is still valid.
func (db *DB) PendingByConfirmToken(confirmToken string, now time.Time) (Subscriber, bool) {
	if confirmToken == "" {
		return Subscriber{}, false
	}
	var s Subscriber
	var rawCreated, rawSent string
	err := db.conn.QueryRow(
		"SELECT id, email, token, CAST(created_at AS TEXT), active, CAST(confirm_sent_at AS TEXT) FROM subscribers WHERE confirm_token = ?", confirmToken,
	).Scan(&s.ID, &s.Email, &s.Token, &rawCreated, &s.Active, &rawSent)
	if err != nil {
		return Subscriber{}, false
	}
	sent, err := parseFlexibleTime(rawSent)
	if err != nil || now.Sub(sent) > ConfirmLinkTTL {
		return Subscriber{}, false
	}
	s.CreatedAt, _ = parseFlexibleTime(rawCreated)
	s.Pending = !s.Active
	return s, true
}

// ConfirmSubscription turns a pending signup into an active subscriber. Each
// link works once, so an old confirm email can't restart alerts after the
// person unsubscribes.
func (db *DB) ConfirmSubscription(confirmToken string, now time.Time) (Subscriber, bool) {
	s, ok := db.PendingByConfirmToken(confirmToken, now)
	if !ok {
		return Subscriber{}, false
	}
	res, err := db.conn.Exec(
		"UPDATE subscribers SET active = 1, confirmed_at = ?, unsubscribed_at = NULL, confirm_token = NULL WHERE id = ? AND confirm_token = ?",
		now.Format(time.RFC3339), s.ID, confirmToken,
	)
	if err != nil {
		return Subscriber{}, false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Subscriber{}, false
	}
	s.Active, s.Pending = true, false
	return s, true
}

// UnsubscribeEmail marks a subscriber as inactive by their unique unsubscribe token.
func (db *DB) UnsubscribeEmail(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}

	now := time.Now()
	res, err := db.conn.Exec("UPDATE subscribers SET active = 0, unsubscribed_at = ? WHERE token = ? AND active = 1", now, token)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// SubscriberByToken looks up a subscriber, active or not, by unsubscribe token.
func (db *DB) SubscriberByToken(token string) (Subscriber, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return Subscriber{}, false
	}
	var s Subscriber
	var rawCreated string
	err := db.conn.QueryRow("SELECT id, email, token, CAST(created_at AS TEXT), active FROM subscribers WHERE token = ?", token).
		Scan(&s.ID, &s.Email, &s.Token, &rawCreated, &s.Active)
	if err != nil {
		return Subscriber{}, false
	}
	s.CreatedAt, _ = parseFlexibleTime(rawCreated)
	return s, true
}

// ActiveSubscribers returns all active email subscribers.
func (db *DB) ActiveSubscribers() ([]Subscriber, error) {
	rows, err := db.conn.Query("SELECT id, email, token, CAST(created_at AS TEXT), active FROM subscribers WHERE active = 1 ORDER BY id ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []Subscriber
	for rows.Next() {
		var s Subscriber
		var rawCreated string
		if err := rows.Scan(&s.ID, &s.Email, &s.Token, &rawCreated, &s.Active); err != nil {
			continue
		}
		s.CreatedAt, _ = parseFlexibleTime(rawCreated)
		list = append(list, s)
	}
	return list, nil
}

// AllSubscribers returns one page of email subscribers, newest first.
func (db *DB) AllSubscribers(limit, offset int) ([]Subscriber, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := db.conn.Query("SELECT id, email, token, CAST(created_at AS TEXT), active, (active = 0 AND confirmed_at IS NULL AND confirm_token IS NOT NULL) FROM subscribers ORDER BY id DESC LIMIT ? OFFSET ?", limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []Subscriber
	for rows.Next() {
		var s Subscriber
		var rawCreated string
		if err := rows.Scan(&s.ID, &s.Email, &s.Token, &rawCreated, &s.Active, &s.Pending); err != nil {
			continue
		}
		s.CreatedAt, _ = parseFlexibleTime(rawCreated)
		list = append(list, s)
	}
	return list, nil
}

// CountSubscribers returns the total number of email subscribers, active or not.
func (db *DB) CountSubscribers() (int, error) {
	var n int
	err := db.conn.QueryRow("SELECT COUNT(*) FROM subscribers").Scan(&n)
	return n, err
}

// DeactivateEmailSubscriber marks an email subscriber inactive by ID.
func (db *DB) DeactivateEmailSubscriber(id int64) error {
	now := time.Now()
	_, err := db.conn.Exec("UPDATE subscribers SET active = 0, unsubscribed_at = ? WHERE id = ?", now, id)
	return err
}

// ── Web Push Subscription Methods ──

// SavePushSubscription inserts or activates a browser push subscription.
func (db *DB) SavePushSubscription(endpoint, p256dh, auth string) error {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" || p256dh == "" || auth == "" {
		return fmt.Errorf("invalid push subscription fields")
	}

	now := time.Now()
	_, err := db.conn.Exec(`
		INSERT INTO push_subscriptions (endpoint, p256dh, auth, created_at, active)
		VALUES (?, ?, ?, ?, 1)
		ON CONFLICT(endpoint) DO UPDATE SET
			p256dh = excluded.p256dh,
			auth = excluded.auth,
			active = 1;
	`, endpoint, p256dh, auth, now)
	return err
}

// DeactivatePushSubscription marks a push endpoint as inactive.
func (db *DB) DeactivatePushSubscription(endpoint string) error {
	_, err := db.conn.Exec("UPDATE push_subscriptions SET active = 0 WHERE endpoint = ?", strings.TrimSpace(endpoint))
	return err
}

// ActivePushSubscriptions returns all active push subscriptions.
func (db *DB) ActivePushSubscriptions() ([]PushSubscription, error) {
	// created_at is read as text and parsed leniently: scanning it straight
	// into time.Time fails on any odd stored format, and that used to drop the
	// whole row, so the device silently stopped getting alerts.
	rows, err := db.conn.Query("SELECT id, endpoint, p256dh, auth, CAST(created_at AS TEXT), active FROM push_subscriptions WHERE active = 1 ORDER BY id ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []PushSubscription
	for rows.Next() {
		var p PushSubscription
		var rawCreated sql.NullString
		if err := rows.Scan(&p.ID, &p.Endpoint, &p.P256DH, &p.Auth, &rawCreated, &p.Active); err != nil {
			continue
		}
		p.CreatedAt, _ = parseFlexibleTime(rawCreated.String)
		list = append(list, p)
	}
	return list, rows.Err()
}

// ── App Settings (VAPID Keys & State) Methods ──

// GetSetting retrieves a key-value setting.
func (db *DB) GetSetting(key string) (string, error) {
	var val string
	err := db.conn.QueryRow("SELECT value FROM app_settings WHERE key = ?", key).Scan(&val)
	if err != nil {
		return "", err
	}
	return val, nil
}

// SetSetting saves or updates a key-value setting.
func (db *DB) SetSetting(key, value string) error {
	_, err := db.conn.Exec(`
		INSERT INTO app_settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value;
	`, key, value)
	return err
}

// ── JSON Legacy Importer ──

// ImportLegacyJSON imports subscribers, VAPID keys, and push endpoints from JSON if tables are empty.
func (db *DB) ImportLegacyJSON(subscribersJSONPath, vapidKeysJSONPath, pushSubsJSONPath string) {
	// 1. Import Email Subscribers
	var subCount int
	_ = db.conn.QueryRow("SELECT COUNT(*) FROM subscribers").Scan(&subCount)
	if subCount == 0 && subscribersJSONPath != "" {
		if data, err := os.ReadFile(subscribersJSONPath); err == nil {
			type legacySub struct {
				Email     string    `json:"email"`
				Token     string    `json:"token"`
				CreatedAt time.Time `json:"created_at"`
				Active    bool      `json:"active"`
			}
			var list []legacySub
			if err := json.Unmarshal(data, &list); err == nil {
				for _, s := range list {
					if s.Email != "" && s.Token != "" {
						_, _ = db.conn.Exec(
							"INSERT OR IGNORE INTO subscribers (email, token, created_at, active) VALUES (?, ?, ?, ?)",
							s.Email, s.Token, s.CreatedAt.Format(time.RFC3339), s.Active,
						)
					}
				}
			}
		}
	}

	// 2. Import VAPID Keys
	var vapidPub string
	_ = db.conn.QueryRow("SELECT value FROM app_settings WHERE key = 'vapid_public_key'").Scan(&vapidPub)
	if vapidPub == "" && vapidKeysJSONPath != "" {
		if data, err := os.ReadFile(vapidKeysJSONPath); err == nil {
			var keys struct {
				PublicKey  string `json:"public_key"`
				PrivateKey string `json:"private_key"`
			}
			if err := json.Unmarshal(data, &keys); err == nil && keys.PublicKey != "" && keys.PrivateKey != "" {
				_ = db.SetSetting("vapid_public_key", keys.PublicKey)
				_ = db.SetSetting("vapid_private_key", keys.PrivateKey)
			}
		}
	}

	// 3. Import Push Subscriptions
	var pushCount int
	_ = db.conn.QueryRow("SELECT COUNT(*) FROM push_subscriptions").Scan(&pushCount)
	if pushCount == 0 && pushSubsJSONPath != "" {
		if data, err := os.ReadFile(pushSubsJSONPath); err == nil {
			type legacyPush struct {
				Endpoint  string    `json:"endpoint"`
				P256DH    string    `json:"p256dh"`
				Auth      string    `json:"auth"`
				CreatedAt time.Time `json:"created_at"`
				Active    bool      `json:"active"`
			}
			var list []legacyPush
			if err := json.Unmarshal(data, &list); err == nil {
				for _, p := range list {
					if p.Endpoint != "" && p.P256DH != "" && p.Auth != "" {
						_, _ = db.conn.Exec(
							"INSERT OR IGNORE INTO push_subscriptions (endpoint, p256dh, auth, created_at, active) VALUES (?, ?, ?, ?, ?)",
							p.Endpoint, p.P256DH, p.Auth, p.CreatedAt, p.Active,
						)
					}
				}
			}
		}
	}
}

// ── Page Hits & Analytics ──

// PageHit represents an individual request hit.
type PageHit struct {
	ID        int64     `json:"id"`
	Path      string    `json:"path"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"user_agent"`
	Referer   string    `json:"referer"`
	CreatedAt time.Time `json:"created_at"`
}

// PathStat represents hit count for a specific path.
type PathStat struct {
	Path  string `json:"path"`
	Count int    `json:"count"`
}

// HitStats aggregates page view analytics.
type HitStats struct {
	TotalHits  int        `json:"total_hits"`
	HitsToday  int        `json:"hits_today"`
	Hits7Days  int        `json:"hits_7_days"`
	UniqueIPs  int        `json:"unique_ips"`
	TopPaths   []PathStat `json:"top_paths"`
	RecentHits []PageHit  `json:"recent_hits"`
}

// OverrideState captures the manual pub or secret pint settings.
type OverrideState struct {
	Mode       string    `json:"mode"` // "none", "secret_pint_stealth", "secret_pint_cheeky", "manual_pub"
	PubName    string    `json:"pub_name"`
	PubAddress string    `json:"pub_address"`
	ArrivedAt  string    `json:"arrived_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// RecordHit saves an incoming HTTP request into page_hits.
func (db *DB) RecordHit(path, ip, userAgent, referer string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		path = "/"
	}
	now := time.Now().UTC()
	_, err := db.conn.Exec(
		"INSERT INTO page_hits (path, ip, user_agent, referer, created_at) VALUES (?, ?, ?, ?, ?)",
		path, ip, userAgent, referer, now,
	)
	return err
}

// AnonymizeHits rewrites the ip and referer of stored page hits with ipFn and
// refFn, touching only rows that change. It returns how many rows changed.
func (db *DB) AnonymizeHits(ipFn, refFn func(string) string) (int64, error) {
	rows, err := db.conn.Query("SELECT id, ip, referer FROM page_hits")
	if err != nil {
		return 0, err
	}
	type change struct {
		id      int64
		ip, ref string
	}
	var changes []change
	for rows.Next() {
		var id int64
		var ip, ref string
		if err := rows.Scan(&id, &ip, &ref); err != nil {
			rows.Close()
			return 0, err
		}
		newIP, newRef := ipFn(ip), refFn(ref)
		if newIP != ip || newRef != ref {
			changes = append(changes, change{id, newIP, newRef})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(changes) == 0 {
		return 0, nil
	}
	tx, err := db.conn.Begin()
	if err != nil {
		return 0, err
	}
	for _, c := range changes {
		if _, err := tx.Exec("UPDATE page_hits SET ip = ?, referer = ? WHERE id = ?", c.ip, c.ref, c.id); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(changes)), nil
}

// PruneHits deletes page hits recorded before cutoff and returns how many were removed.
func (db *DB) PruneHits(cutoff time.Time) (int64, error) {
	res, err := db.conn.Exec("DELETE FROM page_hits WHERE created_at < ?", cutoff.UTC())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// GetHitStats returns aggregated metrics and recent hits.
func (db *DB) GetHitStats() (HitStats, error) {
	var stats HitStats
	now := time.Now().UTC()
	startOfToday := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	sevenDaysAgo := now.AddDate(0, 0, -7)

	// 1. Total hits
	_ = db.conn.QueryRow("SELECT COUNT(*) FROM page_hits").Scan(&stats.TotalHits)

	// 2. Hits today
	_ = db.conn.QueryRow("SELECT COUNT(*) FROM page_hits WHERE created_at >= ?", startOfToday).Scan(&stats.HitsToday)

	// 3. Hits last 7 days
	_ = db.conn.QueryRow("SELECT COUNT(*) FROM page_hits WHERE created_at >= ?", sevenDaysAgo).Scan(&stats.Hits7Days)

	// 4. Unique IPs
	_ = db.conn.QueryRow("SELECT COUNT(DISTINCT ip) FROM page_hits WHERE ip != ''").Scan(&stats.UniqueIPs)

	// 5. Top paths (limit 10)
	rows, err := db.conn.Query("SELECT path, COUNT(*) as cnt FROM page_hits GROUP BY path ORDER BY cnt DESC LIMIT 10")
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var p PathStat
			if err := rows.Scan(&p.Path, &p.Count); err == nil {
				stats.TopPaths = append(stats.TopPaths, p)
			}
		}
	}

	// 6. Recent hits (limit 25)
	rRows, err := db.conn.Query("SELECT id, path, ip, user_agent, referer, created_at FROM page_hits ORDER BY id DESC LIMIT 25")
	if err == nil {
		defer rRows.Close()
		for rRows.Next() {
			var h PageHit
			if err := rRows.Scan(&h.ID, &h.Path, &h.IP, &h.UserAgent, &h.Referer, &h.CreatedAt); err == nil {
				stats.RecentHits = append(stats.RecentHits, h)
			}
		}
	}

	return stats, nil
}

// GetOverrideState retrieves the current manual override or secret pint mode from app_settings.
func (db *DB) GetOverrideState() (OverrideState, error) {
	mode, _ := db.GetSetting("override_mode")
	if mode == "" {
		mode = "none"
	}
	pubName, _ := db.GetSetting("override_pub_name")
	pubAddress, _ := db.GetSetting("override_pub_address")
	arrivedAt, _ := db.GetSetting("override_arrived_at")
	updatedStr, _ := db.GetSetting("override_updated_at")

	var updatedAt time.Time
	if updatedStr != "" {
		updatedAt, _ = time.Parse(time.RFC3339, updatedStr)
	}

	return OverrideState{
		Mode:       mode,
		PubName:    pubName,
		PubAddress: pubAddress,
		ArrivedAt:  arrivedAt,
		UpdatedAt:  updatedAt,
	}, nil
}

// SetOverrideState saves or updates the override settings.
func (db *DB) SetOverrideState(state OverrideState) error {
	if state.Mode == "" {
		state.Mode = "none"
	}
	now := time.Now().UTC()
	if state.UpdatedAt.IsZero() {
		state.UpdatedAt = now
	}

	if err := db.SetSetting("override_mode", state.Mode); err != nil {
		return err
	}
	if err := db.SetSetting("override_pub_name", state.PubName); err != nil {
		return err
	}
	if err := db.SetSetting("override_pub_address", state.PubAddress); err != nil {
		return err
	}
	if err := db.SetSetting("override_arrived_at", state.ArrivedAt); err != nil {
		return err
	}
	return db.SetSetting("override_updated_at", state.UpdatedAt.Format(time.RFC3339))
}

// ClearOverrideState resets any override to normal mode.
func (db *DB) ClearOverrideState() error {
	return db.SetOverrideState(OverrideState{
		Mode:      "none",
		UpdatedAt: time.Now().UTC(),
	})
}

// PubVisit is one recorded arrival at a pub.
type PubVisit struct {
	PubName   string
	ArrivedAt time.Time
}

// RecordPubVisit saves an arrival at a pub.
func (db *DB) RecordPubVisit(pubName string, arrivedAt time.Time) error {
	pubName = strings.TrimSpace(pubName)
	if pubName == "" {
		return nil
	}
	_, err := db.conn.Exec(
		"INSERT INTO pub_visits (pub_name, arrived_at) VALUES (?, ?)",
		pubName, arrivedAt.UTC(),
	)
	return err
}

// PubVisits returns every recorded arrival, oldest first.
func (db *DB) PubVisits() ([]PubVisit, error) {
	rows, err := db.conn.Query("SELECT pub_name, arrived_at FROM pub_visits ORDER BY arrived_at")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var visits []PubVisit
	for rows.Next() {
		var v PubVisit
		if err := rows.Scan(&v.PubName, &v.ArrivedAt); err != nil {
			return nil, err
		}
		visits = append(visits, v)
	}
	return visits, rows.Err()
}
