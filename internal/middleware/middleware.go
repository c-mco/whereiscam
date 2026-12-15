package middleware

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"whereis.cam/internal/storage"
)

type responseWriter struct {
	http.ResponseWriter
	statusCode int
}

func (rw *responseWriter) WriteHeader(code int) {
	rw.statusCode = code
	rw.ResponseWriter.WriteHeader(code)
}

// Logging logs request method, path, remote address, status code, and duration.
func Logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		wrapped := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}

		next.ServeHTTP(wrapped, r)

		duration := time.Since(start)
		log.Printf("%s %s %d %s %s", r.Method, r.URL.Path, wrapped.statusCode, duration, r.RemoteAddr)
	})
}

type nonceKey struct{}

// Nonce returns the per-request CSP nonce that SecurityHeaders put on the
// request, or "" outside that middleware (in tests, say). Inline <script>
// tags must carry it, or the browser refuses to run them.
func Nonce(r *http.Request) string {
	n, _ := r.Context().Value(nonceKey{}).(string)
	return n
}

// contentSecurityPolicy is the page policy. Scripts run only from this site,
// from inline tags carrying the request's nonce, and Cloudflare's analytics
// beacon (Cloudflare injects it at the edge). Styles stay 'unsafe-inline'
// because the templates use style attributes; that allows CSS, not script.
func contentSecurityPolicy(nonce string) string {
	return strings.Join([]string{
		"default-src 'self'",
		"script-src 'self' 'nonce-" + nonce + "' https://static.cloudflareinsights.com",
		"style-src 'self' 'unsafe-inline'",
		"img-src 'self' data:",
		"font-src 'self'",
		"connect-src 'self' https://cloudflareinsights.com",
		"manifest-src 'self'",
		"worker-src 'self'",
		"object-src 'none'",
		"base-uri 'none'",
		"form-action 'self'",
		"frame-ancestors 'none'",
	}, "; ")
}

// SecurityHeaders applies baseline HTTP security headers, including a
// Content-Security-Policy with a fresh nonce for every request.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		// URL-safe alphabet: html/template would escape a "+" in the attribute.
		nonce := base64.RawURLEncoding.EncodeToString(b)

		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy(nonce))
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), nonceKey{}, nonce)))
	})
}

// MaxRequestBody is the most any request body may be. Every endpoint takes a
// small JSON object or form, so anything bigger is refused before a handler
// reads it.
const MaxRequestBody = 64 << 10

// LimitBody caps request bodies at MaxRequestBody.
func LimitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > MaxRequestBody {
			http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBody)
		next.ServeHTTP(w, r)
	})
}

// SameOrigin refuses state-changing requests (POST and friends) that a
// browser made from another site, using Sec-Fetch-Site or, failing that,
// Origin. That includes sibling *.itspartyti.me sites, which share the
// Authelia login cookie. Requests with neither header (mail apps' one-click
// unsubscribe, curl) still get through.
func SameOrigin(next http.Handler) http.Handler {
	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"success":false,"error":"Cross-site request refused"}`))
	}))
	return cop.Handler(next)
}

// Recoverer catches panics and returns a 500 error instead of terminating the server.
func Recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic recovered: %v", rec)
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

const (
	hitQueueSize  = 512
	hitRetention  = 30 * 24 * time.Hour
	hitPruneEvery = 6 * time.Hour
)

type hitRecord struct {
	path, ip, ua, ref string
}

// HitTracker records successful non-static, non-API page requests into SQLite.
// Hits are handed to a single background writer through a bounded queue and
// dropped when it is full, so request bursts never pile up on SQLite's writer.
// Hits older than hitRetention are pruned periodically. Addresses are cut down
// to their network (see anonymizeIP) and referrers to their site before they're
// stored: the dashboard only needs rough counts, and a log of exactly who looked
// at a page about where Cam is shouldn't exist.
func HitTracker(db *storage.DB) func(http.Handler) http.Handler {
	var queue chan hitRecord
	if db != nil {
		queue = make(chan hitRecord, hitQueueSize)
		go runHitWriter(db, queue)
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			if queue == nil || !trackablePath(path) {
				next.ServeHTTP(w, r)
				return
			}

			wrapped := &responseWriter{ResponseWriter: w, statusCode: http.StatusOK}
			next.ServeHTTP(wrapped, r)

			// Skip 404s from scanners and other failed requests.
			if wrapped.statusCode >= 400 {
				return
			}
			select {
			case queue <- hitRecord{path: path, ip: anonymizeIP(extractClientIP(r)), ua: r.UserAgent(), ref: refererSite(r.Referer())}:
			default:
				// Queue full; drop the hit rather than block or spawn more work.
			}
		})
	}
}

func trackablePath(path string) bool {
	return !strings.HasPrefix(path, "/static/") &&
		!strings.HasPrefix(path, "/favicon") &&
		!strings.HasPrefix(path, "/api/") &&
		path != "/sw.js" &&
		path != "/manifest.json" &&
		path != "/health"
}

func runHitWriter(db *storage.DB, queue <-chan hitRecord) {
	prune := func() {
		if n, err := db.PruneHits(time.Now().Add(-hitRetention)); err != nil {
			log.Printf("page hit pruning failed: %v", err)
		} else if n > 0 {
			log.Printf("pruned %d page hits older than %s", n, hitRetention)
		}
	}
	prune()
	// Hits recorded before addresses were trimmed get the same treatment.
	if n, err := db.AnonymizeHits(anonymizeIP, refererSite); err != nil {
		log.Printf("trimming stored page hits failed: %v", err)
	} else if n > 0 {
		log.Printf("trimmed addresses on %d stored page hits", n)
	}

	ticker := time.NewTicker(hitPruneEvery)
	defer ticker.Stop()
	for {
		select {
		case h := <-queue:
			if err := db.RecordHit(h.path, h.ip, h.ua, h.ref); err != nil {
				log.Printf("failed to record page hit: %v", err)
			}
		case <-ticker.C:
			prune()
		}
	}
}

// anonymizeIP keeps only the network part of an address: the first three
// octets of IPv4 (a /24) and the first 48 bits of IPv6. That's still enough
// to count rough visitor numbers, not enough to single out a household.
// Anything that isn't an address is dropped.
func anonymizeIP(ip string) string {
	parsed := net.ParseIP(strings.TrimSpace(ip))
	if parsed == nil {
		return ""
	}
	if v4 := parsed.To4(); v4 != nil {
		return v4.Mask(net.CIDRMask(24, 32)).String()
	}
	return parsed.Mask(net.CIDRMask(48, 128)).String()
}

// refererSite keeps only the scheme and host of a referrer, dropping the path
// and query, which can carry search terms or someone else's page.
func refererSite(ref string) string {
	if ref == "" {
		return ""
	}
	u, err := url.Parse(ref)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func extractClientIP(r *http.Request) string {
	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" {
		return strings.TrimSpace(ip)
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		if len(parts) > 0 {
			return strings.TrimSpace(parts[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}
