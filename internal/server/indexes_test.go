package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/internetarchive"
)

func dayFileNames(t *testing.T, s *Server, kind string) map[string]string {
	t.Helper()
	rows, err := s.DB.Query(`SELECT filename,status||'|'||item_id FROM go_daily_archive_files WHERE kind=? ORDER BY filename`, kind)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, state string
		if err := rows.Scan(&name, &state); err != nil {
			t.Fatal(err)
		}
		out[name] = state
	}
	return out
}

func TestDayMetadataFilesAndTagsOfALocalDay(t *testing.T) {
	s, _ := dailyFixture(t)
	s.ArchiveIndexes = true
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'flac','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "local" {
		t.Fatalf("day %s: %s", status, message)
	}
	meta := dayFileNames(t, s, "meta")
	if len(meta) != 2 || meta["test-20260301-tracks.json"] != "local|" || meta["test-20260301.cue"] != "local|" {
		t.Fatalf("metadata files: %v", meta)
	}
	dir := filepath.Join(s.Exports, "daily", "test")
	// Tags are in the day file, and the notes say so.
	tags, err := archive.ReadTags(ctx, "ffprobe", filepath.Join(dir, "test-20260301.flac"))
	if err != nil {
		t.Fatal(err)
	}
	if tags["artist"] != "Test Radio" || tags["date"] != "2026-03-01" || tags["source_url"] != "https://radio.example/live" ||
		tags["comment"] != "Recorded by OASA" {
		t.Fatalf("tags: %v", tags)
	}
	notes, err := os.ReadFile(filepath.Join(dir, "test-20260301-notes.txt"))
	if err != nil || !strings.Contains(string(notes), "Embedded tags: Vorbis comments") {
		t.Fatalf("notes: %s %v", notes, err)
	}
	// The stored fingerprint is that of the tagged file.
	var stored string
	if err := s.DB.QueryRow(`SELECT sha256 FROM go_daily_archive_files WHERE kind='audio'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "test-20260301.flac"))
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != stored {
		t.Fatal("the fingerprint was computed before tagging")
	}
	var tracks struct {
		Station string `json:"station"`
		Tracks  []struct {
			Start    string   `json:"start"`
			Raw      string   `json:"raw"`
			Offset   *float64 `json:"offset_seconds"`
			File     *string  `json:"file"`
			Position *string  `json:"position"`
		} `json:"tracks"`
	}
	data, err = os.ReadFile(filepath.Join(dir, "test-20260301-tracks.json"))
	if err != nil || json.Unmarshal(data, &tracks) != nil {
		t.Fatalf("tracks: %s %v", data, err)
	}
	if tracks.Station != "Test Radio" || len(tracks.Tracks) != 3 || tracks.Tracks[0].Offset == nil || *tracks.Tracks[0].Offset != 1 ||
		*tracks.Tracks[0].File != "test-20260301.flac" || tracks.Tracks[1].Offset != nil || *tracks.Tracks[2].Position != "00:00:07" {
		t.Fatalf("tracks: %s", data)
	}
	cue, err := os.ReadFile(filepath.Join(dir, "test-20260301.cue"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`FILE "test-20260301.flac" WAVE`, `TITLE "Artist - First <song>"`, "INDEX 01 00:01:00",
		// The title that began in the gap is indexed where its audio starts.
		`TITLE "During the gap"`, "INDEX 01 00:06:00", "INDEX 01 00:07:00", `REM GAP "00:00:06 – 00:00:10 UTC, 00:00:04, at 00:06:00"`} {
		if !strings.Contains(string(cue), want) {
			t.Fatalf("cue sheet lacks %q:\n%s", want, cue)
		}
	}
	if strings.Contains(string(cue), "TRACK 04") {
		t.Fatalf("too many tracks:\n%s", cue)
	}
	// No programmes: no programme files.
	if _, err := os.Stat(filepath.Join(dir, "test-20260301-guide.xmltv")); !os.IsNotExist(err) {
		t.Fatalf("guide written without programmes: %v", err)
	}
	// The index pass writes the station index with the day's MD5.
	var idx stationIndex
	data, err = os.ReadFile(filepath.Join(s.Exports, "index", "test", "index.json"))
	if err != nil || json.Unmarshal(data, &idx) != nil {
		t.Fatalf("index: %s %v", data, err)
	}
	if len(idx.Entries) != 1 || idx.Entries[0].Type != "day" || idx.Entries[0].Local != "present" || len(idx.Entries[0].MD5) != 32 ||
		idx.Entries[0].Format != "flac" || idx.Entries[0].Gaps == nil || *idx.Entries[0].Gaps == 0 || idx.UpdatedAt == "" {
		t.Fatalf("index: %s", data)
	}
	for _, name := range []string{"index.csv", "index.html"} {
		if _, err := os.Stat(filepath.Join(s.Exports, "index", "test", name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Exports, "index", "index.json")); err != nil {
		t.Fatal(err)
	}
}

func TestDayMetadataOffKeepsOldBehaviour(t *testing.T) {
	s, _ := dailyFixture(t)
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'flac','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if meta := dayFileNames(t, s, "meta"); len(meta) != 0 {
		t.Fatalf("metadata files while off: %v", meta)
	}
	notes, _ := os.ReadFile(filepath.Join(s.Exports, "daily", "test", "test-20260301-notes.txt"))
	if strings.Contains(string(notes), "Embedded tags") {
		t.Fatal("tags line while off")
	}
	if _, err := os.Stat(filepath.Join(s.Exports, "index")); !os.IsNotExist(err) {
		t.Fatalf("index written while off: %v", err)
	}
}

func TestStationIndexAPI(t *testing.T) {
	s, _ := dailyFixture(t)
	s.ArchiveIndexes = true
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'original','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	s.sessions["viewer"] = session{user: User{ID: 2, Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	get := func(cookie, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://example.test"+path, nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if w := get("", "/api/stations/1/index.json"); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", w.Code)
	}
	w := get("viewer", "/api/stations/1/index.json")
	var idx stationIndex
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &idx) != nil || len(idx.Entries) != 1 || idx.Entries[0].Format != "mp3" {
		t.Fatalf("json: %d %s", w.Code, w.Body)
	}
	w = get("viewer", "/api/stations/1/index.csv")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "type,id,date,start,end,title,status,local,archive_org,remote") ||
		!strings.Contains(w.Body.String(), "\nday,2026-03-01,") {
		t.Fatalf("csv: %d %s", w.Code, w.Body)
	}
	w = get("viewer", "/api/stations/1/index.html")
	body := w.Body.String()
	if w.Code != http.StatusOK || strings.Contains(strings.ToLower(body), "<script") || !strings.Contains(body, "Test Radio – archive index") ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("html: %d %v %s", w.Code, w.Header(), body)
	}
	for _, path := range []string{"/api/stations/9/index.json", "/api/stations/1/index.xml", "/api/stations/x/index.json"} {
		if w := get("viewer", path); w.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
	s.ArchiveIndexes = false
	if w := get("viewer", "/api/stations/1/index.json"); w.Code != http.StatusNotFound {
		t.Fatalf("off: %d", w.Code)
	}
}

// indexUploadFixture renders the fixture day with Archive.org and S3
// uploading and indexes on.
func indexUploadFixture(t *testing.T, uploadIndexes bool) (*Server, *updatingArchive, time.Time) {
	t.Helper()
	s, day := dailyFixture(t)
	s.ArchiveIndexes = true
	fake := newUpdatingArchive()
	s.Archive = fake
	fakeDestinations(t, s, "download")
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,
		destinations,upload_indexes,updated_at) VALUES(1,1,1,'testradio','original','2026-03-01','x','s3',?,'x')`, uploadIndexes); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, fake, day
}

