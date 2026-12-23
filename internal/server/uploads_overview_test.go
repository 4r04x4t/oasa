package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/telegram"
)

var uploadsNow = time.Date(2026, 12, 10, 10, 20, 0, 0, time.UTC)

func uploadsServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	exports := filepath.Join(dir, "exports")
	if err := os.MkdirAll(filepath.Join(exports, "daily"), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,auto_start,created_at) VALUES
		(1,'Radio A','radio-a','https://a.example/live',0,'x'),(2,'Radio B','radio-b','https://b.example/live',0,'x')`); err != nil {
		t.Fatal(err)
	}
	s := New(db, filepath.Join(dir, "recordings"), exports, false)
	s.Now = func() time.Time { return uploadsNow }
	s.sessions["admin"] = session{user: User{ID: 1, Role: "admin"}, expires: time.Now().Add(time.Hour)}
	s.sessions["viewer"] = session{user: User{ID: 2, Role: "viewer"}, expires: time.Now().Add(time.Hour)}
	return s
}

func uploadsCall(s *Server, token, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader("{}"))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
	req.Header.Set("Origin", "http://example.test")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func TestNextScheduledUploadFollowsPeriodGraceAndPacing(t *testing.T) {
	s := &Server{DailyGrace: 2 * time.Hour}
	day := dailyRule{Enabled: true, Upload: true, Period: "day", FirstDay: "2026-01-01"}
	at := func(text string) time.Time { v, _ := time.Parse(time.RFC3339, text); return v }
	for now, want := range map[string]string{
		"2026-12-10T01:00:00Z": "2026-12-10T02:00:00Z",
		"2026-12-10T03:00:00Z": "2026-12-11T02:00:00Z",
	} {
		if got := s.nextScheduledUpload(day, at(now), time.Time{}); !got.Equal(at(want)) {
			t.Errorf("day at %s: %s, want %s", now, got, want)
		}
	}
	hour := day
	hour.Period = "hour"
	if got := s.nextScheduledUpload(hour, at("2026-12-10T10:20:00Z"), time.Time{}); !got.Equal(at("2026-12-11T11:15:00Z").Add(-24 * time.Hour)) {
		t.Errorf("hour: %s", got)
	}
	if got := s.nextScheduledUpload(hour, at("2026-12-10T10:05:00Z"), time.Time{}); !got.Equal(at("2026-12-10T10:15:00Z")) {
		t.Errorf("hour before the delay: %s", got)
	}
	if got := s.nextScheduledUpload(hour, at("2026-12-10T10:20:00Z"), at("2026-12-10T12:00:00Z")); !got.Equal(at("2026-12-10T12:00:00Z")) {
		t.Errorf("pacing: %s", got)
	}
	// Long segments: the one crossing the end of the hour is finished first.
	long := hour
	long.SegmentMinutes = 60
	for now, want := range map[string]string{
		"2026-12-10T10:01:00Z": "2026-12-10T10:05:00Z",
		"2026-12-10T10:20:00Z": "2026-12-10T11:05:00Z",
	} {
		if got := s.nextScheduledUpload(long, at(now), time.Time{}); !got.Equal(at(want)) {
			t.Errorf("60-minute segments at %s: %s, want %s", now, got, want)
		}
	}
	long.FirstDay = "2026-12-20"
	if got := s.nextScheduledUpload(long, at("2026-12-10T03:00:00Z"), time.Time{}); !got.Equal(at("2026-12-20T02:05:00Z")) {
		t.Errorf("first hour with 60-minute segments: %s", got)
	}
	future := day
	future.FirstDay = "2026-12-20"
	if got := s.nextScheduledUpload(future, at("2026-12-10T03:00:00Z"), time.Time{}); !got.Equal(at("2026-12-21T02:00:00Z")) {
		t.Errorf("first day: %s", got)
	}
	if got := s.nextScheduledUpload(dailyRule{Enabled: true}, at("2026-12-10T03:00:00Z"), time.Time{}); !got.IsZero() {
		t.Errorf("local only: %s", got)
	}
}

func TestUploadsOverviewShowsWhereAndHowOftenAndHidesTheAccount(t *testing.T) {
	s := uploadsServer(t)
	s.Archive = &fakeArchive{}
	s.ArchivePacing.DailyFileCap = 500
	db := s.DB
	if _, err := saveRule(context.Background(), db, dailyRule{StationID: 1, Enabled: true, Upload: true, ItemPrefix: "radio-a", Format: "auto",
		FirstDay: "2026-12-01", RightsConfirmedAt: "2026-12-01T00:00:00Z", Period: "hour", UploadIndexes: true, UploadClips: true}, uploadsNow); err != nil {
		t.Fatal(err)
	}
	stamp := uploadsNow.Add(-time.Hour).Format(time.RFC3339Nano)
	if _, err := db.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,status,created_at) VALUES('go-1',1,'2026-12-10T08:00:00Z','2026-12-10T08:01:00Z','completed','x');
		INSERT INTO go_archive_jobs(id,export_id,item_id,filename,title,description,status,error,created_at,updated_at)
			VALUES('job-failed','go-1','radio-a-clips-202612','oasa-job.mp3','t','d','failed','Archive.org refused the file',?,?);
		INSERT INTO go_daily_archive_days(station_id,day,status,item_id,created_at,updated_at) VALUES(1,'2026-12-09','verified','radio-a-20261209','x','x');
		INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,status,created_at,updated_at)
			VALUES('df-1',1,'2026-12-09','audio','radio-a-20261209','day.ogg','day.ogg','x',10,'verified','x',?);
		INSERT INTO go_archive_puts(item_id,filename,sent_at,size_bytes) VALUES('radio-a-20261209','day.ogg',?,4096)`,
		stamp, stamp, stamp, copyStamp(uploadsNow.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	var overview struct {
		Account  map[string]any   `json:"account"`
		Stations []stationUploads `json:"stations"`
		Bytes    []map[string]any `json:"bytes"`
		Failures []uploadFailure  `json:"failures"`
		Recent   []recentItem     `json:"recent"`
		Queue    map[string]any   `json:"queue"`
	}
	w := uploadsCall(s, "admin", http.MethodGet, "/api/uploads/overview")
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &overview) != nil {
		t.Fatalf("overview: %d %s", w.Code, w.Body)
	}
	if overview.Account == nil || overview.Account["keys_set"] != true {
		t.Fatalf("admin account: %v", overview.Account)
	}
	a := overview.Stations[0]
	if a.StationID != 1 || strings.Join(a.Destinations, ",") != "archiveorg" || a.Frequency != "hour" || !a.Clips || a.Failures != 1 ||
		a.NextUpload != "2026-12-10T11:15:00Z" || a.LastUpload == "" || a.ItemPrefix != "radio-a" {
		t.Fatalf("station A: %+v", a)
	}
	if b := overview.Stations[1]; !b.LocalOnly || b.Frequency != "" || b.NextUpload != "" {
		t.Fatalf("station B: %+v", b)
	}
	if len(overview.Bytes) != 1 || overview.Bytes[0]["destination"] != "archiveorg" || overview.Bytes[0]["today"] != float64(4096) {
		t.Fatalf("bytes: %v", overview.Bytes)
	}
	if len(overview.Failures) != 1 || overview.Failures[0].ID != "job-failed" || overview.Failures[0].Kind != "clip" {
		t.Fatalf("failures: %+v", overview.Failures)
	}
	if len(overview.Recent) != 1 || overview.Recent[0].URL != "https://archive.org/details/radio-a-20261209" {
		t.Fatalf("recent: %+v", overview.Recent)
	}
	if overview.Queue["failed"] != float64(1) || overview.Queue["daily_file_cap"] != float64(500) || overview.Queue["files_today"] != float64(1) {
		t.Fatalf("queue: %v", overview.Queue)
	}
	w = uploadsCall(s, "viewer", http.MethodGet, "/api/uploads/overview")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"account":null`) || strings.Contains(w.Body.String(), "keys_set") {
		t.Fatalf("viewer overview: %d %s", w.Code, w.Body)
	}
	// The station list carries the same information as a badge.
	w = uploadsCall(s, "viewer", http.MethodGet, "/api/stations")
	if !strings.Contains(w.Body.String(), `"uploads":{"clips":true,"frequency":"hourly","where":"Archive.org"}`) ||
		!strings.Contains(w.Body.String(), `"stream_url":"https://a.example/live"`) {
		t.Fatalf("stations: %s", w.Body)
	}
	if w := uploadsCall(s, "viewer", http.MethodPost, "/api/uploads/jobs/job-failed/skip"); w.Code != http.StatusForbidden {
		t.Fatalf("viewer skip: %d", w.Code)
	}
	if w := uploadsCall(s, "admin", http.MethodPost, "/api/uploads/jobs/job-failed/retry"); w.Code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", w.Code, w.Body)
	}
	if w := uploadsCall(s, "admin", http.MethodPost, "/api/uploads/jobs/job-failed/retry"); w.Code != http.StatusConflict {
		t.Fatalf("second retry: %d %s", w.Code, w.Body)
	}
	if w := uploadsCall(s, "admin", http.MethodPost, "/api/uploads/jobs/job-failed/skip"); w.Code != http.StatusAccepted {
		t.Fatalf("skip: %d %s", w.Code, w.Body)
	}
	if w := uploadsCall(s, "admin", http.MethodPost, "/api/uploads/jobs/nothing/skip"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown: %d", w.Code)
	}
	// Pause and resume.
	if w := uploadsCall(s, "admin", http.MethodPost, "/api/archiveorg/pause"); w.Code != http.StatusOK {
		t.Fatalf("pause: %d", w.Code)
	}
	if state := s.archiveQueueState(context.Background()); state["reason"] != "paused_manual" {
		t.Fatalf("paused state: %v", state)
	}
	// A manual pause survives a key change.
	s.ArchiveKeyFingerprint = "other"
	if paused, _ := s.archivePaused(context.Background()); !paused {
		t.Fatal("manual pause ended when the keys changed")
	}
	if w := uploadsCall(s, "admin", http.MethodPost, "/api/archiveorg/resume"); w.Code != http.StatusOK {
		t.Fatalf("resume: %d", w.Code)
	}
	if paused, _ := s.archivePaused(context.Background()); paused {
		t.Fatal("still paused")
	}
}

func TestSkippingAFailedDayFileKeepsLocalData(t *testing.T) {
	s := uploadsServer(t)
	path := filepath.Join(s.Exports, "daily", "day.ogg")
	if err := os.WriteFile(path, []byte("audio"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,item_id,created_at,updated_at) VALUES(1,'2026-12-09','failed','radio-a-20261209','x','x');
		INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,status,error,created_at,updated_at)
			VALUES('df-1',1,'2026-12-09','audio','radio-a-20261209','day.ogg',?,'x',5,'failed','boom','x','x')`, path); err != nil {
		t.Fatal(err)
	}
	if status, err := s.uploadJobAction(context.Background(), s.DB, "df-1", "skip"); err != nil || status != "skipped" {
		t.Fatalf("skip: %q %v", status, err)
	}
	var file, day string
	if err := s.DB.QueryRow(`SELECT f.status,d.status FROM go_daily_archive_files f JOIN go_daily_archive_days d ON d.station_id=f.station_id AND d.day=f.day
		WHERE f.id='df-1'`).Scan(&file, &day); err != nil || file != "skipped" || day != "uploading" {
		t.Fatalf("after skip: %s %s %v", file, day, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the local file was touched: %v", err)
	}
	if _, err := s.uploadJobAction(context.Background(), s.DB, "df-1", "skip"); !errors.Is(err, errUploadState) {
		t.Fatalf("second skip: %v", err)
	}
}

