package handlers

import (
	"path/filepath"
	"testing"
	"time"

	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
)

func names(pubs []pub.PubSummary) []string {
	out := make([]string, len(pubs))
	for i, p := range pubs {
		out[i] = p.Name
	}
	return out
}

func TestOrderByVisitsMostVisitedFirst(t *testing.T) {
	s := &Server{}
	// Alphabetical, as the detector hands them over.
	in := []pub.PubSummary{
		{Name: "CoConspirators"}, {Name: "Comedy Republic"}, {Name: "Foreigner"},
		{Name: "Inner North"}, {Name: "Rocky Ridge"}, {Name: "The Grandview"},
		{Name: "The Union"}, {Name: "The Vic"}, {Name: "Brand New Pub"},
	}
	got := names(s.orderByVisits(in))
	want := []string{
		"The Grandview", "Foreigner", "The Vic", "The Union", "CoConspirators",
		"Comedy Republic", "Inner North", "Rocky Ridge", "Brand New Pub",
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
	if in[0].Name != "CoConspirators" {
		t.Fatal("orderByVisits changed the caller's slice")
	}
}

func TestRecordVisitCountsDaysAndPersists(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	s := &Server{store: db}
	s.loadVisits()
	evening := time.Date(2026, 12, 12, 18, 0, 0, 0, visitZone)
	before := s.visitCount("Rocky Ridge")

	s.recordVisit("Rocky Ridge", evening)
	s.recordVisit("Rocky Ridge", evening.Add(2*time.Hour)) // same night, re-announced
	s.recordVisit("Rocky Ridge", evening.AddDate(0, 0, 1))
	if got := s.visitCount("Rocky Ridge"); got != before+2 {
		t.Fatalf("count after two nights = %d, want %d", got, before+2)
	}

	// A restart reads the same tally back from the database.
	restarted := &Server{store: db}
	restarted.loadVisits()
	if got := restarted.visitCount("rocky ridge"); got != before+2 {
		t.Fatalf("count after restart = %d, want %d", got, before+2)
	}
}

func TestArrivalIsRecordedAsVisit(t *testing.T) {
	db, err := storage.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 12, 17, 30, 0, 0, visitZone)
	s := &Server{store: db, now: func() time.Time { return now }, pubSwitchHold: defaultPubSwitchHold, pubLeaveGrace: defaultPubLeaveGrace}
	s.loadVisits()
	before := s.visitCount("Comedy Republic")

	at := pub.Status{AtPub: true, Pub: &pub.Pub{Name: "Comedy Republic"}}
	s.checkPubTransition(at)
	s.checkPubTransition(at) // still there: not a new visit

	if got := s.visitCount("Comedy Republic"); got != before+1 {
		t.Fatalf("count = %d, want %d", got, before+1)
	}
	visits, err := db.PubVisits()
	if err != nil || len(visits) != 1 || visits[0].PubName != "Comedy Republic" {
		t.Fatalf("stored visits = %v, %v", visits, err)
	}
}