func uploadEverything(t *testing.T, s *Server) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 60; i++ {
		if err := s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"go_daily_archive_files", "go_archive_index_files"} {
			if _, err := s.DB.Exec(`UPDATE ` + table + ` SET updated_at='2000-01-01T00:00:00Z',next_check_at='' WHERE status IN ('staged','uncertain')`); err != nil {
				t.Fatal(err)
			}
		}
		var open int
		_ = s.DB.QueryRow(`SELECT (SELECT count(*) FROM go_daily_archive_files WHERE status IN ('pending','staged','uncertain'))
			+ (SELECT count(*) FROM go_archive_index_files WHERE status IN ('pending','staged','uncertain'))`).Scan(&open)
		if open == 0 {
			break
		}
	}
	runCopies(t, s, 20)
}

func TestArchiveIndexUploadsOncePerDayWhenChanged(t *testing.T) {
	s, fake, day := indexUploadFixture(t, true)
	ctx := context.Background()
	meta := dayFileNames(t, s, "meta")
	if meta["testradio-20260301-tracks.json"] != "pending|testradio-20260301" || meta["testradio-20260301.cue"] != "pending|testradio-20260301" {
		t.Fatalf("metadata files: %v", meta)
	}
	uploadEverything(t, s)
	item := fake.items["testradio-index"]
	if item == nil {
		t.Fatalf("no index item: %v", fake.uploads)
	}
	names := map[string]bool{}
	for _, f := range item.Files {
		names[f.Name] = true
	}
	if !names["index.json"] || !names["index.csv"] || !names["index.html"] || len(item.Files) != 3 {
		t.Fatalf("index item files: %v", item.Files)
	}
	if item.Metadata.Title != "Test Radio – archive index" {
		t.Fatalf("index item metadata: %+v", item.Metadata)
	}
	dayItem := fake.items["testradio-20260301"]
	dayNames := map[string]bool{}
	for _, f := range dayItem.Files {
		dayNames[f.Name] = true
	}
	if !dayNames["testradio-20260301-tracks.json"] || !dayNames["testradio-20260301.cue"] {
		t.Fatalf("day item files: %v", dayItem.Files)
	}
	keys := map[string]string{}
	rows, err := s.DB.Query(`SELECT remote_key,status FROM go_destination_uploads WHERE source_kind='index'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var key, status string
		rows.Scan(&key, &status)
		keys[key] = status
	}
	rows.Close()
	if keys["index/test/index.json"] != "verified" || keys["index/test/index.html"] != "verified" || keys["index/index.json"] != "verified" {
		t.Fatalf("index copies: %v", keys)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("day %s: %s", status, message)
	}
	// The same UTC day: the changed index is not uploaded again.
	before := fake.uploadCount()
	s.indexPassAt = time.Time{}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	var revisions int
	_ = s.DB.QueryRow(`SELECT max(revision) FROM go_archive_index_files WHERE station_id=1`).Scan(&revisions)
	if revisions != 1 {
		t.Fatalf("index uploaded twice on one day: revision %d", revisions)
	}
	// The next day it is, keeping the old version on Archive.org and
	// replacing the S3 copy.
	s.Now = func() time.Time { return day.Add(50 * time.Hour) }
	s.indexPassAt = time.Time{}
	if err := s.maybeRunIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	_ = s.DB.QueryRow(`SELECT max(revision) FROM go_archive_index_files WHERE station_id=1`).Scan(&revisions)
	if revisions != 2 {
		t.Fatalf("revision %d", revisions)
	}
	uploadEverything(t, s)
	if fake.uploadCount() <= before {
		t.Fatal("the new revision was not uploaded")
	}
	last := fake.options[len(fake.options)-1]
	if !last.KeepOldVersion {
		t.Fatalf("index revision did not keep the old version: %+v", last)
	}
	var active, superseded int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_destination_uploads WHERE source_kind='index' AND station_id=1 AND status='verified'`).Scan(&active)
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_destination_uploads WHERE source_kind='index' AND station_id=1 AND status='superseded'`).Scan(&superseded)
	if active != 3 || superseded != 3 {
		t.Fatalf("copies: %d verified, %d superseded", active, superseded)
	}
	// Unchanged content is not uploaded again on a later day.
	s.Now = func() time.Time { return day.Add(80 * time.Hour) }
	s.indexPassAt = time.Time{}
	if err := s.maybeRunIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	_ = s.DB.QueryRow(`SELECT max(revision) FROM go_archive_index_files WHERE station_id=1`).Scan(&revisions)
	if revisions != 2 {
		t.Fatalf("unchanged index uploaded again: revision %d", revisions)
	}
}

func TestArchiveIndexForeignItemIsNotOverwritten(t *testing.T) {
	s, fake, _ := indexUploadFixture(t, true)
	fake.mu.Lock()
	fake.items["testradio-index"] = &internetarchive.Item{Exists: true, Files: []internetarchive.RemoteFile{{Name: "index.json", MD5: "foreign", Size: 1}}}
	fake.mu.Unlock()
	uploadEverything(t, s)
	var conflicts int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_archive_index_files WHERE status='conflict'`).Scan(&conflicts)
	if conflicts == 0 {
		t.Fatal("a foreign index item was written to")
	}
	for _, f := range fake.items["testradio-index"].Files {
		if f.Name != "index.json" || f.MD5 != "foreign" {
			t.Fatalf("foreign item changed: %v", fake.items["testradio-index"].Files)
		}
	}
}

