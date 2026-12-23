package archive

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"
)

// Segment boundaries of one uninterrupted recording differ by rounding, so
// up to joinTolerance between two segments is continuous, as in the timeline
// and the daily archive. Nothing longer is closed up.
func TestResolveJoinsSegmentsWithinTolerance(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	second := func(gap time.Duration) []Segment {
		start := base.Add(2*time.Second + gap)
		return []Segment{{ID: 1, Start: base, End: base.Add(2 * time.Second)}, {ID: 2, Start: start, End: start.Add(2 * time.Second)}}
	}
	for _, gap := range []time.Duration{time.Nanosecond, 312 * time.Microsecond, joinTolerance} {
		segments := second(gap)
		spans, err := Resolve(segments, base.Add(time.Second), base.Add(3*time.Second))
		if err != nil || len(spans) != 2 || spans[0].Length != time.Second || spans[1].Offset != 0 || spans[1].Length != time.Second-gap {
			t.Errorf("across %v: %+v, %v", gap, spans, err)
		}
		// An interval may end between the two segments, or begin there.
		if spans, err := Resolve(segments, base.Add(time.Second), segments[1].Start); err != nil || len(spans) != 1 || spans[0].Length != time.Second {
			t.Errorf("up to the second segment, %v later: %+v, %v", gap, spans, err)
		}
		if span, err := At(segments, segments[0].End); err != nil || span.Segment.ID != 2 || span.Offset != 0 {
			t.Errorf("at the first end, %v before the second segment: %+v, %v", gap, span, err)
		}
	}
	segments := second(joinTolerance + time.Nanosecond)
	if _, err := Resolve(segments, base.Add(time.Second), base.Add(3*time.Second)); !errors.Is(err, ErrGap) {
		t.Errorf("a real gap was closed up: %v", err)
	}
	if _, err := At(segments, segments[0].End); !errors.Is(err, ErrGap) {
		t.Errorf("audio inside a real gap: %v", err)
	}
	if _, err := At(segments, segments[1].End); !errors.Is(err, ErrGap) {
		t.Errorf("audio after the last segment: %v", err)
	}
	if span, err := At(segments, base.Add(500*time.Millisecond)); err != nil || span.Segment.ID != 1 || span.Offset != 500*time.Millisecond {
		t.Errorf("inside a segment: %+v, %v", span, err)
	}
}

// ffprobe prints packet lengths rounded to microseconds. For AAC at 48 kHz
// (1024 samples, 21.333... ms) the lost third adds up to 56 ms in an hour,
// which would leave a gap after every hour-long segment.
func TestPacketDurationDoesNotAddUpRounding(t *testing.T) {
	requireFFmpeg(t)
	path := filepath.Join(t.TempDir(), "long.aac")
	encode(t, path, "-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono:d=300", "-c:a", "aac", "-b:a", "32k")
	seconds, err := packetDuration(context.Background(), "ffprobe", path)
	if err != nil {
		t.Fatal(err)
	}
	const frame = 1024.0 / 48000
	if frames := math.Round(seconds / frame); frames < 14062 || math.Abs(seconds-frames*frame) > 1e-6 {
		t.Fatalf("measured %.6f s, %.1f ms away from %.0f whole frames", seconds, 1000*(seconds-frames*frame), frames)
	}
}

// The beginning of a recording is looked up across rounded boundaries and
// overlapping segments, but not across a gap.
func TestContinuousSince(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) time.Time { return base.Add(d) }
	segments := []Segment{
		{ID: 1, Start: base, End: at(10 * time.Second)},
		// 51 ms later: a new recording, whose first segment also covers the
		// next, short one.
		{ID: 2, Start: at(10*time.Second + 51*time.Millisecond), End: at(20 * time.Second)},
		{ID: 3, Start: at(12 * time.Second), End: at(13 * time.Second)},
		{ID: 4, Start: at(20*time.Second + 50*time.Millisecond), End: at(30 * time.Second)},
		{ID: 5, Start: at(30*time.Second - 39*time.Microsecond), End: at(40 * time.Second)},
	}
	for i, want := range []int{0, 1, 1, 1, 1} {
		if got := ContinuousSince(segments, segments[i].Start); !got.Equal(segments[want].Start) {
			t.Errorf("segment %d is recorded since %v, want %v", segments[i].ID, got.Sub(base), segments[want].Start.Sub(base))
		}
	}
}
