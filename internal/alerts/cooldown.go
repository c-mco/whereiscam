package alerts

import (
	"encoding/json"
	"log"
	"strings"
	"sync"
	"time"

	"whereis.cam/internal/storage"
)

// cooldownTracker remembers when each pub was last announced on a channel
// (email or push) so the same pub isn't announced twice inside the window.
// It keeps one timestamp per pub rather than just the last pub, so a run like
// A, B, A doesn't re-announce A, and it persists to SQLite so a restart or
// redeploy while Cam is at the pub doesn't re-announce the visit.
type cooldownTracker struct {
	mu     sync.Mutex
	db     *storage.DB
	key    string
	window time.Duration
	mem    map[string]time.Time // used when db is nil, and as a fallback
}

func newCooldownTracker(db *storage.DB, key string, window time.Duration) *cooldownTracker {
	return &cooldownTracker{db: db, key: key, window: window, mem: map[string]time.Time{}}
}

func cooldownKey(pubName string) string {
	return strings.ToLower(strings.TrimSpace(pubName))
}

func (c *cooldownTracker) load() map[string]time.Time {
	if c.db == nil {
		return c.mem
	}
	raw, err := c.db.GetSetting(c.key)
	if err != nil || raw == "" {
		return c.mem
	}
	stored := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return c.mem
	}
	out := make(map[string]time.Time, len(stored))
	for k, v := range stored {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			out[k] = t
		}
	}
	return out
}

func (c *cooldownTracker) save(m map[string]time.Time) {
	c.mem = m
	if c.db == nil {
		return
	}
	stored := make(map[string]string, len(m))
	for k, v := range m {
		stored[k] = v.UTC().Format(time.RFC3339)
	}
	data, _ := json.Marshal(stored)
	if err := c.db.SetSetting(c.key, string(data)); err != nil {
		log.Printf("[ALERTS] could not persist %s: %v", c.key, err)
	}
}

// Allow reports whether pubName may be announced at now, and if so records it.
// When it returns false, last is when the pub was previously announced.
func (c *cooldownTracker) Allow(pubName string, now time.Time) (ok bool, last time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	m := c.load()
	for k, t := range m {
		if now.Sub(t) >= c.window {
			delete(m, k)
		}
	}
	key := cooldownKey(pubName)
	if t, seen := m[key]; seen && now.Sub(t) < c.window {
		return false, t
	}
	m[key] = now
	c.save(m)
	return true, time.Time{}
}
