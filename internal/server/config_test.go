package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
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

// The Recording mode, transcode format and bit rate of the station form
// ("Station form settings" profile) survive a configuration export and
// import, into a new installation and over an existing station, and a change
// of them is previewed.
func TestConfigRoundTripKeepsRecordingMode(t *testing.T) {
	ctx := context.Background()
	noEnv := func(string) string { return "" }
	create := func(f *destFixture, mode, codec, bitrate string) {
		t.Helper()
		code, out := f.call(t, "admin", http.MethodPost, "/api/stations", `{"name":"Talk","slug":"talk","stream_url":"https://talk.example/live",
			"description":"","mode":"`+mode+`","transcode_codec":"`+codec+`","bitrate":"`+bitrate+`","segment_minutes":10,"auto_start":false,"retention_days":30}`)
		if code != http.StatusCreated {
			t.Fatalf("%d %v", code, out)
		}
	}
	encoding := func(f *destFixture) string {
		t.Helper()
		var value string
		if err := f.s.DB.QueryRow(`SELECT s.mode||' '||s.transcode_codec||' '||s.bitrate||' '||COALESCE(p.profile,'legacy')
			FROM stations s LEFT JOIN station_profiles p ON p.station_id=s.id WHERE slug='talk'`).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	exported := func(f *destFixture) (string, ConfigDocument) {
		t.Helper()
		doc, err := ExportConfig(ctx, f.s.DB, false, *f.now)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(doc)
		if doc, err = ParseConfig(raw); err != nil {
			t.Fatal(err)
		}
		return string(raw), doc
	}
	changedFields := func(f *destFixture, doc ConfigDocument, dryRun bool) string {
		t.Helper()
		diff, err := ImportConfig(ctx, f.s.DB, doc, dryRun, noEnv, nil, *f.now)
		if err != nil {
			t.Fatal(err)
		}
		for _, change := range diff.Stations {
			if change.Key == "talk" {
				return change.Action + " " + strings.Join(change.Fields, " ")
			}
		}
		return ""
	}
	source := destServer(t)
	create(source, "transcode", "mp3", "64k")
	want := encoding(source)
	raw, doc := exported(source)

	fresh := destServer(t)
	changedFields(fresh, doc, false)
	if got := encoding(fresh); got != want {
		t.Errorf("new installation: exported %q, imported %q", want, got)
	}

	existing := destServer(t)
	create(existing, "bypass", "opus", "96k")
	bypassRaw, bypass := exported(existing)
	if fields := changedFields(existing, doc, true); !strings.Contains(fields, "mode transcode_codec bitrate") {
		t.Errorf("existing station: the preview does not mention the other recording mode: %q", fields)
	}
	changedFields(existing, doc, false)
	if got := encoding(existing); got != want {
		t.Errorf("existing station: exported %q, after the import %q", want, got)
	}
	if fields := changedFields(existing, doc, true); strings.Contains(fields, "mode") {
		t.Errorf("the applied mode is still previewed as a change: %q", fields)
	}

	// A document of an older version carries no mode: the station keeps its own.
	old := strings.Replace(raw, `"mode":"transcode","transcode_codec":"mp3","bitrate":"64k",`, "", 1)
	older, err := ParseConfig([]byte(old))
	if err != nil || old == raw {
		t.Fatalf("a document without mode: %v\n%s", err, old)
	}
	if fields := changedFields(existing, older, false); strings.Contains(fields, "mode") || encoding(existing) != want {
		t.Errorf("a document without mode changed the recording: %q, now %q", fields, encoding(existing))
	}

	// Copying unchanged has no format or bit rate of its own.
	if !strings.Contains(bypassRaw, `"mode":"bypass","segment_minutes"`) {
		t.Errorf("export of an unchanged copy: %s", bypassRaw)
	}
	changedFields(existing, bypass, false)
	if got := encoding(existing); got != "bypass mp3 64k legacy" {
		t.Errorf("after importing an unchanged copy: %q", got)
	}
}

// TestConfigExportWithinInterfaceLimitsImports: whatever the interface
// accepts (up to 20 programme sources per station, the generated name of an
// extra stream) gives an export that OASA imports, also as a
// configuration-only restore.
func TestConfigExportWithinInterfaceLimitsImports(t *testing.T) {
	ctx := context.Background()
	reimport := func(t *testing.T, f *destFixture) {
		t.Helper()
		doc, err := ExportConfig(ctx, f.s.DB, false, *f.now)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(doc)
		if _, err := ParseConfig(raw); err != nil {
			t.Errorf("OASA refuses its own export: %v", err)
		}
		if err := RestoreConfigOnly(ctx, filepath.Join(t.TempDir(), "new"), raw, func(string) string { return "" }, nil); err != nil {
			t.Errorf("OASA_RESTORE_FROM=s3:config stops the start: %v", err)
		}
	}
	t.Run("programme sources", func(t *testing.T) {
		f := destServer(t)
		f.s.EPG = &EPGConfig{}
		for i := 1; i <= epgMaxSources; i++ {
			body := fmt.Sprintf(`{"station_id":1,"kind":"xmltv","label":"Guide %d","url":"https://guide.example/%d.xml","config":{"channel":"c%d"}}`, i, i, i)
			if code, out := f.call(t, "admin", http.MethodPost, "/api/epg/sources", body); code != http.StatusCreated {
				t.Fatalf("source %d: %d %v", i, code, out)
			}
		}
		// Sources removed from OASA_STATIONS are only disabled, so a station
		// can hold more than the interface lets an admin add.
		if _, err := f.s.DB.Exec(`INSERT INTO go_epg_sources(station_id,kind,label,url,enabled,declared,created_at,updated_at)
			VALUES(1,'ics','Old','https://guide.example/old.ics',0,1,'x','x')`); err != nil {
			t.Fatal(err)
		}
		reimport(t, f)
	})
	t.Run("extra stream of a long non-Latin name", func(t *testing.T) {
		f := destServer(t)
		name := strings.Repeat("Радио ", 17) + "Рек" // 198 bytes, 105 characters
		code, out := f.call(t, "admin", http.MethodPost, "/api/stations", `{"name":"`+name+`","slug":"rek","stream_url":"https://r.example/live",
			"mode":"bypass","segment_minutes":5,"retention_days":30}`)
		if code != http.StatusCreated {
			t.Fatalf("station of %d bytes: %d %v", len(name), code, out)
		}
		code, out = f.call(t, "admin", http.MethodPost, fmt.Sprintf("/api/stations/%v/streams", out["id"]),
			`{"label":"MP3 128k","stream_url":"https://r.example/128"}`)
		if code != http.StatusCreated {
			t.Fatalf("stream: %d %v", code, out)
		}
		id := out["id"]
		// The settings of the stream can also be saved in the form.
		code, out = f.call(t, "admin", http.MethodPost, fmt.Sprintf("/api/stations/%v/settings", id), `{"name":"`+name+` (MP3 128k)",
			"slug":"rek-mp3-128k","stream_url":"https://r.example/128","mode":"bypass","segment_minutes":5,"retention_days":30}`)
		if code != http.StatusOK {
			t.Errorf("settings of the stream: %d %v", code, out)
		}
		// So can its folder be renamed, which keeps the name.
		if code, out = f.call(t, "admin", http.MethodPost, fmt.Sprintf("/api/stations/%v/rename", id), `{"name":"","slug":"rek-128"}`); code != http.StatusAccepted {
			t.Errorf("rename of the stream: %d %v", code, out)
		}
		reimport(t, f)
	})
}

// Two guide files without a label share kind, address (empty) and label;
// an import must still create both, and importing again must add none.
func TestConfigImportKeepsSeparateGuideFileSources(t *testing.T) {
	s, _ := epgServer(t)
	createSource(t, s, `{"station_id":1,"kind":"xmltv","config":{"file":"a.xml","channel":"a"}}`)
	createSource(t, s, `{"station_id":1,"kind":"xmltv","config":{"file":"b.xml","channel":"b"}}`)
	ctx := context.Background()
	exported, err := ExportConfig(ctx, s.DB, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(exported)
	doc, err := ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	target := &Server{DB: db}
	for run := 1; run <= 2; run++ {
		if _, err := ImportConfig(ctx, db, doc, false, func(string) string { return "" }, nil, time.Now()); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{"a.xml", "b.xml"} {
			if n := count(t, target, `SELECT count(*) FROM go_epg_sources WHERE config LIKE '%'||?||'%'`, file); n != 1 {
				t.Errorf("import %d: %d sources read %s, want 1", run, n, file)
			}
		}
		if n := count(t, target, `SELECT count(*) FROM go_epg_sources`); n != 2 {
			t.Errorf("import %d: %d sources, want 2", run, n)
		}
	}
	// The same two files declared in OASA_STATIONS: the other file is changed
	// in place, and the one that stays keeps its source.
	kept := count(t, target, `SELECT id FROM go_epg_sources WHERE config LIKE '%a.xml%'`)
	doc.Stations[0].EPG[0].Config, doc.Stations[0].EPG[1].Config =
		json.RawMessage(`{"file":"c.xml","channel":"b"}`), doc.Stations[0].EPG[0].Config
	if err := SyncStations(ctx, db, doc.Stations, time.Now()); err != nil {
		t.Fatal(err)
	}
	if n := count(t, target, `SELECT count(*) FROM go_epg_sources WHERE enabled=1 AND (config LIKE '%c.xml%' OR id=? AND config LIKE '%a.xml%')`, kept); n != 2 {
		t.Errorf("declared: %d of 2 sources as listed", n)
	}
	if n := count(t, target, `SELECT count(*) FROM go_epg_sources`); n != 2 {
		t.Errorf("declared: %d sources, want 2", n)
	}
}

// Settings that are skipped because their secret is missing are listed with
// their value, but do not count as saved. A bot that was turned off by
// clearing its token keeps its other settings, so those are imported.
func TestConfigImportListsSettingsWithoutTheirSecret(t *testing.T) {
	f := destServer(t)
	f.s.Settings = &SettingsHooks{Validate: func(func(string) string) error { return nil }, Env: func(string) string { return "" }}
	body := `{"document":{"oasa_config":1,"settings":{"OASA_TELEGRAM_USERS":"1001"},"stations":[]},"password":"` + adminPassword + `"}`
	saved := func() string {
		t.Helper()
		values, err := storedSettings(context.Background(), f.s.DB)
		if err != nil {
			t.Fatal(err)
		}
		return values["OASA_TELEGRAM_USERS"]
	}
	code, out := f.call(t, "admin", http.MethodPost, "/api/config/import", body)
	raw, _ := json.Marshal(out)
	if code != http.StatusOK || out["restart_required"] != false || saved() != "" ||
		!strings.Contains(string(raw), `{"action":"skip","key":"OASA_TELEGRAM_USERS","kind":"setting","to":"1001"}`) {
		t.Fatalf("%d %s, saved %q", code, raw, saved())
	}
	if _, err := f.s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_TELEGRAM_TOKEN','','x')`); err != nil {
		t.Fatal(err)
	}
	code, out = f.call(t, "admin", http.MethodPost, "/api/config/import", body)
	if code != http.StatusOK || out["restart_required"] != true || saved() != "1001" {
		t.Fatalf("bot turned off: %d %v, saved %q", code, out, saved())
	}
}

// lockedImport is a document of a plain server that holds settings which the
// cloud image locks, and the environment of that image.
func lockedImport() (string, func(string) string) {
	env := map[string]string{"OASA_SECURE_COOKIES": "true", "OASA_LISTEN": "127.0.0.1:8000",
		"OASA_LOCKED_SETTINGS": "OASA_LISTEN,OASA_SECURE_COOKIES,OASA_BACKEND_SECRET,OASA_TELEGRAM_TOKEN"}
	return `{"oasa_config":1,"contains_secrets":true,"settings":{"OASA_LISTEN":"127.0.0.1:9000","OASA_SECURE_COOKIES":"true",
		"OASA_BACKEND_SECRET":"backend-secret-that-must-stay-hidden","OASA_TELEGRAM_TOKEN":"123:token-that-must-stay-hidden",
		"OASA_TELEGRAM_USERS":"1001","OASA_MAX_RECORDERS":"3"},
		"stations":[{"slug":"a","name":"A","url":"https://a.example/","record":false}]}`, func(key string) string { return env[key] }
}

// Settings that this server takes from the environment only are left out and
// named, also a stored value from before they were locked. The rest is
// imported; settings that need a locked secret which is not set here are not.
func TestConfigImportNamesLockedSettings(t *testing.T) {
	document, env := lockedImport()
	f := destServer(t)
	f.s.Settings = &SettingsHooks{Env: env, Validate: func(get func(string) string) error {
		if get("OASA_TELEGRAM_USERS") != "" && get("OASA_TELEGRAM_TOKEN") == "" {
			return errors.New("Telegram configuration requires a bot token")
		}
		return nil
	}}
	if _, err := f.s.DB.Exec(`INSERT INTO go_settings(key,value,updated_at) VALUES('OASA_SECURE_COOKIES','true','x')`); err != nil {
		t.Fatal(err)
	}
	for _, dryRun := range []string{"true", "false"} {
		code, out := f.call(t, "admin", http.MethodPost, "/api/config/import", `{"document":`+document+`,"dry_run":`+dryRun+`,"password":"`+adminPassword+`"}`)
		raw, _ := json.Marshal(out)
		if code != http.StatusOK || strings.Contains(string(raw), "hidden") {
			t.Fatalf("dry run %s: %d %s", dryRun, code, raw)
		}
		for _, want := range []string{
			`{"action":"skip","key":"OASA_LISTEN","kind":"setting","reason":"locked","to":"127.0.0.1:9000"}`,
			`{"action":"skip","key":"OASA_SECURE_COOKIES","kind":"setting","reason":"locked","to":"true"}`,
			`{"action":"skip","key":"OASA_BACKEND_SECRET","kind":"setting","reason":"locked"}`,
			`{"action":"skip","key":"OASA_TELEGRAM_TOKEN","kind":"setting","reason":"locked"}`,
			`{"action":"skip","key":"OASA_TELEGRAM_USERS","kind":"setting","to":"1001"}`,
			`{"action":"set","key":"OASA_MAX_RECORDERS","kind":"setting","to":"3"}`} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("dry run %s: %s is not in %s", dryRun, want, raw)
			}
		}
	}
	saved, err := storedSettings(context.Background(), f.s.DB)
	if want := map[string]string{"OASA_SECURE_COOKIES": "true", "OASA_MAX_RECORDERS": "3"}; err != nil || !reflect.DeepEqual(saved, want) {
		t.Errorf("saved %v %v, want %v", saved, err, want)
	}
	var stations int
	if err := f.s.DB.QueryRow(`SELECT count(*) FROM stations WHERE slug='a'`).Scan(&stations); err != nil || stations != 1 {
		t.Errorf("the station is not imported: %d %v", stations, err)
	}
}

// A container that restores the configuration of a plain server must start:
// a refused document made it exit and restart for ever.
func TestConfigOnlyRestoreLeavesOutLockedSettings(t *testing.T) {
	document, env := lockedImport()
	storage := filepath.Join(t.TempDir(), "data")
	if err := RestoreConfigOnly(context.Background(), storage, []byte(document), env, nil); err != nil {
		t.Fatal(err)
	}
	saved, err := ReadSettings(context.Background(), storage)
	if want := map[string]string{"OASA_MAX_RECORDERS": "3"}; err != nil || !reflect.DeepEqual(saved, want) {
		t.Errorf("saved %v %v, want %v", saved, err, want)
	}
}