func TestTelegramUploadRulesNeedConfirmedRights(t *testing.T) {
	s := uploadsServer(t)
	s.Archive = &fakeArchive{}
	now := uploadsNow
	h := &TelegramCommands{Language: "en", App: s, Now: func() time.Time { return now }}
	run := func(u telegram.AcceptedUpdate) telegram.Reply { return handleReply(t, s.DB, h, u, nil) }
	if reply := run(as(admin, "ia_set", "1 upload on")); !strings.Contains(reply.Text, "/ia_confirm_rights 1") {
		t.Fatalf("upload without rights: %q", reply.Text)
	}
	if reply := run(as(admin, "ia_set", "1 delete_recordings on")); !strings.Contains(reply.Text, "web interface") {
		t.Fatalf("deletion: %q", reply.Text)
	}
	if reply := run(as(admin, "ia_set", "1 prefix radio-a")); !strings.Contains(reply.Text, "Saved: local only") {
		t.Fatalf("prefix: %q", reply.Text)
	}
	if reply := run(as(admin, "ia_set", "1 period hour")); !strings.Contains(reply.Text, "Hourly uploads need") {
		t.Fatalf("hour without upload: %q", reply.Text)
	}
	request := run(as(admin, "ia_confirm_rights", "1"))
	if !strings.Contains(request.Text, "become public") || !hasButton(request, "ia_rights:1") {
		t.Fatalf("rights request: %+v", request)
	}
	other := telegram.AcceptedUpdate{UserID: 12, ChatID: 12, Admin: true}
	if reply := run(as(other, "ia_rights", "1")); !strings.Contains(reply.Text, "expired") {
		t.Fatalf("other admin: %q", reply.Text)
	}
	elsewhere := admin
	elsewhere.ChatID = -20
	if reply := run(as(elsewhere, "ia_rights", "1")); !strings.Contains(reply.Text, "expired") {
		t.Fatalf("other chat: %q", reply.Text)
	}
	now = uploadsNow.Add(6 * time.Minute)
	if reply := run(as(admin, "ia_rights", "1")); !strings.Contains(reply.Text, "expired") {
		t.Fatalf("late: %q", reply.Text)
	}
	now = uploadsNow
	run(as(admin, "ia_confirm_rights", "1"))
	now = uploadsNow.Add(4 * time.Minute)
	if reply := run(as(admin, "ia_rights", "1")); !strings.Contains(reply.Text, "Rights confirmed") {
		t.Fatalf("confirm: %q", reply.Text)
	}
	if reply := run(as(admin, "ia_rights", "1")); !strings.Contains(reply.Text, "expired") {
		t.Fatalf("the button worked twice: %q", reply.Text)
	}
	var upload bool
	var rights string
	if err := s.DB.QueryRow(`SELECT upload,rights_confirmed_at FROM go_daily_archive_rules WHERE station_id=1`).Scan(&upload, &rights); err != nil ||
		!upload || rights == "" {
		t.Fatalf("rule: %v %q %v", upload, rights, err)
	}
	for _, step := range []string{"1 period hour", "1 clips on", "1 format flac"} {
		if reply := run(as(admin, "ia_set", step)); !strings.HasPrefix(reply.Text, "Saved:") {
			t.Fatalf("%s: %q", step, reply.Text)
		}
	}
	if reply := run(as(admin, "ia_set", "1 destinations s3")); !strings.Contains(reply.Text, "not configured") {
		t.Fatalf("unconfigured destination: %q", reply.Text)
	}
	if reply := run(as(viewer, "uploads", "")); !strings.Contains(reply.Text, "1: Radio A – Archive.org · hourly · clips") ||
		!strings.Contains(reply.Text, "2: Radio B – local only") || strings.Contains(reply.Text, "keys") {
		t.Fatalf("uploads: %q", reply.Text)
	}
	if reply := run(as(admin, "ia_station", "1")); !strings.Contains(reply.Text, "format flac; item prefix radio-a") {
		t.Fatalf("ia_station: %q", reply.Text)
	}
	if reply := run(as(admin, "ia", "")); !strings.Contains(reply.Text, "Archive.org keys are set.") {
		t.Fatalf("ia: %q", reply.Text)
	}
	if reply := run(as(viewer, "stream", "2")); reply.Text != "Radio B:\nhttps://b.example/live" {
		t.Fatalf("stream: %q", reply.Text)
	}
	if reply := run(as(admin, "ia_set", "1 upload off")); !strings.Contains(reply.Text, "Saved: local only") {
		t.Fatalf("upload off: %q", reply.Text)
	}
	if err := s.DB.QueryRow(`SELECT rights_confirmed_at FROM go_daily_archive_rules WHERE station_id=1`).Scan(&rights); err != nil || rights != "" {
		t.Fatalf("rights kept after upload off: %q %v", rights, err)
	}
	if reply := run(as(admin, "ia_pause", "")); !strings.Contains(reply.Text, "paused") {
		t.Fatalf("pause: %q", reply.Text)
	}
	if paused, _ := s.archivePaused(context.Background()); !paused {
		t.Fatal("not paused")
	}
	run(as(admin, "ia_resume", ""))
	if paused, _ := s.archivePaused(context.Background()); paused {
		t.Fatal("not resumed")
	}
}

