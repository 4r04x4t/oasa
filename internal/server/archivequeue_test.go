package server

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/internetarchive"
)

// renderedDay renders the fixture day for upload and returns the fake and
// the MD5 of the rendered audio.
func renderedDay(t *testing.T, options string) (*Server, *updatingArchive, string) {
	t.Helper()
	s, _ := dailyFixture(t)
	fake := newUpdatingArchive()
	s.Archive = fake
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
		t.Fatal(err)
	}
	if options != "" {
		if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET ` + options); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(s.Exports, "daily", "test", "testradio-20260301.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	sum := md5.Sum(data)
	return s, fake, hex.EncodeToString(sum[:])
}

// adminPost sends an administrator POST and returns the status and body.
func adminPost(t *testing.T, s *Server, path, body string) (int, string) {
	t.Helper()
	s.sessions["admin"] = session{user: User{ID: 1, Role: "admin"}, expires: time.Now().Add(time.Hour)}
	r := httptest.NewRequest(http.MethodPost, "http://example.test"+path, strings.NewReader(body))
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func fileStates(t *testing.T, s *Server) string {
	t.Helper()
	var states string
	_ = s.DB.QueryRow(`SELECT group_concat(kind||':'||status,',') FROM (SELECT kind,status FROM go_daily_archive_files ORDER BY kind)`).Scan(&states)
	return states
}

func TestArchiveSameContentIsAdoptedWithoutUpload(t *testing.T) {
	s, fake, sum := renderedDay(t, "")
	size, _ := os.Stat(filepath.Join(s.Exports, "daily", "test", "testradio-20260301.mp3"))
	fake.items["testradio-20260301"] = &internetarchive.Item{Exists: true, Metadata: internetarchive.Metadata{Title: "x",
		Extra: map[string]string{"oasa-source": sourceHash("https://radio.example/live")}},
		Files: []internetarchive.RemoteFile{{Name: "testradio-20260301.mp3", MD5: sum, Size: size.Size()}}}
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 0 || fileStates(t, s) != "audio:verified,notes:pending" {
		t.Fatalf("uploads %v states %s", fake.uploads, fileStates(t, s))
	}
}

func TestArchiveDifferentContentIsAConflict(t *testing.T) {
	s, fake, _ := renderedDay(t, "")
	fake.items["testradio-20260301"] = &internetarchive.Item{Exists: true, Metadata: internetarchive.Metadata{Title: "x",
		Extra: map[string]string{"oasa-source": sourceHash("https://radio.example/live")}},
		Files: []internetarchive.RemoteFile{{Name: "testradio-20260301.mp3", MD5: strings.Repeat("0", 32), Size: 5}}}
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 0 || !strings.HasPrefix(fileStates(t, s), "audio:conflict") {
		t.Fatalf("uploads %v states %s", fake.uploads, fileStates(t, s))
	}
	// The administrator uploads it as a revision under another name.
	var id string
	_ = s.DB.QueryRow(`SELECT id FROM go_daily_archive_files WHERE kind='audio'`).Scan(&id)
	if code, body := adminPost(t, s, "/api/daily-archive/files/"+id+"/resolve", `{"action":"revision"}`); code != http.StatusAccepted ||
		!strings.Contains(body, "testradio-20260301.r2.mp3") {
		t.Fatalf("resolve %d %s", code, body)
	}
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 1 || fake.uploads[0] != "testradio-20260301/testradio-20260301.r2.mp3" {
		t.Fatalf("uploads %v", fake.uploads)
	}
}

// takenName puts a different file with that name into the day's own item.
func takenName(fake *updatingArchive, name string) {
	item := fake.items["testradio-20260301"]
	if item == nil {
		item = &internetarchive.Item{Exists: true, Metadata: internetarchive.Metadata{Title: "x",
			Extra: map[string]string{"oasa-source": sourceHash("https://radio.example/live")}}}
		fake.items["testradio-20260301"] = item
	}
	item.Files = append(item.Files, internetarchive.RemoteFile{Name: name, MD5: strings.Repeat("0", 32), Size: 5})
}

// settleConflict settles the only file in conflict through the API.
func settleConflict(t *testing.T, s *Server, action string) {
	t.Helper()
	var id string
	if err := s.DB.QueryRow(`SELECT id FROM go_daily_archive_files WHERE status='conflict'`).Scan(&id); err != nil {
		t.Fatalf("no conflict among %s: %v", fileStates(t, s), err)
	}
	if code, body := adminPost(t, s, "/api/daily-archive/files/"+id+"/resolve", `{"action":"`+action+`"}`); code != http.StatusAccepted {
		t.Fatalf("resolve %d %s", code, body)
	}
}

// Settling a name conflict lets the day finish, whichever way it is
// settled, and retention no longer waits for the day.
func TestResolvedConflictCompletesTheDay(t *testing.T) {
	for _, action := range []string{"revision", "skip"} {
		t.Run(action, func(t *testing.T) {
			s, fake, _ := renderedDay(t, "")
			takenName(fake, "testradio-20260301.mp3")
			uploadAll(t, s)
			if status, message := dayStatus(t, s, "2026-03-01"); status != "failed" || !strings.Contains(message, "different file") {
				t.Fatalf("fixture: the day is %s (%s)", status, message)
			}
			settleConflict(t, s, action)
			uploadAll(t, s)
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || message != "" {
				t.Errorf("the day stays %q (%s) with files %s", status, message, fileStates(t, s))
			}
			if from, ok, err := dailyProtectFrom(context.Background(), s.DB, 1); err != nil || !ok || from.Before(time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)) {
				t.Errorf("retention still keeps everything from %v (%v %v)", from, ok, err)
			}
		})
	}
}

// The day fails again while another of its files is still in conflict.
func TestResolvedConflictLeavesTheOtherConflictOpen(t *testing.T) {
	s, fake, _ := renderedDay(t, "")
	takenName(fake, "testradio-20260301.mp3")
	takenName(fake, "testradio-20260301-notes.txt")
	uploadAll(t, s)
	var id string
	if err := s.DB.QueryRow(`SELECT id FROM go_daily_archive_files WHERE kind='audio' AND status='conflict'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if code, body := adminPost(t, s, "/api/daily-archive/files/"+id+"/resolve", `{"action":"revision"}`); code != http.StatusAccepted {
		t.Fatalf("resolve %d %s", code, body)
	}
	uploadAll(t, s)
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "failed" || fileStates(t, s) != "audio:verified,notes:conflict" {
		t.Fatalf("the day is %s with files %s", status, fileStates(t, s))
	}
}

