package pub

import (
	"testing"
	"time"

	"whereis.cam/internal/homeassistant"
)

func pendingStates(state string, since time.Time) []homeassistant.EntityState {
	return []homeassistant.EntityState{
		{EntityID: "person.cam", State: state, LastChanged: since},
		{EntityID: "zone.the_vic", State: "1", Attributes: map[string]interface{}{
			"friendly_name": "The Vic", "icon": "mdi:glass-mug-variant", "latitude": -37.7668, "longitude": 144.9589,
		}},
	}
}

func TestPendingVisitAndConfirmNow(t *testing.T) {
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	d := NewDetector("person.cam")
	d.SetClock(func() time.Time { return now })
	arrived := now.Add(-2 * time.Minute)
	states := pendingStates("The Vic", arrived)

	if d.Detect(states).AtPub {
		t.Fatal("2 minutes in shouldn't pass the walk-by filter")
	}
	v, ok := d.PendingVisit(states)
	if !ok || v.Name != "The Vic" || v.EntityID != "zone.the_vic" || !v.Since.Equal(arrived) || !v.ConfirmsAt.Equal(arrived.Add(5*time.Minute)) {
		t.Fatalf("pending = %+v, %v", v, ok)
	}

	d.ConfirmNow(v)
	if st := d.Detect(states); !st.AtPub || st.Pub == nil || st.Pub.Name != "The Vic" {
		t.Fatalf("after ConfirmNow Detect should say The Vic, got %+v", st)
	}
	if _, ok := d.PendingVisit(states); ok {
		t.Error("a confirmed visit isn't pending any more")
	}

	// A new stay at the same pub is filtered again.
	again := pendingStates("The Vic", now.Add(-time.Minute))
	if d.Detect(again).AtPub {
		t.Error("ConfirmNow should only cover the stay it was given")
	}
	if _, ok := d.PendingVisit(again); !ok {
		t.Error("the new stay should be pending")
	}
}

func TestPendingVisitNoneWhenPastFilterOrAway(t *testing.T) {
	now := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)
	d := NewDetector("person.cam")
	d.SetClock(func() time.Time { return now })
	if _, ok := d.PendingVisit(pendingStates("The Vic", now.Add(-6*time.Minute))); ok {
		t.Error("past the filter: nothing pending")
	}
	if _, ok := d.PendingVisit(pendingStates("home", now.Add(-time.Minute))); ok {
		t.Error("not at a pub: nothing pending")
	}
	d.SetMinDwellTime(0)
	if _, ok := d.PendingVisit(pendingStates("The Vic", now)); ok {
		t.Error("no filter: nothing pending")
	}
}
