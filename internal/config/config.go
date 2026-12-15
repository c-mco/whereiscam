package config

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config holds runtime configuration for whereis.cam.
type Config struct {
	HassURL      string
	HassToken    string
	PersonEntity string
	Port         string
	// BindAddr is the interface to listen on; empty means all interfaces.
	// Set to 127.0.0.1 when only a local reverse proxy should reach the app.
	BindAddr        string
	CacheTTL        time.Duration
	PubZones        []string
	PubIconKeywords []string
	ResendAPIKey    string
	ResendFrom      string
	SubscribersPath string
	BaseURL         string
	PushSubsPath    string
	VAPIDKeysPath   string
	MinDwellTime    time.Duration
	DBPath          string
	AdminPassword   string
	// TrustedProxies lists IPs or CIDRs of reverse proxies (e.g. Authelia) whose
	// Remote-User and client-IP headers are honoured. Empty means trust none.
	TrustedProxies []string
	// InviteNotifyService is the Home Assistant notify service that beer
	// invites go to, e.g. notify.mobile_app_cams_iphone. Empty turns the
	// invite button off.
	InviteNotifyService string
	// DashboardURL is where Cam opens the dashboard (it may sit behind
	// Authelia on another host). Invite notifications link to it.
	DashboardURL string
	// Role is "production" (default) or "prerelease" (pr.whereis.cam: its
	// own database, sends nothing, banner, hidden from search engines).
	Role string
	// ProductionDBPath is production's database. Pre-release reads the
	// dashboard override (secret pint modes) from it, read-only, so
	// pr.whereis.cam hides Cam whenever whereis.cam does
	// (PRODUCTION_DB_PATH; defaults to .env's DB_PATH, then
	// data/whereiscam.db).
	ProductionDBPath string
	// LeaderLockPath is the lock file that picks which copy runs the
	// background work when two production copies share the database during
	// a deploy. Defaults to leader.lock next to the database.
	LeaderLockPath string
	// ProxyAuthSecret, when set, must arrive as X-Proxy-Auth alongside
	// Remote-User before the dashboard believes it. nginx adds it on the
	// dashboard vhost only.
	ProxyAuthSecret string
	// AllowMockPreview lets anyone see the ?mock=pub preview. For local
	// development; production leaves it off.
	AllowMockPreview bool
	// PubLinesToken is the bearer token for the private /api/lines
	// endpoints (PUB_LINES_TOKEN). Empty, or under 32 characters, keeps them
	// off.
	PubLinesToken string
	// WorkZones are Home Assistant zones (entity IDs or names) where Cam
	// is at work, for the work lines (WORK_ZONES).
	WorkZones []string
	// BusyCalendars are Home Assistant calendar entities; while one has an
	// event on, the busy lines show (BUSY_CALENDARS). Only on/off is read.
	BusyCalendars []string
}

// Roles a copy of the app can run as (WHEREIS_ROLE).
const (
	RoleProduction = "production"
	RolePrerelease = "prerelease"
)

