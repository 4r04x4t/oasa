package recorder

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"

	_ "github.com/mattn/go-sqlite3"
)

func TestConcurrentRunsUseUniquePaths(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=3", "-c:a", "libmp3lame", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(data)
	}))
	defer server.Close()
	root := filepath.Join(dir, "recordings")
	old := filepath.Join(root, "station", "run-existing")
	if err := os.MkdirAll(old, 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(old, "segment-000000000.mp3")
	if err := os.WriteFile(sentinel, []byte("do not overwrite"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, "index.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE segments (id INTEGER PRIMARY KEY, station_id INTEGER, filename TEXT, filepath TEXT,
			start_time TEXT, end_time TEXT, duration_sec REAL, size_bytes INTEGER, codec TEXT, status TEXT, created_at TEXT);
		CREATE TABLE go_finalized_segments(segment_id INTEGER PRIMARY KEY,size_bytes INTEGER,mtime_ns INTEGER)`); err != nil {
		t.Fatal(err)
	}
	w := Worker{DB: db, Root: root}
	station := Station{ID: 1, Slug: "station", URL: server.URL, SegmentSeconds: 1}
	encoding, ext, err := Copy.Encoding("mp3")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { done <- w.capture(context.Background(), root, station, "ffmpeg", encoding, ext) }()
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err == nil || err.Error() != "stream ended" {
			t.Fatalf("capture: %v", err)
		}
	}
	dirs, err := os.ReadDir(filepath.Join(root, "station"))
	if err != nil || len(dirs) != 3 {
		t.Fatalf("run directories=%d err=%v", len(dirs), err)
	}
	for _, entry := range dirs {
		if entry.Name() == "run-existing" {
			continue
		}
		files, err := filepath.Glob(filepath.Join(root, "station", entry.Name(), "segment-*.mp3"))
		if err != nil || len(files) < 2 {
			t.Fatalf("run %s files=%d err=%v", entry.Name(), len(files), err)
		}
	}
	got, err := os.ReadFile(sentinel)
	if err != nil || !bytes.Equal(got, []byte("do not overwrite")) {
		t.Fatalf("existing file changed: %q, %v", got, err)
	}
}

func TestCaptureReconnectAndRecovery(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=4", "-c:a", "libmp3lame", "-b:a", "64k", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		for offset := 0; offset < len(data); offset += 800 {
			end := offset + 800
			if end > len(data) {
				end = len(data)
			}
			if _, err := w.Write(data[offset:end]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}))
	defer server.Close()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "index.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE segments (id INTEGER PRIMARY KEY, station_id INTEGER, filename TEXT, filepath TEXT,
		start_time TEXT, end_time TEXT, duration_sec REAL, size_bytes INTEGER, codec TEXT, status TEXT, created_at TEXT);
		CREATE TABLE go_finalized_segments(segment_id INTEGER PRIMARY KEY,size_bytes INTEGER,mtime_ns INTEGER)`); err != nil {
		t.Fatal(err)
	}
	w := Worker{DB: db, Root: filepath.Join(dir, "recordings"), StallAfter: 10 * time.Second}
	station := Station{ID: 1, Slug: "test", URL: server.URL, Profile: Copy, SourceCodec: "mp3", SegmentSeconds: 1}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx, station) }()
	deadline := time.Now().Add(22 * time.Second)
	var count int
	runs := map[string]bool{}
	for time.Now().Before(deadline) {
		segments, err := archive.Segments(context.Background(), db, station.ID)
		if err != nil {
			t.Fatal(err)
		}
		count = len(segments)
		for _, segment := range segments {
			runs[filepath.Dir(segment.Path)] = true
		}
		if requests.Load() >= 2 && len(runs) >= 2 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("recorder did not stop")
	}
	if requests.Load() < 2 || len(runs) < 2 {
		t.Fatalf("requests=%d indexed=%d runs=%d", requests.Load(), count, len(runs))
	}
	segments, err := archive.Segments(context.Background(), db, station.ID)
	if err != nil {
		t.Fatal(err)
	}
	var previous *archive.Segment
	foundGap := false
	for i := range segments {
		segment := &segments[i]
		if previous != nil && filepath.Dir(segment.Path) != filepath.Dir(previous.Path) && segment.Start.After(previous.End) {
			foundGap = true
		}
		previous = segment
	}
	if !foundGap {
		t.Fatalf("reconnect gap not preserved: %+v", segments)
	}
	var path string
	if err := db.QueryRow("SELECT filepath FROM segments LIMIT 1").Scan(&path); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM segments WHERE filepath=?", path); err != nil {
		t.Fatal(err)
	}
	if err := w.Recover(context.Background(), station); err != nil &&
		!strings.Contains(err.Error(), "ffprobe") && !strings.Contains(err.Error(), "run anchor unavailable") {
		t.Fatal(err)
	}
	var restored int
	if err := db.QueryRow("SELECT count(*) FROM segments WHERE filepath=?", path).Scan(&restored); err != nil || restored != 1 {
		t.Fatalf("recovered=%d err=%v", restored, err)
	}
}
