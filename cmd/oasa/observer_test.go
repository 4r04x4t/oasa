package main

import (
	"context"
	"testing"

	"onlineaudiostreamarchiver/internal/observer"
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
	service, err := startObserver(ctx, cfg, db, app)
	if err != nil || service == nil || app.Observer == nil || app.Observer.Getter == nil || app.Observer.Service != service {
		t.Fatalf("%v %v", service, err)
	}
	servers, err := observer.ListServers(ctx, db)
	if err != nil || len(servers) != 1 || !servers[0].Declared {
		t.Fatalf("%+v %v", servers, err)
	}
	cfg.observer.enabled, cfg.streamFinder = false, false
	if service, err = startObserver(ctx, cfg, db, app); err != nil || service != nil || app.Observer.Getter != nil {
		t.Fatalf("disabled: %v %v", service, err)
	}
	// OASA_SERVERS emptied: the server is an ordinary one again and can be
	// removed.
	cfg.observer.servers = nil
	if _, err := startObserver(ctx, cfg, db, app); err != nil {
		t.Fatal(err)
	}
	if err := observer.DeleteServer(ctx, db, servers[0].ID); err != nil {
		t.Fatalf("server still declared: %v", err)
	}
}
