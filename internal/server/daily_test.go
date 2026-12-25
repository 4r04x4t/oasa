package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/internetarchive"
)

type recordingArchive struct {
	archiveExtras
	uploads  []string
	metadata []internetarchive.Metadata
	options  []internetarchive.UploadOptions
}

func (a *recordingArchive) UploadWith(ctx context.Context, item, name, path string, m internetarchive.Metadata, opts internetarchive.UploadOptions) error {
	a.options = append(a.options, opts)
	return a.Upload(ctx, item, name, path, m)
}

func (a *recordingArchive) Upload(_ context.Context, item, name, _ string, metadata internetarchive.Metadata) error {
	a.uploads = append(a.uploads, item+"/"+name)
	a.metadata = append(a.metadata, metadata)
	return nil
}

func (a *recordingArchive) Verify(context.Context, string, string, string, int64) (bool, error) {
	return true, nil
}

// dailyFixture records a day with two parts and a gap:
// 00:00:00–00:00:06 and 00:00:10–00:00:14 (three 2-second MP3 segments and
// two more after a four-second gap), and two observed titles.
func dailyFixture(t *testing.T) (*Server, time.Time) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	root := t.TempDir()
	db, err := OpenDatabase(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	recordings, exports := filepath.Join(root, "recordings"), filepath.Join(root, "exports")
	dir := filepath.Join(recordings, "test", "run-1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(exports, 0700); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,description,created_at)
		VALUES(1,'Test Radio','test','https://radio.example/live','A test station','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	for i, start := range []int{0, 2, 4, 10, 12} {
		path := filepath.Join(dir, "segment-00000000"+string(rune('0'+i))+".mp3")
		if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
			"sine=frequency=440:sample_rate=44100:duration=2", "-c:a", "libmp3lame", "-b:a", "64k", path).CombinedOutput(); err != nil {
			t.Fatalf("fixture: %v %s", err, out)
		}
		from := day.Add(time.Duration(start) * time.Second)
		if _, err := db.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
			VALUES(1,?,?,?,?,2,1,'mp3','completed','x')`, filepath.Base(path), path,
			from.Format(time.RFC3339Nano), from.Add(2*time.Second).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	for _, track := range []struct {
		at    time.Duration
		title string
	}{{time.Second, "Artist - First <song>"}, {8 * time.Second, "During the gap"}, {11 * time.Second, "Artist - Second"}} {
		at := day.Add(track.at)
		if _, err := db.Exec(`INSERT INTO metadata_logs(station_id,raw_text,timestamp,timestamp_epoch,created_at) VALUES(1,?,?,?,'x')`,
			track.title, at.Format(time.RFC3339), float64(at.UnixNano())/1e9); err != nil {
			t.Fatal(err)
		}
	}
	s := New(db, recordings, exports, false)
	s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
	return s, day
}

func dayStatus(t *testing.T, s *Server, day string) (string, string) {
	t.Helper()
	var status, message string
	if err := s.DB.QueryRow(`SELECT status,error FROM go_daily_archive_days WHERE station_id=1 AND day=?`, day).Scan(&status, &message); err != nil {
		t.Fatal(err)
	}
	return status, message
}

func requireRenderedLayoutEvidence(t *testing.T, s *Server, day, part string) {
	t.Helper()
	var layout, proof string
	var file renderedLayoutEvidence
	if err := s.DB.QueryRow(`SELECT p.layout,p.layout_proof_v1,f.id,f.sha256,f.size_bytes
		FROM go_daily_archive_parts p JOIN go_daily_archive_files f
		ON f.station_id=p.station_id AND f.day=p.day AND f.part=p.part AND f.kind='audio'
		WHERE p.station_id=1 AND p.day=? AND p.part=?`, day, part).
		Scan(&layout, &proof, &file.fileID, &file.sha256, &file.size); err != nil {
		t.Fatal(err)
	}
	if proof == "" || proof != layoutProofV1(layout, file) {
		t.Fatalf("layout evidence does not match rendered audio for %s %s", day, part)
	}
	changed := file
	changed.sha256 = strings.Repeat("0", 64)
	if proof == layoutProofV1(layout+" ", file) || proof == layoutProofV1(layout, changed) {
		t.Fatal("layout evidence did not bind the layout and audio fingerprint")
	}
}

func TestDailyLayoutEvidenceClearedOnReplacement(t *testing.T) {
	s, day := dailyFixture(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'flac','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	requireRenderedLayoutEvidence(t, s, "2026-03-01", "day")
	parts, err := loadParts(ctx, s.DB, 1, "2026-03-01")
	if err != nil || len(parts) != 1 {
		t.Fatalf("parts: %d, %v", len(parts), err)
	}
	if err := saveRenderedPart(ctx, s.DB, 1, "2026-03-01", "day", "rendered", parts[0].Layout, day); err != nil {
		t.Fatal(err)
	}
	var proof string
	if err := s.DB.QueryRow(`SELECT layout_proof_v1 FROM go_daily_archive_parts WHERE station_id=1 AND day='2026-03-01' AND part='day'`).Scan(&proof); err != nil || proof != "" {
		t.Fatalf("replacement proof %q: %v", proof, err)
	}
}

func TestDailyArchiveLocalWithGaps(t *testing.T) {
	s, day := dailyFixture(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'flac','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	// Before the day plus the grace period has passed, nothing is scheduled.
	s.Now = func() time.Time { return day.Add(25*time.Hour + 59*time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	var scheduled int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_days`).Scan(&scheduled)
	if scheduled != 0 {
		t.Fatalf("day scheduled before the grace period ended")
	}
	// Until the day is rendered, retention must keep its recordings.
	from, ok, err := dailyProtectFrom(ctx, s.DB, 1)
	if err != nil || !ok || !from.Equal(day) {
		t.Fatalf("protection before rendering: %v %v %v", from, ok, err)
	}
	s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "local" {
		t.Fatalf("status %s: %s", status, message)
	}
	requireRenderedLayoutEvidence(t, s, "2026-03-01", "day")
	var recorded float64
	var gaps int
	if err := s.DB.QueryRow(`SELECT recorded_seconds,gap_count FROM go_daily_archive_days`).Scan(&recorded, &gaps); err != nil ||
		recorded != 10 || gaps != 2 {
		t.Fatalf("coverage: %.1f s, %d gaps, %v", recorded, gaps, err)
	}
	audio := filepath.Join(s.Exports, "daily", "test", "test-20260301.flac")
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_name", "-of", "csv=p=0", audio).Output()
	if err != nil || !strings.Contains(string(out), "flac") {
		t.Fatalf("rendered day: %q %v", out, err)
	}
	notes, err := os.ReadFile(filepath.Join(s.Exports, "daily", "test", "test-20260301-notes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"00:00:10 of 24:00:00 recorded", "2 gap(s)",
		"00:00:06 – 00:00:10  00:00:04  at 00:00:06", // the 4-second gap falls at 6 s in the file
		"00:00:14 – 24:00:00",
		"00:00:01  00:00:01      Artist - First <song>",
		"00:00:08  not recorded  During the gap",
		"00:00:11  00:00:07      Artist - Second", // 11 s on the clock is 7 s into the file
	} {
		if !strings.Contains(string(notes), want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}
	var description string
	if err := s.DB.QueryRow(`SELECT description FROM go_daily_archive_files WHERE kind='audio'`).Scan(&description); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(description, "Artist - First &lt;song&gt;") || len(description) > descriptionLimit ||
		!strings.Contains(description, "<b>Test Radio</b>") {
		t.Fatalf("description: %s", description)
	}
	// Once rendered, the day no longer needs its recordings.
	if from, ok, _ := dailyProtectFrom(ctx, s.DB, 1); !ok || !from.Equal(day.AddDate(0, 0, 1)) {
		t.Fatalf("protection after rendering: %v %v", from, ok)
	}
	// The files can be downloaded.
	var id string
	_ = s.DB.QueryRow(`SELECT id FROM go_daily_archive_files WHERE kind='notes'`).Scan(&id)
	s.sessions["viewer"] = session{user: User{Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	r := httptest.NewRequest(http.MethodGet, "http://example.test/api/daily-archive/files/"+id+"/download", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "viewer"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "TRACKS") {
		t.Fatalf("download: %d", w.Code)
	}
}

func TestDailyArchiveUploadsAndVerifies(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	publisher := &recordingArchive{}
	s.Archive = publisher
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,
		delete_after_verify,rights_confirmed_at,updated_at) VALUES(1,1,1,'testradio','original','2026-03-01',1,'x','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "uploading" {
		t.Fatalf("status %s: %s", status, message)
	}
	for i := 0; i < 2; i++ {
		if err := s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
	}
	uploads := append([]string(nil), publisher.uploads...)
	sort.Strings(uploads)
	if strings.Join(uploads, " ") != "testradio-20260301/testradio-20260301-notes.txt testradio-20260301/testradio-20260301.mp3" {
		t.Fatalf("uploads: %v", publisher.uploads)
	}
	if m := publisher.metadata[0]; m.Date != "2026-03-01" || m.Title != "Test Radio – 2026-03-01 (UTC)" || len(m.Subjects) != 3 {
		t.Fatalf("metadata: %+v", m)
	}
	// Verification happens 30 s after staging, on the wall clock.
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
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("status %s: %s", status, message)
	}
	// delete_after_verify removes the rendered day files, never recordings.
	if files, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "test", "*")); len(files) != 0 {
		t.Fatalf("rendered files kept: %v", files)
	}
	var segments int
	_ = s.DB.QueryRow(`SELECT count(*) FROM segments`).Scan(&segments)
	if segments != 5 {
		t.Fatalf("recordings changed: %d segments", segments)
	}
}

