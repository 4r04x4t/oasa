package recorder

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/limits"
)

// olderRunStation is a station with one older run that still has a segment to
// index, and a live MP3 stream to record.
func olderRunStation(t *testing.T, capture string) (*sql.DB, *Manager) {
	t.Helper()
	needFFmpeg(t)
	audio := filepath.Join(t.TempDir(), "tone.mp3")
	tone(t, audio, "8")
	data, err := os.ReadFile(audio)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		for chunk := data; ; {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
			chunk = data[:2000] // about real time after the first burst
		}
	}))
	t.Cleanup(server.Close)
	db := titlesOnlyDB(t, server.URL, "timestamps")
	if _, err := db.Exec(`DROP TABLE segments;
		CREATE TABLE segments (id INTEGER PRIMARY KEY, station_id INTEGER, filename TEXT, filepath TEXT,
		start_time TEXT, end_time TEXT, duration_sec REAL, size_bytes INTEGER, codec TEXT, status TEXT, created_at TEXT);
		CREATE TABLE go_finalized_segments(segment_id INTEGER PRIMARY KEY,size_bytes INTEGER,mtime_ns INTEGER);
		CREATE TABLE go_salvaged_segments(segment_id INTEGER PRIMARY KEY,reason TEXT,created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE go_station_options SET capture=?`, capture); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, "titles", "run-1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	tone(t, filepath.Join(dir, "segment-000000000.mp3"), "1.0")
	anchor := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: 1500000}, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte("segment-000000000.mp3,0,1.0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(context.Background(), db, root, "ffmpeg", "ffprobe")
	manager.AllowPrivate = true // the test streams are on loopback
	manager.TitlesOff = true
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = manager.Stop(ctx, 1)
	})
	return db, manager
}

func within(t *testing.T, limit time.Duration, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// Indexing the older runs costs no air time: the capture starts beside it.
// Until it is done the station still says "recovering", which the server's
// daily jobs wait for.
func TestRecordingStartsWhileOlderRunsAreRecovered(t *testing.T) {
	db, manager := olderRunStation(t, "audio")
	pool := limits.NewPool(limits.PoolIndex, 1)
	archive.SetIndexGate(pool)
	t.Cleanup(func() { archive.SetIndexGate(nil) })
	release, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	within(t, 20*time.Second, "no capture while an older run was being recovered", func() bool {
		files, _ := filepath.Glob(filepath.Join(manager.Root, "titles", "run-*", "run.json"))
		return len(files) == 2
	})
	if state, _, _ := manager.Snapshot(1); state != "recovering" {
		t.Fatalf("state %q while recovering", state)
	}
	release()
	within(t, 20*time.Second, "the older run was not indexed", func() bool {
		state, _, _ := manager.Snapshot(1)
		return state == "recording" && count(t, db, "SELECT count(*) FROM segments") >= 1
	})
}

// A recovery that fails (a locked database) is retried while the station
// runs, not only at its next start; a titles-only station recovers the runs
// it recorded as audio too.
func TestFailedRecoveryIsRetriedWhileStationRuns(t *testing.T) {
	for _, capture := range []string{"audio", "metadata"} {
		t.Run(capture, func(t *testing.T) {
			db, manager := olderRunStation(t, capture)
			unlock := lockWrites(t, db)
			if err := manager.Start(1); err != nil {
				t.Fatal(err)
			}
			within(t, 15*time.Second, "the failed recovery was not reported", func() bool {
				_, _, problem := manager.Snapshot(1)
				return problem != ""
			})
			unlock()
			within(t, 20*time.Second, "the older run was not indexed while the station ran", func() bool {
				var n int
				_ = db.QueryRow(`SELECT count(*) FROM segments WHERE filepath LIKE '%run-1%'`).Scan(&n)
				_, _, problem := manager.Snapshot(1)
				return n == 1 && problem == ""
			})
		})
	}
}
