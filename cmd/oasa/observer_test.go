package main

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
	"onlineaudiostreamarchiver/internal/telegram"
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

// TestRunningStatusStationReadsStreamWhenItsStatusSourceGoes: a running
// "Collect titles only" station reads its stream, and keeps reading it, once
// nothing gives it status titles any more: its server was removed with
// /unobserve or disabled by a configuration import, or the station was linked
// with the title source "stream" (to the same or another mount). The real
// startObserver wiring and recorder manager are used.
func TestRunningStatusStationReadsStreamWhenItsStatusSourceGoes(t *testing.T) {
	const identifier, password = "abcdefghijklmnop", "test-passphrase-long"
	type fixture struct {
		app  *server.Server
		post func(path, body string)
	}
	for _, c := range []struct {
		name   string
		change func(t *testing.T, f fixture)
	}{
		{"Telegram unobserve", func(t *testing.T, f fixture) {
			h := &server.TelegramCommands{App: f.app}
			tx, err := f.app.DB.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := h.Handle(context.Background(), tx, telegram.AcceptedUpdate{Command: "unobserve", Argument: "1"}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}},
		{"import disables the server", func(t *testing.T, f fixture) {
			f.post("/api/config/import", `{"document":{"oasa_config":1,"contains_secrets":false,"settings":{},"stations":[],
				"observed_servers":[{"base_url":"http://radio.example/","enabled":false}]},"dry_run":false,"password":"`+password+`"}`)
		}},
		{"stream link to another mount", func(t *testing.T, f fixture) {
			f.post("/api/observer/mounts/2/link", `{"station_id":1,"title_source":"stream"}`)
		}},
		{"stream link to the same mount", func(t *testing.T, f fixture) {
			f.post("/api/observer/mounts/1/link", `{"station_id":1,"title_source":"stream"}`)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var opened, open atomic.Int64
			stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				opened.Add(1)
				open.Add(1)
				defer open.Add(-1)
				w.Header().Set("Content-Type", "audio/mpeg")
				w.Header().Set("icy-metaint", "8")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer stream.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			db, err := server.OpenDatabase(ctx, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := server.Bootstrap(ctx, db, identifier, password); err != nil {
				t.Fatal(err)
			}
			settings := observer.ServerSettings{BaseURL: "http://radio.example/", Enabled: true}
			if err := settings.Normalize(); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			id, err := observer.CreateServer(ctx, db, settings, now)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := observer.RecordResult(ctx, db, id, observer.Result{Mounts: []observer.Mount{
				{Mount: "/a", ListenURL: stream.URL + "/a", Title: "Artist - Song"},
				{Mount: "/b", ListenURL: stream.URL + "/b", Title: "Other - Song"}}}, now); err != nil {
				t.Fatal(err)
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			mount, err := observer.GetMount(ctx, tx, 1)
			if err != nil {
				t.Fatal(err)
			}
			station, err := server.CreateTitleOnlyStation(ctx, tx, mount, "Titles", "titles")
			if err != nil || station != 1 {
				t.Fatal(station, err)
			}
			if err := observer.SetLink(ctx, tx, station, 1, "status", now); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}

			manager := recorder.NewManager(ctx, db, t.TempDir(), "missing-ffmpeg", "missing-ffprobe")
			manager.AllowPrivate = true // the test stream is on loopback
			app := server.New(db, "", "", false)
			if _, err := startObserver(ctx, config{observer: observerConfig{enabled: true, retentionDays: 90}}, db, app, manager); err != nil {
				t.Fatal(err)
			}
			web := httptest.NewServer(app)
			defer web.Close()
			jar, _ := cookiejar.New(nil)
			client := &http.Client{Jar: jar, Timeout: 30 * time.Second}
			post := func(path, body string) {
				t.Helper()
				req, _ := http.NewRequest(http.MethodPost, web.URL+path, strings.NewReader(body))
				req.Header.Set("Origin", web.URL)
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if answer, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK {
					t.Fatalf("%s: %d %s", path, resp.StatusCode, answer)
				}
			}
			post("/api/auth/login", `{"identifier":"`+identifier+`","password":"`+password+`"}`)

			if err := manager.Start(station); err != nil {
				t.Fatal(err)
			}
			defer func() {
				stop, done := context.WithTimeout(context.Background(), 5*time.Second)
				defer done()
				_ = manager.Stop(stop, station)
			}()
			time.Sleep(300 * time.Millisecond)
			if opened.Load() != 0 {
				t.Fatal("setup: the station should use the status page")
			}
			c.change(t, fixture{app: app, post: post})
			// Reading the stream for a full second, not just touching it.
			deadline := time.Now().Add(30 * time.Second)
			var steady time.Time
			for ; ; time.Sleep(50 * time.Millisecond) {
				switch {
				case open.Load() == 0:
					steady = time.Time{}
				case steady.IsZero():
					steady = time.Now()
				case time.Since(steady) > time.Second:
					return
				}
				if time.Now().After(deadline) {
					status := manager.Status(station)
					t.Fatalf("30 s later the stream is not read (opened %d times): state=%s source=%q current=%+v",
						opened.Load(), status.State, status.MetadataSource, status.CurrentTrack)
				}
			}
		})
	}
}
