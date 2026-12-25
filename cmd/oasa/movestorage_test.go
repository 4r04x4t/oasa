package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/server"
)

// storageFixture is a data directory with a database, a segment, a clip,
// a daily file and a tombstone, all with absolute paths.
func storageFixture(t *testing.T) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(parent, "old")
	ctx := context.Background()
	db, err := server.OpenDatabase(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files := map[string]string{
		"recordings/radio/run-1/segment-1.mp3":     "audio",
		"exports/go-c1.mp3":                        "clip",
		"exports/daily/radio/radio-20261201.mp3":   "day",
		"recordings/radio/metadata/2026-12-01.txt": "titles",
	}
	for rel, content := range files {
		path := filepath.Join(old, rel)
		os.MkdirAll(filepath.Dir(path), 0700)
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, statement := range []string{
		`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Radio','radio','https://r.example','x')`,
		`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,size_bytes,status,created_at)
			VALUES(1,1,'segment-1.mp3','` + filepath.Join(old, "recordings/radio/run-1/segment-1.mp3") + `','2026-12-01T00:00:00Z','2026-12-01T00:05:00Z',5,'completed','x')`,
		`INSERT INTO segments(id,station_id,filename,filepath,start_time,size_bytes,status,created_at) VALUES(2,1,'legacy.mp3','/legacy/legacy.mp3','2026-11-01T00:00:00Z',0,'completed','x')`,
		`INSERT INTO export_jobs(id,station_id,start_time,end_time,output_path,status,created_at) VALUES('go-c1',1,'a','b','` + filepath.Join(old, "exports/go-c1.mp3") + `','completed','x')`,
		`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at) VALUES(1,'2026-12-01','local','x','x')`,
		`INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at)
			VALUES('f1',1,'2026-12-01','audio','radio-20261201.mp3','` + filepath.Join(old, "exports/daily/radio/radio-20261201.mp3") + `','x',3,'local','x','x')`,
		`INSERT INTO go_retention_deletions(station_id,filepath,start_time,end_time,deleted_at,file_removed) VALUES(1,'` + filepath.Join(old, "recordings/radio/run-0/x.mp3") + `','a','b','c',1)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	return old
}

func TestMoveStorageCopiesVerifiesAndMarks(t *testing.T) {
	old := storageFixture(t)
	newDir := filepath.Join(filepath.Dir(old), "new")
	ctx := context.Background()
	// A held lock (a running service) stops the move.
	lock, err := server.AcquireLock(old)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := moveStorage(ctx, config{storage: old}, newDir, &out); err == nil {
		t.Fatal("moved while the service runs")
	}
	server.ReleaseLock(lock)
	// A non-empty target is refused.
	busy := filepath.Join(filepath.Dir(old), "busy")
	os.MkdirAll(busy, 0700)
	os.WriteFile(filepath.Join(busy, "x"), nil, 0600)
	if err := moveStorage(ctx, config{storage: old}, busy, &out); err == nil {
		t.Fatal("a non-empty target was accepted")
	}
	// An interrupted copy resumes.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := moveStorage(cancelled, config{storage: old}, newDir, &out); err == nil {
		t.Fatal("a cancelled copy succeeded")
	}
	if err := moveStorage(ctx, config{storage: old}, newDir, &out); err != nil {
		t.Fatalf("move: %v\n%s", err, out.String())
	}
	db, err := server.OpenDatabase(ctx, newDir)
	if err != nil {
		t.Fatal(err)
	}
	var check, segment, clip, day, tomb, legacy string
	db.QueryRow(`PRAGMA integrity_check`).Scan(&check)
	db.QueryRow(`SELECT filepath FROM segments WHERE id=1`).Scan(&segment)
	db.QueryRow(`SELECT filepath FROM segments WHERE id=2`).Scan(&legacy)
	db.QueryRow(`SELECT output_path FROM export_jobs`).Scan(&clip)
	db.QueryRow(`SELECT path FROM go_daily_archive_files`).Scan(&day)
	db.QueryRow(`SELECT filepath FROM go_retention_deletions`).Scan(&tomb)
	var audits int
	db.QueryRow(`SELECT count(*) FROM go_audit_log WHERE action='storage.move' AND actor_kind='cli'`).Scan(&audits)
	db.Close()
	if check != "ok" || audits != 1 || legacy != "/legacy/legacy.mp3" {
		t.Fatalf("database: %s %d %s", check, audits, legacy)
	}
	for _, path := range []string{segment, clip, day, tomb} {
		if !strings.HasPrefix(path, newDir+string(filepath.Separator)) {
			t.Errorf("path not rewritten: %s", path)
		}
	}
	for _, path := range []string{segment, clip, day, filepath.Join(newDir, "recordings/radio/metadata/2026-12-01.txt")} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("missing in the copy: %s", path)
		}
	}
	if to, moved, err := server.MovedTo(old); err != nil || !moved || to != newDir {
		t.Fatalf("marker: %s %v %v", to, moved, err)
	}
	if _, ok, _ := server.MoveInProgress(newDir); ok {
		t.Fatal("the in-progress marker was left")
	}
	// Deleting the old copy needs the exact path.
	cfg := config{storage: newDir}
	if err := deleteOldStorage(ctx, cfg, old, strings.NewReader("/wrong\n"), &out); err == nil {
		t.Fatal("deleted with a wrong typed path")
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal("old copy removed after a wrong path")
	}
	if err := deleteOldStorage(ctx, cfg, filepath.Dir(old), strings.NewReader(filepath.Dir(old)+"\n"), &out); err == nil {
		t.Fatal("an ancestor of the new directory was accepted")
	}
	if err := deleteOldStorage(ctx, cfg, old, strings.NewReader(old+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("the old copy still exists")
	}
}

func TestRunRefusesAMovedDirectory(t *testing.T) {
	old := storageFixture(t)
	newDir := filepath.Join(filepath.Dir(old), "new")
	var out bytes.Buffer
	if err := moveStorage(context.Background(), config{storage: old}, newDir, &out); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	// The media tools only need to exist; run stops before using them.
	cfg := config{storage: old, ffmpeg: "sh", ffprobe: "sh"}
	err = run(context.Background(), cfg, listener, runHooks{})
	if err == nil || !strings.Contains(err.Error(), "was moved to") {
		t.Fatalf("run: %v", err)
	}
}

// Every stored path below the old directory is rewritten, also when the old
// path has non-ASCII characters (SQLite's substr counts characters, not
// bytes) and when OASA_STORAGE is a symbolic link or a relative path (clips
// and day files are stored with the configured path, segments with the
// resolved one).
func TestMoveStorageRewritesEveryFormOfTheOldPath(t *testing.T) {
	ctx := context.Background()
	repath := func(t *testing.T, dir, from, to string, columns ...string) {
		t.Helper()
		db, err := server.OpenDatabase(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, column := range columns {
			table, name, _ := strings.Cut(column, ".")
			if _, err := db.Exec(`UPDATE `+table+` SET `+name+`=replace(`+name+`,?,?)`, from+"/", to+"/"); err != nil {
				t.Fatal(err)
			}
		}
	}
	exported := []string{"export_jobs.output_path", "go_daily_archive_files.path"}
	for name, prepare := range map[string]func(t *testing.T, fixture string) string{
		"non-ASCII": func(t *testing.T, fixture string) string {
			old := filepath.Join(filepath.Dir(fixture), "rádió")
			if err := os.Rename(fixture, old); err != nil {
				t.Fatal(err)
			}
			repath(t, old, fixture, old, append(exported, "segments.filepath", "go_retention_deletions.filepath")...)
			return old
		},
		"symbolic link": func(t *testing.T, fixture string) string {
			link := filepath.Join(filepath.Dir(fixture), "link")
			if err := os.Symlink(fixture, link); err != nil {
				t.Fatal(err)
			}
			repath(t, fixture, fixture, link, exported...)
			return link
		},
		"relative": func(t *testing.T, fixture string) string {
			t.Chdir(filepath.Dir(fixture))
			repath(t, fixture, fixture, "old", "go_daily_archive_files.path")
			return "./old"
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := storageFixture(t)
			newDir := filepath.Join(filepath.Dir(fixture), "new")
			var out bytes.Buffer
			if err := moveStorage(ctx, config{storage: prepare(t, fixture)}, newDir, &out); err != nil {
				t.Fatalf("move: %v\n%s", err, out.String())
			}
			db, err := server.OpenDatabase(ctx, newDir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for what, query := range map[string]string{
				"segment": `SELECT filepath FROM segments WHERE id=1`, "clip": `SELECT output_path FROM export_jobs`,
				"day file": `SELECT path FROM go_daily_archive_files`, "tombstone": `SELECT filepath FROM go_retention_deletions`,
			} {
				var path string
				if err := db.QueryRow(query).Scan(&path); err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(path, newDir+string(filepath.Separator)) {
					t.Errorf("the move succeeded, but the %s path was not rewritten: %s", what, path)
				}
			}
			if t.Failed() {
				t.Logf("output:\n%s", out.String())
			}
		})
	}
}

// A copy whose database still points to the old directory must not pass as
// verified: the next step is the deletion of that directory.
func TestStorageVerificationRefusesPathsOfTheOldDirectory(t *testing.T) {
	ctx := context.Background()
	old := storageFixture(t)
	newDir := filepath.Join(filepath.Dir(old), "new")
	if _, err := server.CopyStorageTree(ctx, old, newDir, nil); err != nil {
		t.Fatal(err)
	}
	oldDB, err := server.OpenDatabase(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	defer oldDB.Close()
	if err := server.SnapshotDatabase(ctx, oldDB, filepath.Join(newDir, "data.db")); err != nil {
		t.Fatal(err)
	}
	db, err := server.OpenDatabase(ctx, newDir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := server.VerifyStorageCopy(ctx, old, newDir, db, nil); err == nil || !strings.Contains(err.Error(), "old directory") {
		t.Fatalf("a database that points to the old directory was verified: %v", err)
	}
	if _, _, err := server.RewriteStoragePaths(ctx, db, old, newDir); err != nil {
		t.Fatal(err)
	}
	if err := server.VerifyStorageCopy(ctx, old, newDir, db, nil); err != nil {
		t.Fatalf("after the rewrite: %v", err)
	}
}

// movedFixture is a storageFixture moved to a new directory below parent.
func movedFixture(t *testing.T, below string) (old, newDir, output string) {
	t.Helper()
	old = storageFixture(t)
	newDir = filepath.Join(filepath.Dir(old), below, "new")
	if err := os.MkdirAll(filepath.Dir(newDir), 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := moveStorage(context.Background(), config{storage: old}, newDir, &out); err != nil {
		t.Fatalf("move: %v\n%s", err, out.String())
	}
	return old, newDir, out.String()
}

// The systemd unit of install.sh allows writes only to the old data store
// (ProtectSystem=strict, ReadWritePaths), so the next steps must say how to
// allow the new one; otherwise the service cannot start after the move.
func TestMoveStorageNextStepsCoverTheSystemdWritePath(t *testing.T) {
	_, newDir, out := movedFixture(t, "")
	_, steps, _ := strings.Cut(out, "Next steps:")
	allow := strings.Index(steps, "ReadWritePaths="+newDir+"\n")
	if allow < 0 || allow > strings.Index(steps, "Start the service") || !strings.Contains(steps, "install.sh") {
		t.Fatalf("the next steps do not allow writes to the new directory before the start:%s", steps)
	}
}

// The documented order is move-storage, start the service on the new
// directory, check it, then delete-old-storage. Files that the service
// changed or removed in the new directory meanwhile must not stop the
// deletion of the old copy, which was verified by the move.
func TestDeleteOldStorageAfterServiceUsedNewDirectory(t *testing.T) {
	segment := "recordings/radio/run-1/segment-1.mp3"
	for name, test := range map[string]struct {
		use  func(old, newDir string) error
		kept string
	}{
		"title log grew": {use: func(_, newDir string) error {
			file, err := os.OpenFile(filepath.Join(newDir, "recordings/radio/metadata/2026-12-01.txt"), os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = file.WriteString("another title\n")
			return errors.Join(err, file.Close())
		}},
		"retention removed a recording": {use: func(_, newDir string) error {
			db, err := server.OpenDatabase(context.Background(), newDir)
			if err != nil {
				return err
			}
			_, err = db.Exec(`DELETE FROM segments WHERE id=1`)
			return errors.Join(err, db.Close(), os.Remove(filepath.Join(newDir, segment)))
		}},
		"an earlier deletion was interrupted": {use: func(old, _ string) error {
			return errors.Join(os.Remove(filepath.Join(old, "data.db")), os.RemoveAll(filepath.Join(old, "exports")))
		}},
		// These keep the old copy.
		"the new directory lost a recording": {kept: "segment-1.mp3 is missing", use: func(_, newDir string) error {
			return os.Remove(filepath.Join(newDir, segment))
		}},
		"the new directory lost its database": {kept: "no OASA database", use: func(_, newDir string) error {
			return os.Remove(filepath.Join(newDir, "data.db"))
		}},
		"a file was added to the old copy": {kept: "5 files", use: func(old, _ string) error {
			return os.WriteFile(filepath.Join(old, "recordings/note.txt"), []byte("mine"), 0600)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			old, newDir, _ := movedFixture(t, "")
			if err := test.use(old, newDir); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err := deleteOldStorage(context.Background(), config{storage: newDir}, old, strings.NewReader(old+"\n"), &out)
			_, left := os.Stat(filepath.Join(old, segment))
			if test.kept != "" {
				if err == nil || !strings.Contains(err.Error(), test.kept) || left != nil {
					t.Fatalf("the old copy should be kept: %v, its recording: %v", err, left)
				}
				return
			}
			if err != nil {
				t.Fatalf("delete-old-storage: %v", err)
			}
			if _, err := os.Stat(old); !os.IsNotExist(err) {
				t.Fatalf("the old copy is still there: %v", err)
			}
		})
	}
}

// The installer creates the data directory for the service user in a parent
// that this user cannot write (/var/lib), so only its contents can go.
func TestDeleteOldStorageInReadOnlyParent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	old, newDir, _ := movedFixture(t, "srv")
	parent := filepath.Dir(old)
	if err := os.Chmod(parent, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0700) })
	var out bytes.Buffer
	if err := deleteOldStorage(context.Background(), config{storage: newDir}, old, strings.NewReader(old+"\n"), &out); err != nil {
		t.Fatalf("delete-old-storage: %v", err)
	}
	if entries, err := os.ReadDir(old); err != nil || len(entries) != 0 {
		t.Fatalf("the old copy is still there: %v %v", entries, err)
	}
	if !strings.Contains(out.String(), "the empty directory itself could not be removed") {
		t.Fatalf("the output does not mention the remaining directory: %s", out.String())
	}
}

// cancelOnCopy ends the move when the copy starts, after the check of the
// free space, so the test never reads the sparse file.
type cancelOnCopy struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelOnCopy) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("Copying")) {
		w.cancel()
	}
	return w.Buffer.Write(p)
}

// An interrupted move-storage that resumes needs space only for the files
// that are not copied yet.
func TestMoveStorageResumeCountsOnlyMissingFiles(t *testing.T) {
	old := storageFixture(t)
	newDir := filepath.Join(filepath.Dir(old), "new")
	free, err := server.FreeSpace(old)
	if err != nil {
		t.Skip(err)
	}
	// A sparse recording larger than the free space, which the interrupted
	// run has already copied (same size and modification time).
	when := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	big := "recordings/radio/run-1/big.flac"
	for _, root := range []string{old, newDir} {
		path := filepath.Join(root, big)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, int64(free)+1<<30); err != nil {
			t.Skipf("no sparse file of this size: %v", err)
		}
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	if err := server.WriteMoveInProgress(old, newDir); err != nil {
		t.Fatal(err)
	}
	resume := func() (string, error) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		out := &cancelOnCopy{cancel: cancel}
		err := moveStorage(ctx, config{storage: old}, newDir, out)
		if err == nil {
			t.Fatal("a cancelled copy succeeded")
		}
		return out.String(), err
	}
	if out, err := resume(); strings.Contains(err.Error(), "free space") || !strings.Contains(out, "Copying") {
		t.Fatalf("the resume was refused although only a few bytes are left to copy: %v", err)
	}
	// Without the earlier copy the space is missing.
	if err := os.Remove(filepath.Join(newDir, big)); err != nil {
		t.Fatal(err)
	}
	if _, err := resume(); !strings.Contains(err.Error(), "free space") {
		t.Fatalf("the missing space was not noticed: %v", err)
	}
}
