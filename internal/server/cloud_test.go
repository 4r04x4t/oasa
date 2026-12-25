package server

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestParseStationSpecs(t *testing.T) {
	specs, err := ParseStationSpecs(`[{"slug":"vapor","name":"Vaporwaves","url":"https://ice.example/v-128-mp3",
		"archive":{"upload":true,"item_prefix":"vapor-somafm","rights_confirmed":true,"delete_recordings":true}}]`)
	if err != nil {
		t.Fatal(err)
	}
	s := specs[0]
	if s.Profile != "copy" || s.SegmentMinutes != 5 || s.Archive.Format != "auto" || s.Archive.KeepDayFiles {
		t.Fatalf("cost-effective defaults: %+v %+v", s, s.Archive)
	}
	for _, bad := range []string{
		`{"slug":"x"}`, `[{"slug":"bad slug","name":"x","url":"https://a.example/"}]`,
		`[{"slug":"a","name":"x","url":"ftp://a.example/"}]`, `[{"slug":"a","name":"","url":"https://a.example/"}]`,
		`[{"slug":"a","name":"x","url":"https://a.example/"},{"slug":"a","name":"y","url":"https://b.example/"}]`,
		`[{"slug":"a","name":"x","url":"https://a.example/","profile":"loud"}]`,
		`[{"slug":"a","name":"x","url":"https://a.example/","archive":{"upload":true,"item_prefix":"p"}}]`,
		`[{"slug":"a","name":"x","url":"https://a.example/","archive":{"delete_recordings":true}}]`,
		`[{"slug":"a","name":"x","url":"https://a.example/","colour":"red"}]`,
	} {
		if _, err := ParseStationSpecs(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	specs, err = ParseStationSpecs(`[{"slug":"a","name":"x","url":"https://a.example/","user_agent":"  VLC/3.0.20 LibVLC/3.0.20 "}]`)
	if err != nil || specs[0].UserAgent != "VLC/3.0.20 LibVLC/3.0.20" {
		t.Fatalf("user_agent: %+v %v", specs, err)
	}
	for _, bad := range []string{`"a\r\nX-Injected: 1"`, `"a\nb"`, `"` + strings.Repeat("a", 300) + `"`} {
		_, err := ParseStationSpecs(`[{"slug":"a","name":"x","url":"https://a.example/","user_agent":` + bad + `}]`)
		if err == nil || !strings.Contains(err.Error(), "OASA_STATIONS station 1: user_agent must") {
			t.Errorf("user_agent %s: %v", bad, err)
		}
	}
}

// The recording mode belongs to the station form settings (profile legacy).
func TestStationSpecRecordingMode(t *testing.T) {
	parse := func(fields string) error {
		_, err := ParseStationSpecs(`[{"slug":"a","name":"A","url":"https://a.example/",` + fields + `}]`)
		return err
	}
	for _, good := range []string{`"profile":"legacy"`, `"profile":"legacy","mode":"bypass"`,
		`"profile":"legacy","mode":"transcode","transcode_codec":"aac","bitrate":"128k"`,
		`"profile":"legacy","mode":"transcode","transcode_codec":"flac","bitrate":"64k"`,
		`"profile":"legacy","mode":"transcode","transcode_codec":"opus","bitrate":"73k","sound":{"channels":"mono"}`} {
		if err := parse(good); err != nil {
			t.Errorf("%s: %v", good, err)
		}
	}
	for _, bad := range []string{`"mode":"bypass"`, `"profile":"efficient","mode":"transcode","transcode_codec":"mp3","bitrate":"64k"`,
		`"profile":"legacy","mode":"transcode"`, `"profile":"legacy","mode":"transcode","transcode_codec":"wma","bitrate":"64k"`,
		`"profile":"legacy","mode":"transcode","transcode_codec":"mp3","bitrate":"9k"`, `"profile":"legacy","mode":"copy"`,
		`"profile":"legacy","bitrate":"64k"`, `"profile":"legacy","mode":"bypass","bitrate":"64k"`} {
		if err := parse(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func TestSyncStations(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	specs, err := ParseStationSpecs(`[{"slug":"vapor","name":"Vaporwaves","url":"https://ice.example/mp3","profile":"efficient",
		"archive":{"upload":true,"item_prefix":"vapor","rights_confirmed":true}},
		{"slug":"talk","name":"Talk","url":"https://talk.example/","record":false}]`)
	if err != nil {
		t.Fatal(err)
	}
	day1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	if err := SyncStations(context.Background(), db, specs, day1); err != nil {
		t.Fatal(err)
	}
	var profile, format, first, confirmed string
	var upload, deleteFiles, desired int
	if err := db.QueryRow(`SELECT p.profile,r.format,r.first_day,r.upload,r.delete_after_verify,r.rights_confirmed_at,i.desired
		FROM stations s JOIN station_profiles p ON p.station_id=s.id JOIN go_daily_archive_rules r ON r.station_id=s.id
		JOIN go_station_intents i ON i.station_id=s.id WHERE s.slug='vapor'`).
		Scan(&profile, &format, &first, &upload, &deleteFiles, &confirmed, &desired); err != nil {
		t.Fatal(err)
	}
	if profile != "efficient" || format != "auto" || first != "2026-05-01" || upload != 1 || deleteFiles != 1 || confirmed == "" || desired != 1 {
		t.Fatalf("synced: %s %s %s %d %d %q %d", profile, format, first, upload, deleteFiles, confirmed, desired)
	}
	var talkIntents int
	_ = db.QueryRow(`SELECT count(*) FROM go_station_intents i JOIN stations s ON s.id=i.station_id WHERE s.slug='talk'`).Scan(&talkIntents)
	if talkIntents != 0 {
		t.Fatal(`"record": false must not start the station`)
	}
	// A later start updates the station, keeps its first archive day, and
	// leaves undeclared stations alone.
	if _, err := db.Exec(`INSERT INTO stations(name,slug,stream_url,created_at) VALUES('Manual','manual','https://m.example/','x')`); err != nil {
		t.Fatal(err)
	}
	specs[0].URL = "https://ice2.example/mp3"
	if err := SyncStations(context.Background(), db, specs[:1], day1.AddDate(0, 0, 3)); err != nil {
		t.Fatal(err)
	}
	var url string
	var stations int
	_ = db.QueryRow(`SELECT stream_url FROM stations WHERE slug='vapor'`).Scan(&url)
	_ = db.QueryRow(`SELECT first_day FROM go_daily_archive_rules`).Scan(&first)
	_ = db.QueryRow(`SELECT count(*) FROM stations`).Scan(&stations)
	if url != "https://ice2.example/mp3" || first != "2026-05-01" || stations != 3 {
		t.Fatalf("resync: %s %s %d", url, first, stations)
	}

	// user_agent is declarative: set when given, removed when omitted,
	// without touching the station, its profile or its archive rule.
	userAgent := func() string {
		var ua string
		_ = db.QueryRow(`SELECT o.user_agent FROM go_station_options o JOIN stations s ON s.id=o.station_id WHERE s.slug='vapor'`).Scan(&ua)
		return ua
	}
	specs[0].UserAgent = "Winamp/5.9"
	if err := SyncStations(context.Background(), db, specs[:1], day1.AddDate(0, 0, 4)); err != nil {
		t.Fatal(err)
	}
	if got := userAgent(); got != "Winamp/5.9" {
		t.Fatalf("declared user_agent: %q", got)
	}
	specs[0].UserAgent = ""
	if err := SyncStations(context.Background(), db, specs[:1], day1.AddDate(0, 0, 5)); err != nil {
		t.Fatal(err)
	}
	if got := userAgent(); got != "" {
		t.Fatalf("omitted user_agent kept: %q", got)
	}
	if err := db.QueryRow(`SELECT p.profile,r.first_day,s.stream_url FROM stations s JOIN station_profiles p ON p.station_id=s.id
		JOIN go_daily_archive_rules r ON r.station_id=s.id WHERE s.slug='vapor'`).Scan(&profile, &first, &url); err != nil ||
		profile != "efficient" || first != "2026-05-01" || url != "https://ice2.example/mp3" {
		t.Fatalf("other fields changed: %s %s %s %v", profile, first, url, err)
	}
}

// TestDeclaredRecordFalseStationDoesNotAutoStart: a station declared with
// "record": false in OASA_STATIONS is not among the stations that OASA starts
// at startup, neither in a new database nor at a later start, while a start
// or stop requested in the interface is kept.
func TestDeclaredRecordFalseStationDoesNotAutoStart(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	specs, err := ParseStationSpecs(`[{"slug":"on","name":"On","url":"https://on.example/"},
		{"slug":"talk","name":"Talk","url":"https://talk.example/","record":false}]`)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	sync := func() {
		t.Helper()
		if err := SyncStations(ctx, db, specs, now); err != nil {
			t.Fatal(err)
		}
	}
	// The condition serve() uses to choose the stations to start.
	starts := func(slug string) bool {
		t.Helper()
		var desired bool
		if err := db.QueryRow(`SELECT COALESCE(i.desired,s.auto_start)=1 FROM stations s
			LEFT JOIN go_station_intents i ON i.station_id=s.id WHERE s.slug=?`, slug).Scan(&desired); err != nil {
			t.Fatal(err)
		}
		return desired
	}
	sync()
	if !starts("on") {
		t.Error("a declared station without record does not start")
	}
	if starts("talk") {
		t.Error(`new database: the "record": false station is started at startup`)
	}
	// An earlier version stored the station as started automatically.
	if _, err := db.Exec(`UPDATE stations SET auto_start=1 WHERE slug='talk'`); err != nil {
		t.Fatal(err)
	}
	sync()
	if starts("talk") {
		t.Error(`database of an earlier version: the "record": false station is started at startup`)
	}
	// Start pressed in the interface stays in force.
	var id int64
	if err := db.QueryRow(`SELECT id FROM stations WHERE slug='talk'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := recordIntent(ctx, db, id, true); err != nil {
		t.Fatal(err)
	}
	sync()
	if !starts("talk") {
		t.Error("the start requested in the interface was undone")
	}
}

func TestDailyRulesMigration(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE stations (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, slug TEXT UNIQUE NOT NULL,
		stream_url TEXT NOT NULL, created_at TEXT NOT NULL);
		INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Old','old','https://o.example/','x');
		CREATE TABLE go_daily_archive_rules (
		  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
		  enabled INTEGER NOT NULL CHECK(enabled IN (0,1)), upload INTEGER NOT NULL CHECK(upload IN (0,1)),
		  item_prefix TEXT NOT NULL DEFAULT '', format TEXT NOT NULL CHECK(format IN ('flac','original')),
		  first_day TEXT NOT NULL, delete_after_verify INTEGER NOT NULL DEFAULT 0 CHECK(delete_after_verify IN (0,1)),
		  rights_confirmed_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL);
		INSERT INTO go_daily_archive_rules VALUES(1,1,0,'','flac','2026-01-01',0,'','x')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	migrated, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	var format, first string
	var deleteRecordings int
	if err := migrated.QueryRow(`SELECT format,first_day,delete_recordings FROM go_daily_archive_rules WHERE station_id=1`).
		Scan(&format, &first, &deleteRecordings); err != nil || format != "flac" || first != "2026-01-01" || deleteRecordings != 0 {
		t.Fatalf("rule after migration: %s %s %d %v", format, first, deleteRecordings, err)
	}
	if _, err := migrated.Exec(`UPDATE go_daily_archive_rules SET format='auto'`); err != nil {
		t.Fatalf("auto not allowed after migration: %v", err)
	}
}

func TestVerifiedDayKeepsSourceRecordings(t *testing.T) {
	s, day := dailyFixture(t)
	ctx := context.Background()
	s.Archive = &recordingArchive{}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,
		delete_after_verify,rights_confirmed_at,updated_at,delete_recordings) VALUES(1,1,1,'testradio','auto','2026-03-01',1,'x','x',1)`); err != nil {
		t.Fatal(err)
	}
	// A segment that began the day before, which was not archived, must be
	// kept.
	early := filepath.Join(s.Recordings, "test", "run-1", "segment-early.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=4",
		"-c:a", "libmp3lame", "-b:a", "64k", early).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	if _, err := s.DB.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
		VALUES(1,'segment-early.mp3',?,?,?,4,5,'mp3','completed','x')`, early,
		day.Add(-2*time.Second).Format(time.RFC3339Nano), day.Add(2*time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	verify := func() {
		if err := s.dailyPass(ctx); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if err := s.processArchiveUpload(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET updated_at='2000-01-01T00:00:00Z'`); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if err := s.processArchiveUpload(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.dailyPass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Without OASA_RETENTION_DELETE nothing is deleted.
	verify()
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("status %s", status)
	}
	var count int
	_ = s.DB.QueryRow(`SELECT count(*) FROM segments`).Scan(&count)
	if count != 6 {
		t.Fatalf("recordings deleted without permission: %d left", count)
	}
	// A verified rendered day does not prove that the source bytes survive.
	s.RetentionDelete = true
	if err := s.dailySourceCleanup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(early); err != nil {
		t.Fatalf("source file without an offload was removed: %v", err)
	}
	_ = s.DB.QueryRow(`SELECT count(*) FROM segments`).Scan(&count)
	if count != 6 {
		t.Fatalf("source segments lost: %d left", count)
	}
	var tombstones int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_retention_deletions WHERE file_removed=1`).Scan(&tombstones)
	if tombstones != 0 {
		t.Fatalf("%d deletions recorded", tombstones)
	}
	if _, err := os.Stat(early); err != nil {
		t.Fatal("the previous day's part was deleted")
	}
}

func TestStationSpecDestinations(t *testing.T) {
	specs, err := ParseStationSpecs(`[{"slug":"a","name":"x","url":"https://a.example/","archive":{"destinations":["s3","ftp"],"delete_recordings":true}}]`)
	if err != nil || len(specs[0].Archive.Destinations) != 2 {
		t.Fatalf("destinations only with delete_recordings: %v", err)
	}
	if used := StationDestinations(specs); !used["s3"] || !used["ftp"] {
		t.Fatalf("used %v", used)
	}
	if !StationDeletesWithDestination(specs, "ftp") {
		t.Fatal("deletion not detected")
	}
	for _, bad := range []string{`["s3","s3"]`, `["gcs"]`, `["S3"]`} {
		if _, err := ParseStationSpecs(`[{"slug":"a","name":"x","url":"https://a.example/","archive":{"destinations":` + bad + `}}]`); err == nil {
			t.Errorf("accepted destinations %s", bad)
		}
	}
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := SyncStations(context.Background(), db, specs, time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	var destinations string
	var deleteFiles, deleteRecordings int
	if err := db.QueryRow(`SELECT destinations,delete_after_verify,delete_recordings FROM go_daily_archive_rules`).
		Scan(&destinations, &deleteFiles, &deleteRecordings); err != nil || destinations != "s3,ftp" || deleteFiles != 1 || deleteRecordings != 1 {
		t.Fatalf("synced rule: %q %d %d %v", destinations, deleteFiles, deleteRecordings, err)
	}
}

func TestStationSpecArchiveUpdates(t *testing.T) {
	for _, bad := range []string{`{"period":"hour"}`, `{"update_metadata":true}`, `{"late_audio":true}`,
		`{"upload":true,"item_prefix":"x","rights_confirmed":true,"period":"week"}`} {
		if _, err := ParseStationSpecs(`[{"slug":"a","name":"x","url":"https://a.example/","archive":` + bad + `}]`); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	specs, err := ParseStationSpecs(`[{"slug":"a","name":"x","url":"https://a.example/","archive":{"upload":true,"item_prefix":"xa",
		"rights_confirmed":true,"period":"hour","update_metadata":true,"late_transcripts":true,"late_audio":true}}]`)
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := SyncStations(context.Background(), db, specs, time.Now()); err != nil {
		t.Fatal(err)
	}
	var period string
	var metadata, transcripts, audio bool
	if err := db.QueryRow(`SELECT period,update_metadata,late_transcripts,late_audio FROM go_daily_archive_rules`).Scan(&period, &metadata,
		&transcripts, &audio); err != nil || period != "hour" || !metadata || !transcripts || !audio {
		t.Fatalf("rule: %s %v %v %v %v", period, metadata, transcripts, audio, err)
	}
}
