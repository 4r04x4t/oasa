package metadata

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestTrackerReconnectStartsNewCoverage(t *testing.T) {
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("icy-metaint", "4")
		_, _ = w.Write(icyBlock("abcd", "StreamTitle='Same';"))
	}))
	defer server.Close()
	tracker, err := NewTracker(db, 1, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	tracker.AllowPrivate = true // the test server is on loopback
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	observed := 0
	tracker.OnStatus = func(_ string, track *Track, _ error) {
		if track != nil {
			observed++
			if observed == 2 {
				cancel()
			}
		}
	}
	go func() {
		tracker.Run(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("tracker did not reconnect")
	}
	var tracks, coverage int
	if err := db.QueryRow("SELECT count(*) FROM metadata_logs WHERE raw_text='Same'").Scan(&tracks); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM go_metadata_coverage").Scan(&coverage); err != nil {
		t.Fatal(err)
	}
	// metadata-dynamics: the still-open title is not stored again after a
	// reconnect; the new connection carries it instead.
	if tracks != 1 || coverage != 2 {
		t.Fatalf("tracks=%d coverage=%d", tracks, coverage)
	}
	var carried int
	if err := db.QueryRow("SELECT count(*) FROM go_metadata_coverage WHERE carried_id IS NOT NULL").Scan(&carried); err != nil || carried != 1 {
		t.Fatalf("carried=%d err=%v", carried, err)
	}
}
