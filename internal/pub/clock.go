package pub

import (
	"strings"
	"time"

	// Embed the time zone database so Melbourne time (and the AEST/AEDT
	// switch) is right even on a host or container image without tzdata.
	// Without it, LoadLocation fails and every time is shown as AEDT (+11),
	// an hour out for half the year.
	_ "time/tzdata"
)

// clockTextLayouts are the ways Cam is likely to type an arrival time.
var clockTextLayouts = []string{
	"3:04 PM", "3:04PM", "3:04 pm", "3:04pm",
	"3 PM", "3PM", "3 pm", "3pm",
	"3.04 PM", "3.04PM", "3.04 pm", "3.04pm",
	"15:04",
}

// NormalizeClockText turns a typed time such as "4:35pm" or "18:30" into the
// "4:35 PM AEDT" form the radar uses, on the Melbourne date of now. Text it
// can't read as a time is returned trimmed but otherwise as typed.
func NormalizeClockText(text string, now time.Time) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	for _, layout := range clockTextLayouts {
		t, err := time.Parse(layout, text)
		if err != nil {
			continue
		}
		local := now.In(melbourneLoc)
		at := time.Date(local.Year(), local.Month(), local.Day(), t.Hour(), t.Minute(), 0, 0, melbourneLoc)
		return FormatClockTime(at)
	}
	return text
}
