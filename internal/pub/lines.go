package pub

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// The "not at a pub" lines live in the database (storage.PubLine) and are
// added and switched on or off through the private /api/lines endpoints.
// Each line has a context saying when it can show:
//
//	general                    any time nothing more specific applies
//	work                       Cam is in a WORK_ZONES zone in Home Assistant
//	busy                       a BUSY_CALENDARS calendar has a timed event on now
//	christmas, australia-day, melbourne-cup, ...   see NamedContexts
//	dates 05-19                one day every year (MM-DD)
//	dates 12-20..01-02         a run of days every year; may wrap past New Year
//	dates 2027-03-06           one day, one year (for events that move, like Mardi Gras)
//	dates 2027-01-17..2027-02-08   a run of days, one year
//
// When any non-general context applies, the line comes from all the lines
// whose context applies; otherwise from the general lines.

const (
	// MaxLineRunes keeps a line short enough for the hero on a phone.
	MaxLineRunes = 160
	// MaxContextLen caps a context string.
	MaxContextLen = 40
)

// NamedContexts are the dates with a name of their own, in Melbourne time,
// with what they cover. Dates that move each year are worked out each year.
var NamedContexts = []struct{ Name, Covers string }{
	{"new-year", "31 Dec and 1 Jan"},
	{"australia-day", "26 Jan"},
	{"international-womens-day", "8 Mar"},
	{"anzac-day", "25 Apr"},
	{"sorry-day", "26 May (National Sorry Day)"},
	{"reconciliation-week", "27 May to 3 Jun"},
	{"mabo-day", "3 Jun"},
	{"naidoc-week", "first Sunday in July to the Sunday after"},
	{"melbourne-cup", "first Tuesday in November (the Cup Day holiday)"},
	{"christmas", "24 to 26 Dec"},
}

// day is a calendar date with no time or zone.
type day struct {
	y int
	m time.Month
	d int
}

func (d day) md() int  { return int(d.m)*100 + d.d }
func (d day) ymd() int { return d.y*10000 + d.md() }

func melbourneDay(t time.Time) day {
	l := t.In(melbourneLoc)
	return day{l.Year(), l.Month(), l.Day()}
}

// firstWeekday returns the day of month of the first wd in month m of year y.
func firstWeekday(y int, m time.Month, wd time.Weekday) int {
	first := time.Date(y, m, 1, 0, 0, 0, 0, time.UTC).Weekday()
	return 1 + (int(wd)-int(first)+7)%7
}

// yearly matches the days from..to (MMDD numbers) every year, wrapping past
// New Year when from > to.
func yearly(from, to int) func(day) bool {
	return func(d day) bool {
		if from <= to {
			return d.md() >= from && d.md() <= to
		}
		return d.md() >= from || d.md() <= to
	}
}

var namedMatchers = map[string]func(day) bool{
	"new-year":                 yearly(1231, 101),
	"australia-day":            yearly(126, 126),
	"international-womens-day": yearly(308, 308),
	"anzac-day":                yearly(425, 425),
	"sorry-day":                yearly(526, 526),
	"reconciliation-week":      yearly(527, 603),
	"mabo-day":                 yearly(603, 603),
	"christmas":                yearly(1224, 1226),
	"naidoc-week": func(d day) bool {
		if d.m != time.July {
			return false
		}
		start := firstWeekday(d.y, time.July, time.Sunday)
		return d.d >= start && d.d <= start+7
	},
	"melbourne-cup": func(d day) bool {
		return d.m == time.November && d.d == firstWeekday(d.y, time.November, time.Tuesday)
	},
}

// Context says when a line can show. Build one with ParseContext.
type Context struct {
	name    string
	kind    string // "general", "work", "busy" or "date"
	matches func(day) bool
}

// String is the normalized form, as stored.
func (c Context) String() string { return c.name }

// Kind is "general", "work", "busy" or "date".
func (c Context) Kind() string { return c.kind }