func TestTelegramArchiveKeysAreSavedButNeverEchoed(t *testing.T) {
	s := uploadsServer(t)
	restarted := make(chan struct{}, 1)
	s.Settings = &SettingsHooks{Env: func(string) string { return "" }, Restart: func() { restarted <- struct{}{} },
		Validate: func(get func(string) string) error {
			if (get("OASA_ARCHIVE_ACCESS_KEY") == "") != (get("OASA_ARCHIVE_SECRET_KEY") == "") {
				return errors.New("both keys")
			}
			return nil
		}}
	h := &TelegramCommands{Language: "en", App: s, ApplyDelay: time.Millisecond}
	const access, secret = "AccessKey123", "SecretKey456"
	keys := as(admin, "ia_keys", access+" "+secret)
	check := func(reply telegram.Reply, want string) {
		t.Helper()
		if !strings.Contains(reply.Text, want) || strings.Contains(reply.Text, access) || strings.Contains(reply.Text, secret) {
			t.Fatalf("reply %q, want %q", reply.Text, want)
		}
	}
	check(handleReply(t, s.DB, h, keys, nil), "turned off")
	if reply := handleReply(t, s.DB, h, as(admin, "apply", ""), nil); !strings.Contains(reply.Text, "No saved changes") {
		t.Fatalf("apply without changes: %q", reply.Text)
	}
	h.AllowSecrets = true
	group := keys
	group.ChatID = -20
	check(handleReply(t, s.DB, h, group, nil), "private chat")
	check(handleReply(t, s.DB, h, as(admin, "ia_keys", ""), nil), "Usage")
	check(handleReply(t, s.DB, h, keys, nil), "send /apply")
	saved, err := storedSettings(context.Background(), s.DB)
	if err != nil || saved["OASA_ARCHIVE_ACCESS_KEY"] != access || saved["OASA_ARCHIVE_SECRET_KEY"] != secret {
		t.Fatalf("saved: %v", err)
	}
	if reply := handleReply(t, s.DB, h, as(admin, "apply", ""), nil); !strings.Contains(reply.Text, "restarts") {
		t.Fatalf("apply: %q", reply.Text)
	}
	select {
	case <-restarted:
	case <-time.After(5 * time.Second):
		t.Fatal("no restart")
	}
}

