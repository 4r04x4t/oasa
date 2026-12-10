package archive

import (
	"context"
	"math"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestDaySpans(t *testing.T) {
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	at := func(seconds float64) time.Time { return day.Add(time.Duration(seconds * float64(time.Second))) }
	segments := []Segment{
		{ID: 1, Start: at(-30), End: at(30)},      // starts the day before
		{ID: 2, Start: at(30.00002), End: at(90)}, // rounding, not a gap
		{ID: 3, Start: at(60), End: at(120)},      // overlaps segment 2
		{ID: 4, Start: at(200), End: at(260)},     // after an 80 s gap
		{ID: 5, Start: at(86390), End: at(86430)}, // runs into the next day
	}
	spans, gaps := DaySpans(segments, day, day.AddDate(0, 0, 1))
	if len(spans) != 5 || spans[0].Offset != 30*time.Second || spans[0].Length != 30*time.Second {
		t.Fatalf("spans: %+v", spans)
	}
	if spans[2].Segment.ID != 3 || spans[2].Offset != 30*time.Second || spans[2].Length != 30*time.Second {
		t.Fatalf("overlap not trimmed: %+v", spans[2])
	}
	if spans[4].Length != 10*time.Second {
		t.Fatalf("next day not cut off: %+v", spans[4])
	}
	if len(gaps) != 2 || !gaps[0].Start.Equal(at(120)) || !gaps[0].End.Equal(at(200)) ||
		!gaps[1].Start.Equal(at(260)) || !gaps[1].End.Equal(at(86390)) {
		t.Fatalf("gaps: %+v", gaps)
	}
	if spans, gaps := DaySpans(nil, day, day.AddDate(0, 0, 1)); len(spans) != 0 || len(gaps) != 1 {
		t.Fatalf("empty day: %v %v", spans, gaps)
	}
}

// FLAC segments keep the run's timestamps; joining them must still cut at
// the right places.
func TestRenderDayFromFLACSegments(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=d=6",
		"-c:a", "flac", "-f", "segment", "-segment_time", "2", "-reset_timestamps", "1",
		filepath.Join(dir, "s-%03d.flac")).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	var segments []Segment
	cursor := day
	for i := 0; i < 3; i++ {
		path := filepath.Join(dir, "s-00"+string(rune('0'+i))+".flac")
		length, err := packetDuration(context.Background(), "ffprobe", path)
		if err != nil {
			t.Fatal(err)
		}
		end := cursor.Add(time.Duration(length * float64(time.Second)))
		segments = append(segments, Segment{ID: int64(i + 1), StationID: 1, Path: path, Start: cursor, End: end})
		cursor = end
	}
	// Leave out the middle second of segment 2 as if it were a gap.
	spans := []Span{
		{Segment: segments[0], Length: segments[0].End.Sub(segments[0].Start)},
		{Segment: segments[1], Length: 500 * time.Millisecond},
		{Segment: segments[1], Offset: 1500 * time.Millisecond, Length: segments[1].End.Sub(segments[1].Start) - 1500*time.Millisecond},
		{Segment: segments[2], Length: segments[2].End.Sub(segments[2].Start)},
	}
	var want time.Duration
	for _, span := range spans {
		want += span.Length
	}
	for _, format := range []string{"flac", "original"} {
		destination := filepath.Join(dir, "day-"+format+".flac")
		got, err := RenderDay(context.Background(), dir, destination, format, spans, "ffmpeg", "ffprobe")
		if err != nil || got != want {
			t.Fatalf("%s: %s %v", format, got, err)
		}
		length, err := packetDuration(context.Background(), "ffprobe", destination)
		if err != nil || math.Abs(length-want.Seconds()) > 0.1 {
			t.Fatalf("%s: rendered %.3f s, want %.3f s: %v", format, length, want.Seconds(), err)
		}
	}
	if _, err := RenderDay(context.Background(), dir, filepath.Join(dir, "x.flac"), "flac", []Span{spans[1], spans[0]}, "ffmpeg", "ffprobe"); err == nil {
		t.Fatal("spans out of order accepted")
	}
}
