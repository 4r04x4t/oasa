package recorder

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestMetadataTrackerFollowsRecordingLifecycle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The station's User-Agent reaches the metadata connection.
		if r.UserAgent() != "Custom/1.0" {
			http.Error(w, "unknown player", http.StatusForbidden)
			return
		}
		w.Header().Set("icy-metaint", "4")
		_, _ = w.Write([]byte("abcd\x01StreamTitle='A';"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "db")+"?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE metadata_logs (id INTEGER PRIMARY KEY,station_id INTEGER,artist TEXT,title TEXT,
		raw_text TEXT,timestamp TEXT,timestamp_epoch REAL,duration_sec REAL,created_at TEXT,
		no_title INTEGER NOT NULL DEFAULT 0,flap INTEGER NOT NULL DEFAULT 0,late INTEGER NOT NULL DEFAULT 0,
		ignored INTEGER NOT NULL DEFAULT 0,stream_url TEXT NOT NULL DEFAULT '',source TEXT NOT NULL DEFAULT '');
		CREATE TABLE go_metadata_coverage (id INTEGER PRIMARY KEY,station_id INTEGER,start_epoch REAL,end_epoch REAL,carried_id INTEGER)`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	manager := NewManager(ctx, db, "", "", "")
	manager.AllowPrivate = true // the test streams are on loopback
	run := &runningStation{}
	manager.runs[1] = run
	manager.startMetadata(ctx, 1, server.URL, "Custom/1.0", run)
	deadline := time.Now().Add(5 * time.Second)
	for {
		state, track, statusErr := manager.CurrentTrack(1)
		if state == "connected" && track != nil && track.Raw == "A" {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			run.metaWG.Wait()
			t.Fatalf("metadata state=%s track=%+v error=%s", state, track, statusErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	run.metaWG.Wait()
	state, track, _ := manager.CurrentTrack(1)
	if state != "stopped" || track != nil {
		t.Fatalf("stale metadata after stop: %s %+v", state, track)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM metadata_logs WHERE raw_text='A'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("metadata count=%d err=%v", count, err)
	}
}
