package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/backup"
	"onlineaudiostreamarchiver/internal/destination"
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

// lockingRecorder calls stopped when it has stopped.
type lockingRecorder struct {
	fakeRecorder
	stopped func()
}

func (r *lockingRecorder) Stop(ctx context.Context, id int64) error {
	defer r.stopped()
	return r.fakeRecorder.Stop(ctx, id)
}

// Another writer holds the database longer than the busy timeout, just when
// the rename saves that the recorder stopped. The job must go on by itself.
func TestStationRenameSurvivesALockedDatabase(t *testing.T) {
	ctx := context.Background()
	s := manageServer(t)
	now := manageNow
	s.Now = func() time.Time { return now }
	addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", manageNow.Add(-time.Hour))
	open := func(timeout string) *sql.DB {
		db, err := sql.Open("sqlite3", "file:"+filepath.Join(filepath.Dir(s.Recordings), "data.db")+"?_foreign_keys=on&_txlock=immediate&_busy_timeout="+timeout)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	other := open("5000")
	// The usual timeout is 15 seconds.
	s.DB = open("1000")
	released := make(chan struct{})
	rec := &lockingRecorder{fakeRecorder{state: "recording"}, func() {
		tx, err := other.Begin()
		if err != nil {
			t.Error(err)
			close(released)
			return
		}
		go func() {
			defer close(released)
			time.Sleep(1500 * time.Millisecond)
			_ = tx.Rollback()
		}()
	}}
	s.Recorders = rec
	if err := s.setRecordingIntent(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-new"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	op := out["op_id"].(string)
	_ = s.managementPass(ctx)
	<-released
	for i := 0; i < 5; i++ {
		now = now.Add(time.Minute)
		if err := s.managementPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.reconcileRecorderIntents(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if status, phase, message := opState(t, s, op); status != "completed" || rec.state != "recording" || rec.stops != 1 {
		t.Fatalf("after the lock: job %s (%s) %q, recorder %s after %d stops", status, phase, message, rec.state, rec.stops)
	}
}

// A job waits an hour for the database and then fails, so that a lasting
// error is seen; other errors end it at once.
func TestJobsRetryDatabaseErrorsForAnHour(t *testing.T) {
	op := &manageOp{ID: "op-1", Kind: "station-rename"}
	for name, err := range map[string]error{"constraint": sqlite3.Error{Code: sqlite3.ErrConstraint}, "final": failOp("no"), "file": os.ErrPermission} {
		if got := retryDatabase(op, err); got != err {
			t.Errorf("%s: %v is tried again", name, err)
		}
	}
	if retryDatabase(op, nil) != nil || op.Progress.DatabaseRetries != 0 {
		t.Error("a step without a database error was counted")
	}
	for _, code := range []sqlite3.ErrNo{sqlite3.ErrBusy, sqlite3.ErrLocked, sqlite3.ErrFull, sqlite3.ErrIoErr} {
		failure := fmt.Errorf("wrapped: %w", sqlite3.Error{Code: code})
		// The attempts before the last one.
		op.Progress.DatabaseRetries = databaseRetries - 1
		var later retryLater
		if err := retryDatabase(op, failure); !errors.As(err, &later) || later.after*databaseRetries != time.Hour {
			t.Errorf("code %d within the hour: %v after %s", code, err, later.after)
		}
		if err := retryDatabase(op, failure); err != failure || op.Progress.DatabaseRetries != 0 {
			t.Errorf("code %d after an hour: %v with %d attempts counted", code, err, op.Progress.DatabaseRetries)
		}
	}
}

// The recordings folder has moved, but that could not be saved. The station
// must not record under the old identifier then, and Retry must finish the
// rename.
func TestStationRenameThatMovedTheFolderKeepsTheMaintenance(t *testing.T) {
	ctx := context.Background()
	s := manageServer(t)
	addManagedSegment(t, s, 1, "radio", "run-1", "segment-a.mp3", manageNow.Add(-time.Hour))
	rec := &folderRecorder{fakeRecorder: fakeRecorder{state: "recording"}, folder: filepath.Join(s.Recordings, "radio")}
	s.Recorders = rec
	if err := s.setRecordingIntent(ctx, 1, true); err != nil {
		t.Fatal(err)
	}
	code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"radio-new"}`)
	if code != http.StatusAccepted {
		t.Fatalf("rename: %d %v", code, out)
	}
	op := out["op_id"].(string)
	if _, err := s.DB.Exec(`CREATE TRIGGER refuse_phase BEFORE UPDATE ON go_manage_ops WHEN NEW.phase='recordings-dir' AND OLD.phase!=NEW.phase
		BEGIN SELECT RAISE(ABORT,'refused'); END`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.managementPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.reconcileRecorderIntents(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if !exists(filepath.Join(s.Recordings, "radio-new")) || exists(filepath.Join(s.Recordings, "radio")) {
		t.Fatal("the folder was not renamed")
	}
	if status, phase, message := opState(t, s, op); status != "failed" || phase != "renaming" || rec.state != "stopped" {
		t.Fatalf("half renamed: job %s (%s) %q, recorder %s", status, phase, message, rec.state)
	}
	if code, _ := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/"+op+"/cancel", `{}`); code != http.StatusConflict {
		t.Errorf("cancel of a half renamed station: %d", code)
	}
	if _, err := s.DB.Exec(`DROP TRIGGER refuse_phase`); err != nil {
		t.Fatal(err)
	}
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/manage/ops/"+op+"/retry", `{}`); code != http.StatusOK {
		t.Fatalf("retry: %d %v", code, out)
	}
	drainOps(t, s)
	rec.folder = filepath.Join(s.Recordings, "radio-new")
	if err := s.reconcileRecorderIntents(ctx); err != nil {
		t.Fatal(err)
	}
	var path string
	if err := s.DB.QueryRow(`SELECT filepath FROM segments WHERE station_id=1`).Scan(&path); err != nil {
		t.Fatal(err)
	}
	if status, _, message := opState(t, s, op); status != "completed" || !exists(path) || rec.state != "recording" || rec.broken {
		t.Fatalf("retry: %s %q, recorder %s, recording at %s: %v", status, message, rec.state, path, exists(path))
	}
}

// putHook runs after once an object was stored.
type putHook struct {
	destination.Store
	after func(key string)
}

func (h putHook) Put(ctx context.Context, key, path string, want destination.Fingerprint, onPart func(destination.MultipartState) error) (destination.Receipt, error) {
	receipt, err := h.Store.Put(ctx, key, path, want, onPart)
	h.after(key)
	return receipt, err
}

// Another writer holds the database longer than the busy timeout just when a
// backup is complete. Its result is stored afterwards. A backup that could not
// store it at all does not keep new ones from being made.
func TestBackupStoresItsResultAfterALongLock(t *testing.T) {
	ctx := context.Background()
	f := backupServer(t, "s3")
	open := func(timeout string) *sql.DB {
		db, err := sql.Open("sqlite3", "file:"+filepath.Join(f.s.Storage, "data.db")+"?_foreign_keys=on&_txlock=immediate&_busy_timeout="+timeout)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	other := open("5000")
	f.s.DB = open("100")
	released := make(chan struct{})
	f.s.Backups.Store = putHook{f.s.Backups.Store, func(key string) {
		if backup.IsKey(key) {
			return
		}
		tx, err := other.Begin()
		if err != nil {
			t.Error(err)
			close(released)
			return
		}
		go func() {
			defer close(released)
			time.Sleep(time.Second)
			_ = tx.Rollback()
		}()
	}}
	id, err := f.s.BackupNow(ctx, "schedule")
	<-released
	if status, _, message := backupStatus(t, f.s.DB, id); err != nil || status != "verified" {
		t.Fatalf("the backup is %s %q: %v", status, message, err)
	}
	f.s.Backups.Store = f.s.Destinations["s3"]
	if _, err := f.s.DB.Exec(`UPDATE go_backups SET status='running' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DB.Exec(`UPDATE stations SET name='Changed'`); err != nil {
		t.Fatal(err)
	}
	*f.now = f.now.Add(2 * time.Hour)
	if next, err := f.s.BackupNow(ctx, "schedule"); err != nil {
		t.Fatal(err)
	} else if status, _, _ := backupStatus(t, f.s.DB, next); status != "verified" {
		t.Errorf("the next backup is %s", status)
	}
	if status, _, message := backupStatus(t, f.s.DB, id); status != "failed" || message != "interrupted" {
		t.Errorf("the backup that never ended is %s %q", status, message)
	}
	if code, out := f.call(t, "admin", http.MethodPost, "/api/backups/run", `{}`); code != http.StatusAccepted {
		t.Errorf("back up now: %d %v", code, out)
	}
}
