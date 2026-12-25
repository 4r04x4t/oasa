package server

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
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

// withdrawArchiveUploads saves the station's rule without Archive.org
// uploading, as the web form does, and checks that the rights confirmation
// is gone.
func withdrawArchiveUploads(t *testing.T, s *Server) {
	t.Helper()
	code, body := adminPost(t, s, "/api/daily-archive/rules", `{"station_id":1,"enabled":true,"upload":false,"item_prefix":"testradio",`+
		`"format":"original","first_day":"2026-03-01","destinations":[]}`)
	var upload int
	var rights string
	if err := s.DB.QueryRow(`SELECT upload,rights_confirmed_at FROM go_daily_archive_rules WHERE station_id=1`).Scan(&upload, &rights); err != nil {
		t.Fatal(err)
	}
	if code != http.StatusOK || upload != 0 || rights != "" {
		t.Fatalf("turning uploads off: %d %s upload=%d rights=%q", code, body, upload, rights)
	}
}

func TestQueuedDayIsNotPublishedAfterUploadsAreTurnedOff(t *testing.T) {
	ctx := context.Background()
	s, fake, _ := renderedDay(t, "")
	if got := fileStates(t, s); got != "audio:pending,notes:pending" {
		t.Fatalf("fixture: %s", got)
	}
	withdrawArchiveUploads(t, s)
	// The queue refuses the files even before the daily archive worker has
	// settled them.
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.dailyPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if fake.uploadCount() != 0 {
		t.Fatalf("published after uploads were turned off and the rights confirmation was cleared: %v", fake.uploads)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || fileStates(t, s) != "audio:skipped,notes:skipped" {
		t.Fatalf("the day is not finished locally: %s %q %s", status, message, fileStates(t, s))
	}
}

// Turning uploads off while the next file is being prepared stops it too.
func TestUploadsTurnedOffDuringTheChecksStopTheFile(t *testing.T) {
	s, fake, _ := renderedDay(t, "")
	s.Archive = &limitHookArchive{updatingArchive: fake, hook: func() { withdrawArchiveUploads(t, s) }}
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.limitCalls != 1 || fake.uploadCount() != 0 {
		t.Fatalf("%d checks, published after uploads were turned off: %v", fake.limitCalls, fake.uploads)
	}
}

// limitHookArchive runs hook during check_limit, just before an upload.
type limitHookArchive struct {
	*updatingArchive
	hook func()
}

func (a *limitHookArchive) CheckLimit(ctx context.Context, item string) (bool, error) {
	a.hook()
	return a.updatingArchive.CheckLimit(ctx, item)
}

func TestRetryDoesNotPublishAfterUploadsAreTurnedOff(t *testing.T) {
	ctx := context.Background()
	s, fake, _ := renderedDay(t, "")
	// The audio failed, the notes are already on Archive.org.
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET status='failed',error='x' WHERE kind='audio';
		UPDATE go_daily_archive_files SET status='verified' WHERE kind='notes';
		UPDATE go_daily_archive_days SET status='failed',error='x'`); err != nil {
		t.Fatal(err)
	}
	withdrawArchiveUploads(t, s)
	var id string
	if err := s.DB.QueryRow(`SELECT id FROM go_daily_archive_files WHERE kind='audio'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	code, body := adminPost(t, s, "/api/uploads/jobs/"+id+"/retry", `{}`)
	if code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", code, body)
	}
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 0 {
		t.Fatalf("a retry published without a rights confirmation: %v", fake.uploads)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || fileStates(t, s) != "audio:skipped,notes:verified" {
		t.Fatalf("the retried day is not finished: %s %q %s", status, message, fileStates(t, s))
	}
}

// Files that were queued for Archive.org only have no other copy: a rule
// that deletes day files after verification must not delete them.
func TestDayWithdrawnFromArchiveOrgIsNotDeletedLocally(t *testing.T) {
	ctx := context.Background()
	s, fake, _ := renderedDay(t, "delete_after_verify=1")
	rule := dailyRule{StationID: 1, Enabled: true, ItemPrefix: "testradio", Format: "original", FirstDay: "2026-03-01",
		DeleteAfterVerify: true, Destinations: []string{"s3"}, UploadIndexes: true}
	if _, err := saveRule(ctx, s.DB, rule, s.clock()); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Exports, "daily", "test", "testradio-20260301.mp3")); err != nil {
		t.Fatalf("the only copy of the day was deleted: %v", err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || message != "Not deleted: not every file was uploaded to Archive.org" {
		t.Fatalf("day %s %q", status, message)
	}
	// A new confirmation covers later days, not the withdrawn files.
	rule.Upload, rule.RightsConfirmedAt, rule.Destinations = true, "2026-03-05T00:00:00Z", nil
	if _, err := saveRule(ctx, s.DB, rule, s.clock()); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 0 {
		t.Fatalf("withdrawn files were published later: %v", fake.uploads)
	}
}

// A day that was withdrawn before anything of it was sent stays private when
// uploading is turned on again: later titles, transcripts and recordings do
// not create a public item without its audio.
func TestWithdrawnDayIsNotPublishedByLaterAdditions(t *testing.T) {
	for _, titlesOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("titlesOnly=%v", titlesOnly), func(t *testing.T) {
			ctx := context.Background()
			s, day := dailyFixture(t)
			fake := newUpdatingArchive()
			s.Archive, s.ArchiveIndexes = fake, true
			s.ArchiveUpdates = ArchiveUpdatePolicy{Days: 14, MetadataPerDay: 50}
			s3, _ := fakeDestinations(t, s, "download")
			if titlesOnly {
				if _, err := s.DB.Exec(`DELETE FROM segments; INSERT INTO go_station_options(station_id,capture,updated_at) VALUES(1,'metadata','x')`); err != nil {
					t.Fatal(err)
				}
			}
			rule := dailyRule{StationID: 1, Enabled: true, Upload: true, ItemPrefix: "testradio", Format: "original", FirstDay: "2026-03-01",
				RightsConfirmedAt: "2026-02-01T00:00:00Z", Destinations: []string{"s3"}, UpdateMetadata: true, UploadIndexes: true,
				LateTranscripts: true, LateAudio: true}
			save := func() {
				t.Helper()
				if _, err := saveRule(ctx, s.DB, rule, s.clock()); err != nil {
					t.Fatal(err)
				}
				if err := s.dailyPass(ctx); err != nil {
					t.Fatal(err)
				}
			}
			save()
			withdrawn := rule
			rule.Upload, rule.RightsConfirmedAt = false, ""
			save()
			rule = withdrawn
			save()
			if open := count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE status!='skipped'`); open != 0 {
				t.Fatalf("fixture: %s", fileStates(t, s))
			}
			runCopies(t, s, 10)
			copies := len(s3.Objects())
			// Everything that adds to a day: a new station name, a transcript
			// with a summary and a recording for the gap at its end.
			if _, err := s.DB.Exec(`UPDATE stations SET name='Renamed Radio'`); err != nil {
				t.Fatal(err)
			}
			if !titlesOnly {
				llmDayFixture(t, s, day)
				path := filepath.Join(s.Recordings, "test", "run-1", "late.mp3")
				if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=330:sample_rate=44100:duration=12",
					"-c:a", "libmp3lame", "-b:a", "64k", path).CombinedOutput(); err != nil {
					t.Fatalf("fixture: %v %s", err, out)
				}
				if err := archive.IndexFileAt(ctx, s.DB, s.Recordings, 1, path, day.Add(20*time.Second), 12*time.Second); err != nil {
					t.Fatal(err)
				}
			}
			describeFor(t, s, 2*time.Hour, true)
			if fake.uploadCount() != 0 || len(fake.items) != 0 {
				t.Fatalf("published without the withdrawn audio: %v", fake.uploads)
			}
			// The additions are kept here and with the private copies.
			if added := count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE status='local'`); added == 0 {
				t.Errorf("no addition was stored: %s", fileStates(t, s))
			}
			if late := count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE part='late01' AND kind='audio'`); !titlesOnly && late != 1 {
				t.Errorf("%d later recordings", late)
			}
			runCopies(t, s, 20)
			describeFor(t, s, 10*time.Minute, true)
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || len(s3.Objects()) <= copies {
				t.Errorf("day %s %q with %d private copies, %d before the additions", status, message, len(s3.Objects()), copies)
			}
			if fake.uploadCount() != 0 {
				t.Errorf("published later: %v", fake.uploads)
			}
			// Retry does not take them for files that only waited for the keys.
			if listed := listedDays(t, s)[0]; listed["unpublished"] == true {
				t.Errorf("Retry would publish the additions: %s", fileStates(t, s))
			}
		})
	}
}

// A withdrawn later revision does not replace the public one: OASA must
// still know which file is on Archive.org, for example to delete it there.
func TestWithdrawnRevisionKeepsThePublicFile(t *testing.T) {
	s, fake, _ := uploadingFixture(t, "")
	before := fake.uploadCount()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,status,created_at,updated_at,revision)
		SELECT 'later',station_id,day,kind,item_id,filename,path,sha256,size_bytes,'pending',created_at,updated_at,2 FROM go_daily_archive_files WHERE kind='notes';
		UPDATE go_daily_archive_days SET status='updating'`); err != nil {
		t.Fatal(err)
	}
	withdrawArchiveUploads(t, s)
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.processArchiveUpload(context.Background()); err != nil {
		t.Fatal(err)
	}
	var states string
	if err := s.DB.QueryRow(`SELECT group_concat(revision||':'||status,',') FROM (SELECT * FROM go_daily_archive_files WHERE kind='notes' ORDER BY revision)`).
		Scan(&states); err != nil {
		t.Fatal(err)
	}
	if status, _ := dayStatus(t, s, "2026-03-01"); states != "1:verified,2:skipped" || status != "verified" || fake.uploadCount() != before {
		t.Fatalf("notes %s, day %s, %d uploads after the withdrawal", states, status, fake.uploadCount()-before)
	}
}

