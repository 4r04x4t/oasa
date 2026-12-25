package archive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestSegmentsAndResolve(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE segments (id INTEGER, station_id INTEGER, filepath TEXT, start_time TEXT, end_time TEXT, status TEXT,
			codec TEXT, size_bytes INTEGER);
		INSERT INTO segments(id,station_id,filepath,start_time,end_time,status) VALUES
		(1,1,'first','2026-01-01T01:00:00+01:00','2026-01-01T01:00:02+01:00','completed'),
		(2,1,'second','2026-01-01T00:00:02Z','2026-01-01T00:00:04Z','completed'),
		(3,2,'other','2026-01-01T00:00:00Z','2026-01-01T00:00:10Z','completed')`)
	if err != nil {
		t.Fatal(err)
	}
	segments, err := Segments(context.Background(), db, 1)
	if err != nil || len(segments) != 2 || segments[0].ID != 1 {
		t.Fatalf("segments = %+v, %v", segments, err)
	}
	start := segments[0].Start.Add(time.Second)
	spans, err := Resolve(segments, start, start.Add(2*time.Second))
	if err != nil || len(spans) != 2 || spans[0].Offset != time.Second || spans[1].Length != time.Second {
		t.Fatalf("spans = %+v, %v", spans, err)
	}
	segments[1].Start = segments[1].Start.Add(60 * time.Millisecond)
	if _, err := Resolve(segments, start, start.Add(2*time.Second)); !errors.Is(err, ErrGap) {
		t.Fatalf("expected gap, got %v", err)
	}
	if _, err := Resolve(segments, start, start); err == nil {
		t.Fatal("accepted empty interval")
	}
}

// SegmentsBetween filters texts through the index, but the parsed times
// decide: the same moment sorts differently with another UTC offset.
func TestSegmentsBetweenComparesTimesNotTexts(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE segments (id INTEGER, station_id INTEGER, filepath TEXT, start_time TEXT, end_time TEXT, status TEXT,
			codec TEXT, size_bytes INTEGER);
		INSERT INTO segments(id,station_id,filepath,start_time,end_time,status) VALUES
		(1,1,'before','2025-12-31T23:59:59.9Z','2026-01-01T00:05:00Z','completed'),
		(2,1,'from','2026-01-01T14:00:00+14:00','2026-01-01T14:05:00+14:00','completed'),
		(3,1,'to','2025-12-31T13:00:00-12:00','2025-12-31T13:05:00-12:00','completed'),
		(4,1,'after','2026-01-01T01:00:00.1Z','2026-01-01T01:05:00Z','completed'),
		(5,1,'recording','2026-01-01T00:10:00Z',NULL,'recording'),
		(6,2,'other','2026-01-01T00:10:00Z','2026-01-01T00:15:00Z','completed')`); err != nil {
		t.Fatal(err)
	}
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	segments, err := SegmentsBetween(context.Background(), db, 1, from, from.Add(time.Hour))
	if err != nil || len(segments) != 2 || segments[0].ID != 2 || segments[1].ID != 3 {
		t.Fatalf("segments = %+v, %v", segments, err)
	}
}

func TestSafePath(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	file := filepath.Join(outside, "audio.mp3")
	if err := os.WriteFile(file, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := SafePath(root, filepath.Join(root, "escape")); err == nil {
		t.Fatal("accepted a symlink outside the archive")
	}
	if _, err := SafePath(root, file); err == nil {
		t.Fatal("accepted a path outside the archive")
	}
}

func TestExportCrossSegment(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var segments []Segment
	for i, frequency := range []string{"440", "880"} {
		path := filepath.Join(dir, strconv.Itoa(i)+".wav")
		output, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency="+frequency+":duration=2", "-c:a", "pcm_s16le", path).CombinedOutput()
		if err != nil {
			t.Fatalf("generate input: %v: %s", err, output)
		}
		start := base.Add(time.Duration(i) * 2 * time.Second)
		segments = append(segments, Segment{ID: int64(i + 1), StationID: 1, Path: path, Start: start, End: start.Add(2 * time.Second)})
	}
	spans, err := Resolve(segments, base.Add(time.Second), base.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "clip.mp3")
	if err := Export(context.Background(), dir, destination, "mp3", spans); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", destination).Output()
	if err != nil {
		t.Fatal(err)
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(output)), 64)
	if err != nil || duration < 1.95 || duration > 2.1 {
		t.Fatalf("unexpected clip duration: %q, %v", output, err)
	}
	pcm, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", destination, "-ac", "1", "-ar", "48000", "-f", "s16le", "pipe:1").Output()
	if err != nil || len(pcm) < 4*48000 {
		t.Fatalf("decode clip: bytes=%d error=%v", len(pcm), err)
	}
	for _, check := range []struct {
		offset, low, high int
	}{
		{12000, 200, 240}, {60000, 420, 460},
	} {
		crossings := 0
		for i := check.offset + 1; i < check.offset+24000; i++ {
			previous := int16(binary.LittleEndian.Uint16(pcm[(i-1)*2:]))
			current := int16(binary.LittleEndian.Uint16(pcm[i*2:]))
			if previous <= 0 && current > 0 {
				crossings++
			}
		}
		if crossings < check.low || crossings > check.high {
			t.Fatalf("unexpected tone at sample %d: %d crossings", check.offset, crossings)
		}
	}
	if err := Export(context.Background(), dir, destination, "mp3", spans); err == nil {
		t.Fatal("overwrote an existing export")
	}
	// A FLAC export of PCM sources is bit-exact: decoding it gives back the
	// same samples as cutting the sources directly.
	flacClip := filepath.Join(dir, "clip.flac")
	if err := Export(context.Background(), dir, flacClip, "flac", spans); err != nil {
		t.Fatal(err)
	}
	if err := Export(context.Background(), dir, filepath.Join(dir, "clip2.mp3"), "flac", spans); err == nil {
		t.Fatal("FLAC export accepted a .mp3 destination")
	}
	decoded, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", flacClip, "-f", "s16le", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	reference, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-ss", "1", "-t", "1", "-i", filepath.Join(dir, "0.wav"),
		"-ss", "0", "-t", "1", "-i", filepath.Join(dir, "1.wav"), "-filter_complex", "[0:a][1:a]concat=n=2:v=0:a=1", "-f", "s16le", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, reference) {
		t.Fatalf("FLAC export is not bit-exact: %d vs %d bytes", len(decoded), len(reference))
	}
	if err := Export(context.Background(), dir, filepath.Join(dir, "clip.opus"), "opus", spans); err != nil {
		t.Fatalf("Opus export: %v", err)
	}
}

func TestIndexFileIsIdempotent(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "station_20260101_120000.wav")
	out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "pcm_s16le", path).CombinedOutput()
	if err != nil {
		t.Fatalf("generate input: %v: %s", err, out)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE segments (id INTEGER PRIMARY KEY, station_id INTEGER, filename TEXT, filepath TEXT,
		start_time TEXT, end_time TEXT, duration_sec REAL, size_bytes INTEGER, codec TEXT, status TEXT, created_at TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := IndexFile(context.Background(), db, dir, 1, path); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	var duration float64
	if err := db.QueryRow("SELECT count(*), duration_sec FROM segments").Scan(&count, &duration); err != nil {
		t.Fatal(err)
	}
	if count != 1 || duration < 0.99 || duration > 1.01 {
		t.Fatalf("count=%d duration=%v", count, duration)
	}
	if err := IndexFile(context.Background(), db, dir, 2, path); err == nil {
		t.Fatal("accepted a different station for indexed file")
	}
}