// CoversDate reports whether a date context covers t's Melbourne date.
func (c Context) CoversDate(t time.Time) bool {
	return c.kind == "date" && c.matches(melbourneDay(t))
}

// ParseContext reads a context, case and spacing aside. Empty means general.
func ParseContext(s string) (Context, error) {
	name := strings.ToLower(strings.Join(strings.Fields(s), " "))
	if name == "" {
		name = "general"
	}
	if len(name) > MaxContextLen {
		return Context{}, fmt.Errorf("context is too long")
	}
	switch name {
	case "general", "work", "busy":
		return Context{name: name, kind: name}, nil
	}
	if m, ok := namedMatchers[name]; ok {
		return Context{name: name, kind: "date", matches: m}, nil
	}
	if rest, ok := strings.CutPrefix(name, "dates "); ok {
		rest = strings.ReplaceAll(rest, " ", "")
		m, norm, err := parseDates(rest)
		if err != nil {
			return Context{}, err
		}
		return Context{name: "dates " + norm, kind: "date", matches: m}, nil
	}
	return Context{}, fmt.Errorf("unknown context; use one of: %s", strings.Join(ContextNames(), ", "))
}

// ContextNames lists the contexts, for error messages and docs.
func ContextNames() []string {
	names := []string{"general", "work", "busy"}
	named := make([]string, 0, len(NamedContexts))
	for _, n := range NamedContexts {
		named = append(named, n.Name)
	}
	sort.Strings(named)
	names = append(names, named...)
	return append(names, "dates MM-DD[..MM-DD]", "dates YYYY-MM-DD[..YYYY-MM-DD]")
}

func parseDates(s string) (func(day) bool, string, error) {
	a, b, ranged := strings.Cut(s, "..")
	if !ranged {
		b = a
	}
	from, fromYear, err := parseDate(a)
	if err != nil {
		return nil, "", err
	}
	to, toYear, err := parseDate(b)
	if err != nil {
		return nil, "", err
	}
	if fromYear != toYear {
		return nil, "", fmt.Errorf("dates mix a date with a year and one without")
	}
	norm := a
	if a != b {
		norm = a + ".." + b
	}
	if !fromYear {
		return yearly(from.md(), to.md()), norm, nil
	}
	if from.ymd() > to.ymd() {
		return nil, "", fmt.Errorf("dates end before they start")
	}
	lo, hi := from.ymd(), to.ymd()
	return func(d day) bool { return d.ymd() >= lo && d.ymd() <= hi }, norm, nil
}

// parseDate reads MM-DD or YYYY-MM-DD.
func parseDate(s string) (day, bool, error) {
	bad := fmt.Errorf("dates should look like 12-25 or 2027-12-25")
	parts := strings.Split(s, "-")
	year := 2024 // a leap year, so 02-29 is allowed every year
	withYear := len(parts) == 3
	if withYear {
		y, err := strconv.Atoi(parts[0])
		if err != nil || len(parts[0]) != 4 || y < 2000 || y > 2100 {
			return day{}, false, bad
		}
		year = y
		parts = parts[1:]
	}
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return day{}, false, bad
	}
	m, err1 := strconv.Atoi(parts[0])
	d, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || m < 1 || m > 12 || d < 1 {
		return day{}, false, bad
	}
	if d > time.Date(year, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day() {
		return day{}, false, fmt.Errorf("that date doesn't exist")
	}
	return day{year, time.Month(m), d}, withYear, nil
}

// CheckLineText holds a line to what the hero can show: plain text, a
// short sentence or two. It returns the line trimmed.
func CheckLineText(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", fmt.Errorf("line is empty")
	}
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("line is not UTF-8 text")
	}
	if n := utf8.RuneCountInString(s); n > MaxLineRunes {
		return "", fmt.Errorf("line is %d characters; the limit is %d", n, MaxLineRunes)
	}
	for _, r := range s {
		switch {
		case unicode.IsControl(r), r == 0x2028, r == 0x2029, r == 0xFEFF:
			return "", fmt.Errorf("line has a control character")
		case r == '<' || r == '>':
			return "", fmt.Errorf("line has < or >; lines are plain text")
		}
	}
	return s, nil
}

