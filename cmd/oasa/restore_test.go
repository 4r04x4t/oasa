package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/backup"
	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/destination/destinationtest"
	"onlineaudiostreamarchiver/internal/server"
)

const restoreKey = "restore-test-passphrase-0123456789abcdef"

// restoreEnv declares a fake S3 destination in the environment.
func restoreEnv(t *testing.T) (*destinationtest.FakeS3, destination.Store, string) {
	t.Helper()
	fake := destinationtest.NewS3(t, destinationtest.S3Options{})
	o := fake.Options()
	storage := t.TempDir()
	for key, value := range map[string]string{"OASA_STORAGE": storage, "OASA_S3_ENDPOINT": fake.URL, "OASA_S3_BUCKET": o.Bucket,
		"OASA_S3_ACCESS_KEY": o.AccessKey, "OASA_S3_SECRET_KEY": o.SecretKey, "OASA_S3_REGION": o.Region, "OASA_S3_ADDRESSING": "path",
		"OASA_BACKUP_KEY": restoreKey, "OASA_RESTORE_FROM": "s3"} {
		t.Setenv(key, value)
	}
	stores, err := destination.FromLookup(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	old := restoreRetry
	restoreRetry.first, restoreRetry.most, restoreRetry.total = 10*time.Millisecond, 20*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { restoreRetry = old })
	return fake, stores["s3"], storage
}

