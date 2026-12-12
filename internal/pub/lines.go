package pub

import (
	"bufio"
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// The "not at a pub" lines live in a plain text file, so they can change
// without a code change or a deploy. The app reads it from the publines
// branch on GitHub (see LineFeed) and falls back to DefaultLines.
//
// File format: one line per line of text. Blank lines and lines starting
// with "#" are ignored. Lines before any section header, or under [general],
// are the everyday lines. These sections are for context:
//
//	[work]                 Cam is in a work zone in Home Assistant
//	[busy]                 one of the busy calendars has an event on now
//	[christmas]            24 to 26 December, Melbourne time
//	[new-year]             31 December and 1 January
//	[dates 05-19]          one day (MM-DD)
//	[dates 12-20..01-02]   a run of days, which may wrap past New Year
//
// When any context section applies, the line comes from those sections
// only; otherwise from the general lines.

const (
	// MaxLineRunes keeps a line short enough for the hero on a phone.
	MaxLineRunes = 160
	// MinGeneralLines is the fewest everyday lines a file may have.
	MinGeneralLines = 3
	// MaxLines caps the whole file.
	MaxLines = 300
	// MaxLinesFileBytes caps the file's size.
	MaxLinesFileBytes = 64 << 10
)

// DatedLines are lines for a span of the year, given as month-day pairs in
// Melbourne time. From may be after To when the span wraps past New Year.
type DatedLines struct {
	Label    string
	From, To MonthDay
	Lines    []string
}

// MonthDay is a day of the year without the year.
type MonthDay struct {
	Month time.Month
	Day   int
}

func (m MonthDay) String() string { return fmt.Sprintf("%02d-%02d", int(m.Month), m.Day) }

func (m MonthDay) before(o MonthDay) bool {
	if m.Month != o.Month {
		return m.Month < o.Month
	}
	return m.Day < o.Day
}

// Covers reports whether t's Melbourne date falls in the span.
func (d DatedLines) Covers(t time.Time) bool {
	local := t.In(melbourneLoc)
	day := MonthDay{local.Month(), local.Day()}
	if !d.To.before(d.From) {
		return !day.before(d.From) && !d.To.before(day)
	}
	// Wraps past New Year.
	return !day.before(d.From) || !d.To.before(day)
}

// LineSet is one complete set of lines.
type LineSet struct {
	General []string
	Work    []string
	Busy    []string
	Dated   []DatedLines
}

// Count is the number of lines in the set.
func (s LineSet) Count() int {
	n := len(s.General) + len(s.Work) + len(s.Busy)
	for _, d := range s.Dated {
		n += len(d.Lines)
	}
	return n
}

// Summary describes the set for logs, without any of its text.
func (s LineSet) Summary() string {
	parts := []string{fmt.Sprintf("%d general", len(s.General))}
	if len(s.Work) > 0 {
		parts = append(parts, fmt.Sprintf("%d work", len(s.Work)))
	}
	if len(s.Busy) > 0 {
		parts = append(parts, fmt.Sprintf("%d busy", len(s.Busy)))
	}
	for _, d := range s.Dated {
		parts = append(parts, fmt.Sprintf("%d %s", len(d.Lines), d.Label))
	}
	return strings.Join(parts, ", ")
}

// Format writes the set back out in the file format.
func (s LineSet) Format() string {
	var b strings.Builder
	write := func(header string, lines []string) {
		if len(lines) == 0 {
			return
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "[%s]\n", header)
		for _, l := range lines {
			b.WriteString(l)
			b.WriteString("\n")
		}
	}
	write("general", s.General)
	write("work", s.Work)
	write("busy", s.Busy)
	for _, d := range s.Dated {
		write(d.Label, d.Lines)
	}
	return b.String()
}

// namedSpans are the date sections with a name of their own.
var namedSpans = map[string][2]MonthDay{
	"christmas": {{time.December, 24}, {time.December, 26}},
	"new-year":  {{time.December, 31}, {time.January, 1}},
}

// ParseLines reads a lines file. It rejects the whole file on any problem,
// so a bad edit leaves the lines the site already has in place.
func ParseLines(data []byte) (LineSet, error) {
	var set LineSet
	if len(data) > MaxLinesFileBytes {
		return set, fmt.Errorf("file is %d bytes; the limit is %d", len(data), MaxLinesFileBytes)
	}
	if !utf8.Valid(data) {
		return set, fmt.Errorf("file is not UTF-8 text")
	}

	target := &set.General
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), MaxLinesFileBytes+1)
	n := 0
	for sc.Scan() {
		n++
		raw := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff"))
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		if strings.HasPrefix(raw, "[") {
			if !strings.HasSuffix(raw, "]") {
				return LineSet{}, fmt.Errorf("line %d: section header %q has no closing ]", n, raw)
			}
			header := strings.ToLower(strings.Join(strings.Fields(raw[1:len(raw)-1]), " "))
			if seen[header] {
				return LineSet{}, fmt.Errorf("line %d: section [%s] appears twice", n, header)
			}
			seen[header] = true
			t, err := set.section(header)
			if err != nil {
				return LineSet{}, fmt.Errorf("line %d: %w", n, err)
			}
			target = t
			continue
		}
		if err := checkLine(raw); err != nil {
			return LineSet{}, fmt.Errorf("line %d: %w", n, err)
		}
		*target = append(*target, raw)
	}
	if err := sc.Err(); err != nil {
		return LineSet{}, err
	}

	if len(set.General) < MinGeneralLines {
		return LineSet{}, fmt.Errorf("needs at least %d general lines, has %d", MinGeneralLines, len(set.General))
	}
	if set.Count() > MaxLines {
		return LineSet{}, fmt.Errorf("has %d lines; the limit is %d", set.Count(), MaxLines)
	}
	for _, d := range set.Dated {
		if len(d.Lines) == 0 {
			return LineSet{}, fmt.Errorf("section [%s] has no lines", d.Label)
		}
	}
	return set, nil
}

