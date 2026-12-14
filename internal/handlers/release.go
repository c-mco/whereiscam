package handlers

import (
	"encoding/json"
	"net/http"
)

// Build says which build this process is and where it runs.
type Build struct {
	// Version is the git commit the binary was built from ("dev" locally).
	Version string
	// Prerelease is true for the copy at pr.whereis.cam: its own database,
	// no alerts, no sign-ups and a banner. Both copies are hidden from search.
	Prerelease bool
}

// ShortVersion is the first 7 characters of the commit.
func (b Build) ShortVersion() string {
	if len(b.Version) > 7 {
		return b.Version[:7]
	}
	if b.Version == "" {
		return "dev"
	}
	return b.Version
}

// Role names the copy in /health.
func (b Build) Role() string {
	if b.Prerelease {
		return "prerelease"
	}
	return "production"
}

// SetBuild records which build this is. Call it before Handler.
func (s *Server) SetBuild(b Build) { s.build = b }

// SetLeaderCheck tells /health whether this copy runs the background work
// (alerts, invite buttons). Only one copy does at a time during a deploy.
func (s *Server) SetLeaderCheck(leading func() bool) { s.leading = leading }

type healthResponse struct {
	Status     string `json:"status"`
	Version    string `json:"version"`
	Role       string `json:"role"`
	Background bool   `json:"background"`
}

// handleHealth answers the deploy script. It reports the commit so a deploy
// can tell the new build from the old one, and whether this copy holds the
// background work.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	version := s.build.Version
	if version == "" {
		version = "dev"
	}
	_ = json.NewEncoder(w).Encode(healthResponse{
		Status:     "ok",
		Version:    version,
		Role:       s.build.Role(),
		Background: s.leading != nil && s.leading(),
	})
}

// robotsTag goes on every response, production and pre-release alike.
const robotsTag = "noindex, nofollow, noarchive"

// hideFromSearch wraps the whole site. The page shows where Cam is, so it
// stays out of search engines and archives: every response says noindex, and
// robots.txt asks crawlers to stay away.
func hideFromSearch(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Robots-Tag", robotsTag)
		if r.URL.Path == "/robots.txt" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "public, max-age=86400")
			_, _ = w.Write([]byte("User-agent: *\nDisallow: /\n"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// prereleaseGuard wraps the whole site on pr.whereis.cam. Everything that
// would reach a person (sign-ups, push, invites, test alerts) is a POST, so
// pre-release refuses every request that isn't a read.
func prereleaseGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"success": false,
				"error":   "This is the pre-release copy, so sign-ups, alerts and invites are switched off. Use whereis.cam for the real thing.",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}
