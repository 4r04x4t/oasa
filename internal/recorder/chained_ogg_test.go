package recorder

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// Icecast starts a new Ogg chain at every title change. Recent FFmpeg
// versions carry the chain boundary into a copied .opus or .ogg segment;
// the container length then covers only the last chain (or is unknown) and
// ffprobe warns on stderr. Such segments are measured by their packets and
// indexed like any other.
func TestChainedOggCopySegmentsAreIndexed(t *testing.T) {
	needFFmpeg(t)
	const songs, songSeconds, segmentSeconds = 6, 25, 60
	for _, c := range []struct{ codec, encoder, ext string }{{"opus", "libopus", ".opus"}, {"vorbis", "libvorbis", ".ogg"}} {
		t.Run(c.codec, func(t *testing.T) {
			var stream []byte
			for i := 0; i < songs; i++ {
				song := filepath.Join(t.TempDir(), "song.ogg")
				if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
					fmt.Sprintf("sine=frequency=%d:sample_rate=48000:duration=%d", 300+40*i, songSeconds), "-ac", "2",
					"-c:a", c.encoder, "-b:a", "96k", "-page_duration", "200000", "-serial_offset", fmt.Sprint(1000+i),
					"-metadata", fmt.Sprintf("title=Song %d", i), "-f", "ogg", song).CombinedOutput(); err != nil {
					t.Skipf("no %s encoder: %v %s", c.encoder, err, out)
				}
				data, err := os.ReadFile(song)
				if err != nil {
					t.Fatal(err)
				}
				stream = append(stream, data...)
			}
			source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/ogg")
				w.Write(stream)
			}))
			defer source.Close()
			db, root, dir := salvageFixture(t)
			plan, err := Copy.Plan(SourceInfo{Codec: c.codec, Channels: 2, SampleRate: 48000})
			if err != nil || plan.Ext != c.ext {
				t.Fatalf("plan %+v: %v", plan, err)
			}
			station := Station{ID: 1, Slug: "station", URL: source.URL, SegmentSeconds: segmentSeconds}
			if out, err := exec.Command("ffmpeg", captureArgs(station, plan.Args, plan.Ext, dir)...).Output(); err != nil {
				t.Fatalf("capture: %v %s", err, out)
			}
			rows, err := readManifest(dir)
			if err != nil || len(rows) != 3 {
				t.Fatalf("%d segments listed: %v", len(rows), err)
			}
			anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 200e6}, true); err != nil {
				t.Fatal(err)
			}
			// An earlier version gave the first segment up because of the warning.
			if _, err := db.Exec(`CREATE TABLE go_unindexable_segments(filepath TEXT PRIMARY KEY,station_id INTEGER,start_time TEXT,end_time TEXT,
				reason TEXT,attempts INTEGER,size_bytes INTEGER,mtime_ns INTEGER,updated_at TEXT)`); err != nil {
				t.Fatal(err)
			}
			first := filepath.Join(dir, rows[0].name)
			info, err := os.Stat(first)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO go_unindexable_segments VALUES(?,1,'x','x',?,?,?,?,'x')`, first,
				"segment media cannot be indexed: invalid duration for "+rows[0].name+": \"[ogg @ 0x5581] failed to create or replace stream\\nN/A\\n\"",
				unindexableAfter, info.Size(), info.ModTime().UnixNano()); err != nil {
				t.Fatal(err)
			}
			if err := indexManifest(context.Background(), db, root, 1, dir, "ffprobe", nil, nil); err != nil {
				t.Errorf("indexing: %v", err)
			}
			var indexed int
			var seconds float64
			if err := db.QueryRow(`SELECT count(*),COALESCE(sum(duration_sec),0) FROM segments`).Scan(&indexed, &seconds); err != nil {
				t.Fatal(err)
			}
			if indexed != len(rows) || seconds < songs*songSeconds-1 || seconds > songs*songSeconds+1 {
				t.Fatalf("%d of %d segments indexed with %.1f s of the recorded %d s", indexed, len(rows), seconds, songs*songSeconds)
			}
			if n := count(t, db, `SELECT count(*) FROM go_unindexable_segments`); n != 0 {
				t.Errorf("%d segments are still marked unindexable", n)
			}
			// The title changes leave no gap or overlap between segments.
			segments, err := archive.Segments(context.Background(), db, 1)
			if err != nil {
				t.Fatal(err)
			}
			for i := 1; i < len(segments); i++ {
				if apart := segments[i].Start.Sub(segments[i-1].End).Abs(); apart > time.Millisecond {
					t.Errorf("segments %d and %d are %v apart", i-1, i, apart)
				}
			}
		})
	}
}
