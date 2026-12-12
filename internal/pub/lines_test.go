package pub

import (
	"strings"
	"testing"
	"time"
)

const sampleLinesFile = `# whereis.cam not-at-a-pub lines
First general line.
Second general line.

[work]
At work line.

[busy]
Busy line.

[christmas]
Christmas line.

[dates 12-20..01-02]
Summer holidays line.

[dates 05-19]
Birthday line.
Third general line? No, this one is still a birthday line.
`

func TestParseLinesSections(t *testing.T) {
	set, err := ParseLines([]byte("General one.\nGeneral two.\n[general]\nGeneral three.\n[work]\nWork.\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(set.General) != 3 || len(set.Work) != 1 {
		t.Fatalf("got %+v", set)
	}

	full := "A.\nB.\nC.\n" + sampleLinesFile
	set, err = ParseLines([]byte(full))
	if err != nil {
		t.Fatal(err)
	}
	if got := set.Summary(); got != "5 general, 1 work, 1 busy, 1 christmas, 1 dates 12-20..01-02, 2 dates 05-19" {
		t.Fatalf("summary = %q", got)
	}
	if set.Dated[2].From != (MonthDay{time.May, 19}) || set.Dated[2].To != (MonthDay{time.May, 19}) {
		t.Fatalf("single-day span = %+v", set.Dated[2])
	}

	// Format reads back as the same set.
	again, err := ParseLines([]byte(set.Format()))
	if err != nil {
		t.Fatal(err)
	}
	if again.Format() != set.Format() {
		t.Fatalf("round trip changed the set:\n%s\nvs\n%s", again.Format(), set.Format())
	}
}

func TestParseLinesRejects(t *testing.T) {
	general := "One.\nTwo.\nThree.\n"
	cases := map[string]string{
		"too few general":  "One.\nTwo.\n",
		"unknown section":  general + "[xmas]\nHo.\n",
		"bad date":         general + "[dates 13-01]\nNope.\n",
		"impossible date":  general + "[dates 02-30]\nNope.\n",
		"unclosed header":  general + "[work\nNope.\n",
		"duplicate":        general + "[work]\nA.\n[work]\nB.\n",
		"empty date":       general + "[christmas]\n",
		"html":             general + "<b>bold</b>\n",
		"control":          general + "tab\there\n",
		"too long":         general + strings.Repeat("x", MaxLineRunes+1) + "\n",
		"not utf8":         general + "\xff\xfe\n",
		"too big":          general + strings.Repeat("# padding\n", MaxLinesFileBytes/10+1),
		"too many lines":   strings.Repeat("Line.\n", MaxLines+1),
		"empty file":       "",
		"only comments":    "# nothing here\n",
		"line separator":   general + "split\u2028here\n",
		"bad range":        general + "[dates 12-01..1-02]\nNope.\n",
		"range with words": general + "[dates soon]\nNope.\n",
	}
	for name, file := range cases {
		if _, err := ParseLines([]byte(file)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseLinesAllowsBOMAndLongestLine(t *testing.T) {
	file := "\ufeffOne.\nTwo.\n" + strings.Repeat("é", MaxLineRunes) + "\n"
	set, err := ParseLines([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if set.General[0] != "One." {
		t.Fatalf("BOM kept: %q", set.General[0])
	}
}

func TestDatedLinesCovers(t *testing.T) {
	mel := func(y int, m time.Month, d, h int) time.Time {
		return time.Date(y, m, d, h, 0, 0, 0, melbourneLoc)
	}
	xmas := DatedLines{From: MonthDay{time.December, 24}, To: MonthDay{time.December, 26}}
	summer := DatedLines{From: MonthDay{time.December, 20}, To: MonthDay{time.January, 2}}

	checks := []struct {
		span DatedLines
		at   time.Time
		want bool
	}{
		{xmas, mel(2026, time.December, 23, 23), false},
		{xmas, mel(2026, time.December, 24, 0), true},
		{xmas, mel(2026, time.December, 26, 23), true},
		{xmas, mel(2026, time.December, 27, 0), false},
		{summer, mel(2026, time.December, 19, 12), false},
		{summer, mel(2026, time.December, 31, 12), true},
		{summer, mel(2027, time.January, 2, 12), true},
		{summer, mel(2027, time.January, 3, 12), false},
		{summer, mel(2027, time.June, 1, 12), false},
		// Christmas morning in Melbourne is still Christmas Eve in UTC.
		{xmas, time.Date(2026, time.December, 23, 14, 0, 0, 0, time.UTC), true},
	}
	for i, c := range checks {
		if got := c.span.Covers(c.at); got != c.want {
			t.Errorf("check %d: Covers(%s) = %v, want %v", i, c.at, got, c.want)
		}
	}
}

func TestDefaultLinesParse(t *testing.T) {
	def := DefaultLines()
	set, err := ParseLines([]byte(def.Format()))
	if err != nil {
		t.Fatalf("built-in lines don't pass their own checks: %v", err)
	}
	if set.Format() != def.Format() {
		t.Fatal("built-in lines don't round-trip")
	}
	if len(def.Work) == 0 || len(def.Busy) == 0 || len(def.Dated) == 0 {
		t.Fatal("built-in lines should cover work, busy and dates")
	}
}
