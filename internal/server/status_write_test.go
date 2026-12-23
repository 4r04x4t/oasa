package server

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"
)

// refuseStatus makes every update of table to the given status fail, as a
// full disk or a lock held for too long does, until the returned function
// is called.
func refuseStatus(t *testing.T, db *sql.DB, table, status string) func() {
	t.Helper()
	if _, err := db.Exec(`CREATE TRIGGER refuse_status BEFORE UPDATE ON ` + table + ` WHEN NEW.status='` + status + `' AND OLD.status!=NEW.status
		BEGIN SELECT RAISE(ABORT,'database is locked'); END`); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if _, err := db.Exec(`DROP TRIGGER refuse_status`); err != nil {
			t.Fatal(err)
		}
	}
}

// The write that puts a waiting rename back into the queue fails once. The
// job must go on when the database can be written again; otherwise the
// station stays in maintenance until the worker is restarted.
func TestWaitingStationRenameSurvivesAFailedStatusWrite(t *testing.T) {
	ctx := context.Background()
	s := manageServer(t)
	now := manageNow
	s.Now = func() time.Time { return now }
	rec := &fakeRecorder{state: "recording"}
	s.Recorders = rec
	if err := s.setRecordingIntent(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	// The rename waits once, for a clip that is being made.
	clipFixture(t, s, "go-c1", "running")
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-new"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	op := out["op_id"].(string)
	allow := refuseStatus(t, s.DB, "go_manage_ops", "pending")
	if err := s.managementPass(ctx); err == nil {
		t.Fatal("the status write did not fail")
	}
	allow()
	if _, err := s.DB.Exec(`UPDATE export_jobs SET status='completed' WHERE id='go-c1'`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		now = now.Add(time.Minute)
		if err := s.managementPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.reconcileRecorderIntents(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if status, phase, message := opState(t, s, op); status != "completed" || rec.state != "recording" {
		t.Fatalf("after the database recovered: job %s (%s) %q, recorder %s, stations in maintenance %d", status, phase, message,
			rec.state, count(t, s, `SELECT count(*) FROM go_station_maintenance`))
	}
}

// The same after a private copy and an Archive.org file were sent: both are
// checked at their destination and not sent a second time.
func TestFinishedUploadsSurviveAFailedStatusWrite(t *testing.T) {
	ctx := context.Background()
	f := destServer(t)
	code, out := f.call(t, "admin", http.MethodPost, "/api/exports/go-clip1/send", `{"destination":"s3"}`)
	if code != http.StatusAccepted {
		t.Fatalf("send: %d %v", code, out)
	}
	id := out["id"].(string)
	allow := refuseStatus(t, f.s.DB, "go_destination_uploads", "verified")
	if err := f.s.destinationPass(ctx); err == nil {
		t.Fatal("the status write of the copy did not fail")
	}
	allow()
	archive := &recordingArchive{}
	f.s.Archive = archive
	if _, err := f.s.DB.Exec(`INSERT INTO go_archive_jobs(id,export_id,item_id,filename,title,description,status,created_at,updated_at)
		VALUES('ia-c1','go-clip1','item-x','c.mp3','t','d','pending','x','x')`); err != nil {
		t.Fatal(err)
	}
	allow = refuseStatus(t, f.s.DB, "go_archive_jobs", "staged")
	if err := f.s.processArchiveUpload(ctx); err == nil {
		t.Fatal("the status write of the Archive.org file did not fail")
	}
	allow()
	if len(f.s3.Objects()) != 1 || len(archive.uploads) != 1 {
		t.Fatalf("not sent: %d objects, %v", len(f.s3.Objects()), archive.uploads)
	}
	for i := 0; i < 5; i++ {
		*f.now = f.now.Add(10 * time.Minute)
		f.pass(t)
		if err := f.s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if status, _, _, message := copyState(t, f.s.DB, id); status != "verified" {
		t.Errorf("the stored private copy is still %s %q", status, message)
	}
	puts := 0
	for _, r := range f.s3.Requests() {
		if strings.HasPrefix(r, http.MethodPut+" ") {
			puts++
		}
	}
	if puts != 1 {
		t.Errorf("the private copy was sent %d times", puts)
	}
	var status string
	if err := f.s.DB.QueryRow(`SELECT status FROM go_archive_jobs WHERE id='ia-c1'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "verified" || len(archive.uploads) != 1 {
		t.Errorf("the file sent to Archive.org is %s after %d uploads", status, len(archive.uploads))
	}
}