// section returns where lines under header go.
func (s *LineSet) section(header string) (*[]string, error) {
	switch header {
	case "general":
		return &s.General, nil
	case "work":
		return &s.Work, nil
	case "busy":
		return &s.Busy, nil
	}
	if span, ok := namedSpans[header]; ok {
		s.Dated = append(s.Dated, DatedLines{Label: header, From: span[0], To: span[1]})
		return &s.Dated[len(s.Dated)-1].Lines, nil
	}
	if rest, ok := strings.CutPrefix(header, "dates "); ok {
		from, to, err := parseSpan(strings.ReplaceAll(rest, " ", ""))
		if err != nil {
			return nil, err
		}
		s.Dated = append(s.Dated, DatedLines{Label: header, From: from, To: to})
		return &s.Dated[len(s.Dated)-1].Lines, nil
	}
	return nil, fmt.Errorf("unknown section [%s]; use general, work, busy, christmas, new-year or dates MM-DD..MM-DD", header)
}

func parseSpan(s string) (MonthDay, MonthDay, error) {
	a, b, ranged := strings.Cut(s, "..")
	from, err := parseMonthDay(a)
	if err != nil {
		return MonthDay{}, MonthDay{}, err
	}
	if !ranged {
		return from, from, nil
	}
	to, err := parseMonthDay(b)
	return from, to, err
}

func parseMonthDay(s string) (MonthDay, error) {
	m, d, ok := strings.Cut(s, "-")
	month, err1 := strconv.Atoi(m)
	day, err2 := strconv.Atoi(d)
	if !ok || err1 != nil || err2 != nil || len(m) != 2 || len(d) != 2 || month < 1 || month > 12 || day < 1 {
		return MonthDay{}, fmt.Errorf("date %q should look like 12-25", s)
	}
	// 2024 is a leap year, so 02-29 is allowed.
	if day > time.Date(2024, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day() {
		return MonthDay{}, fmt.Errorf("date %q doesn't exist", s)
	}
	return MonthDay{time.Month(month), day}, nil
}

// checkLine holds a line to what the hero can show: plain text, one short
// sentence or two.
func checkLine(l string) error {
	if n := utf8.RuneCountInString(l); n > MaxLineRunes {
		return fmt.Errorf("line is %d characters; the limit is %d", n, MaxLineRunes)
	}
	for _, r := range l {
		switch {
		case unicode.IsControl(r), r == '\u2028', r == '\u2029':
			return fmt.Errorf("line has a control character")
		case r == '<' || r == '>':
			return fmt.Errorf("line has < or >; lines are plain text")
		}
	}
	return nil
}

// DefaultLines are the lines built into the binary, used until the file
// is read and whenever it can't be.
func DefaultLines() LineSet {
	return LineSet{
		General: []string{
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
		},
		Work: []string{
			"Cam is at work, writing tests for things that haven't broken yet.",
			"Office hours. The only thing he's pouring right now is coffee.",
			"He's earning the next round. Check back after knock-off.",
		},
		Busy: []string{
			"Cam's tied up for the moment. The bar will have to wait.",
			"Something's on his calendar, and for once it isn't a pint.",
			"He's busy right now. The stool can stay warm without him.",
		},
		Dated: []DatedLines{
			{
				Label: "christmas",
				From:  MonthDay{time.December, 24}, To: MonthDay{time.December, 26},
				Lines: []string{
					"Cam's off somewhere festive. The pub will have to settle for a Christmas card.",
					"Too busy with the pav to make it to the pub. Merry Christmas.",
					"Somewhere between the ham and the backyard cricket. Back at the bar soon.",
				},
			},
			{
				Label: "new-year",
				From:  MonthDay{time.December, 31}, To: MonthDay{time.January, 1},
				Lines: []string{
					"Saving himself for the countdown. Check back near midnight.",
					"New year, same thirst. Expect a sighting any minute.",
				},
			},
		},
	}
}

// LineStore holds the current lines. It is safe for concurrent use.
type LineStore struct {
	mu  sync.RWMutex
	set LineSet
}

// NewLineStore starts with the built-in lines.
func NewLineStore() *LineStore {
	return &LineStore{set: DefaultLines()}
}

// Get returns the current set.
func (s *LineStore) Get() LineSet {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.set
}

// Set replaces the current set.
func (s *LineStore) Set(set LineSet) {
	s.mu.Lock()
	s.set = set
	s.mu.Unlock()
}