func TestDailyArchiveRulesAndDayActions(t *testing.T) {
	s, _ := dailyFixture(t)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	post := func(path, body string) int {
		r := httptest.NewRequest(http.MethodPost, "http://example.test"+path, strings.NewReader(body))
		r.Header.Set("Origin", "http://example.test")
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	rule := `{"station_id":1,"enabled":true,"upload":%s,"item_prefix":"%s","format":"flac","first_day":"2026-03-01","delete_after_verify":false,"rights_confirmed":%s}`
	format := func(upload, prefix, rights string) string {
		return strings.NewReplacer("%s", "").Replace(strings.Replace(strings.Replace(strings.Replace(rule, "%s", upload, 1), "%s", prefix, 1), "%s", rights, 1))
	}
	if code := post("/api/daily-archive/rules", format("true", "testradio", "true")); code != http.StatusServiceUnavailable {
		t.Fatalf("upload without Archive.org: %d", code)
	}
	s.Archive = &recordingArchive{}
	if code := post("/api/daily-archive/rules", format("true", "testradio", "false")); code != http.StatusBadRequest {
		t.Fatalf("upload without rights confirmation: %d", code)
	}
	if code := post("/api/daily-archive/rules", format("true", "bad prefix!", "true")); code != http.StatusBadRequest {
		t.Fatalf("invalid prefix: %d", code)
	}
	if code := post("/api/daily-archive/rules", format("true", "testradio", "true")); code != http.StatusOK {
		t.Fatalf("valid rule: %d", code)
	}
	if code := post("/api/daily-archive/rules", format("false", "", "false")); code != http.StatusOK {
		t.Fatalf("local rule: %d", code)
	}
	var confirmed string
	_ = s.DB.QueryRow(`SELECT rights_confirmed_at FROM go_daily_archive_rules`).Scan(&confirmed)
	if confirmed != "" {
		t.Fatal("rights confirmation kept after turning uploads off")
	}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-03-02','failed','x','x')`); err != nil {
		t.Fatal(err)
	}
	if code := post("/api/daily-archive/days/1/2026-03-02/skip", ""); code != http.StatusAccepted {
		t.Fatalf("skip: %d", code)
	}
	if code := post("/api/daily-archive/days/1/2026-03-02/skip", ""); code != http.StatusConflict {
		t.Fatalf("skip twice: %d", code)
	}
	if code := post("/api/daily-archive/days/1/2026-03-02/retry", ""); code != http.StatusAccepted {
		t.Fatalf("retry: %d", code)
	}
	r := httptest.NewRequest(http.MethodGet, "http://example.test/api/daily-archive", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	var state struct {
		Configured bool              `json:"archive_configured"`
		Rules      []dailyRule       `json:"rules"`
		Days       []json.RawMessage `json:"days"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &state) != nil || !state.Configured || len(state.Rules) != 1 || len(state.Days) != 1 {
		t.Fatalf("state: %d %s", w.Code, w.Body)
	}
}

func TestEmptyDayIsNotRendered(t *testing.T) {
	s, _ := dailyFixture(t)
	if _, err := s.DB.Exec(`DELETE FROM segments; INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'flac','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "empty" {
		t.Fatalf("status %s", status)
	}
}

// dailyWork runs every worker a day needs, passes times and ten minutes
// apart, and returns the clock to use.
func dailyWork(t *testing.T, s *Server) func(passes int) {
	t.Helper()
	ctx := context.Background()
	now := s.Now()
	s.Now = func() time.Time { return now }
	return func(passes int) {
		t.Helper()
		for i := 0; i < passes; i++ {
			if err := s.dailyPass(ctx); err != nil {
				t.Fatal(err)
			}
			if err := s.destinationPass(ctx); err != nil {
				t.Fatal(err)
			}
			if s.Archive != nil {
				if err := s.processArchiveUpload(ctx); err != nil {
					t.Fatal(err)
				}
			}
			now = now.Add(10 * time.Minute)
		}
	}
}

// listedDays returns the days of GET /api/daily-archive.
func listedDays(t *testing.T, s *Server) []map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	s.dailyArchiveState(w, httptest.NewRequest(http.MethodGet, "/api/daily-archive", nil), User{Role: "admin"})
	var body struct{ Days []map[string]any }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%d %s %v", w.Code, w.Body, err)
	}
	return body.Days
}

