package metadata

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/netguard"
)

func TestTrackerPersistsICYChanges(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "db"))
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
		// Without a custom value the default is sent unchanged.
		if r.UserAgent() != UserAgent || UserAgent != "oasa-archiver/1.0" {
			t.Errorf("User-Agent %q", r.UserAgent())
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
	tracker.AllowPrivate = true // the test server is on loopback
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

func TestTrackerTimesICYTransitionFromMediaPosition(t *testing.T) {
	db := metadataDB(t)
	const interval = 4000 // 32 kbit/s: one media second per ICY block.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("icy-metaint", "4000")
		w.Header().Set("icy-br", "32")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for i := 0; i < 7; i++ {
			title := "Artist - Track A"
			if i >= 4 {
				title = "Artist - Track B"
			}
			block := icyBlock(strings.Repeat("a", interval), "StreamTitle='"+title+"';")
			time.Sleep(time.Second)
			if _, err := w.Write(block); err != nil {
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
	tracker.AllowPrivate = true
	defer tracker.client.CloseIdleConnections()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- tracker.readOnce(ctx) }()
	defer cancel()

	deadline := time.Now().Add(8 * time.Second)
	var transitionEpoch float64
	for time.Now().Before(deadline) {
		err := db.QueryRow(`SELECT timestamp_epoch FROM metadata_logs WHERE raw_text='Artist - Track B' ORDER BY id LIMIT 1`).
			Scan(&transitionEpoch)
		if err == nil {
			break
		}
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if transitionEpoch == 0 {
		t.Fatal("synthetic track transition was not persisted")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("metadata reader did not stop after cancellation")
	}
	var anchor float64
	if err := db.QueryRow(`SELECT start_epoch FROM go_metadata_coverage WHERE station_id=1 ORDER BY id LIMIT 1`).Scan(&anchor); err != nil {
		t.Fatal(err)
	}
	observedOffset := time.Duration((transitionEpoch - anchor) * float64(time.Second))
	const expectedOffset = 5 * time.Second
	if delta := observedOffset - expectedOffset; delta < -750*time.Millisecond || delta > 750*time.Millisecond {
		t.Fatalf("transition media offset=%s, want %s ±750ms", observedOffset, expectedOffset)
	}
	t.Logf("synthetic track B at %s from coverage start; expected %s", observedOffset, expectedOffset)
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
	tracker.AllowPrivate = true // the test server is on loopback
	defer tracker.client.CloseIdleConnections()
	if err := tracker.readOnce(context.Background()); err == nil {
		t.Fatal("missing ICY metadata accepted")
	}
}

func metadataDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE metadata_logs (id INTEGER PRIMARY KEY,station_id INTEGER,artist TEXT,title TEXT,
		raw_text TEXT,timestamp TEXT,timestamp_epoch REAL,duration_sec REAL,created_at TEXT,
		no_title INTEGER NOT NULL DEFAULT 0,flap INTEGER NOT NULL DEFAULT 0,late INTEGER NOT NULL DEFAULT 0,
		ignored INTEGER NOT NULL DEFAULT 0,stream_url TEXT NOT NULL DEFAULT '',source TEXT NOT NULL DEFAULT '');
		CREATE TABLE go_metadata_coverage (id INTEGER PRIMARY KEY,station_id INTEGER,start_epoch REAL,end_epoch REAL,carried_id INTEGER)`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestTrackerUsesCustomUserAgent(t *testing.T) {
	db := metadataDB(t)
	data := icyBlock("abcd", "StreamTitle='Artist - One';")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Like a server that only serves known players.
		if r.UserAgent() != "Winamp/5.9" {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		w.Header().Set("icy-metaint", "4")
		_, _ = w.Write(data)
	}))
	defer server.Close()
	tracker, err := NewTracker(db, 1, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	tracker.AllowPrivate = true // the test server is on loopback
	defer tracker.client.CloseIdleConnections()
	tracker.UserAgent = "Winamp/5.9"
	if err := tracker.readOnce(context.Background()); err == nil {
		t.Fatal("expected end of stream")
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM metadata_logs WHERE raw_text='Artist - One'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("stored=%d error=%v", count, err)
	}
}

func TestTrackerRejectsInvalidUserAgent(t *testing.T) {
	db := metadataDB(t)
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer server.Close()
	tracker, err := NewTracker(db, 1, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	tracker.AllowPrivate = true // the test server is on loopback
	tracker.UserAgent = "Winamp\r\nX-Injected: 1"
	err = tracker.readOnce(context.Background())
	if err == nil || err.Error() != "invalid metadata User-Agent" {
		t.Fatalf("invalid User-Agent: %v", err)
	}
	if hits != 0 {
		t.Fatalf("server contacted %d times", hits)
	}
}

// TestTrackerRefusesPrivateAddresses: without AllowPrivate the tracker never
// connects to a loopback HLS playlist (checked at dial time, so a host name
// resolving inward is refused too) and refuses redirects to private
// addresses; with AllowPrivate (OASA_STREAM_FINDER_ALLOW_PRIVATE) the
// playlist is read.
func TestTrackerRefusesPrivateAddresses(t *testing.T) {
	db := metadataDB(t)
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:1.0,\nseg1.aac\n")
	}))
	defer server.Close()
	for _, address := range []string{server.URL + "/live.m3u8", strings.Replace(server.URL, "127.0.0.1", "localhost", 1) + "/live.m3u8"} {
		tracker, err := NewTracker(db, 1, address)
		if err != nil {
			t.Fatal(err)
		}
		defer tracker.client.CloseIdleConnections()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = tracker.readHLS(ctx, UserAgent)
		cancel()
		if !errors.Is(err, ErrPrivateAddress) || hits.Load() != 0 {
			t.Fatalf("%s: err %v, hits %d; want ErrPrivateAddress and no request", address, err, hits.Load())
		}
		req, _ := http.NewRequest(http.MethodGet, "http://10.0.0.7/live.m3u8", nil)
		if err := tracker.client.CheckRedirect(req, []*http.Request{{URL: &url.URL{Scheme: "http", Host: "radio.example"}}}); !errors.Is(err, netguard.ErrBlockedAddress) {
			t.Fatalf("redirect to a private address: %v", err)
		}
	}
	tracker, err := NewTracker(db, 1, server.URL+"/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.client.CloseIdleConnections()
	tracker.AllowPrivate = true
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	// The playlist and its segment are fetched; the run ends with ctx.
	tracker.readHLS(ctx, UserAgent)
	if hits.Load() < 2 {
		t.Fatalf("with AllowPrivate: %d requests, want the playlist and a segment", hits.Load())
	}
	req, _ := http.NewRequest(http.MethodGet, "http://10.0.0.7/live.m3u8", nil)
	if err := tracker.client.CheckRedirect(req, []*http.Request{{URL: &url.URL{Scheme: "http", Host: "radio.example"}}}); err != nil {
		t.Fatalf("redirect with AllowPrivate: %v", err)
	}
}
