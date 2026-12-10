package main

import (
	"context"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
)

func TestObserverSettings(t *testing.T) {
	t.Setenv("OASA_STORAGE", t.TempDir())
	c, err := settings()
	if err != nil || !c.observer.enabled || c.observer.retentionDays != 90 || len(c.observer.servers) != 0 {
		t.Fatalf("defaults: %+v %v", c.observer, err)
	}
	t.Setenv("OASA_OBSERVER", "false")
	t.Setenv("OASA_OBSERVER_RETENTION_DAYS", "30")
	t.Setenv("OASA_SERVERS", `[{"base_url":"https://radio.example/status-json.xsl","label":"Radio"}]`)
	if c, err = settings(); err != nil || c.observer.enabled || c.observer.retentionDays != 30 ||
		len(c.observer.servers) != 1 || c.observer.servers[0].BaseURL != "https://radio.example/" {
		t.Fatalf("set: %+v %v", c.observer, err)
	}
	for key, bad := range map[string]string{"OASA_OBSERVER": "maybe", "OASA_OBSERVER_RETENTION_DAYS": "0", "OASA_SERVERS": `[{"base_url":"http://x.example/admin/"}]`} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, bad)
			if _, err := settings(); err == nil {
				t.Fatalf("%s=%s accepted", key, bad)
			}
		})
	}
}

func TestStartObserverDeclaresServers(t *testing.T) {
	ctx := context.Background()
	db, err := server.OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	specs, err := observer.ParseServerSpecs(`[{"base_url":"https://radio.example/"}]`)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{streamFinder: true, observer: observerConfig{enabled: true, retentionDays: 90, servers: specs}}
	app := server.New(db, "", "", false)
	service, err := startObserver(ctx, cfg, db, app, nil)
	if err != nil || service == nil || app.Observer == nil || app.Observer.Getter == nil || app.Observer.Service != service {
		t.Fatalf("%v %v", service, err)
	}
	servers, err := observer.ListServers(ctx, db)
	if err != nil || len(servers) != 1 || !servers[0].Declared {
		t.Fatalf("%+v %v", servers, err)
	}
	cfg.observer.enabled, cfg.streamFinder = false, false
	if service, err = startObserver(ctx, cfg, db, app, nil); err != nil || service != nil || app.Observer.Getter != nil {
		t.Fatalf("disabled: %v %v", service, err)
	}
	// OASA_SERVERS emptied: the server is an ordinary one again and can be
	// removed.
	cfg.observer.servers = nil
	if _, err := startObserver(ctx, cfg, db, app, nil); err != nil {
		t.Fatal(err)
	}
	if err := observer.DeleteServer(ctx, db, servers[0].ID); err != nil {
		t.Fatalf("server still declared: %v", err)
	}
}

func TestStatusTitleSource(t *testing.T) {
	ctx := context.Background()
	db, err := server.OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'T','t','http://radio.example/m','x'),(2,'S','s','http://radio.example/m','x')`); err != nil {
		t.Fatal(err)
	}
	settings := observer.ServerSettings{BaseURL: "http://radio.example/", Enabled: true}
	if err := settings.Normalize(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	serverID, err := observer.CreateServer(ctx, db, settings, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := observer.RecordResult(ctx, db, serverID, observer.Result{Mounts: []observer.Mount{
		{Mount: "/m", ListenURL: "http://radio.example/m", Title: "Artist - Song"}}}, now); err != nil {
		t.Fatal(err)
	}
	if err := observer.SetLink(ctx, db, 1, 1, "status", now); err != nil {
		t.Fatal(err)
	}
	if err := observer.SetLink(ctx, db, 2, 1, "stream", now); err != nil {
		t.Fatal(err)
	}
	check := func(source func(context.Context, int64) (string, string, error), id int64, want, wantTitle string) {
		t.Helper()
		got, title, err := source(ctx, id)
		if err != nil || got != want || title != wantTitle {
			t.Fatalf("station %d: %q %q %v", id, got, title, err)
		}
	}
	polling := statusTitleSource(db, true)
	check(polling, 1, recorder.TitleSourceStatus, "Artist - Song")
	check(polling, 2, recorder.TitleSourceStream, "")
	check(polling, 3, recorder.TitleSourceStream, "")
	// OASA_OBSERVER off, or the server disabled: the stream is read.
	check(statusTitleSource(db, false), 1, recorder.TitleSourceStream, "")
	// A failing server: its last title may be stale, so none is used and
	// the station reads the stream until a poll succeeds.
	if _, err := observer.RecordFailure(ctx, db, serverID, settings.BaseURL, "timeout"); err != nil {
		t.Fatal(err)
	}
	check(polling, 1, recorder.TitleSourceStatus, "")
	settings.Enabled = false
	if err := observer.UpdateServer(ctx, db, serverID, settings); err != nil {
		t.Fatal(err)
	}
	check(polling, 1, recorder.TitleSourceStream, "")
}