// A day of a rule that uploads to Archive.org, rendered while the keys are
// missing, was not published: it waits, its files are kept, and it is
// uploaded once the keys are back.
func TestDayRenderedWithoutArchiveKeysWaitsForThem(t *testing.T) {
	for _, dest := range []string{"s3", ""} {
		t.Run("copies="+dest, func(t *testing.T) {
			s, _ := dailyFixture(t)
			fakeDestinations(t, s, "download")
			if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,
				delete_after_verify,rights_confirmed_at,updated_at,destinations) VALUES(1,1,1,'testradio','original','2026-03-01',1,'x','x',?)`, dest); err != nil {
				t.Fatal(err)
			}
			work := dailyWork(t, s)
			work(4)
			if status, message := dayStatus(t, s, "2026-03-01"); status != "uploading" || message != "" {
				t.Errorf("a day that was never published is %s (%q)", status, message)
			}
			if day := listedDays(t, s)[0]; day["error"] != "Archive.org is not configured" {
				t.Errorf("the list does not say what the day waits for: %v", day)
			}
			if files, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "test", "*")); len(files) != 2 {
				t.Errorf("day files before Archive.org verified them: %v", files)
			}
			archive := &recordingArchive{}
			s.Archive = archive
			work(6)
			sort.Strings(archive.uploads)
			if got := strings.Join(archive.uploads, " "); got != "testradio-20260301/testradio-20260301-notes.txt testradio-20260301/testradio-20260301.mp3" {
				t.Errorf("uploads after the keys returned: %q", got)
			}
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || message != "" {
				t.Errorf("the published day is %s (%q)", status, message)
			}
			if files, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "test", "*")); len(files) != 0 {
				t.Errorf("day files kept after verification: %v", files)
			}
		})
	}
}

// The same for the hours of an hourly day and for a titles-only day.
func TestHoursAndTitlesWithoutArchiveKeysWaitForThem(t *testing.T) {
	s, fake, day := hourlyFixture(t)
	s.Archive = nil
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_after_verify=1`); err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
	work := dailyWork(t, s)
	work(3)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "uploading" {
		t.Errorf("an hourly day that was never uploaded is %q (%s)", status, message)
	}
	if hours, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "test", "*.mp3")); len(hours) != 2 {
		t.Errorf("hour files before Archive.org verified them: %v", hours)
	}
	s.Archive = fake
	work(8)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || fake.uploadCount() != 3 {
		t.Errorf("with the keys back the hourly day is %q (%s), uploads %v", status, message, fake.uploads)
	}

	s, _ = dailyFixture(t)
	if _, err := s.DB.Exec(`DELETE FROM segments`); err != nil {
		t.Fatal(err)
	}
	if err := setTitleOptions(context.Background(), s.DB, 1, titleOptions{Capture: "metadata"}, s.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
		t.Fatal(err)
	}
	dailyWork(t, s)(2)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "uploading" || fileStates(t, s) != "notes:pending" {
		t.Errorf("a titles-only day that was never uploaded is %q (%s) with %s", status, message, fileStates(t, s))
	}
}

