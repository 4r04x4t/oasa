package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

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