// The station index was uploaded to Archive.org again after the backup. The
// restored server does not know that revision, but the index item holds only
// OASA's own index files, so later indexes must still reach it.
func TestRestoredServerKeepsUpdatingTheArchiveIndex(t *testing.T) {
	ctx := context.Background()
	s, fake, day := indexUploadFixture(t, true)
	uploadEverything(t, s)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	indexUploads := func() (n int) {
		for _, upload := range fake.uploads {
			if strings.HasPrefix(upload, "testradio-index/") {
				n++
			}
		}
		return n
	}
	// nextDay changes the archive and runs the index and upload workers.
	nextDay := func(s *Server, days int) {
		t.Helper()
		at := day.Add(time.Duration(26+24*days) * time.Hour)
		s.Now = func() time.Time { return at }
		if _, err := s.DB.Exec(`UPDATE stations SET name=? WHERE id=1`, "Test Radio "+at.Format(dayLayout)); err != nil {
			t.Fatal(err)
		}
		s.indexPassAt = time.Time{}
		if err := s.maybeRunIndexes(ctx); err != nil {
			t.Fatal(err)
		}
		uploadEverything(t, s)
	}
	nextDay(s, 1)
	if indexUploads() == 0 {
		t.Fatalf("no index was uploaded before the backup: %v", fake.uploads)
	}
	restored := t.TempDir()
	if err := SnapshotDatabase(ctx, s.DB, filepath.Join(restored, "data.db")); err != nil {
		t.Fatal(err)
	}
	before := indexUploads()
	nextDay(s, 2)
	if indexUploads() == before {
		t.Fatalf("no index was uploaded after the backup: %v", fake.uploads)
	}
	if err := RestoreFixup(ctx, restored, restored, "s3", "backups/oasa-20260303T000000Z.sqlite.gz.enc"); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, restored)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	n := New(db, s.Recordings, s.Exports, false)
	n.ArchiveIndexes, n.Archive, n.Destinations = true, fake, s.Destinations
	before = indexUploads()
	for days := 3; days < 5; days++ {
		nextDay(n, days)
	}
	if indexUploads() == before {
		var states string
		if err := db.QueryRow(`SELECT group_concat(filename||' r'||revision||' '||status||' '||error,'; ') FROM (SELECT * FROM go_archive_index_files
			ORDER BY revision DESC,filename LIMIT 3)`).Scan(&states); err != nil {
			t.Fatal(err)
		}
		t.Errorf("the public index was not updated after the restore: %s", states)
	}
}

