package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/internetarchive"
)

// managedArchive adds the ArchiveManager methods to the upload fake.
type managedArchive struct {
	*updatingArchive
	mu        sync.Mutex
	deleted   []string
	listed    bool
	deleteErr error
}

func (a *managedArchive) DeleteFile(_ context.Context, item, name string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.deleteErr != nil {
		return a.deleteErr
	}
	a.deleted = append(a.deleted, item+"/"+name)
	return nil
}

func (a *managedArchive) FileListed(context.Context, string, string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.listed, nil
}

// withAdmin gives a daily fixture an admin with adminPassword.
func withAdmin(t *testing.T, s *Server) {
	t.Helper()
	if err := Bootstrap(context.Background(), s.DB, "abcdefghijklmnop", adminPassword); err != nil {
		t.Fatal(err)
	}
	var admin User
	if err := s.DB.QueryRow(`SELECT id,identifier,role FROM users`).Scan(&admin.ID, &admin.Identifier, &admin.Role); err != nil {
		t.Fatal(err)
	}
	s.sessions["admin"] = session{user: admin, expires: time.Now().Add(time.Hour)}
}

func TestDayDeleteOfALocalDayAndRetry(t *testing.T) {
	s, _ := dailyFixture(t)
	withAdmin(t, s)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'original','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	audio := filepath.Join(s.Exports, "daily", "test", "test-20260301.mp3")
	if !exists(audio) {
		matches, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "test", "*"))
		t.Fatalf("rendered files: %v", matches)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete", `{"password":"`+adminPassword+`","local":true}`)
	if code != http.StatusOK || out["status"] != "deleted" {
		t.Fatalf("delete: %d %v", code, out)
	}
	if exists(audio) || count(t, s, `SELECT count(*) FROM go_daily_archive_files`) != 0 {
		t.Fatal("files not removed")
	}
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "deleted" {
		t.Fatalf("day: %s", status)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/retry", `{}`); code != http.StatusAccepted {
		t.Fatalf("retry: %d", code)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(audio) {
		t.Fatal("retry did not render the day again")
	}
}

func TestDayRenameKeepsOverrideAndQueuesRefresh(t *testing.T) {
	s, fake, sum := renderedDay(t, "")
	withAdmin(t, s)
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET status='verified',md5=?`, sum); err != nil {
		t.Fatal(err)
	}
	s.DB.Exec(`UPDATE go_daily_archive_days SET status='verified',item_id='testradio-20260301'`)
	_ = fake
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/rename", `{"title":"Special day"}`)
	if code != http.StatusOK || out["archive_org_update"] != true {
		t.Fatalf("rename: %d %v", code, out)
	}
	if count(t, s, `SELECT count(*) FROM go_daily_archive_metadata WHERE forced=1`) != 1 ||
		count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE title='Special day'`) == 0 {
		t.Fatal("refresh not queued or titles not updated")
	}
	m, _, err := s.desiredDayMetadata(context.Background(), 1, "2026-03-01")
	if err != nil || m.Title != "Special day" {
		t.Fatalf("desired title: %q %v", m.Title, err)
	}
}