// Days that wait for missing Archive.org keys stay on this server once
// uploading is turned off for the station: setting the keys later, perhaps for
// another station, does not publish them, and they can be deleted.
func TestWaitingDayIsNotPublishedAfterUploadingWasTurnedOff(t *testing.T) {
	// Without any target the rule no longer deletes day files.
	for dest, want := range map[string]string{"": "", "s3": "Not deleted: not every file was uploaded to Archive.org"} {
		t.Run("copies="+dest, func(t *testing.T) {
			s, _ := dailyFixture(t)
			withAdmin(t, s)
			fakeDestinations(t, s, "download")
			if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,
				delete_after_verify,rights_confirmed_at,updated_at,destinations) VALUES(1,1,1,'testradio','original','2026-03-01',1,'x','x',?)`, dest); err != nil {
				t.Fatal(err)
			}
			work := dailyWork(t, s)
			work(3)
			if status, message := dayStatus(t, s, "2026-03-01"); status != "uploading" {
				t.Fatalf("without keys the day is %s (%s)", status, message)
			}
			destinations := `[]`
			if dest != "" {
				destinations = `["` + dest + `"]`
			}
			if code, body := adminPost(t, s, "/api/daily-archive/rules", `{"station_id":1,"enabled":true,"upload":false,"format":"original",
				"first_day":"2026-03-01","delete_after_verify":true,"destinations":`+destinations+`}`); code != http.StatusOK {
				t.Fatalf("save %d %s", code, body)
			}
			// The queue may run before the next pass settles the day.
			archive := &recordingArchive{}
			s.Archive = archive
			if err := s.processArchiveUpload(context.Background()); err != nil {
				t.Fatal(err)
			}
			work(6)
			if len(archive.uploads) != 0 {
				t.Errorf("published after uploading was turned off: %v", archive.uploads)
			}
			// The withdrawn files are skipped, so they are never deleted
			// automatically, also when they have a private copy.
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || message != want ||
				fileStates(t, s) != "audio:skipped,notes:skipped" {
				t.Errorf("the day is %s (%s) with %s", status, message, fileStates(t, s))
			}
			if listed := listedDays(t, s)[0]; listed["item_id"] != nil || listed["unpublished"] == true {
				t.Errorf("the list offers an Archive.org item or a later upload: %v", listed)
			}
			if files, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "test", "*")); len(files) != 2 {
				t.Errorf("day files on this server: %v", files)
			}
			if n, err := s.archiveJobsInFlight(context.Background(), 1); err != nil || n != 0 {
				t.Errorf("the station cannot be deleted: %d uploads in flight, %v", n, err)
			}
			if code, body := adminPost(t, s, "/api/daily-archive/days/1/2026-03-01/delete", `{"password":"`+adminPassword+`","local":true}`); code != http.StatusOK {
				t.Errorf("delete the day: %d %s", code, body)
			}
		})
	}
}

// The same for later files of a published day. Its files on Archive.org stay
// known, although newer revisions of them stay on this server.
func TestLaterFilesStayLocalAfterUploadingWasTurnedOff(t *testing.T) {
	s, fake, day := uploadingFixture(t, "late_transcripts=1")
	ctx := context.Background()
	s.ArchiveRemoteDelete = true
	s.Archive = &takedownArchive{updatingArchive: fake}
	uploads := fake.uploadCount()
	llmDayFixture(t, s, day)
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE kind='notes' AND revision=2 AND status='pending'`); n != 1 {
		t.Fatalf("%d new revisions of the notes are queued: %s", n, fileStates(t, s))
	}
	if code, body := adminPost(t, s, "/api/daily-archive/rules",
		`{"station_id":1,"enabled":true,"upload":false,"format":"original","first_day":"2026-03-01"}`); code != http.StatusOK {
		t.Fatalf("save %d %s", code, body)
	}
	uploadAll(t, s)
	uploadAll(t, s)
	if fake.uploadCount() != uploads {
		t.Errorf("published after uploading was turned off: %v", fake.uploads[uploads:])
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Errorf("the published day is %s (%s)", status, message)
	}
	if n := count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE kind='notes' AND revision=1 AND status='verified'`); n != 1 {
		t.Errorf("the notes on Archive.org are no longer known: %s", fileStates(t, s))
	}
	if listed := listedDays(t, s)[0]; listed["uploaded"] != true || listed["remote_deletable"] != true {
		t.Errorf("the list no longer offers to delete the day on Archive.org: %v", listed)
	}
	// The revisions that stayed here do not keep the day from being deleted
	// there and archived again.
	withAdmin(t, s)
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete",
		`{"password":"`+adminPassword+`","remote":true,"confirm_remote":true}`); code != http.StatusAccepted {
		t.Fatalf("delete: %d %v", code, out)
	}
	now := s.clock()
	s.Now = func() time.Time { return now }
	for i := 0; i < 10; i++ {
		now = now.Add(10 * time.Minute)
		if err := s.managementPass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "deleted" {
		t.Errorf("after the deletion on Archive.org the day is %s (%s): %s", status, message, fileStates(t, s))
	}
}

// Earlier versions closed such a day as local or verified. Retry uploads
// its files, but only where the rule still uploads and the keys are set.
func TestRetryUploadsDayClosedWithoutArchiveKeys(t *testing.T) {
	for _, closed := range []string{"local", "verified"} {
		t.Run(closed, func(t *testing.T) {
			ctx := context.Background()
			s, _, _ := renderedDay(t, "")
			for _, statement := range []string{`UPDATE go_daily_archive_files SET status='local'`,
				`UPDATE go_daily_archive_days SET status='` + closed + `'`} {
				if _, err := s.DB.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			refused := func(why string) {
				t.Helper()
				if next, err := s.retryDay(ctx, 1, "2026-03-01", s.Now()); err != nil || next != "" {
					t.Fatalf("%s: retry gives %q %v", why, next, err)
				}
				if listed, _ := listedDays(t, s)[0]["unpublished"].(bool); listed {
					t.Fatalf("%s: the day is offered for uploading", why)
				}
			}
			fake := s.Archive
			s.Archive = nil
			refused("without keys")
			s.Archive = fake
			if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET upload=0`); err != nil {
				t.Fatal(err)
			}
			refused("upload off")
			if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET upload=1`); err != nil {
				t.Fatal(err)
			}
			if listed, _ := listedDays(t, s)[0]["unpublished"].(bool); !listed {
				t.Error("the list does not offer Retry")
			}
			if next, err := s.retryDay(ctx, 1, "2026-03-01", s.Now()); err != nil || next == "" {
				t.Fatalf("retry gives %q %v", next, err)
			}
			uploadAll(t, s)
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || fileStates(t, s) != "audio:verified,notes:verified" {
				t.Errorf("the day is %s (%s) with files %s", status, message, fileStates(t, s))
			}
		})
	}
}

// Retry and Skip exist only in the list of archived days, and a failed day
// protects its station's recordings until one of them is used. So the list
// has to include it however many newer days there are.
func TestArchivedDaysListIncludesOldFailedDay(t *testing.T) {
	s := destServer(t).s
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for station := 2; station <= 8; station++ {
		exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES(?,?,?,'https://x.example/',5,'x')`,
			station, fmt.Sprint("S", station), fmt.Sprint("s", station))
	}
	const failed, hourly = "2026-02-16", "2026-02-15"
	for back := 0; back < 20; back++ {
		day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -back).Format(dayLayout)
		for station := 1; station <= 8; station++ {
			status := "verified"
			if station == 1 && day == failed {
				status = "failed"
			} else if station == 1 && day == hourly {
				status = "hourly"
			}
			exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(?,?,?,'x','x')`, station, day, status)
		}
	}
	days := listedDays(t, s)
	var open []any
	for i, day := range days {
		if day["status"] != "verified" {
			open = append(open, day["day"])
		}
		if i > 0 && day["day"].(string) > days[i-1]["day"].(string) {
			t.Errorf("%v is listed after %v", day["day"], days[i-1]["day"])
		}
	}
	if len(days) != 102 || fmt.Sprint(open) != "["+failed+" "+hourly+"]" {
		t.Errorf("%d days listed, open days %v", len(days), open)
	}
}

// Moving a rule's first day back schedules the older days too.
func TestEarlierFirstDaySchedulesOlderDays(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	s.Now = func() time.Time { return time.Date(2026, 3, 6, 3, 0, 0, 0, time.UTC) }
	for _, first := range []string{"2026-03-05", "2026-03-01"} {
		if code, body := adminPost(t, s, "/api/daily-archive/rules",
			`{"station_id":1,"enabled":true,"upload":false,"format":"original","first_day":"`+first+`"}`); code != http.StatusOK {
			t.Fatalf("save %s: %d %s", first, code, body)
		}
		if err := s.dailyPass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var days int
	var status string
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_days WHERE station_id=1`).Scan(&days)
	_ = s.DB.QueryRow(`SELECT status FROM go_daily_archive_days WHERE station_id=1 AND day='2026-03-01'`).Scan(&status)
	if days != 5 || status != "local" {
		t.Errorf("first day 2026-03-01: %d of 5 days scheduled, 2026-03-01 (with recordings) is %q, want \"local\"", days, status)
	}
}