// A foreign <prefix>-index item is refused every day, not only the first
// time: the refused files of earlier days do not make the item OASA's.
func TestArchiveIndexForeignItemStaysUntouchedOnLaterDays(t *testing.T) {
	ctx := context.Background()
	s, fake, day := indexUploadFixture(t, true)
	fake.items["testradio-index"] = &internetarchive.Item{Exists: true, Files: []internetarchive.RemoteFile{{Name: "index.json", MD5: "foreign", Size: 1}}}
	uploadEverything(t, s)
	for days := 1; days < 3; days++ {
		at := day.Add(time.Duration(26+24*days) * time.Hour)
		s.Now = func() time.Time { return at }
		if _, err := s.DB.Exec(`UPDATE stations SET name=? WHERE id=1`, "Test Radio "+at.Format(dayLayout)); err != nil {
			t.Fatal(err)
		}
		s.indexPassAt = time.Time{}
		if err := s.maybeRunIndexes(ctx); err != nil {
			t.Fatal(err)
		}
		uploadEverything(t, s)
	}
	if n := count(t, s, `SELECT max(revision) FROM go_archive_index_files`); n != 3 {
		t.Fatalf("fixture: only %d index revisions", n)
	}
	if files := fake.items["testradio-index"].Files; len(files) != 1 || files[0].MD5 != "foreign" {
		t.Fatalf("foreign item changed: %v", files)
	}
}