func TestDayDeleteOnArchiveOrg(t *testing.T) {
	s, fake, sum := renderedDay(t, "")
	withAdmin(t, s)
	manager := &managedArchive{updatingArchive: fake, listed: true}
	s.Archive = manager
	s.DB.Exec(`UPDATE go_daily_archive_files SET status='verified',md5=?`, sum)
	s.DB.Exec(`UPDATE go_daily_archive_days SET status='verified',item_id='testradio-20260301'`)
	body := `{"password":"` + adminPassword + `","local":false,"remote":true,"confirm_remote":true}`
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete", body); code != http.StatusForbidden {
		t.Fatalf("setting off: %d", code)
	}
	s.ArchiveRemoteDelete = true
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete",
		strings.Replace(body, `"confirm_remote":true`, `"confirm_remote":false`, 1)); code != http.StatusBadRequest {
		t.Fatalf("no confirmation: %d", code)
	}
	// A remote failure fails the job; Retry finishes it.
	manager.deleteErr = errors.New("refused")
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete", body)
	if code != http.StatusAccepted {
		t.Fatalf("delete: %d %v", code, out)
	}
	op := out["op_id"].(string)
	drainOps(t, s)
	if status, _, _ := opState(t, s, op); status != "failed" {
		t.Fatalf("op after refusal: %s", status)
	}
	manager.deleteErr = nil
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/"+op+"/retry", `{}`); code != http.StatusOK {
		t.Fatal("retry")
	}
	s.DB.Exec(`UPDATE go_manage_ops SET not_before=''`)
	if err := s.managementPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	files := count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE md5!='' AND item_id!=''`)
	if len(manager.deleted) == 0 || count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE status='remote_deleting'`) == 0 {
		t.Fatalf("deleted %v of %d files", manager.deleted, files)
	}
	if status, phase, _ := opState(t, s, op); status != "pending" || phase != "remote" {
		t.Fatalf("waiting for the listing: %s %s", status, phase)
	}
	manager.listed = false
	drainOps(t, s)
	if status, _, message := opState(t, s, op); status != "completed" {
		t.Fatalf("op: %s %s", status, message)
	}
	if count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE status='remote_deleted'`) == 0 ||
		count(t, s, `SELECT count(*) FROM go_daily_archive_metadata WHERE status NOT IN ('held')`) != 0 {
		t.Fatal("files not marked deleted or updates not held")
	}
	if !exists(filepath.Join(s.Exports, "daily", "test", "testradio-20260301.mp3")) {
		t.Fatal("a remote-only delete removed the local file")
	}
	_ = os.Remove
}

// TestDayDeleteOnArchiveOrgIsPaced checks that remote deletes go through
// the upload queue's pacing: check_limit before each DELETE, nothing sent
// while over the limit, one DELETE per pass, the item spacing between them,
// and each counted as a write the upload queue waits for.
func TestDayDeleteOnArchiveOrgIsPaced(t *testing.T) {
	s, fake, sum := renderedDay(t, "")
	withAdmin(t, s)
	manager := &managedArchive{updatingArchive: fake, listed: true}
	s.Archive = manager
	s.ArchiveRemoteDelete = true
	s.ArchivePacing = ArchivePacing{MinInterval: 30 * time.Second, ItemSpacing: 2 * time.Minute, DailyFileCap: 1000}
	now := time.Date(2026, 3, 3, 12, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	s.DB.Exec(`UPDATE go_daily_archive_files SET status='verified',md5=?`, sum)
	s.DB.Exec(`UPDATE go_daily_archive_days SET status='verified',item_id='testradio-20260301'`)
	files := count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE md5!='' AND item_id!=''`)
	if files < 2 {
		t.Fatalf("the fixture has %d Archive.org files", files)
	}
	ctx := context.Background()
	pass := func() {
		t.Helper()
		s.DB.Exec(`UPDATE go_manage_ops SET not_before=''`)
		if err := s.managementPass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	deleted := func() int {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		return len(manager.deleted)
	}
	fake.mu.Lock()
	fake.over = true
	fake.mu.Unlock()
	body := `{"password":"` + adminPassword + `","local":false,"remote":true,"confirm_remote":true}`
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete", body)
	if code != http.StatusAccepted {
		t.Fatalf("delete: %d %v", code, out)
	}
	op := out["op_id"].(string)
	pass()
	fake.mu.Lock()
	limitCalls := fake.limitCalls
	fake.over = false
	fake.mu.Unlock()
	if limitCalls == 0 || deleted() != 0 {
		t.Fatalf("over the limit: %d check_limit calls, %d deletes", limitCalls, deleted())
	}
	if status, phase, _ := opState(t, s, op); status != "pending" || phase != "local" {
		t.Fatalf("op while over the limit: %s %s", status, phase)
	}
	if state := s.archiveQueueState(ctx); state["reason"] != "over_limit" {
		t.Fatalf("queue state: %v", state["reason"])
	}
	// Still inside the over-limit backoff: nothing is sent, not even a check.
	now = now.Add(5 * time.Second)
	pass()
	if deleted() != 0 {
		t.Fatal("a DELETE was sent during the over-limit backoff")
	}
	now = now.Add(20 * time.Minute)
	pass()
	if deleted() != 1 || count(t, s, `SELECT count(*) FROM go_archive_puts`) != 1 ||
		count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE status='remote_deleting'`) != 1 {
		t.Fatalf("after the backoff: %d deletes, %d writes", deleted(), count(t, s, `SELECT count(*) FROM go_archive_puts`))
	}
	// The same instant: the item spacing holds the second file, and the
	// upload queue waits for the delete as for any write.
	pass()
	if deleted() != 1 {
		t.Fatalf("item spacing ignored: %d deletes", deleted())
	}
	if status, phase, _ := opState(t, s, op); status != "pending" || phase != "local" {
		t.Fatalf("op between files: %s %s", status, phase)
	}
	if until, reason, err := s.archiveWriteWait(ctx, "", now); err != nil || reason != "min_interval" || !until.Equal(now.Add(30*time.Second)) {
		t.Fatalf("upload gate after a delete: %v %s %v", until, reason, err)
	}
	if until, reason, err := s.archiveWriteWait(ctx, "testradio-20260301", now.Add(time.Minute)); err != nil || reason != "item_spacing" ||
		!until.Equal(now.Add(2*time.Minute)) {
		t.Fatalf("item gate after a delete: %v %s %v", until, reason, err)
	}
	for i := 0; i < 2*files && deleted() < files; i++ {
		now = now.Add(2 * time.Minute)
		pass()
	}
	if deleted() != files {
		t.Fatalf("deleted %d of %d files", deleted(), files)
	}
	if status, phase, _ := opState(t, s, op); status != "pending" || phase != "remote" {
		t.Fatalf("waiting for the listing: %s %s", status, phase)
	}
	manager.mu.Lock()
	manager.listed = false
	manager.mu.Unlock()
	drainOps(t, s)
	if status, _, message := opState(t, s, op); status != "completed" {
		t.Fatalf("op: %s %s", status, message)
	}
	if count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE status='remote_deleted'`) != files {
		t.Fatal("files not marked deleted")
	}
}