// uploadBackup stores a sealed database with one station.
func uploadBackup(t *testing.T, store destination.Store) string {
	t.Helper()
	dir := t.TempDir()
	db, err := server.OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Bootstrap(context.Background(), db, "TEST-IDENTITY-01", "test-passphrase-long"); err != nil {
		t.Fatal(err)
	}
	db.Exec(`INSERT INTO stations(name,slug,stream_url,created_at) VALUES('Restored Radio','restored','https://r.example/','x')`)
	db.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,status,created_at) VALUES(1,'a.mp3',?,'2026-12-01T00:00:00Z','completed','x')`,
		filepath.Join(os.Getenv("OASA_STORAGE"), "recordings/restored/run-1/a.mp3"))
	db.Close()
	raw, _ := os.ReadFile(filepath.Join(dir, "data.db"))
	var sealed bytes.Buffer
	if err := backup.Seal(&sealed, bytes.NewReader(raw), restoreKey); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sealed")
	os.WriteFile(path, sealed.Bytes(), 0600)
	s, m := sha256.Sum256(sealed.Bytes()), md5.Sum(sealed.Bytes())
	key := backup.Key(time.Now())
	if _, err := store.Put(context.Background(), key, path, destination.Fingerprint{Size: int64(sealed.Len()), SHA256: hex.EncodeToString(s[:]),
		MD5: hex.EncodeToString(m[:])}, func(destination.MultipartState) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return key
}

func TestRestoreAtStartup(t *testing.T) {
	_, store, storage := restoreEnv(t)
	key := uploadBackup(t, store)
	cfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreIfNeeded(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var station, status, from string
	db.QueryRow(`SELECT name FROM stations`).Scan(&station)
	db.QueryRow(`SELECT status FROM go_backups WHERE requested_by='restore'`).Scan(&status)
	db.QueryRow(`SELECT value FROM go_offload_meta WHERE key='restored_from'`).Scan(&from)
	if station != "Restored Radio" || status != "restored" || from != "s3:"+key {
		t.Fatalf("restored: %q %q %q", station, status, from)
	}
	var users int
	db.QueryRow(`SELECT count(*) FROM users`).Scan(&users)
	if users != 1 {
		t.Fatal("the administrator was not restored")
	}
}

func TestRestoreKeepsExistingDatabase(t *testing.T) {
	fake, store, storage := restoreEnv(t)
	uploadBackup(t, store)
	existing := []byte("an existing database that must stay")
	os.WriteFile(filepath.Join(storage, "data.db"), existing, 0600)
	before := len(fake.Requests())
	cfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreIfNeeded(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(storage, "data.db")); !bytes.Equal(got, existing) {
		t.Fatal("the existing database changed")
	}
	if len(fake.Requests()) != before {
		t.Fatal("the destination was contacted although a database exists")
	}
}

func TestRestoreRefusesEmptyDatabaseFile(t *testing.T) {
	fake, store, storage := restoreEnv(t)
	uploadBackup(t, store)
	path := filepath.Join(storage, "data.db")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	before := len(fake.Requests())
	cfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreIfNeeded(context.Background(), cfg); err == nil {
		t.Fatal("restore allowed startup with an ambiguous empty database file")
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatalf("empty database changed: info=%v err=%v", info, err)
	}
	if len(fake.Requests()) != before {
		t.Fatal("destination was contacted despite an existing empty database")
	}
}

func TestRestoreWithoutBackupStartsFresh(t *testing.T) {
	_, _, storage := restoreEnv(t)
	cfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreIfNeeded(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(storage, "data.db")); err == nil {
		t.Fatal("restore created a database")
	}
}

func TestRestoreFailureStopsStart(t *testing.T) {
	fake, store, storage := restoreEnv(t)
	uploadBackup(t, store)
	for i := 0; i < 50; i++ {
		fake.FailNext("GET", http.StatusForbidden, "AccessDenied")
	}
	cfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreIfNeeded(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "not starting") {
		t.Fatalf("restore error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(storage, "data.db")); err == nil {
		t.Fatal("a database was created although the restore failed")
	}
}

func TestConfigOnlyRestoreAtStartup(t *testing.T) {
	_, store, storage := restoreEnv(t)
	t.Setenv("OASA_RESTORE_FROM", "s3:config")
	raw := []byte(`{"oasa_config":1,"settings":{"OASA_BACKUP_INTERVAL":"1h"},"stations":[]}`)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	s, m := sha256.Sum256(raw), md5.Sum(raw)
	key := backup.ConfigKey(backup.Key(time.Now()))
	if _, err := store.Put(context.Background(), key, path, destination.Fingerprint{
		Size: int64(len(raw)), SHA256: hex.EncodeToString(s[:]), MD5: hex.EncodeToString(m[:]),
	}, func(destination.MultipartState) error { return nil }); err != nil {
		t.Fatal(err)
	}
	cfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreIfNeeded(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var interval string
	if err := db.QueryRow(`SELECT value FROM go_settings WHERE key='OASA_BACKUP_INTERVAL'`).Scan(&interval); err != nil {
		t.Fatal(err)
	}
	if interval != "1h" {
		t.Fatalf("restored interval=%q", interval)
	}
}

func TestBackupSettingsValidation(t *testing.T) {
	base := func() map[string]string {
		return map[string]string{"OASA_STORAGE": t.TempDir()}
	}
	t.Setenv("OASA_BACKUP_KEY", "")
	for name, change := range map[string]map[string]string{
		"unknown destination":   {"OASA_BACKUP_DESTINATION": "r2"},
		"no key":                {"OASA_BACKUP_DESTINATION": "s3"},
		"short key":             {"OASA_BACKUP_DESTINATION": "s3", "OASA_BACKUP_KEY": "short"},
		"interval too short":    {"OASA_BACKUP_INTERVAL": "5m"},
		"keep too small":        {"OASA_BACKUP_KEEP": "1"},
		"keep too large":        {"OASA_BACKUP_KEEP": "400"},
		"local keep too long":   {"OASA_OFFLOAD_DESTINATION": "s3", "OASA_OFFLOAD_LOCAL_KEEP": "800h"},
		"cache too small":       {"OASA_OFFLOAD_CACHE": "1MiB"},
		"delete without dest":   {"OASA_OFFLOAD_DELETE_LOCAL": "true"},
		"remote without dest":   {"OASA_OFFLOAD_DELETE_REMOTE": "true"},
		"backfill without dest": {"OASA_OFFLOAD_BACKFILL": "true"},
		"bad restore":           {"OASA_RESTORE_FROM": "s3:../etc"},
		"restore without key":   {"OASA_RESTORE_FROM": "s3"},
	} {
		env := base()
		for k, v := range change {
			env[k] = v
		}
		if _, err := settingsFrom(func(key string) string { return env[key] }); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	env := base()
	for k, v := range map[string]string{"OASA_BACKUP_DESTINATION": "ftp", "OASA_BACKUP_KEY": strings.Repeat("k", 32), "OASA_BACKUP_INTERVAL": "1h",
		"OASA_BACKUP_KEEP": "3", "OASA_OFFLOAD_DESTINATION": "s3", "OASA_OFFLOAD_DELETE_LOCAL": "true", "OASA_OFFLOAD_LOCAL_KEEP": "15m",
		"OASA_OFFLOAD_CACHE": "512MiB", "OASA_RESTORE_FROM": "s3:config"} {
		env[k] = v
	}
	c, err := settingsFrom(func(key string) string { return env[key] })
	if err != nil || c.backupInterval != time.Hour || c.backupKeep != 3 || c.offloadCache != 512<<20 || c.offloadLocalKeep != 15*time.Minute ||
		!c.backupOnShutdown || !c.offloadDeleteLocal {
		t.Fatalf("valid settings: %+v %v", c, err)
	}
}

func TestConfigCommand(t *testing.T) {
	source := t.TempDir()
	db, err := server.OpenDatabase(context.Background(), source)
	if err != nil {
		t.Fatal(err)
	}
	db.Exec(`INSERT INTO stations(name,slug,stream_url,created_at) VALUES('CLI Radio','cli','https://c.example/','x')`)
	db.Close()
	var out bytes.Buffer
	if err := configCommand(context.Background(), config{storage: source}, []string{"export"}, &out); err != nil ||
		!strings.Contains(out.String(), `"slug": "cli"`) {
		t.Fatalf("export: %v %s", err, out.String())
	}
	file := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(file, out.Bytes(), 0600)
	target := t.TempDir()
	out.Reset()
	if err := configCommand(context.Background(), config{storage: target}, []string{"import", file, "--dry-run"}, &out); err != nil ||
		!strings.Contains(out.String(), `"applied": false`) || !strings.Contains(out.String(), `"cli"`) {
		t.Fatalf("dry run: %v %s", err, out.String())
	}
	out.Reset()
	if err := configCommand(context.Background(), config{storage: target}, []string{"import", file}, &out); err != nil ||
		!strings.Contains(out.String(), `"applied": true`) {
		t.Fatalf("import: %v %s", err, out.String())
	}
	if err := configCommand(context.Background(), config{storage: target}, []string{"export", "--everything"}, &out); err == nil {
		t.Fatal("bad flag accepted")
	}
}

// stopOnceRestored is a context that is cancelled (as by SIGTERM) as soon as
// a restored database is in the storage directory or in a staging directory
// in it.
type stopOnceRestored struct {
	context.Context
	storage string
	done    chan struct{}
}

func (c stopOnceRestored) restored() bool {
	for _, dir := range []string{"", ".db-restore-*"} {
		if found, _ := filepath.Glob(filepath.Join(c.storage, dir, "data.db")); len(found) > 0 {
			return true
		}
	}
	return false
}

func (c stopOnceRestored) Done() <-chan struct{} {
	if c.restored() {
		return c.done
	}
	return nil
}

func (c stopOnceRestored) Err() error {
	if c.restored() {
		return context.Canceled
	}
	return nil
}

// A stop before the restored database is corrected must not skip the
// correction: a next start that finds a database restores nothing, and
// without the correction no re-index of later segments is ever requested and
// the management jobs of the snapshot go on.
func TestInterruptedRestoreIsCompletedAtTheNextStart(t *testing.T) {
	_, store, storage := restoreEnv(t)
	key := uploadBackup(t, store)
	cfg, err := settings()
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	close(stopped)
	if err := restoreIfNeeded(stopOnceRestored{context.Background(), storage, stopped}, cfg); err == nil {
		t.Fatal("the interrupted restore reported success")
	}
	// What a killed process leaves behind.
	stage := filepath.Join(storage, ".db-restore-123")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "data.db"), []byte("unfinished"), 0600); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	if err := restoreIfNeeded(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	db, err := server.OpenDatabase(context.Background(), storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var station, from, pending string
	_ = db.QueryRow(`SELECT name FROM stations`).Scan(&station)
	_ = db.QueryRow(`SELECT value FROM go_offload_meta WHERE key='restored_from'`).Scan(&from)
	_ = db.QueryRow(`SELECT value FROM go_offload_meta WHERE key='reindex_pending'`).Scan(&pending)
	if station != "Restored Radio" || from != "s3:"+key || pending != "1" {
		t.Errorf("after the second start: station=%q restored_from=%q reindex_pending=%q: the restore was never completed", station, from, pending)
	}
	if left, _ := filepath.Glob(filepath.Join(storage, ".*restore-*")); len(left) != 0 {
		t.Errorf("staging files were left: %v", left)
	}
	if strings.Contains(logged.String(), "are outside") {
		t.Errorf("the recordings are in the storage directory: %s", logged.String())
	}
}
