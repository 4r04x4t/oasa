package server

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/backup"
	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/telegram"
)

const testBackupKey = "a-long-backup-passphrase-for-tests-0123456789"

func backupServer(t *testing.T, dest string) *destFixture {
	t.Helper()
	f := destServer(t)
	f.s.Storage = filepath.Dir(f.s.Recordings)
	f.s.Backups = &BackupConfig{Store: f.s.Destinations[dest], Destination: dest, Interval: time.Hour, Keep: 2, Key: testBackupKey, OnShutdown: true}
	return f
}

func backupObjects(t *testing.T, f *destFixture) []string {
	t.Helper()
	objects, err := backup.ListAll(context.Background(), f.s.Backups.Store, backup.Prefix)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range objects {
		if backup.IsKey(o.Key) {
			keys = append(keys, o.Key)
		}
	}
	sort.Strings(keys)
	return keys
}

func backupStatus(t *testing.T, db *sql.DB, id int64) (status, key, message string) {
	t.Helper()
	if err := db.QueryRow(`SELECT status,object_key,error FROM go_backups WHERE id=?`, id).Scan(&status, &key, &message); err != nil {
		t.Fatal(err)
	}
	return
}

func TestBackupNowUploadsEncryptedSnapshot(t *testing.T) {
	for _, dest := range []string{"s3", "ftp"} {
		f := backupServer(t, dest)
		ctx := context.Background()
		id, err := f.s.BackupNow(ctx, "schedule")
		if err != nil {
			t.Fatalf("%s: %v", dest, err)
		}
		status, key, _ := backupStatus(t, f.s.DB, id)
		if status != "verified" || key != backup.Key(*f.now) {
			t.Fatalf("%s: %s %s", dest, status, key)
		}
		var sealed bytes.Buffer
		if _, err := f.s.Backups.Store.Get(ctx, key, &sealed); err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(sealed.Bytes(), []byte("SQLite format")) {
			t.Fatal("the backup is not encrypted")
		}
		restored := filepath.Join(t.TempDir(), "restored.db")
		out, _ := os.Create(restored)
		if err := backup.Unseal(out, &sealed, testBackupKey); err != nil {
			t.Fatal(err)
		}
		out.Close()
		db, err := sql.Open("sqlite3", (&url.URL{Scheme: "file", Path: restored}).String())
		if err != nil {
			t.Fatal(err)
		}
		var name string
		db.QueryRow(`SELECT name FROM stations WHERE id=1`).Scan(&name)
		db.Close()
		if name != "Radio" {
			t.Fatalf("%s: restored station %q", dest, name)
		}
		var config bytes.Buffer
		if _, err := f.s.Backups.Store.Get(ctx, backup.ConfigKey(key), &config); err != nil || !strings.Contains(config.String(), `"oasa_config": 1`) {
			t.Fatalf("%s: config export %v %s", dest, err, config.String())
		}
		// Nothing changed: no new upload.
		*f.now = f.now.Add(time.Hour)
		id, err = f.s.BackupNow(ctx, "schedule")
		if status, _, _ := backupStatus(t, f.s.DB, id); err != nil || status != "skipped" || len(backupObjects(t, f)) != 1 {
			t.Fatalf("%s: unchanged: %s %v %v", dest, status, err, backupObjects(t, f))
		}
		if entries, _ := os.ReadDir(filepath.Join(f.s.Storage, ".backup")); len(entries) != 0 {
			t.Fatalf("%s: snapshot files left: %v", dest, entries)
		}
	}
}

