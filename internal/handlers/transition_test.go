package handlers

import (
	"testing"
	"time"

	"whereis.cam/internal/pub"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTransitionServer(clock *fakeClock) *Server {
	return &Server{
		pubSwitchHold: 10 * time.Minute,
		pubLeaveGrace: 10 * time.Minute,
		now:           clock.now,
	}
}

func atPub(name string) pub.Status {
	return pub.Status{AtPub: true, Pub: &pub.Pub{Name: name, ArrivedAt: "7:00 PM AEDT"}}
}

func TestPubTransitionIgnoresFlappingBetweenNeighbours(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC)}
	s := newTransitionServer(clock)

	s.checkPubTransition(atPub("The Vic"))
	if s.lastPubName != "The Vic" {
		t.Fatalf("expected arrival at The Vic, got %q", s.lastPubName)
	}

	// An hour of polls every 30s alternating with Inner North.
	for i := 0; i < 120; i++ {
		clock.advance(30 * time.Second)
		if i%2 == 0 {
			s.checkPubTransition(atPub("Inner North"))
		} else {
			s.checkPubTransition(atPub("The Vic"))
		}
		if s.lastPubName != "The Vic" {
			t.Fatalf("poll %d: flapping changed the announced pub to %q", i, s.lastPubName)
		}
	}
}

func TestPubTransitionAnnouncesRealMoveAfterHold(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC)}
	s := newTransitionServer(clock)

	s.checkPubTransition(atPub("The Vic"))
	for i := 0; i < 20; i++ {
		clock.advance(30 * time.Second)
		s.checkPubTransition(atPub("Inner North"))
		if s.lastPubName != "The Vic" {
			t.Fatalf("switched after only %v", time.Duration(i+1)*30*time.Second)
		}
	}
	clock.advance(30 * time.Second)
	s.checkPubTransition(atPub("Inner North"))
	if s.lastPubName != "Inner North" {
		t.Fatalf("expected move to Inner North after 10 minutes, still %q", s.lastPubName)
	}
}

func TestPubTransitionBriefDropoutIsNotALeave(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 12, 19, 0, 0, 0, time.UTC)}
	s := newTransitionServer(clock)

	s.checkPubTransition(atPub("The Vic"))
	clock.advance(30 * time.Second)
	s.checkPubTransition(pub.Status{AtPub: false})
	clock.advance(5 * time.Minute)
	s.checkPubTransition(pub.Status{AtPub: false})
	if !s.lastPubState {
		t.Fatalf("5 minute drop-out should not count as leaving")
	}
	clock.advance(30 * time.Second)
	s.checkPubTransition(atPub("The Vic"))
	if !s.lastPubState || s.lastPubName != "The Vic" {
		t.Fatalf("expected still at The Vic, got %v %q", s.lastPubState, s.lastPubName)
	}

	// A real leave clears state after the grace period.
	clock.advance(30 * time.Second)
	s.checkPubTransition(pub.Status{AtPub: false})
	clock.advance(11 * time.Minute)
	s.checkPubTransition(pub.Status{AtPub: false})
	if s.lastPubState {
		t.Fatalf("expected leave after grace period")
	}
}
