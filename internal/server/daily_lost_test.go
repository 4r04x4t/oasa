package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func removeRecordings(t *testing.T, s *Server, where string) {
	t.Helper()
	rows, err := s.DB.Query(`SELECT filepath FROM segments WHERE ` + where)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func retryTestDay(t *testing.T, s *Server) {
	t.Helper()
	if code, body := adminPost(t, s, "/api/daily-archive/days/1/2026-03-01/retry", `{}`); code != http.StatusAccepted {
		t.Fatalf("retry: %d %s (files %s)", code, body, fileStates(t, s))
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Recordings made before a disk was lost are gone, but the restored database
// still lists them. An administrator's Retry archives the rest of the day,
// with the lost part as a gap; nothing incomplete is archived before that.
func TestDayWithLostRecordingsArchivesTheRestOnRetry(t *testing.T) {
	ctx := context.Background()
	s, _ := dailyFixture(t)
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,updated_at)
		VALUES(1,1,0,'','original','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	removeRecordings(t, s, `id=(SELECT min(id) FROM segments)`)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "failed" || message != msgRecordingsMissing {
		t.Fatalf("before Retry the day is %s (%s)", status, message)
	}
	retryTestDay(t, s)
	status, message := dayStatus(t, s, "2026-03-01")
	var recorded float64
	if err := s.DB.QueryRow(`SELECT recorded_seconds FROM go_daily_archive_days`).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if status != "local" || recorded != 8 {
		t.Errorf("the day is %s (%s, %.0f s); 4 of its 5 segments (8 s) are still here", status, message, recorded)
	}
	notes, err := os.ReadFile(filepath.Join(s.Exports, "daily", "test", "test-20260301-notes.txt"))
	if err != nil || !strings.Contains(string(notes), "00:00:00") {
		t.Errorf("notes: %s (%v)", notes, err)
	}
	month := s.Now().AddDate(0, 0, 30)
	s.Now = func() time.Time { return month }
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if from, protect, err := dailyProtectFrom(ctx, s.DB, 1); err != nil || protect && from.Format(dayLayout) == "2026-03-01" {
		t.Errorf("a month later retention may still delete nothing from %v on (%v)", from, err)
	}
}

// When every recording of a day is missing, their volume is probably not
// mounted: the day keeps failing until the recordings are back.
func TestDayWithoutAnyRecordingFileIsNotArchivedAsEmpty(t *testing.T) {
	s, _ := dailyFixture(t)
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,updated_at)
		VALUES(1,1,0,'','original','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(s.Recordings, s.Recordings+"-unmounted"); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		retryTestDay(t, s)
		if status, message := dayStatus(t, s, "2026-03-01"); status != "failed" || message == msgRecordingsMissing {
			t.Fatalf("the day is %s (%s)", status, message)
		}
	}
	if err := os.Rename(s.Recordings+"-unmounted", s.Recordings); err != nil {
		t.Fatal(err)
	}
	retryTestDay(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "local" {
		t.Fatalf("with the volume mounted again the day is %s (%s)", status, message)
	}
}

// The hours of an hourly rule follow the same rule: the part of the hour that
// is lost becomes a gap on Retry, and an hour that is lost entirely is empty.
func TestHourWithLostRecordingsIsUploadedOnRetry(t *testing.T) {
	for _, c := range []struct {
		name, lost, h00 string
	}{{"part of the hour", `id=1`, "verified"}, {"the whole hour", `start_time<'2026-03-01T01'`, "empty"}} {
		t.Run(c.name, func(t *testing.T) {
			s, fake, day := hourlyFixture(t)
			removeRecordings(t, s, c.lost)
			s.Now = func() time.Time { return day.Add(26*time.Hour + time.Minute) }
			if err := s.dailyPass(context.Background()); err != nil {
				t.Fatal(err)
			}
			hour := func(name string) (status, message string) {
				t.Helper()
				if err := s.DB.QueryRow(`SELECT status,error FROM go_daily_archive_parts WHERE part=?`, name).Scan(&status, &message); err != nil {
					t.Fatal(err)
				}
				return status, message
			}
			if status, message := hour("h00"); status != "failed" || message != msgRecordingsMissing {
				t.Fatalf("before Retry the hour is %s (%s)", status, message)
			}
			for i := 0; i < 3; i++ {
				if status, _ := dayStatus(t, s, "2026-03-01"); status == "verified" {
					break
				}
				if status, _ := hour("h00"); status == "failed" {
					retryTestDay(t, s)
				}
				uploadAll(t, s)
				if err := s.dailyPass(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			uploadAll(t, s)
			if status, message := hour("h00"); status != c.h00 {
				t.Errorf("after Retry the hour is %s (%s)", status, message)
			}
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
				t.Errorf("after Retry the day is %s (%s), uploads %v", status, message, fake.uploads)
			}
		})
	}
}

// lostTextsDay is a day whose audio is on Archive.org, but whose notes and
// metadata files were lost with the disk before their upload. It also returns
// the content of these files.
func lostTextsDay(t *testing.T) (*Server, map[string]string) {
	t.Helper()
	ctx := context.Background()
	s, _ := dailyFixture(t)
	s.ArchiveIndexes = true
	fake := newUpdatingArchive()
	s.Archive = fake
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	// Only the audio is uploaded before the disk is lost.
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET next_attempt_at='9999' WHERE kind!='audio'`); err != nil {
		t.Fatal(err)
	}
	if err := s.processArchiveUpload(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.uploadCount() != 1 || fake.uploads[0] != "testradio-20260301/testradio-20260301.mp3" {
		t.Fatalf("uploads %v", fake.uploads)
	}
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET next_attempt_at=''`); err != nil {
		t.Fatal(err)
	}
	content := map[string]string{}
	for _, name := range []string{"testradio-20260301-notes.txt", "testradio-20260301-tracks.json", "testradio-20260301.cue"} {
		data, err := os.ReadFile(filepath.Join(s.Exports, "daily", "test", name))
		if err != nil {
			t.Fatal(err)
		}
		content[name] = string(data)
	}
	if err := os.RemoveAll(filepath.Join(s.Exports, "daily")); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "failed" {
		t.Fatalf("day %s (%s), files %s", status, message, fileStates(t, s))
	}
	return s, content
}

// Retry makes the lost text files of a day again from the database.
func TestRetryRebuildsLostTextsOfUploadedDay(t *testing.T) {
	s, content := lostTextsDay(t)
	retryTestDay(t, s)
	for name, want := range content {
		if data, err := os.ReadFile(filepath.Join(s.Exports, "daily", "test", name)); err != nil || string(data) != want {
			t.Errorf("%s was not rebuilt: %v\n%s\nwant:\n%s", name, err, data, want)
		}
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Errorf("after Retry the day is %s (%s), files %s", status, message, fileStates(t, s))
	}
}

// Recordings that are missing on this server are not offered as later
// additions of a day that was archived without them.
func TestLostRecordingsAreNoLateAudio(t *testing.T) {
	ctx := context.Background()
	s, _, day := uploadingFixture(t, "late_audio=1")
	path := filepath.Join(s.Recordings, "test", "run-1", "gone.mp3")
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_days SET late_until=?;
		INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
		VALUES(1,'gone.mp3',?,?,?,12,1,'mp3','completed','x')`, copyStamp(s.clock().Add(10*24*time.Hour)), path,
		day.Add(20*time.Second).Format(time.RFC3339Nano), day.Add(32*time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := s.scanDailyUpdates(ctx, false); err != nil {
		t.Fatal(err)
	}
	var late int
	if err := s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_parts WHERE part LIKE 'late%'`).Scan(&late); err != nil || late != 0 {
		t.Fatalf("%d later additions from a missing recording (%v)", late, err)
	}
}