// The same for a rule with hourly uploads, 31 days per pass, and the
// recordings of the days still to be scheduled are kept meanwhile.
func TestEarlierFirstDayOfAnHourlyRuleIsWorkedThrough(t *testing.T) {
	s, _, day := hourlyFixture(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`DELETE FROM segments; UPDATE go_daily_archive_rules SET first_day='2026-03-01'`); err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return day.Add(3 * time.Hour) }
	if err := s.scheduleHours(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_days SET status='verified'; UPDATE go_daily_archive_rules SET first_day='2026-01-20'`); err != nil {
		t.Fatal(err)
	}
	for pass, want := range []int{1, 32, 41, 41} {
		if n := count(t, s, `SELECT count(*) FROM go_daily_archive_days WHERE station_id=1`); n != want {
			t.Fatalf("after %d passes %d days are scheduled, want %d", pass, n, want)
		}
		from, ok, err := dailyProtectFrom(ctx, s.DB, 1)
		if next := day.AddDate(0, 0, []int{-40, -9, 1, 1}[pass]); err != nil || !ok || !from.Equal(next) {
			t.Fatalf("after %d passes recordings are kept from %v (%v %v), want %v", pass, from, ok, err, next)
		}
		if err := s.scheduleHours(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`UPDATE go_daily_archive_days SET status='verified'`); err != nil {
			t.Fatal(err)
		}
	}
}

// Earlier versions ignored a first day that was moved back. The update does
// not publish those older days by itself: the first day of an uploading rule
// becomes the one that was really used, once.
func TestUpdateDoesNotPublishDaysBeforeTheScheduledOnes(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	open := func() *sql.DB {
		t.Helper()
		db, err := OpenDatabase(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	firstDays := func(db *sql.DB) string {
		t.Helper()
		var days string
		if err := db.QueryRow(`SELECT group_concat(first_day) FROM (SELECT first_day FROM go_daily_archive_rules ORDER BY station_id)`).Scan(&days); err != nil {
			t.Fatal(err)
		}
		return days
	}
	db := open()
	for station, rule := range []struct {
		upload bool
		first  string
		days   []string
	}{
		{true, "2026-03-01", []string{"2026-03-05", "2026-03-06"}},                             // moved back
		{true, "2026-03-01", []string{"2026-03-01", "2026-03-02", "2026-03-05", "2026-03-06"}}, // forward and back
		{true, "2026-03-01", []string{"2026-03-01", "2026-03-02"}},
		{true, "2026-03-09", []string{"2026-03-05"}},
		{true, "2026-03-01", nil},
		{false, "2026-03-01", []string{"2026-03-05"}}, // nothing is published
	} {
		id := station + 1
		if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(?,?,?,'https://r.example/','x')`,
			id, "R"+strconv.Itoa(id), "r"+strconv.Itoa(id)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
			VALUES(?,1,?,'radio','original',?,'x','x')`, id, rule.upload, rule.first); err != nil {
			t.Fatal(err)
		}
		for _, day := range rule.days {
			if _, err := db.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(?,?,'verified','x','x')`, id, day); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A database of an earlier version has no such mark.
	if _, err := db.Exec(`DELETE FROM go_offload_meta`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open()
	const aligned = "2026-03-05,2026-03-05,2026-03-01,2026-03-09,2026-03-01,2026-03-01"
	if got := firstDays(db); got != aligned {
		t.Errorf("first days after the update: %s, want %s", got, aligned)
	}
	// An earlier day set from now on is kept over later starts.
	if _, err := db.Exec(`UPDATE go_daily_archive_rules SET first_day='2026-02-01'`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open()
	defer db.Close()
	if got := firstDays(db); strings.Count(got, "2026-02-01") != 6 {
		t.Errorf("first days after another start: %s", got)
	}
}

// OASA_STATIONS is applied after the migration, at every start. A first day
// declared there that earlier versions ignored must not undo the migration
// either; changing the declaration still archives the older days.
func TestUpdateDoesNotPublishDaysOfADeclaredEarlierFirstDay(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
		t.Fatal(err)
	}
	// Only 2 March was ever scheduled.
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-03-02','verified','x','x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`DELETE FROM go_offload_meta`); err != nil {
		t.Fatal(err)
	}
	archive := &recordingArchive{}
	s.Archive = archive
	work := dailyWork(t, s)
	start := func(declared, want string) {
		t.Helper()
		db, err := OpenDatabase(ctx, filepath.Dir(s.Recordings))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		field := ""
		if declared != "" {
			field = `,"first_day":"` + declared + `"`
		}
		specs, err := ParseStationSpecs(`[{"slug":"test","name":"Test Radio","url":"https://radio.example/live","record":false,
			"archive":{"upload":true,"item_prefix":"testradio","rights_confirmed":true,"format":"original"` + field + `}}]`)
		if err != nil {
			t.Fatal(err)
		}
		if err := SyncStations(ctx, db, specs, s.Now()); err != nil {
			t.Fatal(err)
		}
		var first string
		if err := db.QueryRow(`SELECT first_day FROM go_daily_archive_rules`).Scan(&first); err != nil || first != want {
			t.Errorf("started with %q: the first day is %s (%v), want %s", declared, first, err, want)
		}
	}
	start("2026-03-01", "2026-03-02")
	start("2026-03-01", "2026-03-02")
	work(4)
	if len(archive.uploads) != 0 {
		t.Errorf("the update published an older day by itself: %v", archive.uploads)
	}
	// Removed and declared again, or changed, it is a new instruction.
	start("", "2026-03-02")
	start("2026-03-01", "2026-03-01")
	work(4)
	if len(archive.uploads) != 2 {
		t.Errorf("uploads after the first day was declared again: %v", archive.uploads)
	}
	start("2026-03-03", "2026-03-03")
	start("2026-02-27", "2026-02-27")
	start("2026-02-27", "2026-02-27")
}

