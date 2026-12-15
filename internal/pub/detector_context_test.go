package pub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"whereis.cam/internal/homeassistant"
)

// contextTestLines has one line per section, so the line shown says which
// context was picked.
func contextTestLines(t *testing.T) *LineStore {
	t.Helper()
	store := NewLineStore()
	store.Set([]Line{
		{"GENERAL one.", "general"},
		{"GENERAL two.", ""},
		{"GENERAL three.", "general"},
		{"WORK line.", "work"},
		{"BUSY line.", "busy"},
		{"CHRISTMAS line.", "christmas"},
	})
	if store.Len() != 6 {
		t.Fatalf("store has %d lines", store.Len())
	}
	return store
}

func contextStates(camState string, extra ...homeassistant.EntityState) []homeassistant.EntityState {
	states := sampleStates(camState, nil)
	states = append(states, homeassistant.EntityState{
		EntityID: "zone.office",
		State:    "0",
		Attributes: map[string]interface{}{
			"friendly_name": "Office",
			"icon":          "mdi:briefcase",
			"latitude":      -37.8136,
			"longitude":     144.9631,
			"radius":        80.0,
		},
	})
	return append(states, extra...)
}

func calendar(id, state string, attrs map[string]interface{}) homeassistant.EntityState {
	return homeassistant.EntityState{EntityID: id, State: state, Attributes: attrs}
}

// subtextsFor runs Detect many times and returns every subtext seen.
func subtextsFor(d *Detector, states []homeassistant.EntityState) map[string]bool {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		st := d.Detect(states)
		if st.AtPub {
			panic("unexpectedly at a pub")
		}
		seen[st.Subtext] = true
	}
	return seen
}

func onlyPrefix(seen map[string]bool, prefixes ...string) bool {
	for s := range seen {
		ok := false
		for _, p := range prefixes {
			ok = ok || strings.HasPrefix(s, p)
		}
		if !ok {
			return false
		}
	}
	return len(seen) > 0
}

func newContextDetector(t *testing.T, at time.Time) *Detector {
	d := NewDetector("person.cam", nil, nil)
	d.SetLineStore(contextTestLines(t))
	d.SetWorkZones([]string{"Office"})
	d.SetBusyCalendars([]string{"calendar.cam", "sensor.not_a_calendar"})
	d.SetClock(func() time.Time { return at })
	return d
}

func ordinaryDay() time.Time { return time.Date(2026, time.December, 15, 14, 0, 0, 0, melbourneLoc) }

func TestNotAtPubUsesGeneralLinesByDefault(t *testing.T) {
	d := newContextDetector(t, ordinaryDay())
	seen := subtextsFor(d, contextStates("not_home"))
	for s := range seen {
		if strings.HasPrefix(s, "WORK") || strings.HasPrefix(s, "BUSY") || strings.HasPrefix(s, "CHRISTMAS") {
			t.Fatalf("context line with no context: %q", s)
		}
	}
	if !seen["GENERAL one."] {
		t.Fatalf("general lines not used: %v", seen)
	}
}

func TestNotAtPubWorkLines(t *testing.T) {
	d := newContextDetector(t, ordinaryDay())
	// By state, the way Home Assistant reports a named zone.
	if seen := subtextsFor(d, contextStates("Office")); !onlyPrefix(seen, "WORK") {
		t.Fatalf("at work by state: %v", seen)
	}
	// By in_zones.
	states := contextStates("not_home")
	states[0].Attributes["in_zones"] = []interface{}{"zone.office"}
	if seen := subtextsFor(d, states); !onlyPrefix(seen, "WORK") {
		t.Fatalf("at work by in_zones: %v", seen)
	}
	// With no work zones set, Origin is just somewhere.
	d.SetWorkZones(nil)
	if seen := subtextsFor(d, contextStates("Office")); !onlyPrefix(seen, "GENERAL", "Scanning", "Taps", "Not at") {
		t.Fatalf("work lines with no work zones: %v", seen)
	}
}