func TestFinishedClipIsUploadedAutomaticallyWhenTheRuleSaysSo(t *testing.T) {
	s := uploadsServer(t)
	s.Archive = &fakeArchive{}
	if _, err := s.DB.Exec(`INSERT INTO export_jobs(id,station_id,start_time,end_time,output_path,status,created_at)
		VALUES('go-clip',1,'2026-12-10T08:00:00Z','2026-12-10T08:05:00Z','/x/go-clip.mp3','completed','x')`); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		var n int
		if err := s.DB.QueryRow(`SELECT count(*) FROM go_archive_jobs WHERE export_id='go-clip'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	rule := dailyRule{StationID: 1, Enabled: true, Upload: true, ItemPrefix: "radio-a", Format: "auto", FirstDay: "2026-12-01",
		RightsConfirmedAt: "2026-12-01T00:00:00Z", Period: "day", UploadIndexes: true}
	if _, err := saveRule(context.Background(), s.DB, rule, uploadsNow); err != nil {
		t.Fatal(err)
	}
	s.autoUploadClip(context.Background(), "go-clip")
	if count() != 0 {
		t.Fatal("clip uploaded without the clips option")
	}
	rule.UploadClips = true
	if _, err := saveRule(context.Background(), s.DB, rule, uploadsNow); err != nil {
		t.Fatal(err)
	}
	s.autoUploadClip(context.Background(), "go-clip")
	s.autoUploadClip(context.Background(), "go-clip")
	var item string
	if err := s.DB.QueryRow(`SELECT item_id FROM go_archive_jobs WHERE export_id='go-clip'`).Scan(&item); err != nil || item != "radio-a-clips-202612" || count() != 1 {
		t.Fatalf("job: %q %d %v", item, count(), err)
	}
	// Turning uploads off also turns clip uploads off.
	rule.Upload = false
	if _, err := saveRule(context.Background(), s.DB, rule, uploadsNow); err != nil {
		t.Fatal(err)
	}
	var clips bool
	if err := s.DB.QueryRow(`SELECT upload_clips FROM go_daily_archive_rules WHERE station_id=1`).Scan(&clips); err != nil || clips {
		t.Fatalf("clips without upload: %v %v", clips, err)
	}
}

func TestAutomaticClipIsNotPublishedAfterUploadsAreTurnedOff(t *testing.T) {
	f := destServer(t)
	fake := newUpdatingArchive()
	f.s.Archive = fake
	ctx := context.Background()
	rule := dailyRule{StationID: 1, Enabled: true, Upload: true, ItemPrefix: "radio-a", Format: "auto", FirstDay: "2026-12-01",
		RightsConfirmedAt: "2026-02-01T00:00:00Z", Period: "day", UploadIndexes: true, UploadClips: true}
	if _, err := saveRule(ctx, f.s.DB, rule, *f.now); err != nil {
		t.Fatal(err)
	}
	f.s.autoUploadClip(ctx, "go-clip1")
	if queued := count(t, f.s, `SELECT count(*) FROM go_archive_jobs WHERE status='pending'`); queued != 1 {
		t.Fatalf("fixture: %d automatic clips queued", queued)
	}
	rule.UploadClips = false
	if _, err := saveRule(ctx, f.s.DB, rule, *f.now); err != nil {
		t.Fatal(err)
	}
	if err := f.s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 0 {
		t.Fatalf("an automatic clip was published after clip uploads were turned off: %v", fake.uploads)
	}
	if err := f.s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	var status, message string
	if err := f.s.DB.QueryRow(`SELECT status,error FROM go_archive_jobs`).Scan(&status, &message); err != nil || status != "skipped" || message == "" {
		t.Fatalf("withdrawn clip: %s %q %v", status, message, err)
	}
	// A clip published by hand carries its own confirmation.
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/publish", `{"item_id":"by-hand","title":"t","description":"d","rights_confirmed":true}`)
	if code != http.StatusAccepted {
		t.Fatalf("publish: %d %v", code, out)
	}
	*f.now = time.Now().UTC().Add(time.Minute)
	if err := f.s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 1 || !strings.HasPrefix(fake.uploads[0], "by-hand/") {
		t.Fatalf("a clip published by hand: %v", fake.uploads)
	}
}

func TestUploadRepliesAreTranslated(t *testing.T) {
	s := uploadsServer(t)
	h := &TelegramCommands{Language: "hu", App: s}
	reply := handleReply(t, s.DB, h, as(viewer, "uploads", ""), nil)
	if !strings.HasPrefix(reply.Text, "Feltöltések") || !strings.Contains(reply.Text, "csak helyben") || !strings.Contains(reply.Text, "Archive.org sor:") {
		t.Fatalf("Hungarian /uploads: %q", reply.Text)
	}
	if reply := handleReply(t, s.DB, h, as(admin, "ia_set", "1 delete on"), nil); !strings.Contains(reply.Text, "webes felületen") {
		t.Fatalf("Hungarian /ia_set: %q", reply.Text)
	}
}

// Uploads that wait for Archive.org when its keys are removed for good are
// listed and can be skipped, so that they do not keep the clip, the day and
// the station from being deleted for ever. With keys the queue settles them.
func TestWaitingUploadsCanBeSkippedWithoutArchiveKeys(t *testing.T) {
	for _, state := range []string{"pending", "uploading", "staged", "uncertain"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			s := manageServer(t)
			clipFixture(t, s, "go-c1", "completed")
			segment, _ := addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", manageNow.Add(-time.Hour))
			for _, statement := range []string{
				`INSERT INTO go_archive_jobs(id,export_id,item_id,filename,title,description,status,md5,size_bytes,created_at,updated_at)
					VALUES('ia-c1','go-c1','item','c.mp3','t','d',?1,'m',1,'x','x')`,
				`INSERT INTO go_archive_segment_jobs(id,segment_id,item_id,filename,title,description,status,md5,size_bytes,created_at,updated_at)
					VALUES('ia-s1',?2,'item','s.mp3','t','d',?1,'m',1,'x','x')`,
				`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,updated_at) VALUES(1,0,1,'radio-x','flac','2026-12-01','x')`,
				`INSERT INTO go_daily_archive_days(station_id,day,status,item_id,created_at,updated_at) VALUES(1,'2026-12-01','uploading','radio-x-20261201','x','x')`,
				`INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,status,md5,created_at,updated_at)
					VALUES('day-1',1,'2026-12-01','audio','radio-x-20261201','a.flac','/x','s',1,?1,'m','x','x')`,
			} {
				args := []any{state, segment}
				if _, err := s.DB.Exec(statement, args[:strings.Count(statement, "?")]...); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET path=?`, filepath.Join(s.Exports, "daily", "radio", "a.flac")); err != nil {
				t.Fatal(err)
			}
			jobs := []string{"ia-c1", "ia-s1", "day-1"}
			s.Archive = &recordingArchive{}
			if state != "pending" {
				for _, id := range jobs {
					if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/uploads/jobs/"+id+"/skip", `{}`); code != http.StatusConflict {
						t.Errorf("skip of %s while the queue works: %d", id, code)
					}
				}
			}
			if _, out := epgCall(t, s, "admin", http.MethodGet, "/api/uploads/overview", ""); len(out["failures"].([]any)) != 0 {
				t.Errorf("waiting uploads are listed as failures while the queue works: %v", out["failures"])
			}
			s.Archive = nil
			_, out := epgCall(t, s, "admin", http.MethodGet, "/api/uploads/overview", "")
			listed := map[any]bool{}
			for _, item := range out["failures"].([]any) {
				f := item.(map[string]any)
				listed[f["id"]] = f["skip"] == true && f["retry"] == false && f["error"] != ""
			}
			for _, id := range jobs {
				if !listed[id] {
					t.Errorf("%s is not offered for skipping: %v", id, out["failures"])
				}
				if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/uploads/jobs/"+id+"/skip", `{}`); code != http.StatusAccepted {
					t.Errorf("skip of %s: %d %v", id, code, out)
				}
			}
			if err := s.dailyPass(ctx); err != nil {
				t.Fatal(err)
			}
			for _, request := range [][2]string{
				{"/api/exports/go-c1/delete", `{"password":"` + adminPassword + `"}`},
				{"/api/daily-archive/days/1/2026-12-01/delete", `{"password":"` + adminPassword + `","local":true}`},
				{"/api/stations/1/delete", `{"password":"` + adminPassword + `","confirm_slug":"radio"}`},
			} {
				if code, out := epgCall(t, s, "admin", http.MethodPost, request[0], request[1]); code/100 != 2 {
					t.Errorf("%s: %d %v", request[0], code, out)
				}
			}
			drainOps(t, s)
			if n := count(t, s, `SELECT count(*) FROM stations WHERE id=1`); n != 0 {
				t.Error("the station was not deleted")
			}
		})
	}
}

