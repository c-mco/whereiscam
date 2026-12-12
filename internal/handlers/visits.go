package handlers

import (
	"log"
	"sort"
	"strings"
	"time"

	"whereis.cam/internal/pub"
)

// historicVisitDays counts the days Cam went to each pub before visits were
// recorded, taken from the arrival alerts sent between 9 October and
// 11 December 2026. Evenings when GPS flipped between The Vic and Inner North
// count for The Vic, the pub the first alert named.
var historicVisitDays = map[string]int{
	"the grandview":   14,
	"the vic":         8,
	"foreigner":       8,
	"the union":       7,
	"coconspirators":  4,
	"inner north":     1,
	"comedy republic": 1,
	"rocky ridge":     1,
}

// visitZone is where a "day" starts and ends when counting visits.
var visitZone = func() *time.Location {
	if loc, err := time.LoadLocation("Australia/Melbourne"); err == nil {
		return loc
	}
	return time.Local
}()

func visitKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// loadVisits fills the in-memory visit tally from the database.
func (s *Server) loadVisits() {
	s.visitMu.Lock()
	defer s.visitMu.Unlock()
	s.visitDays = make(map[string]map[string]bool)
	if s.store == nil {
		return
	}
	visits, err := s.store.PubVisits()
	if err != nil {
		log.Printf("could not load pub visits: %v", err)
		return
	}
	for _, v := range visits {
		s.addVisitDayLocked(v.PubName, v.ArrivedAt)
	}
}

func (s *Server) addVisitDayLocked(name string, at time.Time) {
	key := visitKey(name)
	if key == "" {
		return
	}
	if s.visitDays == nil {
		s.visitDays = make(map[string]map[string]bool)
	}
	days := s.visitDays[key]
	if days == nil {
		days = make(map[string]bool)
		s.visitDays[key] = days
	}
	days[at.In(visitZone).Format("2006-01-02")] = true
}

// recordVisit notes an arrival at a pub, in memory and in the database.
func (s *Server) recordVisit(name string, at time.Time) {
	s.visitMu.Lock()
	s.addVisitDayLocked(name, at)
	s.visitMu.Unlock()
	if s.store != nil {
		if err := s.store.RecordPubVisit(name, at); err != nil {
			log.Printf("could not record visit to %s: %v", name, err)
		}
	}
}

// visitCount is how many different days Cam has been to a pub. Counting
// days rather than arrivals means a GPS wobble that re-announces the same
// evening doesn't inflate a pub's count.
func (s *Server) visitCount(name string) int {
	key := visitKey(name)
	s.visitMu.Lock()
	defer s.visitMu.Unlock()
	return historicVisitDays[key] + len(s.visitDays[key])
}

// orderByVisits returns the pubs with the ones Cam goes to most first.
// Pubs with the same count keep their alphabetical order.
func (s *Server) orderByVisits(pubs []pub.PubSummary) []pub.PubSummary {
	if len(pubs) < 2 {
		return pubs
	}
	ordered := make([]pub.PubSummary, len(pubs))
	copy(ordered, pubs)
	counts := make(map[string]int, len(ordered))
	for _, p := range ordered {
		counts[p.Name] = s.visitCount(p.Name)
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return counts[ordered[i].Name] > counts[ordered[j].Name]
	})
	return ordered
}