func TestNotAtPubBusyLines(t *testing.T) {
	d := newContextDetector(t, ordinaryDay())
	secret := map[string]interface{}{
		"message":     "Dentist with Dr Secret",
		"description": "Bring the forms",
		"location":    "12 Hidden Lane",
		"all_day":     false,
	}

	busy := contextStates("not_home", calendar("calendar.cam", "on", secret))
	seen := subtextsFor(d, busy)
	if !onlyPrefix(seen, "BUSY") {
		t.Fatalf("busy calendar: %v", seen)
	}
	// Nothing about the event reaches the status, in any field.
	raw, _ := json.Marshal(d.Detect(busy))
	for _, v := range []string{"Dentist", "Secret", "forms", "Hidden"} {
		if strings.Contains(string(raw), v) {
			t.Fatalf("event detail %q leaked into the status: %s", v, raw)
		}
	}

	// Off, all-day, unlisted and non-calendar entities don't count.
	for name, st := range map[string]homeassistant.EntityState{
		"off":          calendar("calendar.cam", "off", nil),
		"all day":      calendar("calendar.cam", "on", map[string]interface{}{"all_day": true}),
		"not listed":   calendar("calendar.erica", "on", nil),
		"not calendar": calendar("sensor.not_a_calendar", "on", nil),
	} {
		if seen := subtextsFor(d, contextStates("not_home", st)); !onlyPrefix(seen, "GENERAL", "Scanning", "Taps", "Not at") {
			t.Fatalf("%s: %v", name, seen)
		}
	}
}

func TestNotAtPubContextsCombine(t *testing.T) {
	xmasEve := time.Date(2026, time.December, 24, 10, 0, 0, 0, melbourneLoc)
	d := newContextDetector(t, xmasEve)

	if seen := subtextsFor(d, contextStates("not_home")); !onlyPrefix(seen, "CHRISTMAS") {
		t.Fatalf("christmas: %v", seen)
	}
	seen := subtextsFor(d, contextStates("Office", calendar("calendar.cam", "on", nil)))
	if !onlyPrefix(seen, "CHRISTMAS", "WORK", "BUSY") || !seen["CHRISTMAS line."] || !seen["WORK line."] || !seen["BUSY line."] {
		t.Fatalf("christmas at work and busy should mix all three: %v", seen)
	}
}

func TestContextWithoutLinesForItFallsBack(t *testing.T) {
	// No work lines: at work shows the general lines.
	store := NewLineStore()
	store.Set([]Line{{"One.", "general"}, {"Two.", "general"}})
	d := newContextDetector(t, ordinaryDay())
	d.SetLineStore(store)
	if seen := subtextsFor(d, contextStates("Office")); !seen["One."] {
		t.Fatalf("no general fallback: %v", seen)
	}

	// No general lines at all: the built-in ones stand in.
	store.Set([]Line{{"WORK only.", "work"}})
	seen := subtextsFor(d, contextStates("not_home"))
	if seen["WORK only."] || !seen["Every stool in town is unoccupied by Cam. For now."] {
		t.Fatalf("built-in fallback not used: %v", seen)
	}
}

func TestAtPubIgnoresContext(t *testing.T) {
	d := newContextDetector(t, time.Date(2026, time.December, 25, 18, 0, 0, 0, melbourneLoc))
	states := contextStates("The Vic", calendar("calendar.cam", "on", nil))
	for i := range states {
		if states[i].EntityID == "person.cam" {
			states[i].LastChanged = time.Date(2026, time.December, 25, 17, 0, 0, 0, melbourneLoc)
		}
	}
	st := d.Detect(states)
	if !st.AtPub || !strings.Contains(st.Subtext, "Pints are pouring") {
		t.Fatalf("at the pub on Christmas: %+v", st)
	}
}