// An export that an earlier version made still holds the first day which the
// migration moved. Importing it must not publish the older days either; the
// rule of a station without archived days takes the imported first day.
func TestImportDoesNotPublishDaysBeforeTheScheduledOnes(t *testing.T) {
	for _, scheduled := range []bool{true, false} {
		s, _ := dailyFixture(t)
		ctx := context.Background()
		if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
			VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) SELECT 1,'2026-03-02','verified','x','x' WHERE ?`, scheduled); err != nil {
			t.Fatal(err)
		}
		doc, err := ExportConfig(ctx, s.DB, false, s.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET first_day='2026-03-02',item_prefix='newradio'`); err != nil {
			t.Fatal(err)
		}
		archive := &recordingArchive{}
		s.Archive = archive
		work := dailyWork(t, s)
		if _, err := ImportConfig(ctx, s.DB, doc, false, func(string) string { return "" }, nil, s.Now()); err != nil {
			t.Fatal(err)
		}
		var first, prefix string
		if err := s.DB.QueryRow(`SELECT first_day,item_prefix FROM go_daily_archive_rules`).Scan(&first, &prefix); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]string{true: "2026-03-02", false: "2026-03-01"}[scheduled]; first != want || prefix != "testradio" {
			t.Errorf("days scheduled %v: first day %s with prefix %s after the import, want %s with testradio", scheduled, first, prefix, want)
		}
		work(4)
		if (len(archive.uploads) == 0) != scheduled {
			t.Errorf("days scheduled %v: uploads after the import: %v", scheduled, archive.uploads)
		}
	}
}

