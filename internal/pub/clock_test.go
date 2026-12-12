package pub

import (
	"testing"
	"time"
)

func TestNormalizeClockText(t *testing.T) {
	summer := time.Date(2026, 11, 15, 6, 0, 0, 0, time.UTC) // 15 Nov, AEDT
	winter := time.Date(2026, 7, 15, 6, 0, 0, 0, time.UTC)  // 15 Jul, AEST

	cases := []struct {
		in   string
		now  time.Time
		want string
	}{
		{"4:35pm", summer, "4:35 PM AEDT"},
		{"2:10 PM", summer, "2:10 PM AEDT"},
		{"18:30", summer, "6:30 PM AEDT"},
		{"6pm", summer, "6:00 PM AEDT"},
		{"6:08 PM", winter, "6:08 PM AEST"},
		{"  ", summer, ""},
		{"after work", summer, "after work"},
	}
	for _, c := range cases {
		if got := NormalizeClockText(c.in, c.now); got != c.want {
			t.Errorf("NormalizeClockText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