// Line is one line that can show.
type Line struct {
	Text    string
	Context string
}

// DefaultLines seed the database the first time, and stand in when the
// database can't be read.
func DefaultLines() []Line {
	lines := []Line{}
	add := func(ctx string, texts ...string) {
		for _, t := range texts {
			lines = append(lines, Line{Text: t, Context: ctx})
		}
	}
	add("general",
		"Reports indicate sobriety. Highly irregular for Cam.",
		"System diagnostics: Pint levels critically low. He is bound to drop in somewhere soon.",
		"Must be between rounds. Check back soon if you fancy a drink with Cam.",
		"No sign of him at the bar. The schooner glasses are getting restless.",
		"Cam is currently off the radar. Probably fixing something that wasn't broken.",
		"Every stool in town is unoccupied by Cam. For now.",
		"Thirst levels rising steadily. Expect a sighting before last orders.",
		"He's not at the pub, which means he's thinking about the pub.",
		"Radar shows a Cam-shaped gap at the bar. Nature abhors a vacuum.",
		"All quiet on the Brunswick front. Keep your phone handy.",
	)
	add("work",
		"Cam is at work, writing tests for things that haven't broken yet.",
		"Office hours. The only thing he's pouring right now is coffee.",
		"He's earning the next round. Check back after knock-off.",
	)
	add("busy",
		"Cam's tied up for the moment. The bar will have to wait.",
		"Something's on his calendar, and for once it isn't a pint.",
		"He's busy right now. The stool can stay warm without him.",
	)
	add("christmas",
		"Cam's off somewhere festive. The pub will have to settle for a Christmas card.",
		"Too busy with the pav to make it to the pub. Merry Christmas.",
		"Somewhere between the ham and the backyard cricket. Back at the bar soon.",
	)
	add("new-year",
		"Saving himself for the countdown. Check back near midnight.",
		"New year, same thirst. Expect a sighting any minute.",
	)
	add("australia-day",
		"Cam's having a quiet one today. He'll raise a glass when we change the date.",
		"Not a day for flag capes. Cam will see you at the pub on the 27th.",
	)
	add("melbourne-cup",
		"Cam's skipping the Cup. The only race he backs is to the bar before last orders.",
		"No horses were harmed in the making of Cam's day off.",
	)
	return lines
}

// LineStore holds the enabled lines in memory. It is safe for concurrent use.
type LineStore struct {
	mu    sync.RWMutex
	lines []storedLine
}

type storedLine struct {
	text string
	ctx  Context
}

// NewLineStore starts with the built-in lines.
func NewLineStore() *LineStore {
	s := &LineStore{}
	s.Set(DefaultLines())
	return s
}

// Set replaces the lines. Lines whose text or context doesn't pass the
// checks are left out.
func (s *LineStore) Set(lines []Line) {
	out := make([]storedLine, 0, len(lines))
	for _, l := range lines {
		text, err := CheckLineText(l.Text)
		if err != nil {
			continue
		}
		ctx, err := ParseContext(l.Context)
		if err != nil {
			continue
		}
		out = append(out, storedLine{text, ctx})
	}
	s.mu.Lock()
	s.lines = out
	s.mu.Unlock()
}

// Len is the number of lines held.
func (s *LineStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.lines)
}

// pick returns the lines for the moment: every line whose date, work or
// busy context applies, or, when none does, the general lines.
func (s *LineStore) pick(now time.Time, atWork, busy bool) (lines []string, contextual bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var general []string
	for _, l := range s.lines {
		switch l.ctx.kind {
		case "general":
			general = append(general, l.text)
		case "work":
			if atWork {
				lines = append(lines, l.text)
			}
		case "busy":
			if busy {
				lines = append(lines, l.text)
			}
		case "date":
			if l.ctx.CoversDate(now) {
				lines = append(lines, l.text)
			}
		}
	}
	if len(lines) > 0 {
		return lines, true
	}
	return general, false
}
