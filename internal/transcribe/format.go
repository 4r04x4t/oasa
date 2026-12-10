package transcribe

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// TimedLine is a stored transcript line with observed UTC times. Like segment
// times, these are arrival estimates, not authoritative broadcast times.
type TimedLine struct {
	Start, End time.Time
	Text       string
	// Confidence is 0 to 1, or 0 when unknown.
	Confidence float64
}

func cueText(text string) string {
	// A cue separator inside the text would end the cue early, and so would
	// a blank line (translations can contain one): line breaks are kept, but
	// blank lines are removed and each line's spacing is collapsed.
	text = strings.ReplaceAll(text, "-->", "→")
	var lines []string
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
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

// PlainText renders the recognised text only, one cue per line, like the
// tracklist variant of the title log.
func PlainText(lines []TimedLine) string {
	var b strings.Builder
	for _, line := range lines {
		b.WriteString(line.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

// JSONSegment is one cue of the JSON output, with UTC archive times.
type JSONSegment struct {
	Start      string   `json:"start"`
	End        string   `json:"end"`
	Text       string   `json:"text"`
	Confidence *float64 `json:"confidence"`
}

// JSONSegments converts cues for the JSON output; an unknown confidence is
// null.
func JSONSegments(lines []TimedLine) []JSONSegment {
	out := make([]JSONSegment, 0, len(lines))
	for _, line := range lines {
		segment := JSONSegment{Start: line.Start.UTC().Format(time.RFC3339Nano), End: line.End.UTC().Format(time.RFC3339Nano), Text: line.Text}
		if line.Confidence > 0 {
			confidence := math.Round(line.Confidence*1000) / 1000
			segment.Confidence = &confidence
		}
		out = append(out, segment)
	}
	return out
}
