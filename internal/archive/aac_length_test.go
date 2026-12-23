package archive

import (
	"context"
	"math"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// aacJoinFixture encodes the lavfi source as raw ADTS AAC and returns the
// file as one recorded segment with its measured length, as indexing does.
func aacJoinFixture(t *testing.T, dir, source string) Segment {
	t.Helper()
	path := filepath.Join(dir, "segment-000000000.aac")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", source,
		"-ac", "2", "-c:a", "aac", "-b:a", "128k", path).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	length, err := MeasureDuration(context.Background(), "ffprobe", path)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return Segment{ID: 1, StationID: 1, Path: path, Start: start, End: start.Add(length)}
}

// Raw ADTS AAC has no length, and ffprobe's format=duration is only a guess
// from the bit rate of the first frames. An AAC recording joined or clipped
// without re-encoding must be checked by its measured length, not by that
// guess, and a file that holds less audio than expected is still refused.
func TestAACOriginalDayAndClipAreCheckedByMeasuredLength(t *testing.T) {
	requireFFmpeg(t)
	ctx := context.Background()
	for name, source := range map[string]string{
		"silent opening": "aevalsrc='(0.3*sin(2*PI*440*t)+0.2*(random(0)-0.5))*gte(t,8)':s=44100:d=60",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			segment := aacJoinFixture(t, dir, source)
			spans, err := Resolve([]Segment{segment}, segment.Start.Add(time.Second), segment.End.Add(-time.Second))
			if err != nil {
				t.Fatal(err)
			}
			want := segment.End.Sub(segment.Start) - 2*time.Second
			check := func(kind, path string, err error) {
				t.Helper()
				if err != nil {
					t.Errorf("%s of an intact AAC recording is refused: %v", kind, err)
					return
				}
				got, err := MeasureDuration(ctx, "ffprobe", path)
				if err != nil || math.Abs((got-want).Seconds()) > 0.2 {
					t.Errorf("%s holds %v, want %v (%v)", kind, got, want, err)
				}
			}
			day := filepath.Join(dir, "day.aac")
			_, err = RenderDay(ctx, dir, day, "auto", spans, "ffmpeg", "ffprobe")
			check("day", day, err)
			clip := filepath.Join(dir, "clip.aac")
			err = ExportWithOptions(ctx, dir, clip, ExportOptions{Format: "copy"}, spans, "ffmpeg", "ffprobe", nil)
			check("original clip", clip, err)

			// The index claims 5 s more than the file holds.
			segment.End = segment.End.Add(5 * time.Second)
			spans, err = Resolve([]Segment{segment}, segment.Start, segment.End)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := RenderDay(ctx, dir, filepath.Join(dir, "short-day.aac"), "auto", spans, "ffmpeg", "ffprobe"); err == nil {
				t.Error("a day with 5 s of audio missing was accepted")
			}
			if err := ExportWithOptions(ctx, dir, filepath.Join(dir, "short-clip.aac"), ExportOptions{Format: "copy"}, spans, "ffmpeg", "ffprobe", nil); err == nil {
				t.Error("a clip with 5 s of audio missing was accepted")
			}
		})
	}
}
