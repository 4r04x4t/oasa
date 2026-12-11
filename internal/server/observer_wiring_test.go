package server

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/streamfind"
)

// TestCollectTitlesOnlyCreatesMetadataStation: "Collect titles only" makes
// a metadata-only station on the mount's listen URL that starts on its own
// and takes its titles from the status page.
func TestCollectTitlesOnlyCreatesMetadataStation(t *testing.T) {
	s, db := observerTestServer(t)
	ctx := context.Background()
	id, err := observer.CreateServer(ctx, db, mustSettings(t, "http://radio.example/"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := observer.RecordResult(ctx, db, id, observer.Result{Mounts: []observer.Mount{
		{Mount: "/m", ListenURL: "http://radio.example/m"}, {Mount: "/bad", ListenURL: "ftp://radio.example/bad"}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	s.Observer = &ObserverControl{CreateTitleOnlyStation: CreateTitleOnlyStation}
	w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/1/collect-titles", `{"name":"Titles","slug":"titles"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var url, capture string
	var autoStart, desired int
	if err := db.QueryRow(`SELECT s.stream_url,s.auto_start,o.capture,i.desired FROM stations s
		JOIN go_station_options o ON o.station_id=s.id JOIN go_station_intents i ON i.station_id=s.id WHERE s.slug='titles'`).
		Scan(&url, &autoStart, &capture, &desired); err != nil {
		t.Fatal(err)
	}
	if url != "http://radio.example/m" || autoStart != 1 || capture != "metadata" || desired != 1 {
		t.Fatalf("%q %d %q %d", url, autoStart, capture, desired)
	}
	if source, mount, err := observer.StationTitleSource(ctx, db, 2); err != nil || source != "status" || mount != 1 {
		t.Fatalf("%q %d %v", source, mount, err)
	}
	// A mount without an http(s) listen URL cannot become a station, and
	// nothing is left behind.
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/2/collect-titles", `{"name":"Bad","slug":"bad"}`); w.Code != http.StatusConflict {
		t.Fatalf("bad listen URL: %d", w.Code)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM stations WHERE slug='bad'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d %v", n, err)
	}
}

func TestObserverRecoveryPreservesStationHistory(t *testing.T) {
	_, db := observerTestServer(t)
	ctx := context.Background()
	var failing atomic.Bool
	statusPage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"icestats":{"source":{"listenurl":"http://localhost:8000/live","title":"Artist - Song","listeners":1}}}`))
	}))
	defer statusPage.Close()
	settings := mustSettings(t, statusPage.URL+"/")
	id, err := observer.CreateServer(ctx, db, settings, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	fallback := false
	var switches []bool
	sink := &ObserverTitleSink{DB: db, Control: &ObserverControl{
		StatusTitleMissing: func(_ int64, missing bool) {
			fallback = missing
			switches = append(switches, missing)
		},
	}}
	svc := &observer.Service{DB: db, Getter: streamfind.NewFetcher(true), Sink: sink, Now: func() time.Time { return now }}
	poll := func() error {
		_, err := svc.PollOnce(ctx, id, settings.BaseURL, observer.KindIcecastJSON, "")
		return err
	}
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	mounts, err := observer.ListMounts(ctx, db, id, 0, 0)
	if err != nil || len(mounts) != 1 {
		t.Fatalf("mounts: %+v, %v", mounts, err)
	}
	if err := observer.SetLink(ctx, db, 1, mounts[0].ID, "status", now); err != nil {
		t.Fatal(err)
	}
	if err := sink.ObservedTitle(ctx, observer.TitleEvent{StationID: 1, MountID: mounts[0].ID, TitleSource: "status", Title: "Artist - Song", At: now}); err != nil {
		t.Fatal(err)
	}
	failing.Store(true)
	now = now.Add(time.Minute)
	if err := poll(); err == nil || !fallback {
		t.Fatalf("failure did not start fallback: %v", err)
	}
	failing.Store(false)
	now = now.Add(time.Minute)
	if err := poll(); err != nil || fallback {
		t.Fatalf("recovery did not restore status source: %v", err)
	}
	if len(switches) != 2 || !switches[0] || switches[1] {
		t.Fatalf("source switches: %v", switches)
	}
	var count int
	var raw, artist, title, source string
	if err := db.QueryRow(`SELECT count(*),raw_text,artist,title,source FROM metadata_logs WHERE station_id=1`).Scan(&count, &raw, &artist, &title, &source); err != nil {
		t.Fatal(err)
	}
	if count != 1 || raw != "Artist - Song" || artist != "Artist" || title != "Song" || source != "icecast-status" {
		t.Fatalf("history: %d %q %q %q %q", count, raw, artist, title, source)
	}
}

// TestObserverTitleSinkAppliesTitleRules: status titles of a station not
// running here go through the change store with the source icecast-status,
// the station's title order and ignore list, and the blank rule; a running
// station gets them through StatusTitle instead.
func TestObserverTitleSinkAppliesTitleRules(t *testing.T) {
	_, db := observerTestServer(t)
	ctx := context.Background()
	if _, err := db.Exec(`INSERT INTO go_station_options(station_id,title_order,title_ignore,updated_at) VALUES(1,'title-artist','["^Jingle"]','x')`); err != nil {
		t.Fatal(err)
	}
	running := map[int64]bool{}
	var handed []string
	sink := &ObserverTitleSink{DB: db, Control: &ObserverControl{
		StatusTitle: func(_ context.Context, id int64, title string, _ time.Time) (bool, error) {
			if running[id] {
				handed = append(handed, title)
			}
			return running[id], nil
		}}}
	at := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	send := func(offset time.Duration, title string) {
		t.Helper()
		if err := sink.ObservedTitle(ctx, observer.TitleEvent{StationID: 1, Title: title, At: at.Add(offset)}); err != nil {
			t.Fatal(err)
		}
	}
	send(0, "Song - Artist")
	send(time.Minute, "Jingle 3")
	send(2*time.Minute, "-")
	send(3*time.Minute, "Song - Artist")
	running[1] = true
	send(4*time.Minute, "Handed - Over")
	rows, err := db.Query(`SELECT artist,title,raw_text,no_title,ignored,source,duration_sec FROM metadata_logs WHERE station_id=1 ORDER BY timestamp_epoch`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type row struct {
		artist, title, raw string
		noTitle, ignored   bool
		source             string
		duration           sql.NullFloat64
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.artist, &r.title, &r.raw, &r.noTitle, &r.ignored, &r.source, &r.duration); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	if len(got) != 4 {
		t.Fatalf("%+v", got)
	}
	for _, r := range got {
		if r.source != "icecast-status" {
			t.Fatalf("source %q", r.source)
		}
	}
	if got[0].artist != "Artist" || got[0].title != "Song" || got[0].duration.Float64 != 60 || !got[1].ignored || !got[2].noTitle || got[3].raw != "Song - Artist" {
		t.Fatalf("%+v", got)
	}
	if len(handed) != 1 || handed[0] != "Handed - Over" {
		t.Fatalf("handed %v", handed)
	}
}

// TestStatusTitlesStoppedFallsBack: a running status-sourced station is told
// to read the stream when nothing polls its mount any more: the server is
// disabled or removed, the mount is unlinked, or the title source becomes
// the stream.
func TestStatusTitlesStoppedFallsBack(t *testing.T) {
	s, db := observerTestServer(t)
	ctx := context.Background()
	settings := mustSettings(t, "http://radio.example/")
	serverID, err := observer.CreateServer(ctx, db, settings, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := observer.RecordResult(ctx, db, serverID, observer.Result{Mounts: []observer.Mount{
		{Mount: "/m", ListenURL: "http://radio.example/m", Title: "A - B"}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	var missing []int64
	s.Observer = &ObserverControl{StatusTitleMissing: func(id int64, m bool) {
		if m {
			missing = append(missing, id)
		}
	}}
	link := func(source string) {
		t.Helper()
		if err := observer.SetLink(ctx, db, 1, 1, source, time.Now()); err != nil {
			t.Fatal(err)
		}
		missing = nil
	}
	expect := func(what string, want int) {
		t.Helper()
		if len(missing) != want || (want > 0 && missing[0] != 1) {
			t.Fatalf("%s: missing %v", what, missing)
		}
	}

	link("status")
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/1/link", `{"station_id":1,"title_source":"stream"}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	expect("switched to stream", 1)

	link("stream")
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/1/unlink", `{"station_id":1}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	expect("stream link removed", 0)

	link("status")
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/mounts/1/unlink", `{"station_id":1}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	expect("unlinked", 1)

	link("status")
	if w := observerCall(s, "admin", http.MethodPost, "/api/observer/servers/1", `{"base_url":"http://radio.example/","enabled":false}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	expect("server disabled", 1)

	link("status")
	if w := observerCall(s, "admin", http.MethodDelete, "/api/observer/servers/1", ""); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	expect("server removed", 1)
}
