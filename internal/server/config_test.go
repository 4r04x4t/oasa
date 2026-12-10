package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestConfigExportImportRoundTrip(t *testing.T) {
	f := destServer(t)
	ctx := context.Background()
	db := f.s.DB
	for _, statement := range []string{
		`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_EPG_REFRESH','12h','x'),('OASA_S3_SECRET_KEY','hidden-secret','x'),
			('OASA_BACKUP_INTERVAL','1h','x')`,
		`UPDATE stations SET retention_days=14,description='News' WHERE id=1`,
		`INSERT INTO go_retention_policies(station_id,enabled_at) VALUES(1,'x')`,
		`INSERT INTO station_profiles(station_id,profile) VALUES(1,'efficient')`,
		`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES(2,'Radio (HQ)','radio-hq','https://radio.example/hq',5,'x')`,
		`INSERT INTO go_station_streams(station_id,parent_id,label) VALUES(2,1,'HQ')`,
		`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,delete_after_verify,rights_confirmed_at,updated_at,destinations)
			VALUES(1,1,1,'radio-archive','flac','2026-01-01',0,'2026-01-01T00:00:00Z','x','s3')`,
		`INSERT INTO go_epg_sources(station_id,kind,label,url,created_at,updated_at) VALUES(1,'xmltv','Guide','https://guide.example/x.xml','x','x')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	doc, err := ExportConfig(ctx, db, false, *f.now)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(doc)
	if strings.Contains(string(raw), "hidden-secret") || doc.ContainsSecrets || doc.Settings["OASA_EPG_REFRESH"] != "12h" {
		t.Fatalf("export: %s", raw)
	}
	if len(doc.Stations) != 2 || doc.Stations[1].Parent != "radio" || doc.Stations[1].StreamLabel != "HQ" ||
		doc.Stations[0].Retention == nil || doc.Stations[0].Retention.Days != 14 || !doc.Stations[0].Retention.Enabled ||
		doc.Stations[0].Archive == nil || doc.Stations[0].Archive.ItemPrefix != "radio-archive" || len(doc.Stations[0].EPG) != 1 {
		t.Fatalf("stations: %s", raw)
	}
	// The stations array works as OASA_STATIONS.
	stations, _ := json.Marshal(doc.Stations)
	if _, err := ParseStationSpecs(string(stations)); err != nil {
		t.Fatal(err)
	}
	withSecrets, _ := ExportConfig(ctx, db, true, *f.now)
	if withSecrets.Settings["OASA_S3_SECRET_KEY"] != "hidden-secret" || !withSecrets.ContainsSecrets {
		t.Fatal("secrets not included on request")
	}

	// Import into a fresh database.
	g := destServer(t)
	parsed, err := ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	validated := 0
	validate := func(get func(string) string) error { validated++; return nil }
	env := func(string) string { return "" }
	diff, err := ImportConfig(ctx, g.s.DB, parsed, true, env, validate, *g.now)
	if err != nil || diff.Applied || len(diff.Settings) != 2 || len(diff.Stations) != 2 || len(diff.Rules) != 1 || validated != 1 {
		t.Fatalf("dry run: %+v %v", diff, err)
	}
	var n int
	g.s.DB.QueryRow(`SELECT count(*) FROM stations`).Scan(&n)
	if n != 1 {
		t.Fatal("dry run changed stations")
	}
	if diff, err = ImportConfig(ctx, g.s.DB, parsed, false, env, validate, *g.now); err != nil || !diff.Applied {
		t.Fatalf("apply: %+v %v", diff, err)
	}
	again, _ := ExportConfig(ctx, g.s.DB, false, *g.now)
	if len(again.Stations) != 2 || again.Stations[1].Parent != "radio" || again.Settings["OASA_BACKUP_INTERVAL"] != "1h" ||
		again.Stations[0].Retention.Days != 14 || again.Stations[0].Archive == nil {
		t.Fatalf("after import: %+v", again)
	}
	diff, _ = ImportConfig(ctx, g.s.DB, parsed, true, env, validate, *g.now)
	if len(diff.Settings) != 0 || len(diff.Rules) != 0 {
		t.Fatalf("second dry run: %+v", diff)
	}
	if _, err := ParseConfig([]byte(`{"oasa_config":1,"settings":{"OASA_UNKNOWN":"x"},"stations":[]}`)); err == nil {
		t.Fatal("unknown setting accepted")
	}
	if _, err := ParseConfig([]byte(`{"oasa_config":1,"extra":true,"settings":{},"stations":[]}`)); err == nil {
		t.Fatal("unknown key accepted")
	}
}

func TestConfigHTTP(t *testing.T) {
	f := destServer(t)
	f.s.Settings = &SettingsHooks{Validate: func(func(string) string) error { return nil }, Env: func(string) string { return "" }}
	if code, _ := f.call(t, "viewer", http.MethodGet, "/api/config/export", ""); code != http.StatusForbidden {
		t.Fatalf("viewer export: %d", code)
	}
	code, doc := f.call(t, "admin", http.MethodGet, "/api/config/export", "")
	if code != http.StatusOK || doc["oasa_config"] != float64(1) {
		t.Fatalf("export: %d %v", code, doc)
	}
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/config/export", `{"include_secrets":true,"password":"wrong"}`); code != http.StatusForbidden {
		t.Fatalf("secrets without password: %d", code)
	}
	raw, _ := json.Marshal(doc)
	body := `{"document":` + strings.Replace(string(raw), `"radio"`, `"radio2"`, 1) + `,"dry_run":true}`
	code, out := f.call(t, "admin", http.MethodPost, "/api/config/import", body)
	if code != http.StatusOK || out["diff"] == nil {
		t.Fatalf("dry run: %d %v", code, out)
	}
	body = strings.Replace(body, `"dry_run":true`, `"dry_run":false,"password":"wrong"`, 1)
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/config/import", body); code != http.StatusForbidden {
		t.Fatalf("apply without password: %d", code)
	}
	body = strings.Replace(body, `"password":"wrong"`, `"password":"`+adminPassword+`"`, 1)
	if code, out := f.call(t, "admin", http.MethodPost, "/api/config/import", body); code != http.StatusOK {
		t.Fatalf("apply: %d %v", code, out)
	}
	var n int
	f.s.DB.QueryRow(`SELECT count(*) FROM stations WHERE slug='radio2'`).Scan(&n)
	if n != 1 {
		t.Fatal("station not created")
	}
}
