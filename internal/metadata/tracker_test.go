package metadata

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestTrackerPersistsICYChanges(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE metadata_logs (id INTEGER PRIMARY KEY,station_id INTEGER,artist TEXT,title TEXT,
		raw_text TEXT,timestamp TEXT,timestamp_epoch REAL,duration_sec REAL,created_at TEXT);
		CREATE TABLE go_metadata_coverage (id INTEGER PRIMARY KEY,station_id INTEGER,start_epoch REAL,end_epoch REAL)`); err != nil {
		t.Fatal(err)
	}
	var data []byte
	for _, title := range []string{"StreamTitle='Artist - One';", "StreamTitle='Artist - One';", "StreamTitle='Artist - Two';", "StreamTitle='';"} {
		data = append(data, icyBlock("abcd", title)...)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Icy-MetaData") != "1" {
			t.Error("metadata header missing")
		}
		// Like SomaFM: Go's default client name is refused.
		if strings.HasPrefix(r.UserAgent(), "Go-http-client") {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		w.Header().Set("icy-metaint", "4")
		for i := 0; i < len(data); i += 2 {
			end := i + 2
			if end > len(data) {
				end = len(data)
			}
			if _, err := w.Write(data[i:end]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()
	tracker, err := NewTracker(db, 1, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.client.CloseIdleConnections()
	var got []Track
	tracker.OnStatus = func(state string, track *Track, err error) {
		if track != nil {
			got = append(got, *track)
		}
	}
	if err := tracker.readOnce(context.Background()); err == nil {
		t.Fatal("expected end of stream")
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM metadata_logs").Scan(&count); err != nil || count != 3 {
		t.Fatalf("stored changes=%d error=%v", count, err)
	}
	if len(got) != 4 || got[0].Artist != "Artist" || got[2].Title != "Two" || got[3].Raw != "" {
		t.Fatalf("unexpected observations: %+v", got)
	}
}

func TestTrackerUnavailableMetadata(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "audio without metadata")
	}))
	defer server.Close()
	tracker, err := NewTracker(db, 1, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.client.CloseIdleConnections()
	if err := tracker.readOnce(context.Background()); err == nil {
		t.Fatal("missing ICY metadata accepted")
	}
}