// takedownArchive is updatingArchive with working file deletion. While
// listing is set, Archive.org still lists the deleted files.
type takedownArchive struct {
	*updatingArchive
	listing bool
}

func (a *takedownArchive) DeleteFile(_ context.Context, item, name string) error {
	a.updatingArchive.mu.Lock()
	defer a.updatingArchive.mu.Unlock()
	it := a.items[item]
	if it == nil {
		return nil
	}
	var keep []internetarchive.RemoteFile
	for _, f := range it.Files {
		if f.Name != name {
			keep = append(keep, f)
		}
	}
	it.Files = keep
	return nil
}

func (a *takedownArchive) FileListed(context.Context, string, string) (bool, error) {
	return a.listing, nil
}

func (a *takedownArchive) files(item string) []string {
	a.updatingArchive.mu.Lock()
	defer a.updatingArchive.mu.Unlock()
	var names []string
	if it := a.items[item]; it != nil {
		for _, f := range it.Files {
			names = append(names, f.Name)
		}
	}
	return names
}

// Deleting a day's files on Archive.org stops the automatic updates of the
// item: a transcript that is finished afterwards is not published there,
// neither while Archive.org still lists the files nor after the job is done
// when the day keeps files that were never uploaded.
func TestDayDeletedOnArchiveOrgIsNotPublishedAgain(t *testing.T) {
	const item = "testradio-20260301"
	for _, test := range []struct {
		name    string
		options string
		listing bool
		local   string
	}{
		{"while the files are still listed", "late_transcripts=1,update_metadata=1", true, "true"},
		{"after the job, with metadata files kept local", "late_transcripts=1,update_metadata=1,upload_indexes=0", false, "false"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, day := dailyFixture(t)
			withAdmin(t, s)
			ctx := context.Background()
			archive := &takedownArchive{updatingArchive: newUpdatingArchive(), listing: test.listing}
			s.Archive, s.ArchiveIndexes, s.ArchiveRemoteDelete = archive, true, true
			s.ArchiveUpdates = ArchiveUpdatePolicy{Days: 14, MetadataPerDay: 50}
			now := s.clock()
			s.Now = func() time.Time { return now }
			if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
				VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET ` + test.options); err != nil {
				t.Fatal(err)
			}
			// round runs the daily and the Archive.org worker for a while.
			round := func() {
				t.Helper()
				now = now.Add(11 * time.Minute)
				if err := s.dailyPass(ctx); err != nil {
					t.Fatal(err)
				}
				uploadAll(t, s)
				for i := 0; i < 3; i++ {
					now = now.Add(2 * time.Minute)
					if err := s.processArchiveMetadata(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			for i := 0; i < 3; i++ {
				round()
			}
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || len(archive.files(item)) < 2 {
				t.Fatalf("before the deletion: day %s %s, item %v", status, message, archive.files(item))
			}
			code, out := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete",
				`{"password":"`+adminPassword+`","local":`+test.local+`,"remote":true,"confirm_remote":true}`)
			if code != http.StatusAccepted {
				t.Fatalf("delete: %d %v", code, out)
			}
			op := out["op_id"].(string)
			for i := 0; i < 10; i++ {
				s.DB.Exec(`UPDATE go_manage_ops SET not_before=''`)
				if err := s.managementPass(ctx); err != nil {
					t.Fatal(err)
				}
			}
			status, phase, message := opState(t, s, op)
			if want := map[bool]string{true: "pending", false: "completed"}[test.listing]; status != want || len(archive.files(item)) != 0 {
				t.Fatalf("after the DELETEs: job %s/%s %q, item %v", status, phase, message, archive.files(item))
			}
			archive.updatingArchive.mu.Lock()
			writes := len(archive.writes)
			archive.updatingArchive.mu.Unlock()

			// Neither a refresh nor a corrected track history brings files back.
			if code, body := adminPost(t, s, "/api/daily-archive/days/1/2026-03-01/refresh", `{}`); code != http.StatusConflict {
				t.Errorf("refresh of the deleted day: %d %s", code, body)
			}
			if _, err := s.DB.Exec(`DELETE FROM metadata_logs WHERE id=(SELECT max(id) FROM metadata_logs)`); err != nil {
				t.Fatal(err)
			}
			s.refreshDerived(ctx, 1, []string{"2026-03-01"})
			// Now the day's transcript, summary and translation are ready.
			llmDayFixture(t, s, day)
			for i := 0; i < 6; i++ {
				round()
			}
			if files := archive.files(item); len(files) != 0 {
				t.Errorf("published on Archive.org again after the deletion: %v", files)
			}
			archive.updatingArchive.mu.Lock()
			defer archive.updatingArchive.mu.Unlock()
			if n := len(archive.writes) - writes; n != 0 {
				t.Errorf("the item description was written %d times after the deletion", n)
			}
		})
	}
}

// Retry archives a day again after its files were deleted on Archive.org, also
// when it had later revisions, or local files that were removed before.
func TestRetryArchivesADayDeletedOnArchiveOrgAgain(t *testing.T) {
	const item = "testradio-20260301"
	for _, test := range []struct {
		name, options, local string
		hourly               bool
	}{
		{"with a later revision", "late_transcripts=1", "true", false},
		{"with a later revision, day files removed", "late_transcripts=1,delete_after_verify=1", "true", false},
		{"with metadata files kept local", "upload_indexes=0", "true", false},
		{"hourly", "delete_after_verify=1", "true", true},
		{"hourly, day files and no recordings left", "delete_after_verify=0", "false", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, day := dailyFixture(t)
			fake := newUpdatingArchive()
			if test.hourly {
				s, fake, day = hourlyFixture(t)
			} else if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
				VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET ` + test.options); err != nil {
				t.Fatal(err)
			}
			s.ArchiveUpdates = ArchiveUpdatePolicy{Days: 14, MetadataPerDay: 50}
			withAdmin(t, s)
			ctx := context.Background()
			archive := &takedownArchive{updatingArchive: fake}
			s.Archive, s.ArchiveIndexes, s.ArchiveRemoteDelete = archive, true, true
			now := day.Add(27 * time.Hour)
			s.Now = func() time.Time { return now }
			settle := func() string {
				t.Helper()
				for i := 0; i < 3; i++ {
					now = now.Add(11 * time.Minute)
					if err := s.dailyPass(ctx); err != nil {
						t.Fatal(err)
					}
					uploadAll(t, s)
				}
				status, message := dayStatus(t, s, "2026-03-01")
				return strings.TrimSpace(status + " " + message)
			}
			before := settle()
			if !test.hourly {
				// The transcript makes later files and a revision of the notes.
				llmDayFixture(t, s, day)
				before = settle()
			}
			files := archive.files(item)
			sort.Strings(files)
			if before != "verified" || len(files) < 2 {
				t.Fatalf("before the deletion: %s, item %v", before, archive.files(item))
			}
			if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete",
				`{"password":"`+adminPassword+`","local":`+test.local+`,"remote":true,"confirm_remote":true}`); code != http.StatusAccepted {
				t.Fatalf("delete: %d %v", code, out)
			}
			for i := 0; i < 2*len(files); i++ {
				s.DB.Exec(`UPDATE go_manage_ops SET not_before=''`)
				if err := s.managementPass(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if status := settle(); status != "deleted" || len(archive.files(item)) != 0 {
				t.Fatalf("after the deletion: %s %s, item %v", status, fileStates(t, s), archive.files(item))
			}
			if test.local == "false" {
				if _, err := s.DB.Exec(`DELETE FROM segments`); err != nil {
					t.Fatal(err)
				}
			}
			if code, body := adminPost(t, s, "/api/daily-archive/days/1/2026-03-01/retry", `{}`); code != http.StatusAccepted {
				t.Fatalf("retry: %d %s", code, body)
			}
			status := settle()
			again := archive.files(item)
			sort.Strings(again)
			if status != "verified" || !slices.Equal(again, files) {
				t.Errorf("after the retry: %s %s, item %v, want %v", status, fileStates(t, s), again, files)
			}
		})
	}
}

