package archive

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func timingFixture(t *testing.T) (*sql.DB, string) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	root := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(root, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE segments (id INTEGER PRIMARY KEY, station_id INTEGER, filename TEXT, filepath TEXT,
		start_time TEXT, end_time TEXT, duration_sec REAL, size_bytes INTEGER, codec TEXT, status TEXT, created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	return db, root
}

func encode(t *testing.T, path string, args ...string) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error", "-y"}, append(args, path)...)...).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
}

func stored(t *testing.T, db *sql.DB, path string) (time.Time, float64) {
	t.Helper()
	var start string
	var seconds float64
	if err := db.QueryRow(`SELECT start_time,duration_sec FROM segments WHERE filepath=?`, path).Scan(&start, &seconds); err != nil {
		t.Fatal(err)
	}
	at, err := time.Parse(time.RFC3339Nano, start)
	if err != nil {
		t.Fatal(err)
	}
	return at, seconds
}

// For formats whose packets are measured (FLAC, ADTS AAC), the measured
// length wins over the manifest span: a segment holding less audio than its
// span is not stretched over it, and the first segment of a run, whose span
// starts at 0 before its first packet, is placed at the end of its span.
func TestMeasuredDurationTakesPrecedenceOverManifest(t *testing.T) {
	db, root := timingFixture(t)
	anchor := time.Date(2026, 12, 10, 8, 49, 23, 0, time.UTC)
	for _, ext := range []string{".flac", ".aac"} {
		codec := map[string][]string{".flac": {"-c:a", "flac"}, ".aac": {"-c:a", "aac", "-b:a", "64k"}}[ext]
		first := filepath.Join(root, "first"+ext)
		encode(t, first, append([]string{"-f", "lavfi", "-i", "sine=sample_rate=44100:duration=4"}, codec...)...)
		measured, err := MeasureDuration(context.Background(), "ffprobe", first)
		if err != nil {
			t.Fatal(err)
		}
		// The manifest claims 4.4 s from 0 (within 10 % of the length).
		claimed := measured + 400*time.Millisecond
		if err := IndexManifestSegment(context.Background(), db, root, 1, first, anchor, claimed, true, "ffprobe"); err != nil {
			t.Fatal(err)
		}
		start, seconds := stored(t, db, first)
		if math.Abs(seconds-measured.Seconds()) > 0.001 || math.Abs(start.Sub(anchor).Seconds()-0.4) > 0.001 {
			t.Errorf("%s first segment: start +%s, %.3f s; want +0.4 s, %.3f s", ext, start.Sub(anchor), seconds, measured.Seconds())
		}
		later := filepath.Join(root, "later"+ext)
		encode(t, later, append([]string{"-f", "lavfi", "-i", "sine=sample_rate=44100:duration=4"}, codec...)...)
		if err := IndexManifestSegment(context.Background(), db, root, 1, later, anchor, claimed, false, "ffprobe"); err != nil {
			t.Fatal(err)
		}
		if start, seconds := stored(t, db, later); !start.Equal(anchor) || math.Abs(seconds-measured.Seconds()) > 0.001 {
			t.Errorf("%s later segment: start %s, %.3f s", ext, start, seconds)
		}
		// A file holding clearly more than its span is refused.
		err = IndexManifestSegment(context.Background(), db, root, 1, later, anchor, measured/2, false, "ffprobe")
		if !errors.Is(err, ErrUnreadableMedia) {
			t.Errorf("%s: more audio than the span accepted: %v", ext, err)
		}
	}
	// An estimated MP3 length keeps the manifest's value.
	mp3 := filepath.Join(root, "a.mp3")
	encode(t, mp3, "-f", "lavfi", "-i", "sine=duration=4", "-c:a", "libmp3lame", "-b:a", "64k")
	if err := IndexManifestSegment(context.Background(), db, root, 1, mp3, anchor, 4100*time.Millisecond, true, "ffprobe"); err != nil {
		t.Fatal(err)
	}
	if start, seconds := stored(t, db, mp3); !start.Equal(anchor) || seconds != 4.1 {
		t.Errorf("mp3: start %s, %.3f s", start, seconds)
	}
}

// FLAC frames copied from a chained Ogg stream (recordings made before the
// lossless re-encode) restart their timestamps at every chain boundary; the
// measured length still counts every frame once.
func TestPacketDurationAcrossChainedFLACResets(t *testing.T) {
	_, root := timingFixture(t)
	var chained []byte
	for i, seconds := range []string{"2.5", "1.5", "3"} {
		chain := filepath.Join(root, "chain"+string(rune('0'+i))+".oga")
		encode(t, chain, "-f", "lavfi", "-i", "sine=sample_rate=44100:duration="+seconds, "-c:a", "flac", "-f", "ogg")
		data, err := os.ReadFile(chain)
		if err != nil {
			t.Fatal(err)
		}
		chained = append(chained, data...)
	}
	source := filepath.Join(root, "chained.oga")
	if err := os.WriteFile(source, chained, 0600); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(root, "copied.flac")
	encode(t, copied, "-i", source, "-c:a", "copy")
	got, err := packetDuration(context.Background(), "ffprobe", copied)
	if err != nil || math.Abs(got-7) > 0.01 {
		t.Fatalf("measured %.3f s of 7 s: %v", got, err)
	}
}