func TestBackupPruning(t *testing.T) {
	f := backupServer(t, "s3")
	ctx := context.Background()
	var first int64
	for i := 0; i < 4; i++ {
		*f.now = f.now.Add(time.Hour)
		f.s.DB.Exec(`UPDATE stations SET description=? WHERE id=1`, "change "+string(rune('a'+i)))
		id, err := f.s.BackupNow(ctx, "schedule")
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = id
		}
	}
	if keys := backupObjects(t, f); len(keys) != 2 || keys[1] != backup.Key(*f.now) {
		t.Fatalf("kept %v", keys)
	}
	if status, _, _ := backupStatus(t, f.s.DB, first); status != "pruned" {
		t.Fatal(status)
	}
	for key := range f.s3.Objects() {
		if strings.HasSuffix(key, ".config.json") && !strings.Contains(key, f.now.UTC().Format("20060102T15")) &&
			!strings.Contains(key, f.now.Add(-time.Hour).UTC().Format("20060102T15")) {
			t.Fatalf("config export of a pruned backup left: %s", key)
		}
	}
}

func TestBackupFailuresAlertOnce(t *testing.T) {
	f := backupServer(t, "s3")
	ctx := context.Background()
	notifier := &recordedNotifier{}
	for i := 0; i < 3; i++ {
		*f.now = f.now.Add(time.Hour)
		f.s.DB.Exec(`UPDATE stations SET description=? WHERE id=1`, "fail "+string(rune('a'+i)))
		f.s3.FailNext("PUT", http.StatusForbidden, "AccessDenied")
		id, err := f.s.BackupNow(ctx, "schedule")
		if err == nil {
			t.Fatal("no error")
		}
		if status, _, message := backupStatus(t, f.s.DB, id); status != "failed" || strings.Contains(message, "127.0.0.1") || message == "" {
			t.Fatalf("failure row: %s %q", status, message)
		}
		f.s.notifyBackups(ctx, notifier)
	}
	if len(notifier.messages) != 1 || !strings.HasPrefix(notifier.messages[0], "Backup failed: ") {
		t.Fatalf("alerts: %q", notifier.messages)
	}
	if _, err := f.s.BackupNow(ctx, "schedule"); err != nil {
		t.Fatal(err)
	}
	f.s.notifyBackups(ctx, notifier)
	if len(notifier.messages) != 2 || notifier.messages[1] != "Backups work again." {
		t.Fatalf("recovery: %q", notifier.messages)
	}
}