// One hour of an hourly day settled by hand, also with Skip in the list of
// failed uploads, does not keep the day open for ever.
func TestSettledHourCompletesTheHourlyDay(t *testing.T) {
	for _, action := range []string{"revision", "skip", "skip failed upload"} {
		t.Run(action, func(t *testing.T) {
			s, fake, day := hourlyFixture(t)
			takenName(fake, "testradio-20260301-h00.mp3")
			s.Now = func() time.Time { return day.Add(time.Hour + 16*time.Minute) }
			if err := s.dailyPass(context.Background()); err != nil {
				t.Fatal(err)
			}
			if action == "skip failed upload" {
				if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET status='failed',error='x'`); err != nil {
					t.Fatal(err)
				}
			}
			uploadAll(t, s)
			part := func() (status string) {
				_ = s.DB.QueryRow(`SELECT status FROM go_daily_archive_parts WHERE day='2026-03-01' AND part='h00'`).Scan(&status)
				return status
			}
			if part() != "failed" {
				t.Fatalf("fixture: hour 00 is %s", part())
			}
			if action == "skip failed upload" {
				var id string
				if err := s.DB.QueryRow(`SELECT id FROM go_daily_archive_files`).Scan(&id); err != nil {
					t.Fatal(err)
				}
				if code, body := adminPost(t, s, "/api/uploads/jobs/"+id+"/skip", ""); code != http.StatusAccepted {
					t.Fatalf("skip %d %s", code, body)
				}
			} else {
				settleConflict(t, s, action)
			}
			s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
			for i := 0; i < 3; i++ {
				uploadAll(t, s)
			}
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
				t.Errorf("the day stays %q (%s): hour 00 is %q, files %s", status, message, part(), fileStates(t, s))
			}
		})
	}
}

// A conflict of a later addition leaves the day verified with a note; once
// settled, the note goes away.
func TestResolvedConflictOfALaterAddition(t *testing.T) {
	for _, action := range []string{"revision", "skip"} {
		t.Run(action, func(t *testing.T) {
			s, fake, day := uploadingFixture(t, "")
			s.Now = func() time.Time { return day.Add(28 * time.Hour) }
			takenName(fake, "testradio-20260301-transcript.txt")
			if _, err := s.writeTextRevision(context.Background(), 1, "2026-03-01", "transcript", "day",
				"testradio-20260301-transcript.txt", []byte("text")); err != nil {
				t.Fatal(err)
			}
			uploadAll(t, s)
			note := func() (message string) {
				_ = s.DB.QueryRow(`SELECT update_error FROM go_daily_archive_days`).Scan(&message)
				return message
			}
			if status, _ := dayStatus(t, s, "2026-03-01"); status != "verified" || note() == "" {
				t.Fatalf("fixture: the day is %s (%s) with files %s", status, note(), fileStates(t, s))
			}
			settleConflict(t, s, action)
			uploadAll(t, s)
			if status, _ := dayStatus(t, s, "2026-03-01"); status != "verified" || note() != "" {
				t.Errorf("the day is %s (%s) with files %s", status, note(), fileStates(t, s))
			}
		})
	}
}

func TestArchiveForeignItemIsNotWritten(t *testing.T) {
	s, fake, _ := renderedDay(t, "")
	fake.items["testradio-20260301"] = &internetarchive.Item{Exists: true, Metadata: internetarchive.Metadata{Title: "someone else"}}
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 0 || !strings.HasPrefix(fileStates(t, s), "audio:conflict") {
		t.Fatalf("uploads %v states %s", fake.uploads, fileStates(t, s))
	}
}

func TestArchiveSearchHitCoveringTheDayIsSkipped(t *testing.T) {
	s, fake, _ := renderedDay(t, "delete_after_verify=1")
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	fake.hits = []internetarchive.SearchHit{{Identifier: "someone-20260301", Start: day, End: day.AddDate(0, 0, 1), Coverage: 50}}
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 0 || fileStates(t, s) != "audio:skipped_duplicate,notes:skipped_duplicate" {
		t.Fatalf("uploads %v states %s", fake.uploads, fileStates(t, s))
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The MD5 differs: the local copy is kept.
	status, message := dayStatus(t, s, "2026-03-01")
	if status != "verified" || !strings.Contains(message, "different content") {
		t.Fatalf("status %s %s", status, message)
	}
	if _, err := os.Stat(filepath.Join(s.Exports, "daily", "test", "testradio-20260301.mp3")); err != nil {
		t.Fatal("day file deleted although the duplicate differs")
	}
}

func TestArchivePartialOverlapIsUploadedWithOverlaps(t *testing.T) {
	s, fake, _ := renderedDay(t, "")
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	fake.hits = []internetarchive.SearchHit{{Identifier: "other-part", Start: day, End: day.Add(time.Hour), Coverage: 100}}
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	it := fake.items["testradio-20260301"]
	if fake.uploadCount() != 1 || it == nil || it.Metadata.Extra["oasa-overlaps"] != "other-part" ||
		!strings.Contains(it.Metadata.Description, "also on Archive.org: other-part") || it.Metadata.Extra["oasa-source"] == "" {
		t.Fatalf("uploads %v item %+v", fake.uploads, it)
	}
}

func TestArchivePartialOverlapSkippedWithSkipPartial(t *testing.T) {
	s, fake, _ := renderedDay(t, "skip_partial=1")
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	fake.hits = []internetarchive.SearchHit{{Identifier: "most", Start: day, End: day.Add(23 * time.Hour), Coverage: 100}}
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 0 || !strings.HasPrefix(fileStates(t, s), "audio:skipped_duplicate") {
		t.Fatalf("uploads %v states %s", fake.uploads, fileStates(t, s))
	}
}

func TestArchiveSearchErrorStillChecksIdentifier(t *testing.T) {
	s, fake, _ := renderedDay(t, "")
	fake.searchErr = os.ErrDeadlineExceeded
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 1 || fake.itemReads == 0 || fake.searches != 1 {
		t.Fatalf("uploads %d reads %d searches %d", fake.uploadCount(), fake.itemReads, fake.searches)
	}
}

func TestArchivePacingAndRejections(t *testing.T) {
	s, fake, _ := renderedDay(t, "")
	ctx := context.Background()
	now := s.clock()
	s.Now = func() time.Time { return now }
	// check_limit over the limit: nothing is sent.
	fake.over = true
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 0 || s.archiveQueueState(ctx)["reason"] != "over_limit" {
		t.Fatalf("over limit: %d %v", fake.uploadCount(), s.archiveQueueState(ctx))
	}
	fake.over = false
	s.archiveState.limitUntil = time.Time{}
	// A SlowDown returns the file to pending with a later attempt.
	fake.uploadErr = &internetarchive.RetryError{Reason: "slowdown"}
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	var status, next string
	_ = s.DB.QueryRow(`SELECT status,next_attempt_at FROM go_daily_archive_files WHERE kind='audio'`).Scan(&status, &next)
	if status != "pending" || next < copyStamp(now.Add(30*time.Second)) || s.archiveQueueState(ctx)["reason"] != "slowdown_backoff" {
		t.Fatalf("slowdown: %s %s %v", status, next, s.archiveQueueState(ctx))
	}
	// Minimum interval and the daily cap.
	now = now.Add(time.Hour)
	s.ArchivePacing = ArchivePacing{MinInterval: 30 * time.Second, DailyFileCap: 1000}
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 2 {
		t.Fatalf("upload after the backoff: %d", fake.uploadCount())
	}
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 2 || s.archiveQueueState(ctx)["reason"] != "min_interval" {
		t.Fatalf("min interval: %d %v", fake.uploadCount(), s.archiveQueueState(ctx))
	}
	now = now.Add(time.Minute)
	s.ArchivePacing.DailyFileCap = 1
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 2 || s.archiveQueueState(ctx)["reason"] != "daily_cap" {
		t.Fatalf("daily cap: %d %v", fake.uploadCount(), s.archiveQueueState(ctx))
	}
	// Rejected keys pause the queue until the keys change.
	s.ArchivePacing = ArchivePacing{}
	s.ArchiveKeyFingerprint = "one"
	fake.uploadErr = internetarchive.ErrAuth
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if paused, _ := s.archivePaused(ctx); !paused {
		t.Fatal("not paused after 401/403")
	}
	before := fake.uploadCount()
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != before {
		t.Fatal("uploaded while paused")
	}
	s.ArchiveKeyFingerprint = "two"
	if paused, _ := s.archivePaused(ctx); paused {
		t.Fatal("still paused after the keys changed")
	}
	// A spam rejection fails the file for good.
	fake.uploadErr = internetarchive.ErrSpam
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fileStates(t, s), "notes:failed") {
		t.Fatalf("spam: %s", fileStates(t, s))
	}
}

func TestClipInsideVerifiedDayIsNeverQueued(t *testing.T) {
	s, _, _ := uploadingFixture(t, "")
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	clip := filepath.Join(s.Exports, "go-clip1.mp3")
	if err := os.WriteFile(clip, []byte("clip"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO export_jobs(id,station_id,title,start_time,end_time,format,output_path,status,created_at)
		VALUES('go-clip1',1,'c',?,?,'mp3',?,'completed','x')`, day.Add(time.Second).Format(time.RFC3339Nano),
		day.Add(5*time.Second).Format(time.RFC3339Nano), clip); err != nil {
		t.Fatal(err)
	}
	code, body := adminPost(t, s, "/api/exports/go-clip1/publish",
		`{"item_id":"clip-item","title":"Clip","description":"","rights_confirmed":true}`)
	if code != http.StatusConflict || !strings.Contains(body, "testradio-20260301") || !strings.Contains(body, "00:00:01") {
		t.Fatalf("publish %d %s", code, body)
	}
	var jobs int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_archive_jobs`).Scan(&jobs)
	if jobs != 0 {
		t.Fatal("clip queued")
	}
}

// While check_limit stays over the limit nothing is sent, also after the
// hour's cap: the file is deferred to a later attempt instead.
func TestArchiveOverLimitNeverSends(t *testing.T) {
	s, fake, _ := renderedDay(t, "")
	ctx := context.Background()
	now := s.clock()
	s.Now = func() time.Time { return now }
	fake.over = true
	for i := 0; i < 12; i++ {
		if err := s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
		now = now.Add(16 * time.Minute)
	}
	if fake.uploadCount() != 0 {
		t.Fatalf("sent %d files while over the limit", fake.uploadCount())
	}
	var deferred int
	_ = s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_files WHERE status='pending' AND error=?`, archiveDeferredMessage).Scan(&deferred)
	if deferred == 0 || s.archiveQueueState(ctx)["reason"] != "over_limit" {
		t.Fatalf("deferred %d, state %v", deferred, s.archiveQueueState(ctx))
	}
	fake.over = false
	now = now.Add(time.Hour)
	uploadAll(t, s)
	if fake.uploadCount() == 0 {
		t.Fatal("not sent once below the limit")
	}
}

// A 403 for one item (for example another account's) fails only that file;
// the queue is not paused and goes on with the next one.
func TestArchiveForbiddenItemDoesNotPauseTheQueue(t *testing.T) {
	s, fake, _ := renderedDay(t, "")
	ctx := context.Background()
	fake.uploadErr = internetarchive.ErrForbidden
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if paused, _ := s.archivePaused(ctx); paused {
		t.Fatal("paused by a 403 for one item")
	}
	if !strings.Contains(fileStates(t, s), "audio:failed") {
		t.Fatalf("states %s", fileStates(t, s))
	}
	fake.uploadErr = nil
	before := fake.uploadCount()
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != before+1 {
		t.Fatalf("the next file was not sent: %d", fake.uploadCount())
	}
}

func TestUploadDeadlineGrowsWithTheFile(t *testing.T) {
	if got := uploadDeadline(0, 0); got != 6*time.Hour {
		t.Fatalf("empty: %v", got)
	}
	// 100 MB at 200 kbit/s needs about 67 minutes: the floor applies.
	if got := uploadDeadline(100_000_000, 0); got != 6*time.Hour {
		t.Fatalf("small file: %v", got)
	}
	// 2 GB at 200 kbit/s needs 80,000 s (about 22 hours).
	if got := uploadDeadline(2_000_000_000, 200); got != 80000*time.Second {
		t.Fatalf("2 GB at 200 kbit/s: %v", got)
	}
	// A slower minimum rate lengthens it; a fast one never goes below 6 hours.
	if got := uploadDeadline(2_000_000_000, 100); got != 160000*time.Second {
		t.Fatalf("2 GB at 100 kbit/s: %v", got)
	}
	if got := uploadDeadline(2_000_000_000, 100_000); got != 6*time.Hour {
		t.Fatalf("fast link: %v", got)
	}
}