func TestUploadIndexesOffKeepsMetadataLocal(t *testing.T) {
	s, fake, _ := indexUploadFixture(t, false)
	meta := dayFileNames(t, s, "meta")
	if meta["testradio-20260301-tracks.json"] != "local|" {
		t.Fatalf("metadata files: %v", meta)
	}
	var copies, indexRows int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_destination_uploads u JOIN go_daily_archive_files f ON f.id=u.source_id WHERE f.kind='meta'`).Scan(&copies)
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_archive_index_files`).Scan(&indexRows)
	if copies != 0 || indexRows != 0 {
		t.Fatalf("%d metadata copies, %d index files", copies, indexRows)
	}
	uploadEverything(t, s)
	if fake.items["testradio-index"] != nil {
		t.Fatal("index item created")
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "uploading" {
		t.Fatalf("day %s: %s", status, message)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("local metadata files hold the day: %s %s", status, message)
	}
}

func TestDailyRuleUploadIndexesDefault(t *testing.T) {
	s, _ := dailyFixture(t)
	if code, body := adminPost(t, s, "/api/daily-archive/rules", `{"station_id":1,"enabled":true,"format":"auto","first_day":"2026-03-01"}`); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, body)
	}
	rules, err := s.dailyRules(context.Background(), s.DB)
	if err != nil || len(rules) != 1 || !rules[0].UploadIndexes {
		t.Fatalf("default: %+v %v", rules, err)
	}
	if code, body := adminPost(t, s, "/api/daily-archive/rules", `{"station_id":1,"enabled":true,"format":"auto","first_day":"2026-03-01","upload_indexes":false}`); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, body)
	}
	if rules, _ = s.dailyRules(context.Background(), s.DB); rules[0].UploadIndexes {
		t.Fatal("upload_indexes not saved")
	}
}

func TestProgrammeFilesAndXMLTV(t *testing.T) {
	start := time.Date(2026, 3, 1, 6, 0, 0, 0, time.UTC)
	programmes := []dayProgramme{{start: start, end: start.Add(time.Hour), title: `News & "Views" <live>`, source: "announced: web"}}
	guide := string(programmesXMLTV("Test & Radio", "test", programmes))
	for _, want := range []string{`<channel id="test.oasa">`, "<display-name>Test &amp; Radio</display-name>",
		`<programme start="20260301060000 +0000" stop="20260301070000 +0000" channel="test.oasa">`,
		"<title>News &amp; &#34;Views&#34; &lt;live&gt;</title>"} {
		if !strings.Contains(guide, want) {
			t.Fatalf("xmltv lacks %q:\n%s", want, guide)
		}
	}
	if strings.Contains(guide, "_meta.xml") || strings.Contains(guide, "_files.xml") {
		t.Fatal("reserved name")
	}
	data, err := programmesJSON("Test", "2026-03-01", programmes, nil)
	if err != nil || !strings.Contains(string(data), `"title": "News & \"Views\" <live>"`) {
		t.Fatalf("programmes: %s %v", data, err)
	}
	if cueText(`a "b"`+"\n") != "a 'b'" || cueTime(90*time.Minute+500*time.Millisecond) != "90:00:38" {
		t.Fatal("cue helpers")
	}
	if publicSourceURL("https://user:secret@radio.example:8000/live?token=x#y") != "https://radio.example:8000/live" {
		t.Fatal("credentials kept in the source address")
	}
}

