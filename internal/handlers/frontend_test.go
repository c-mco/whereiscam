package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"whereis.cam/internal/homeassistant"
	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
)

func get(t *testing.T, srv *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestStaticCacheControl(t *testing.T) {
	etags := map[string]string{
		"style.css":                   `"abc123"`,
		"fonts/calistoga-latin.woff2": `"f00"`,
	}
	cases := []struct {
		path, v, want string
	}{
		{"style.css", "abc123", immutableCache},
		{"style.css", "stale", "no-cache"},
		{"style.css", "", "no-cache"},
		{"missing.css", "abc123", "no-cache"},
		{"fonts/calistoga-latin.woff2", "", immutableCache},
		{"favicon.svg", "", "no-cache"},
	}
	for _, c := range cases {
		if got := staticCacheControl(c.path, c.v, etags); got != c.want {
			t.Errorf("staticCacheControl(%q, %q) = %q, want %q", c.path, c.v, got, c.want)
		}
	}
}

// The page links the stylesheet by content hash, and that URL (only that
// URL) may be cached for a year, so a deploy reaches returning visitors at
// once while repeat views skip the round trip to the server.
func TestIndexLinksVersionedStylesheet(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}
	defer mockHA.Close()

	// The public page has its own stylesheet; the dashboard keeps style.css.
	for page, sheet := range map[string]string{"/": "home", "/dashboard": "style"} {
		body := get(t, srv, page).Body.String()
		if !regexp.MustCompile(`href="/static/` + sheet + `\.css\?v=[0-9a-f]{16}"`).MatchString(body) {
			t.Errorf("%s: expected a versioned %s.css link, got none", page, sheet)
		}
	}

	body := get(t, srv, "/").Body.String()
	href := regexp.MustCompile(`/static/home\.css\?v=[0-9a-f]{16}`).FindString(body)

	rec := get(t, srv, href)
	if rec.Code != http.StatusOK {
		t.Fatalf("versioned stylesheet: expected 200, got %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != immutableCache {
		t.Errorf("versioned stylesheet: Cache-Control = %q, want %q", cc, immutableCache)
	}

	if cc := get(t, srv, "/static/style.css?v=0000000000000000").Header().Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("stale version must revalidate, got Cache-Control %q", cc)
	}
	if cc := get(t, srv, "/static/style.css").Header().Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("unversioned stylesheet must revalidate, got Cache-Control %q", cc)
	}
	if cc := get(t, srv, "/static/fonts/calistoga-latin.woff2").Header().Get("Cache-Control"); cc != immutableCache {
		t.Errorf("font: Cache-Control = %q, want %q", cc, immutableCache)
	}
}

// When Home Assistant can't be reached the page must not tell visitors Cam
// isn't at a pub: it doesn't know.
func TestIndexSaysOfflineWhenHomeAssistantIsDown(t *testing.T) {
	deadHA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer deadHA.Close()

	store, _ := storage.Open(filepath.Join(os.TempDir(), fmt.Sprintf("test_whereis_offline_%d.db", time.Now().UnixNano())))
	srv, err := NewServer(homeassistant.NewClient(deadHA.URL, "dummy-token", 2*time.Second), pub.NewDetector("person.cam", nil, nil), nil, nil, store, "cam")
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}

	rec := get(t, srv, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Can&#39;t see Cam right now.", "Radar Offline", "const pageOffline = true;"} {
		if !strings.Contains(body, want) {
			t.Errorf("offline page: expected %q", want)
		}
	}
	if strings.Contains(body, "not at a pub") {
		t.Errorf("offline page must not claim Cam is not at a pub")
	}
}

func TestIndexAccessibilityAndSharingMarkup(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatalf("failed to create server: %v", err)
	}
	defer mockHA.Close()

	body := get(t, srv, "/").Body.String()
	for _, want := range []string{
		// Maps chooser is a real modal dialog, named by the pub.
		`role="dialog" aria-modal="true" aria-labelledby="sheet-pub-name"`,
		// Its keyboard handling: Escape closes, focus moves in and back.
		`e.key === "Escape"`,
		`setBackgroundInert(true)`,
		`sheetOpener.focus()`,
		// The coaster is the home link, named for screen readers.
		`<a href="/" class="coaster-frame not-at-pub" aria-label="whereis.cam home"`,
		// Section titles are headings for screen reader navigation.
		`<h2 class="panel-title haunts-header" id="haunts-title">`,
		`<h2 class="panel-title alert-header" id="alerts-title">`,
		// Check-again results are announced.
		`id="status-subtext" aria-live="polite"`,
		// Times stay in Melbourne time with a zone label.
		`timeZone: "Australia/Melbourne"`,
		// Polling pauses in background tabs.
		`"visibilitychange"`,
		// A status change doesn't reload under someone filling in an invite.
		`const inviting = inviteForm && !inviteForm.hidden;`,
		// Link previews when shared.
		`<meta property="og:title" content="Where's Cam?">`,
		`<meta name="twitter:card" content="summary">`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("index: expected %q", want)
		}
	}
	if strings.Contains(body, "toLocaleTimeString") {
		t.Errorf("index: last-sweep time must not use the visitor's locale and zone")
	}

	srv.SetAllowMockPreview(true)
	atPub := get(t, srv, "/?mock=pub").Body.String()
	if !strings.Contains(atPub, `<meta property="og:title" content="Cam is at The Grandview!">`) {
		t.Errorf("at-pub page: expected og:title naming the pub")
	}
	if !strings.Contains(atPub, `<a href="/" class="coaster-frame at-pub" aria-label="whereis.cam home"`) {
		t.Errorf("at-pub page: expected the coaster to be the home link")
	}
}

// The pub name is sized by its longest word so it fits on a phone.
func TestLongestWordLen(t *testing.T) {
	for in, want := range map[string]int{
		"The Vic":         3,
		"CoConspirators":  14,
		"Comedy Republic": 8,
		"Café Gigi":       4,
		"":                0,
	} {
		if got := longestWordLen(in); got != want {
			t.Errorf("longestWordLen(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestHeroSubtextHoldsItsSpace(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	css := get(t, srv, "/static/home.css").Body.String()
	for _, want := range []string{"min-height: calc(3 * 1.45em);", "min-height: calc(2 * 1.45em);"} {
		if !strings.Contains(css, want) {
			t.Errorf("the hero subtext should reserve room so the button doesn't jump: missing %q", want)
		}
	}
}

func TestNoHeaderBarButOfflineStillShows(t *testing.T) {
	srv, _ := inviteServer(t, "home", []string{"zone.home"})
	body := get(t, srv, "/").Body.String()
	if strings.Contains(body, "<header") || strings.Contains(body, "Brunswick, VIC") {
		t.Error("the header bar is gone: the hero opens the page")
	}
	if !strings.Contains(body, `<a href="/" class="coaster-frame not-at-pub" aria-label="whereis.cam home"`) {
		t.Error("the coaster icon should be the home link now the wordmark's gone")
	}
	if !strings.Contains(body, `<main class="saloon-container"`) {
		t.Error("the page should still have its main landmark")
	}

	srv.hassClient = homeassistant.NewClient("http://127.0.0.1:1", "token", 200*time.Millisecond)
	offline := get(t, srv, "/").Body.String()
	if !strings.Contains(offline, "Radar Offline") {
		t.Error("with the header gone, the hero's badge still says the radar's offline")
	}
	if strings.Count(offline, `class="coaster-frame`) != 1 || strings.Count(offline, `aria-label="whereis.cam home"`) != 1 {
		t.Error("exactly one coaster home link should render")
	}
}
