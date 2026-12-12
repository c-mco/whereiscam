package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadEnvFile(t *testing.T) {
	tempDir := t.TempDir()
	envPath := filepath.Join(tempDir, "test.env")

	content := `
# Comment line
HASS_URL=https://test.local/
PORT=9999
QUOTED_VAL="quoted string"
SINGLE_QUOTED='single quoted'
EMPTY_LINE=
`
	if err := os.WriteFile(envPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test env file: %v", err)
	}

	// Ensure clean env for test
	os.Unsetenv("HASS_URL")
	os.Unsetenv("PORT")
	os.Unsetenv("QUOTED_VAL")
	os.Unsetenv("SINGLE_QUOTED")

	if err := LoadEnvFile(envPath); err != nil {
		t.Fatalf("LoadEnvFile returned error: %v", err)
	}

	if got := os.Getenv("PORT"); got != "9999" {
		t.Errorf("expected PORT=9999, got %q", got)
	}
	if got := os.Getenv("QUOTED_VAL"); got != "quoted string" {
		t.Errorf("expected QUOTED_VAL='quoted string', got %q", got)
	}
	if got := os.Getenv("SINGLE_QUOTED"); got != "single quoted" {
		t.Errorf("expected SINGLE_QUOTED='single quoted', got %q", got)
	}
}

func TestLoad(t *testing.T) {
	t.Setenv("HASS_TOKEN", "test-token-123")
	t.Setenv("HASS_URL", "https://fitz.example.com/")
	t.Setenv("PORT", "3000")
	t.Setenv("CACHE_TTL_SECONDS", "45")
	t.Setenv("PUB_ZONES", "zone.the_vic, zone.the_union")
	t.Setenv("ADMIN_PASSWORD", "supersecret123")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if cfg.BindAddr != "" {
		t.Errorf("expected BindAddr to default to all interfaces, got %q", cfg.BindAddr)
	}

	if cfg.AdminPassword != "supersecret123" {
		t.Errorf("expected AdminPassword 'supersecret123', got %q", cfg.AdminPassword)
	}

	if cfg.HassURL != "https://fitz.example.com" {
		t.Errorf("expected trimmed HassURL, got %q", cfg.HassURL)
	}
	if cfg.HassToken != "test-token-123" {
		t.Errorf("expected HassToken 'test-token-123', got %q", cfg.HassToken)
	}
	if cfg.Port != "3000" {
		t.Errorf("expected Port '3000', got %q", cfg.Port)
	}
	if cfg.CacheTTL != 45*time.Second {
		t.Errorf("expected CacheTTL 45s, got %v", cfg.CacheTTL)
	}
	if len(cfg.PubZones) != 2 || cfg.PubZones[0] != "zone.the_vic" || cfg.PubZones[1] != "zone.the_union" {
		t.Errorf("unexpected PubZones: %v", cfg.PubZones)
	}
}

func TestLoadMissingToken(t *testing.T) {
	os.Unsetenv("HASS_TOKEN")
	_, err := Load()
	if err == nil {
		t.Error("expected error when HASS_TOKEN is missing, got nil")
	}
}

func TestPrereleaseNeedsItsOwnDatabase(t *testing.T) {
	dir := t.TempDir()
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HASS_TOKEN", "x")
	t.Setenv("WHEREIS_ROLE", "prerelease")

	t.Setenv("DB_PATH", "")
	if _, err := Load(); err == nil {
		t.Fatal("pre-release without DB_PATH should be refused")
	}
	t.Setenv("DB_PATH", "data/whereiscam.db")
	if _, err := Load(); err == nil {
		t.Fatal("pre-release on production's database should be refused")
	}
	if err := os.WriteFile(".env", []byte("DB_PATH=\"/srv/prod.db\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DB_PATH", "/srv/prod.db")
	if _, err := Load(); err == nil {
		t.Fatal("pre-release on the DB_PATH from .env should be refused")
	}
	t.Setenv("DB_PATH", "data/prerelease/whereiscam.db")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("pre-release with its own database: %v", err)
	}
	if cfg.Role != RolePrerelease || cfg.LeaderLockPath != "data/prerelease/leader.lock" {
		t.Fatalf("unexpected config: role=%q lock=%q", cfg.Role, cfg.LeaderLockPath)
	}

	t.Setenv("WHEREIS_ROLE", "staging")
	if _, err := Load(); err == nil {
		t.Fatal("an unknown role should be refused")
	}
}

func TestDashboardHost(t *testing.T) {
	cases := []struct {
		base, dash, want string
	}{
		{"https://whereis.cam", "https://whereis.itspartyti.me", "whereis.itspartyti.me"},
		{"https://whereis.cam", "https://Whereis.ItsPartyTi.me/", "whereis.itspartyti.me"},
		// Dashboard on the public host (the default): no host check, or the
		// one host there is would lock Cam out.
		{"https://whereis.cam", "https://whereis.cam", ""},
		{"https://whereis.cam", "", ""},
	}
	for _, tc := range cases {
		c := &Config{BaseURL: tc.base, DashboardURL: tc.dash}
		if got := c.DashboardHost(); got != tc.want {
			t.Errorf("base %q dash %q: got %q, want %q", tc.base, tc.dash, got, tc.want)
		}
	}
}

func TestLoadPubLineSettings(t *testing.T) {
	t.Chdir(t.TempDir()) // no stray .env
	t.Setenv("HASS_TOKEN", "test-token")
	t.Setenv("PUB_LINES_URL", "")
	t.Setenv("WORK_ZONES", "")
	t.Setenv("BUSY_CALENDARS", "")
	t.Setenv("PUB_LINES_REFRESH_MINUTES", "")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PubLinesURL != "https://raw.githubusercontent.com/c-mco/whereiscam/publines/publines.txt" {
		t.Errorf("default PubLinesURL = %q", cfg.PubLinesURL)
	}
	if cfg.PubLinesRefresh != 10*time.Minute {
		t.Errorf("default PubLinesRefresh = %s", cfg.PubLinesRefresh)
	}
	if len(cfg.WorkZones) != 1 || cfg.WorkZones[0] != "zone.work" {
		t.Errorf("default WorkZones = %q", cfg.WorkZones)
	}
	if len(cfg.BusyCalendars) != 0 {
		t.Errorf("busy calendars should be off by default, got %q", cfg.BusyCalendars)
	}

	t.Setenv("PUB_LINES_URL", "OFF")
	t.Setenv("WORK_ZONES", "zone.origin, Origin")
	t.Setenv("BUSY_CALENDARS", "calendar.cam_busy")
	t.Setenv("PUB_LINES_REFRESH_MINUTES", "30")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PubLinesURL != "" {
		t.Errorf("PUB_LINES_URL=off left %q", cfg.PubLinesURL)
	}
	if cfg.PubLinesRefresh != 30*time.Minute {
		t.Errorf("PubLinesRefresh = %s", cfg.PubLinesRefresh)
	}
	if len(cfg.WorkZones) != 2 || cfg.WorkZones[1] != "Origin" {
		t.Errorf("WorkZones = %q", cfg.WorkZones)
	}
	if len(cfg.BusyCalendars) != 1 || cfg.BusyCalendars[0] != "calendar.cam_busy" {
		t.Errorf("BusyCalendars = %q", cfg.BusyCalendars)
	}
}