func TestTitlesOnlyDayGetsTrackList(t *testing.T) {
	s, _ := dailyFixture(t)
	s.ArchiveIndexes = true
	if _, err := s.DB.Exec(`DELETE FROM segments`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_station_options(station_id,capture,updated_at) VALUES(1,'metadata','x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'auto','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	meta := dayFileNames(t, s, "meta")
	if len(meta) != 1 || meta["test-20260301-tracks.json"] == "" {
		t.Fatalf("metadata files: %v", meta)
	}
	data, _ := os.ReadFile(filepath.Join(s.Exports, "daily", "test", "test-20260301-tracks.json"))
	if !strings.Contains(string(data), `"offset_seconds": null`) || !strings.Contains(string(data), "During the gap") {
		t.Fatalf("tracks: %s", data)
	}
	var idx stationIndex
	data, _ = os.ReadFile(filepath.Join(s.Exports, "index", "test", "index.json"))
	if json.Unmarshal(data, &idx) != nil || len(idx.Entries) != 1 || idx.Entries[0].Type != "titles" || idx.Entries[0].CoveragePercent != nil {
		t.Fatalf("index: %s", data)
	}
}

func TestHourlyDayMetadataFiles(t *testing.T) {
	s, _, day := hourlyFixture(t)
	s.ArchiveIndexes = true
	s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
	for i := 0; i < 2; i++ {
		if err := s.dailyPass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	meta := dayFileNames(t, s, "meta")
	if meta["testradio-20260301-tracks.json"] != "pending|testradio-20260301" || meta["testradio-20260301.cue"] == "" {
		t.Fatalf("metadata files: %v", meta)
	}
	cue, err := os.ReadFile(filepath.Join(s.Exports, "daily", "test", "testradio-20260301.cue"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cue), `FILE "testradio-20260301-h00.mp3" MP3`) || !strings.Contains(string(cue), `FILE "testradio-20260301-h01.mp3" MP3`) {
		t.Fatalf("cue:\n%s", cue)
	}
	// The hour files are tagged too.
	tags, err := archive.ReadTags(context.Background(), "ffprobe", filepath.Join(s.Exports, "daily", "test", "testradio-20260301-h01.mp3"))
	if err != nil || tags["artist"] != "Test Radio" {
		t.Fatalf("hour tags: %v %v", tags, err)
	}
}

func TestClipsGetTags(t *testing.T) {
	env := newClipTestEnv(t)
	env.s.ArchiveIndexes = true
	paths := recordFixture(t, env.rec, "seg", "libmp3lame", ".mp3", "mp3", nil, 2)
	for i, path := range paths {
		env.addSegment(t, 1, path, clipBase.Add(time.Duration(i)*2*time.Second), 2*time.Second)
	}
	w := env.call(http.MethodPost, "/api/exports/slice", clipBody(1, 0, 3*time.Second, `"format":"mp3"`), "admin")
	var job map[string]string
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &job) != nil {
		t.Fatalf("queue: %d %s", w.Code, w.Body)
	}
	if err := env.s.processNextExport(context.Background()); err != nil {
		t.Fatal(err)
	}
	var path, sum string
	if err := env.db.QueryRow(`SELECT e.output_path,a.sha256 FROM export_jobs e JOIN go_export_artifacts a ON a.job_id=e.id WHERE e.id=? AND e.status='completed'`,
		job["id"]).Scan(&path, &sum); err != nil {
		t.Fatal(err)
	}
	tags, err := archive.ReadTags(context.Background(), "ffprobe", path)
	if err != nil || tags["artist"] != "Test 1" || tags["comment"] != "Recorded by OASA" || tags["date"] != "2026-01-01" ||
		tags["source_url"] != "https://invalid.example" {
		t.Fatalf("clip tags: %v %v", tags, err)
	}
	data, _ := os.ReadFile(path)
	if digest := sha256.Sum256(data); hex.EncodeToString(digest[:]) != sum {
		t.Fatal("the clip fingerprint does not match the tagged file")
	}
}

func TestDayMetadataRevisedOnlyWhenChanged(t *testing.T) {
	s, _, day := indexUploadFixture(t, true)
	ctx := context.Background()
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET update_metadata=1`); err != nil {
		t.Fatal(err)
	}
	s.ArchiveUpdates = ArchiveUpdatePolicy{Days: 14, MetadataPerDay: 50}
	uploadEverything(t, s)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	revisions := func() int {
		var n int
		_ = s.DB.QueryRow(`SELECT max(revision) FROM go_daily_archive_files WHERE filename='testradio-20260301-tracks.json'`).Scan(&n)
		return n
	}
	// A refresh without any change adds nothing.
	if _, err := requestDayRefresh(ctx, s.DB, 1, "2026-03-01", s.clock()); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := revisions(); n != 1 {
		t.Fatalf("revision %d without a change", n)
	}
	at := day.Add(12 * time.Second)
	if _, err := s.DB.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,'Artist - Late title',?,?,'x')`,
		at.Format(time.RFC3339), float64(at.UnixNano())/1e9); err != nil {
		t.Fatal(err)
	}
	if _, err := requestDayRefresh(ctx, s.DB, 1, "2026-03-01", s.clock()); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := revisions(); n != 2 {
		t.Fatalf("revision %d after a new title", n)
	}
	var status string
	_ = s.DB.QueryRow(`SELECT status FROM go_daily_archive_files WHERE filename='testradio-20260301-tracks.json' AND revision=2`).Scan(&status)
	if status != "pending" {
		t.Fatalf("new revision %s", status)
	}
}
