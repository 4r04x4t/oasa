package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/observer"
)

func TestConfigExportImportStationOptions(t *testing.T) {
	f := destServer(t)
	ctx := context.Background()
	db := f.s.DB
	enabled := true
	if err := observer.ImportServers(ctx, db, []observer.ServerSpec{{BaseURL: "https://icecast.example/", Label: "Main", Interval: 60,
		Enabled: &enabled, UserAgent: "Probe/1.0"}}, *f.now); err != nil {
		t.Fatal(err)
	}
	if err := saveTrackStatsOptions(ctx, db, 1, trackStatsOptions{Enabled: true, StripQualifiers: false, MinSeconds: 45,
		Ignore: []string{"jingle*"}}, *f.now); err != nil {
		t.Fatal(err)
	}
	if err := upsertAutoRule(ctx, db, 1, true, "programmes", []string{"Morning news"}, []string{"talk"}, 6*60, 22*60, "hu", *f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO go_llm_auto(station_id,summarize_day,translate_to,summary_language,in_notes,updated_at)
		VALUES(1,1,'en,de','hu',1,'x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE go_station_options SET user_agent='Station/2.0',timezone='Europe/Budapest' WHERE station_id=1`); err != nil {
		t.Fatal(err)
	}
	doc, err := ExportConfig(ctx, db, false, *f.now)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(doc)
	opts, ok := doc.StationOptions["radio"]
	if !ok || len(doc.ObservedServers) != 1 || doc.ObservedServers[0].UserAgent != "Probe/1.0" ||
		opts.TrackStats == nil || opts.TrackStats.MinSeconds != 45 || opts.TrackStats.Ignore[0] != "jingle*" ||
		opts.Transcription == nil || opts.Transcription.WindowStart != "06:00" || opts.Transcription.Mode != "programmes" ||
		opts.LLM == nil || strings.Join(opts.LLM.TranslateTo, ",") != "en,de" || !opts.LLM.InNotes {
		t.Fatalf("export: %s", raw)
	}
	if doc.Stations[0].UserAgent != "Station/2.0" || doc.Stations[0].TimeZone != "Europe/Budapest" {
		t.Fatalf("station options missing: %s", raw)
	}
	// The stations array stays usable as OASA_STATIONS.
	stations, _ := json.Marshal(doc.Stations)
	if _, err := ParseStationSpecs(string(stations)); err != nil {
		t.Fatal(err)
	}

	g := destServer(t)
	parsed, err := ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	env := func(string) string { return "" }
	diff, err := ImportConfig(ctx, g.s.DB, parsed, true, env, nil, *g.now)
	if err != nil || len(diff.Servers) != 1 || diff.Servers[0].Action != "create" || len(diff.Options) != 1 ||
		strings.Join(diff.Options[0].Fields, ",") != "track_stats,transcription,llm" {
		t.Fatalf("dry run: %+v %v", diff, err)
	}
	var n int
	g.s.DB.QueryRow(`SELECT count(*) FROM go_observed_servers`).Scan(&n)
	if n != 0 {
		t.Fatal("dry run created a server")
	}
	if diff, err = ImportConfig(ctx, g.s.DB, parsed, false, env, nil, *g.now); err != nil || !diff.Applied {
		t.Fatalf("apply: %+v %v", diff, err)
	}
	again, err := ExportConfig(ctx, g.s.DB, false, *g.now)
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(again.ObservedServers, doc.ObservedServers) || !jsonEqual(again.StationOptions, doc.StationOptions) {
		a, _ := json.Marshal(again)
		t.Fatalf("round trip:\n%s\n%s", raw, a)
	}
	var declared int
	g.s.DB.QueryRow(`SELECT declared FROM go_observed_servers`).Scan(&declared)
	if declared != 0 {
		t.Fatal("an imported server is marked declared")
	}
	diff, _ = ImportConfig(ctx, g.s.DB, parsed, true, env, nil, *g.now)
	if len(diff.Servers) != 0 || len(diff.Options) != 0 {
		t.Fatalf("second dry run: %+v", diff)
	}

	for name, bad := range map[string]string{
		"bad mode":       `{"oasa_config":1,"settings":{},"stations":[],"station_options":{"radio":{"transcription":{"enabled":true,"mode":"x","titles":[],"categories":[],"window_start_utc":"00:00","window_end_utc":"00:00","language":"auto"}}}}`,
		"bad minimum":    `{"oasa_config":1,"settings":{},"stations":[],"station_options":{"radio":{"track_stats":{"enabled":true,"strip_qualifiers":true,"min_seconds":-1,"ignore":[]}}}}`,
		"bad language":   `{"oasa_config":1,"settings":{},"stations":[],"station_options":{"radio":{"llm":{"summarize_day":true,"translate_to":["zz-top"],"in_notes":false}}}}`,
		"unknown field":  `{"oasa_config":1,"settings":{},"stations":[],"station_options":{"radio":{"other":{}}}}`,
		"bad server":     `{"oasa_config":1,"settings":{},"stations":[],"observed_servers":[{"base_url":"ftp://x"}]}`,
		"invalid slug":   `{"oasa_config":1,"settings":{},"stations":[],"station_options":{"Bad Slug":{}}}`,
		"programmes nil": `{"oasa_config":1,"settings":{},"stations":[],"station_options":{"radio":{"transcription":{"enabled":true,"mode":"programmes","titles":[],"categories":[],"window_start_utc":"00:00","window_end_utc":"00:00","language":"auto"}}}}`,
	} {
		if _, err := ParseConfig([]byte(bad)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	unknown, err := ParseConfig([]byte(`{"oasa_config":1,"settings":{},"stations":[],"station_options":{"nowhere":{"llm":{"summarize_day":true,"translate_to":[],"in_notes":false}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ImportConfig(ctx, g.s.DB, unknown, true, env, nil, *g.now); err == nil {
		t.Fatal("options of an unknown station accepted")
	}
	// A document of an older export without the new keys still imports.
	if _, err := ParseConfig([]byte(`{"oasa_config":1,"settings":{},"stations":[]}`)); err != nil {
		t.Fatal(err)
	}
}

// TestConfigRoundTripKeepsObservedMountLink: after a configuration import a
// "Collect titles only" station still takes its titles from the status page
// of its mount, instead of keeping an audio connection open.
func TestConfigRoundTripKeepsObservedMountLink(t *testing.T) {
	ctx := context.Background()
	mounts := observer.Result{Mounts: []observer.Mount{{Mount: "/a", ListenURL: "http://radio.example/a", Name: "A", Title: "X - Y"}}}
	f := destServer(t)
	server, err := observer.CreateServer(ctx, f.s.DB, mustSettings(t, "http://radio.example/"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := observer.RecordResult(ctx, f.s.DB, server, mounts, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.s.Observer = &ObserverControl{CreateTitleOnlyStation: CreateTitleOnlyStation}
	if code, out := f.call(t, "admin", http.MethodPost, "/api/observer/mounts/1/collect-titles", `{"name":"A","slug":"a-titles"}`); code != http.StatusCreated {
		t.Fatalf("%d %v", code, out)
	}
	exported, err := ExportConfig(ctx, f.s.DB, false, *f.now)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(exported)
	doc, err := ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	g := destServer(t)
	apply := func(doc ConfigDocument, dryRun bool) string {
		t.Helper()
		diff, err := ImportConfig(ctx, g.s.DB, doc, dryRun, func(string) string { return "" }, nil, *g.now)
		if err != nil {
			t.Fatal(err)
		}
		var changes []string
		for _, change := range diff.Options {
			changes = append(changes, change.Key+" "+strings.Join(change.Fields, ","))
		}
		return strings.Join(changes, ";")
	}
	if changes := apply(doc, true); changes != "a-titles observed_mount" {
		t.Errorf("the preview does not show the link: %q", changes)
	}
	apply(doc, false)
	// The first poll of the imported server finds the mount again.
	var imported, station int64
	if err := g.s.DB.QueryRow(`SELECT id FROM go_observed_servers WHERE base_url='http://radio.example/'`).Scan(&imported); err != nil {
		t.Fatal(err)
	}
	if _, err := observer.RecordResult(ctx, g.s.DB, imported, mounts, time.Now()); err != nil {
		t.Fatal(err)
	}
	var capture string
	if err := g.s.DB.QueryRow(`SELECT s.id,o.capture FROM stations s JOIN go_station_options o ON o.station_id=s.id WHERE s.slug='a-titles'`).
		Scan(&station, &capture); err != nil {
		t.Fatal(err)
	}
	source, _, err := observer.StationTitleSource(ctx, g.s.DB, station)
	if err != nil || capture != "metadata" || source != "status" {
		t.Fatalf("imported station: capture %q, title source %q, want metadata from the status page (%v)", capture, source, err)
	}
	if changes := apply(doc, false); changes != "" {
		t.Errorf("importing again changes %q", changes)
	}

	// Over HTTP, a running station whose link changes is told to read the
	// stream until its new mount has a title.
	var told []int64
	g.s.Observer = &ObserverControl{StatusTitleMissing: func(id int64, missing bool) {
		if missing {
			told = append(told, id)
		}
	}}
	link := *doc.StationOptions["a-titles"].ObservedMount
	link.Mount = "/b"
	doc.StationOptions["a-titles"] = StationOptionsSpec{ObservedMount: &link}
	body, _ := json.Marshal(map[string]any{"document": doc, "password": adminPassword})
	if code, out := g.call(t, "admin", http.MethodPost, "/api/config/import", string(body)); code != http.StatusOK {
		t.Fatalf("%d %v", code, out)
	}
	if len(told) != 1 || told[0] != station {
		t.Errorf("stations told about the changed link: %v, want %d", told, station)
	}

	// A link to a server that is neither observed nor in the document is refused.
	link.Server = "http://other.example/"
	if _, err := ImportConfig(ctx, g.s.DB, doc, false, func(string) string { return "" }, nil, *g.now); err == nil {
		t.Error("a link to an unknown server was imported")
	}
	link.Mount = "" // a mount that the status page lists without an address
	nameless, _ := json.Marshal(doc)
	if _, err := ParseConfig(nameless); err != nil {
		t.Error(err)
	}
	link.TitleSource = "both"
	bad, _ := json.Marshal(doc)
	if _, err := ParseConfig(bad); err == nil {
		t.Error("an unknown title source was accepted")
	}
}
