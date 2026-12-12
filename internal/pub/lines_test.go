package pub

import (
	"strings"
	"testing"
	"time"
)

func mel(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 12, 0, 0, 0, melbourneLoc)
}

func TestParseContextNormalizes(t *testing.T) {
	cases := map[string]string{
		"":                             "general",
		"  General ":                   "general",
		"WORK":                         "work",
		"busy":                         "busy",
		"Melbourne-Cup":                "melbourne-cup",
		"dates 05-19":                  "dates 05-19",
		"dates  12-20 .. 01-02":        "dates 12-20..01-02",
		"dates 2027-03-06":             "dates 2027-03-06",
		"dates 2027-01-17..2027-02-08": "dates 2027-01-17..2027-02-08",
		"dates 02-29":                  "dates 02-29",
		"dates 2028-02-29":             "dates 2028-02-29",
		"dates 05-19..05-19":           "dates 05-19",
	}
	for in, want := range cases {
		c, err := ParseContext(in)
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		if c.String() != want {
			t.Errorf("%q -> %q, want %q", in, c.String(), want)
		}
	}
	for _, n := range NamedContexts {
		if _, err := ParseContext(n.Name); err != nil {
			t.Errorf("named context %q: %v", n.Name, err)
		}
	}
}

func TestParseContextRejects(t *testing.T) {
	for _, in := range []string{
		"xmas", "holiday", "dates", "dates 13-01", "dates 02-30", "dates 2027-02-29",
		"dates 1-02", "dates 12-01..1-02", "dates 2027-03-01..03-02", "dates 2027-03-05..2027-03-01",
		"dates 1999-01-01", "dates soon", strings.Repeat("x", MaxContextLen+1), "dates 12-25..12-26..12-27",
	} {
		if c, err := ParseContext(in); err == nil {
			t.Errorf("%q accepted as %q", in, c.String())
		}
	}
}

func TestContextDates(t *testing.T) {
	ctx := func(s string) Context {
		c, err := ParseContext(s)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	checks := []struct {
		ctx  string
		at   time.Time
		want bool
	}{
		{"christmas", mel(2026, time.December, 23), false},
		{"christmas", mel(2026, time.December, 24), true},
		{"christmas", mel(2026, time.December, 26), true},
		{"christmas", mel(2026, time.December, 27), false},
		// Christmas Eve morning in Melbourne is still the 23rd in UTC.
		{"christmas", time.Date(2026, time.December, 23, 14, 0, 0, 0, time.UTC), true},
		{"new-year", mel(2026, time.December, 31), true},
		{"new-year", mel(2027, time.January, 1), true},
		{"new-year", mel(2027, time.January, 2), false},
		{"australia-day", mel(2027, time.January, 26), true},
		{"australia-day", mel(2027, time.January, 27), false},
		{"anzac-day", mel(2027, time.April, 25), true},
		{"reconciliation-week", mel(2027, time.May, 27), true},
		{"reconciliation-week", mel(2027, time.June, 3), true},
		{"reconciliation-week", mel(2027, time.June, 4), false},
		// Cup Day: first Tuesday in November.
		{"melbourne-cup", mel(2026, time.November, 3), true},
		{"melbourne-cup", mel(2027, time.November, 2), true},
		{"melbourne-cup", mel(2027, time.November, 9), false},
		{"melbourne-cup", mel(2025, time.November, 4), true},
		// NAIDOC Week 2025 ran 6 to 13 July; 2026 runs 5 to 12 July.
		{"naidoc-week", mel(2025, time.July, 5), false},
		{"naidoc-week", mel(2025, time.July, 6), true},
		{"naidoc-week", mel(2025, time.July, 13), true},
		{"naidoc-week", mel(2025, time.July, 14), false},
		{"naidoc-week", mel(2026, time.July, 5), true},
		{"naidoc-week", mel(2026, time.July, 12), true},
		{"dates 12-20..01-02", mel(2026, time.December, 19), false},
		{"dates 12-20..01-02", mel(2026, time.December, 31), true},
		{"dates 12-20..01-02", mel(2027, time.January, 2), true},
		{"dates 12-20..01-02", mel(2027, time.June, 1), false},
		{"dates 05-19", mel(2031, time.May, 19), true},
		{"dates 2027-03-06..2027-03-07", mel(2027, time.March, 7), true},
		{"dates 2027-03-06..2027-03-07", mel(2028, time.March, 7), false},
		{"general", mel(2027, time.March, 7), false},
	}
	for _, c := range checks {
		if got := ctx(c.ctx).CoversDate(c.at); got != c.want {
			t.Errorf("%s on %s = %v, want %v", c.ctx, c.at.Format("2006-01-02 15:04 MST"), got, c.want)
		}
	}
}

func TestCheckLineText(t *testing.T) {
	if got, err := CheckLineText("  Fine line.  "); err != nil || got != "Fine line." {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := CheckLineText(strings.Repeat("é", MaxLineRunes)); err != nil {
		t.Fatalf("longest line refused: %v", err)
	}
	for name, in := range map[string]string{
		"empty":    "   ",
		"too long": strings.Repeat("x", MaxLineRunes+1),
		"html":     "<b>bold</b>",
		"gt":       "Cam > you",
		"tab":      "tab\there",
		"newline":  "two\nlines",
		"sep":      "split" + string(rune(0x2028)) + "here",
		"bom":      string(rune(0xFEFF)) + "hidden",
		"bad utf8": "bad \xff",
		"null":     "nul\x00",
	} {
		if _, err := CheckLineText(in); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestDefaultLinesAllPass(t *testing.T) {
	store := NewLineStore()
	if store.Len() != len(DefaultLines()) {
		t.Fatalf("%d of %d built-in lines pass the checks", store.Len(), len(DefaultLines()))
	}
}
