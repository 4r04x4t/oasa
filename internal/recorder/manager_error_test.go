package recorder

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A capture error shown while the recorder retries is cleared when the
// station is stopped, and a new start begins without it.
func TestStopClearsRecorderError(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	defer server.Close()
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "index.db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE stations (id INTEGER PRIMARY KEY,name TEXT,slug TEXT,stream_url TEXT,mode TEXT,transcode_codec TEXT,bitrate TEXT,segment_minutes INTEGER,is_recording INTEGER);
		CREATE TABLE station_profiles (station_id INTEGER PRIMARY KEY,profile TEXT);
		CREATE TABLE go_station_options (station_id INTEGER PRIMARY KEY,user_agent TEXT NOT NULL DEFAULT '',updated_at TEXT NOT NULL,capture TEXT NOT NULL DEFAULT 'audio',rate_mode TEXT NOT NULL DEFAULT '',channels TEXT NOT NULL DEFAULT '',sample_rate INTEGER NOT NULL DEFAULT 0,effort TEXT NOT NULL DEFAULT '',metadata_log TEXT NOT NULL DEFAULT 'timestamps',title_order TEXT NOT NULL DEFAULT 'artist-title',title_ignore TEXT NOT NULL DEFAULT '[]');
		CREATE TABLE segments (id INTEGER PRIMARY KEY,station_id INTEGER,filename TEXT,filepath TEXT,start_time TEXT,end_time TEXT,
			duration_sec REAL,size_bytes INTEGER,codec TEXT,status TEXT,created_at TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO stations(id,slug,stream_url,mode,transcode_codec,bitrate,segment_minutes,is_recording) VALUES(1,'gone',?,'transcode','opus','96k',1,0)", server.URL); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(context.Background(), db, filepath.Join(dir, "recordings"), "", "")
	manager.AllowPrivate = true // the test streams are on loopback
	for round := 0; round < 2; round++ {
		if err := manager.Start(1); err != nil {
			t.Fatal(err)
		}
		if status := manager.Status(1); status.Error != "" {
			t.Fatalf("round %d: a new start shows the old error %q", round, status.Error)
		}
		deadline := time.Now().Add(15 * time.Second)
		for manager.Status(1).Error == "" && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if manager.Status(1).Error == "" {
			t.Fatal("the failing capture reported no error")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := manager.Stop(ctx, 1)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if status := manager.Status(1); status.State != "stopped" || status.Error != "" {
			t.Fatalf("round %d after stop: state=%s error=%q", round, status.State, status.Error)
		}
	}
}
