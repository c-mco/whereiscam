package handlers

import (
	"log"
	"sync"

	"whereis.cam/internal/storage"
)

// OverrideSource reads the dashboard's manual override / secret pint mode
// from somewhere other than this copy's own database.
type OverrideSource func() (storage.OverrideState, error)

// overrideFallback is what the page goes by when the override can't be read
// from its source: stealth, so a broken read hides where Cam is rather than
// showing it.
var overrideFallback = storage.OverrideState{Mode: "secret_pint_stealth"}

var overrideSourceLogOnce sync.Once

// SetOverrideSource makes the public page, the API and invites read the
// override from src instead of this copy's database. Pre-release uses it to
// follow production's override live: its own database is a copy taken at
// deploy time, so a secret pint started after that deploy would otherwise
// not reach pr.whereis.cam, which reads the same live Home Assistant.
func (s *Server) SetOverrideSource(src OverrideSource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.overrideSource = src
}

// overrideState is the override that decides what the public page, the API
// and invites show. With a source set, a failed read counts as stealth.
func (s *Server) overrideState() (storage.OverrideState, error) {
	s.mu.Lock()
	src := s.overrideSource
	s.mu.Unlock()
	if src != nil {
		st, err := src()
		if err != nil {
			overrideSourceLogOnce.Do(func() {
				log.Printf("can't read the override from its source, hiding Cam's pub until it can be read: %v", err)
			})
			return overrideFallback, nil
		}
		return st, nil
	}
	if s.store == nil {
		return storage.OverrideState{Mode: "none"}, nil
	}
	return s.store.GetOverrideState()
}