// /ia offers Retry only for uploads that can be retried, and counts the
// uploads that wait for a missing Archive.org account apart from the failures.
func TestTelegramArchiveReportSeparatesWaitingUploads(t *testing.T) {
	s := uploadsServer(t)
	h := &TelegramCommands{Language: "en", App: s}
	add := func(id, status string) {
		t.Helper()
		clipFixture(t, s, "go-"+id, "completed")
		if _, err := s.DB.Exec(`INSERT INTO go_archive_jobs(id,export_id,item_id,filename,title,description,status,error,created_at,updated_at)
			VALUES('ia-'||?1,'go-'||?1,'item',?1||'.mp3','t','d',?2,'','x',?1)`, id, status); err != nil {
			t.Fatal(err)
		}
	}
	report := func() string { t.Helper(); return handleReply(t, s.DB, h, as(admin, "ia", ""), nil).Text }
	add("f1", "failed")
	for _, id := range []string{"w1", "w2", "w3", "w4", "w5", "w6", "w7"} {
		add(id, "staged")
	}
	text := report()
	if !strings.Contains(text, "/ia_retry ia-f1 · /ia_skip ia-f1") || strings.Count(text, "/ia_retry ia-") != 1 ||
		!strings.Contains(text, " – /ia_skip ia-w7") || strings.Count(text, "/ia_skip ia-") != 5 {
		t.Errorf("offered actions: %q", text)
	}
	if !strings.Contains(text, "1 failed.") || !strings.Contains(text, "… and 3 more waiting uploads.") || strings.Contains(text, "more failures") {
		t.Errorf("counts: %q", text)
	}
	if reply := handleReply(t, s.DB, h, as(admin, "ia_skip", "ia-w7"), nil); reply.Text != "Skipped; local files are kept." {
		t.Errorf("the offered skip: %q", reply.Text)
	}
	for _, id := range []string{"f2", "f3", "f4", "f5", "f6", "f7"} {
		add(id, "failed")
	}
	if text := report(); !strings.Contains(text, "… and 2 more failures.") || !strings.Contains(text, "… and 6 more waiting uploads.") {
		t.Errorf("counts of 7 failures and 6 waiting uploads: %q", text)
	}
	h.Language = "hu"
	if text := report(); !strings.Contains(text, "… és még 2 hiba.") || !strings.Contains(text, "… és még 6 várakozó feltöltés.") {
		t.Errorf("Hungarian counts: %q", text)
	}
}
