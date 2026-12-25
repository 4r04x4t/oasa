package recorder

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestManagerStartsOneWorkerAndStops(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "source.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=5", "-c:a", "libmp3lame", "-b:a", "64k", path).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v: %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	if _, err := db.Exec(`CREATE TABLE stations (id INTEGER PRIMARY KEY,name TEXT,slug TEXT,stream_url TEXT,mode TEXT,transcode_codec TEXT,bitrate TEXT,segment_minutes INTEGER,is_recording INTEGER);
		CREATE TABLE station_profiles (station_id INTEGER PRIMARY KEY,profile TEXT);
		CREATE TABLE go_station_options (station_id INTEGER PRIMARY KEY,user_agent TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL,capture TEXT NOT NULL DEFAULT 'audio',rate_mode TEXT NOT NULL DEFAULT '',channels TEXT NOT NULL DEFAULT '',sample_rate INTEGER NOT NULL DEFAULT 0,effort TEXT NOT NULL DEFAULT '',metadata_log TEXT NOT NULL DEFAULT 'timestamps',title_order TEXT NOT NULL DEFAULT 'artist-title',title_ignore TEXT NOT NULL DEFAULT '[]');
		CREATE TABLE segments (id INTEGER PRIMARY KEY,station_id INTEGER,filename TEXT,filepath TEXT,start_time TEXT,end_time TEXT,
			duration_sec REAL,size_bytes INTEGER,codec TEXT,status TEXT,created_at TEXT);
		CREATE TABLE go_finalized_segments(segment_id INTEGER PRIMARY KEY,size_bytes INTEGER,mtime_ns INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO stations(id,slug,stream_url,mode,transcode_codec,bitrate,segment_minutes,is_recording) VALUES(1,'local',?,'transcode','opus','96k',1,0)", server.URL); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(context.Background(), db, filepath.Join(dir, "recordings"), "", "")
	manager.AllowPrivate = true // the test streams are on loopback
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := manager.StopAll(ctx); err != nil {
			t.Errorf("stop workers: %v", err)
		}
	}()
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(1); err == nil {
		t.Fatal("started a second worker")
	}
	deadline := time.Now().Add(10 * time.Second)
	for manager.Status(1).State != "recording" && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if state := manager.Status(1).State; state != "recording" {
		t.Fatalf("recording state=%s", state)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := manager.Stop(stopCtx, 1); err != nil {
		t.Fatal(err)
	}
	var recording int
	if err := db.QueryRow("SELECT is_recording FROM stations WHERE id=1").Scan(&recording); err != nil || recording != 0 || manager.Status(1).State != "stopped" {
		t.Fatalf("recording=%d state=%s err=%v", recording, manager.Status(1).State, err)
	}
}