// An hourly day whose local files were deleted before anything was uploaded
// is rendered again hour by hour.
func TestRetryRendersADeletedHourlyDayAgain(t *testing.T) {
	s, fake, day := hourlyFixture(t)
	s.Now = func() time.Time { return day.Add(27 * time.Hour) }
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-03-01','deleted','x','x')`); err != nil {
		t.Fatal(err)
	}
	if code, body := adminPost(t, s, "/api/daily-archive/days/1/2026-03-01/retry", `{}`); code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", code, body)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || fake.uploadCount() != 3 {
		t.Errorf("after the retry: %s (%s), uploads %v", status, message, fake.uploads)
	}
}

// Deleting only on Archive.org leaves a day that was never uploaded there,
// and its local files, as they are.
func TestRemoteDeleteOfALocalDayKeepsIt(t *testing.T) {
	s, _ := dailyFixture(t)
	withAdmin(t, s)
	ctx := context.Background()
	s.Archive, s.ArchiveRemoteDelete = &managedArchive{updatingArchive: newUpdatingArchive()}, true
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'original','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	before, _ := dayStatus(t, s, "2026-03-01")
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete",
		`{"password":"`+adminPassword+`","remote":true,"confirm_remote":true}`)
	if code != http.StatusAccepted {
		t.Fatalf("delete: %d %v", code, out)
	}
	if err := s.managementPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _, message := opState(t, s, out["op_id"].(string)); status != "completed" {
		t.Fatalf("job %s %q", status, message)
	}
	if after, _ := dayStatus(t, s, "2026-03-01"); after != before || after == "deleted" {
		t.Errorf("the day was %s and is %s", before, after)
	}
	if n := count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE status='local'`); n == 0 {
		t.Error("no local file is left")
	}
}