// While the Archive.org keys are missing, the rule of a station that uploads
// can still be changed. It had to be saved without the upload otherwise, which
// gives up the days that wait for the keys for good.
func TestUploadingRuleCanBeChangedWithoutArchiveKeys(t *testing.T) {
	s, _ := dailyFixture(t)
	withAdmin(t, s)
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
		t.Fatal(err)
	}
	work := dailyWork(t, s)
	work(4)
	save := func(fields string) (int, string) {
		t.Helper()
		return adminPost(t, s, "/api/daily-archive/rules", `{"station_id":1,"first_day":"2026-03-01","upload":true,"rights_confirmed":true,`+fields+`}`)
	}
	if code, body := save(`"enabled":false,"item_prefix":"testradio","format":"flac"`); code != http.StatusOK {
		t.Errorf("pausing the rule and changing its format: %d %s", code, body)
	}
	if code, _ := save(`"enabled":true,"item_prefix":"otherradio","format":"flac"`); code != http.StatusServiceUnavailable {
		t.Errorf("another item prefix: %d", code)
	}
	h := &TelegramCommands{App: s, Language: "en"}
	if reply := dispatchTelegram(t, s.DB, h, "/ia_set 1 format original"); !strings.HasPrefix(reply, "Saved") {
		t.Errorf("/ia_set 1 format original: %q", reply)
	}
	if reply := dispatchTelegram(t, s.DB, h, "/ia_set 1 prefix otherradio"); reply != "Archive.org is not configured" {
		t.Errorf("/ia_set 1 prefix otherradio: %q", reply)
	}
	if code, body := save(`"enabled":true,"item_prefix":"testradio","format":"original"`); code != http.StatusOK {
		t.Fatalf("enabling the rule: %d %s", code, body)
	}
	archive := &recordingArchive{}
	s.Archive = archive
	work(6)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || len(archive.uploads) != 2 {
		t.Errorf("after the keys returned the day is %s (%s), uploads %v", status, message, archive.uploads)
	}
	// A station that did not upload before cannot begin without keys.
	s.Archive = nil
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET upload=0`); err != nil {
		t.Fatal(err)
	}
	if code, _ := save(`"enabled":true,"item_prefix":"testradio","format":"original"`); code != http.StatusServiceUnavailable {
		t.Errorf("turning the upload on: %d", code)
	}
}
