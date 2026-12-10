package transcribe

import (
	"fmt"
	"strings"
	"time"
)

// TimedLine is a stored transcript line with observed UTC times. Like segment
// times, these are arrival estimates, not authoritative broadcast times.
type TimedLine struct {
	Start, End time.Time
	Text       string
}

func cueText(text string) string {
	// A cue separator inside the text would end the cue early.
	return strings.ReplaceAll(text, "-->", "→")
}

func clock(d time.Duration, separator string) string {
	if d < 0 {
		d = 0
	}
	ms := d.Milliseconds()
	return fmt.Sprintf("%02d:%02d:%02d%s%03d", ms/3600000, ms/60000%60, ms/1000%60, separator, ms%1000)
}

// SRT renders cues relative to origin, the start of the transcribed range.
func SRT(lines []TimedLine, origin time.Time) string {
	var b strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", i+1, clock(line.Start.Sub(origin), ","), clock(line.End.Sub(origin), ","), cueText(line.Text))
	}
	return b.String()
}

// VTT renders WebVTT cues relative to origin.
func VTT(lines []TimedLine, origin time.Time) string {
	var b strings.Builder
	b.WriteString("WEBVTT\n\n")
	for _, line := range lines {
		fmt.Fprintf(&b, "%s --> %s\n%s\n\n", clock(line.Start.Sub(origin), "."), clock(line.End.Sub(origin), "."), cueText(line.Text))
	}
	return b.String()
}

// Text renders one line per cue prefixed with its UTC start time.
func Text(lines []TimedLine) string {
	var b strings.Builder
	for _, line := range lines {
		fmt.Fprintf(&b, "[%s UTC] %s\n", line.Start.UTC().Format("2006-01-02 15:04:05"), line.Text)
	}
	return b.String()
}