// slowLimitArchive holds the first check_limit until resume is closed.
type slowLimitArchive struct {
	*updatingArchive
	once            sync.Once
	started, resume chan struct{}
}

func (a *slowLimitArchive) CheckLimit(ctx context.Context, item string) (bool, error) {
	a.once.Do(func() {
		close(a.started)
		<-a.resume
	})
	return a.updatingArchive.CheckLimit(ctx, item)
}

// A day file whose Archive.org upload is being prepared (check_limit, item
// metadata, duplicate search) while the station gets a new identifier is
// uploaded from its new folder. Nothing was sent, so it must not wait 24
// hours for a verification that can only fail.
func TestArchiveUploadPreparedDuringStationRenameIsSent(t *testing.T) {
	s, fake, _ := renderedDay(t, "")
	withAdmin(t, s)
	ctx := context.Background()
	slow := &slowLimitArchive{updatingArchive: fake, started: make(chan struct{}), resume: make(chan struct{})}
	s.Archive = slow
	done := make(chan error, 1)
	go func() { done <- s.processArchiveUpload(ctx) }()
	select {
	case <-slow.started:
	case <-time.After(time.Minute):
		t.Fatal("no upload was prepared")
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"renamed"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	if err := s.managementPass(ctx); err != nil {
		t.Fatal(err)
	}
	close(slow.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	drainOps(t, s)
	if status, phase, message := opState(t, s, out["op_id"].(string)); status != "completed" {
		t.Fatalf("rename: %s/%s %q", status, phase, message)
	}
	uploadAll(t, s)
	var status, message, path string
	if err := s.DB.QueryRow(`SELECT status,error,path FROM go_daily_archive_files WHERE kind='audio'`).Scan(&status, &message, &path); err != nil {
		t.Fatal(err)
	}
	if status != "verified" {
		t.Errorf("the audio file is %s (%q); it exists at its new path: %v", status, message, exists(path))
	}
	if day, message := dayStatus(t, s, "2026-03-01"); day != "verified" {
		t.Errorf("the day is %s %q", day, message)
	}
}

// readHook is a context that calls hook when the first file is fingerprinted.
type readHook struct {
	context.Context
	once sync.Once
	hook func()
}

func (c *readHook) Err() error {
	if pc, _, _, ok := runtime.Caller(1); ok && strings.Contains(runtime.FuncForPC(pc).Name(), "contextReader") {
		c.once.Do(c.hook)
	}
	return c.Context.Err()
}

// A day file that moves to the folder of the new identifier while it is read
// for an upload is prepared again, for Archive.org and for a private copy.
func TestUploadReadDuringStationRenameIsPreparedAgain(t *testing.T) {
	for _, queue := range []string{"archive", "copy"} {
		t.Run(queue, func(t *testing.T) {
			ctx := context.Background()
			s, _ := dailyFixture(t)
			withAdmin(t, s)
			s.Archive = newUpdatingArchive()
			fakeDestinations(t, s, "download")
			columns, table, pass := "upload,item_prefix,rights_confirmed_at) VALUES(1,1,'original','2026-03-01','x',1,'testradio','x')",
				"go_daily_archive_files", s.processArchiveUpload
			if queue == "copy" {
				columns, table, pass = "upload,destinations) VALUES(1,1,'original','2026-03-01','x',0,'s3')", "go_destination_uploads", s.destinationPass
			}
			if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,format,first_day,updated_at,` + columns); err != nil {
				t.Fatal(err)
			}
			if err := s.dailyPass(ctx); err != nil {
				t.Fatal(err)
			}
			renamed := false
			reading := &readHook{Context: ctx, hook: func() {
				code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"renamed"}`)
				if code != http.StatusAccepted {
					t.Errorf("rename: %d %v", code, out)
					return
				}
				drainOps(t, s)
				status, phase, message := opState(t, s, out["op_id"].(string))
				if renamed = status == "completed"; !renamed {
					t.Errorf("rename: %s/%s %q", status, phase, message)
				}
			}}
			if err := pass(reading); err != nil {
				t.Fatal(err)
			}
			if !renamed {
				t.Fatal("the station was not renamed while the file was read")
			}
			var failed int
			var message string
			if err := s.DB.QueryRow(`SELECT count(*),COALESCE(max(error),'') FROM `+table+` WHERE status='failed'`).Scan(&failed, &message); err != nil {
				t.Fatal(err)
			}
			if failed != 0 {
				t.Errorf("%d failed uploads: %q", failed, message)
			}
			// The file waits a moment before it is prepared again.
			later := s.clock().Add(10 * time.Minute)
			s.Now = func() time.Time { return later }
			if queue == "copy" {
				runCopies(t, s, 10)
				if err := s.dailyPass(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				uploadAll(t, s)
			}
			if day, message := dayStatus(t, s, "2026-03-01"); day != "verified" {
				t.Errorf("the day is %s %q", day, message)
			}
		})
	}
}