func TestRunBackupsResetsRunningAndServesRequests(t *testing.T) {
	f := backupServer(t, "s3")
	f.s.DB.Exec(`INSERT INTO go_backups(destination,status,created_at,updated_at) VALUES('s3','running','x','x')`)
	if code, _ := f.call(t, "viewer", http.MethodPost, "/api/backups/run", `{}`); code != http.StatusForbidden {
		t.Fatalf("viewer: %d", code)
	}
	if code, _ := f.call(t, "viewer", http.MethodGet, "/api/backups", ""); code != http.StatusForbidden {
		t.Fatalf("viewer status: %d", code)
	}
	h := &TelegramCommands{Backups: func() bool { return true }, Now: func() time.Time { return *f.now }}
	telegramBackup := func() string {
		tx, err := f.s.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Commit()
		reply, err := h.Handle(context.Background(), tx, telegram.AcceptedUpdate{UserID: 7, ChatID: 7, Command: "backup"})
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	if reply := telegramBackup(); reply != "A backup is already queued or running." {
		t.Fatalf("telegram while running: %q", reply)
	}
	f.s.backupTick = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.s.RunBackups(ctx, nil) }()
	waitFor := func(query string) string {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			var value string
			f.s.DB.QueryRow(query).Scan(&value)
			if value != "" {
				return value
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out: %s", query)
		return ""
	}
	waitFor(`SELECT error FROM go_backups WHERE status='failed' AND error='interrupted'`)
	// The scheduled first backup may run now; wait for it before asking.
	waitFor(`SELECT status FROM go_backups WHERE status='verified'`)
	f.s.DB.Exec(`UPDATE stations SET description='changed' WHERE id=1`)
	if reply := telegramBackup(); reply != "A backup has been queued." {
		t.Fatalf("telegram: %q", reply)
	}
	if code, out := f.call(t, "admin", http.MethodPost, "/api/backups/run", `{}`); code != http.StatusConflict {
		t.Fatalf("second request: %d %v", code, out)
	}
	requested := waitFor(`SELECT requested_by FROM go_backups WHERE requested_by LIKE 'telegram:%' AND status='verified'`)
	cancel()
	<-done
	var interrupted int
	f.s.DB.QueryRow(`SELECT count(*) FROM go_backups WHERE status='failed' AND error='interrupted'`).Scan(&interrupted)
	if requested != "telegram:7" || interrupted != 1 {
		t.Fatalf("requested %q interrupted %d", requested, interrupted)
	}
	if code, out := f.call(t, "admin", http.MethodPost, "/api/backups/run", `{}`); code != http.StatusAccepted || out["status"] != "queued" {
		t.Fatalf("web request: %d %v", code, out)
	}
	code, out := f.call(t, "admin", http.MethodGet, "/api/backups", "")
	b, _ := out["backup"].(map[string]any)
	if code != http.StatusOK || b["state"] != "ok" || b["destination"] != "s3" || len(b["recent"].([]any)) < 2 {
		t.Fatalf("status: %d %v", code, out)
	}
	f.s.Backups = nil
	if code, _ := f.call(t, "admin", http.MethodPost, "/api/backups/run", `{}`); code != http.StatusServiceUnavailable {
		t.Fatalf("not configured: %d", code)
	}
}

func TestRestoreFixup(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	key := backup.Key(time.Now())
	db.Exec(`INSERT INTO go_backups(destination,object_key,status,created_at,updated_at) VALUES('s3',?,'running','x','x')`, key)
	// A pending job in the snapshot may have been cancelled since.
	if _, err := db.Exec(`INSERT INTO go_manage_ops(id,kind,status,actor_kind,actor,created_at,updated_at)
		VALUES('op1','range-delete','pending','web','admin','x','x'),('op2','range-delete','completed','web','admin','x','x')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := RestoreFixup(context.Background(), dir, dir, "s3", key); err != nil {
		t.Fatal(err)
	}
	db, _ = OpenDatabase(context.Background(), dir)
	defer db.Close()
	var status string
	db.QueryRow(`SELECT status FROM go_backups WHERE object_key=? AND requested_by!='restore'`, key).Scan(&status)
	from, _ := getMeta(context.Background(), db, "restored_from")
	pending, _ := getMeta(context.Background(), db, "reindex_pending")
	if status != "verified" || from != "s3:"+key || pending != "1" {
		t.Fatalf("%s %s %s", status, from, pending)
	}
	var op1, op2 string
	db.QueryRow(`SELECT status FROM go_manage_ops WHERE id='op1'`).Scan(&op1)
	db.QueryRow(`SELECT status FROM go_manage_ops WHERE id='op2'`).Scan(&op2)
	if op1 != "cancelled" || op2 != "completed" {
		t.Fatalf("management jobs after the restore: %s %s", op1, op2)
	}
	s := New(db, filepath.Join(dir, "recordings"), "", false)
	if protect, _ := s.protectedBackup(context.Background()); protect != key {
		t.Fatalf("restored key not protected: %q", protect)
	}
}

// cancelAfterStat cancels once an object with the suffix was looked up.
type cancelAfterStat struct {
	destination.Store
	suffix string
	cancel context.CancelFunc
}

func (c cancelAfterStat) Stat(ctx context.Context, key string) (destination.Object, error) {
	object, err := c.Store.Stat(ctx, key)
	if strings.HasSuffix(key, c.suffix) {
		c.cancel()
	}
	return object, err
}

// A backup that is stored and verified stays verified when the program stops
// during the pruning that follows.
func TestStopWhilePruningKeepsTheBackupVerified(t *testing.T) {
	f := backupServer(t, "s3")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Looking up the configuration export is the last step before "verified".
	f.s.Backups.Store = cancelAfterStat{Store: f.s.Backups.Store, suffix: ".json", cancel: cancel}
	id, err := f.s.BackupNow(ctx, "schedule")
	var status, message string
	f.s.DB.QueryRow(`SELECT status,error FROM go_backups WHERE id=?`, id).Scan(&status, &message)
	if err != nil || status != "verified" || message != "" {
		t.Fatalf("status %q error %q: %v", status, message, err)
	}
}