// Load reads configuration from environment variables, optionally loading from
// .env or other env files first.
func Load() (*Config, error) {
	// Attempt loading .env if present (non-fatal if missing)
	_ = LoadEnvFile(".env")

	cfg := &Config{
		HassURL:         getEnv("HASS_URL", "https://fitz.itspartyti.me"),
		HassToken:       getEnv("HASS_TOKEN", ""),
		PersonEntity:    getEnv("PERSON_ENTITY", "person.cam"),
		Port:            getEnv("PORT", "8080"),
		BindAddr:        getEnv("BIND_ADDR", ""),
		CacheTTL:        15 * time.Second,
		PubIconKeywords: []string{"glass", "beer", "mug", "wine", "pub", "bar", "cocktail", "liquor"},
		ResendAPIKey:    getEnv("RESEND_API_KEY", ""),
		ResendFrom:      getEnv("RESEND_FROM", "Cam's Pub Radar <alerts@whereis.cam>"),
		SubscribersPath: getEnv("SUBSCRIBERS_PATH", "data/subscribers.json"),
		BaseURL:         getEnv("BASE_URL", "https://whereis.cam"),
		PushSubsPath:    getEnv("PUSH_SUBS_PATH", "data/push_subscriptions.json"),
		VAPIDKeysPath:   getEnv("VAPID_KEYS_PATH", "data/vapid_keys.json"),
		MinDwellTime:    5 * time.Minute,
		DBPath:          getEnv("DB_PATH", "data/whereiscam.db"),
		AdminPassword:   getEnv("ADMIN_PASSWORD", getEnv("DASHBOARD_PASSWORD", "")),

		InviteNotifyService: getEnv("INVITE_NOTIFY_SERVICE", ""),
		ProxyAuthSecret:     getEnv("PROXY_AUTH_SECRET", ""),
		AllowMockPreview:    getEnv("ALLOW_MOCK_PREVIEW", "") == "1",

		PubLinesToken: getEnv("PUB_LINES_TOKEN", ""),
		WorkZones:     splitAndTrim(getEnv("WORK_ZONES", "zone.work"), ","),
		BusyCalendars: splitAndTrim(getEnv("BUSY_CALENDARS", ""), ","),
	}
	cfg.DashboardURL = strings.TrimRight(getEnv("DASHBOARD_URL", cfg.BaseURL), "/")
	cfg.Role = strings.ToLower(strings.TrimSpace(getEnv("WHEREIS_ROLE", RoleProduction)))
	cfg.LeaderLockPath = getEnv("LEADER_LOCK", filepath.Join(filepath.Dir(cfg.DBPath), "leader.lock"))

	if ttlStr := os.Getenv("CACHE_TTL_SECONDS"); ttlStr != "" {
		if ttlSec, err := strconv.Atoi(strings.TrimSpace(ttlStr)); err == nil && ttlSec >= 0 {
			cfg.CacheTTL = time.Duration(ttlSec) * time.Second
		}
	}

	if zonesStr := os.Getenv("PUB_ZONES"); zonesStr != "" {
		cfg.PubZones = splitAndTrim(zonesStr, ",")
	}

	if keywordsStr := os.Getenv("PUB_ICON_KEYWORDS"); keywordsStr != "" {
		cfg.PubIconKeywords = splitAndTrim(keywordsStr, ",")
	}

	if proxiesStr := os.Getenv("TRUSTED_PROXIES"); proxiesStr != "" {
		cfg.TrustedProxies = splitAndTrim(proxiesStr, ",")
	}

	// Clean trailing slash from HassURL
	cfg.HassURL = strings.TrimRight(cfg.HassURL, "/")

	switch cfg.Role {
	case RoleProduction:
	case RolePrerelease:
		if err := checkPrereleaseDB(cfg.DBPath); err != nil {
			return nil, err
		}
		cfg.ProductionDBPath = os.Getenv("PRODUCTION_DB_PATH")
		if cfg.ProductionDBPath == "" {
			cfg.ProductionDBPath = productionDBPath
			if v, ok := readEnvFileValue(".env", "DB_PATH"); ok && v != "" {
				cfg.ProductionDBPath = v
			}
		}
	default:
		return nil, fmt.Errorf("WHEREIS_ROLE must be %q or %q, not %q", RoleProduction, RolePrerelease, cfg.Role)
	}

	if cfg.HassToken == "" {
		return nil, fmt.Errorf("HASS_TOKEN is required. Set it in .env or via environment variables")
	}

	return cfg, nil
}

// DashboardHost is the host name Remote-User sign-ins are accepted on: the
// dashboard's own host when it lives apart from the public site, otherwise ""
// (no host check), so a single-host setup keeps working.
func (c *Config) DashboardHost() string {
	dash, err := url.Parse(c.DashboardURL)
	if err != nil || dash.Hostname() == "" {
		return ""
	}
	base, err := url.Parse(c.BaseURL)
	if err == nil && strings.EqualFold(base.Hostname(), dash.Hostname()) {
		return ""
	}
	return strings.ToLower(dash.Hostname())
}

// LoadEnvFile parses a simple KEY=VALUE formatted file and sets env variables
// if they are not already set in the current process environment.
func LoadEnvFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])

		// Strip optional outer matching quotes
		if (strings.HasPrefix(val, "\"") && strings.HasSuffix(val, "\"")) ||
			(strings.HasPrefix(val, "'") && strings.HasSuffix(val, "'")) {
			if len(val) >= 2 {
				val = val[1 : len(val)-1]
			}
		}

		// Only set if not already defined in environment
		if _, exists := os.LookupEnv(key); !exists {
			os.Setenv(key, val)
		}
	}

	return scanner.Err()
}

func getEnv(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

func splitAndTrim(s, sep string) []string {
	parts := strings.Split(s, sep)
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

// productionDBPath is where production keeps its database (DB_PATH's
// default).
const productionDBPath = "data/whereiscam.db"

// checkPrereleaseDB refuses a pre-release copy that would open production's
// database: it must name its own with DB_PATH. It checks the default path and
// any DB_PATH in .env (which production reads).
func checkPrereleaseDB(dbPath string) error {
	if os.Getenv("DB_PATH") == "" {
		return fmt.Errorf("WHEREIS_ROLE=prerelease needs its own DB_PATH, so it can't touch production's database")
	}
	prod := []string{productionDBPath}
	if v, ok := readEnvFileValue(".env", "DB_PATH"); ok && v != "" {
		prod = append(prod, v)
	}
	mine, err := filepath.Abs(dbPath)
	if err != nil {
		return err
	}
	for _, p := range prod {
		if abs, err := filepath.Abs(p); err == nil && filepath.Clean(abs) == filepath.Clean(mine) {
			return fmt.Errorf("WHEREIS_ROLE=prerelease must not use production's database (%s)", p)
		}
	}
	return nil
}

// readEnvFileValue reads one key from a KEY=VALUE file without touching the
// process environment.
func readEnvFileValue(path, key string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") || strings.TrimSpace(k) != key {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		return v, true
	}
	return "", false
}
