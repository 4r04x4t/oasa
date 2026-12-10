package backup

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/destination/destinationtest"
)

func stores(t *testing.T) map[string]destination.Store {
	t.Helper()
	fakeS3 := destinationtest.NewS3(t, destinationtest.S3Options{})
	o := fakeS3.Options()
	s3, err := destination.NewS3(destination.S3Config{Endpoint: fakeS3.URL, Bucket: o.Bucket, AccessKey: o.AccessKey, SecretKey: o.SecretKey,
		Region: o.Region, Prefix: "oasa", Addressing: "path", HTTPClient: fakeS3.Client()})
	if err != nil {
		t.Fatal(err)
	}
	fakeFTP := destinationtest.NewFTP(t, destinationtest.FTPOptions{TLS: true})
	fo := fakeFTP.Options()
	ftp, err := destination.NewFTP(destination.FTPConfig{URL: "ftp://" + fakeFTP.Addr + "/oasa", User: fo.User, Password: fo.Password,
		TLS: "explicit", RootCAs: fakeFTP.CertPool(), Verify: "download"})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]destination.Store{"s3": s3, "ftp": ftp}
}

func putBytes(t *testing.T, store destination.Store, key string, data []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(data)
	m := md5.Sum(data)
	if _, err := store.Put(context.Background(), key, path, destination.Fingerprint{Size: int64(len(data)),
		SHA256: hex.EncodeToString(s[:]), MD5: hex.EncodeToString(m[:])}, func(destination.MultipartState) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func openDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite3", u.String()+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func sampleDatabase(t *testing.T, path string) *sql.DB {
	db := openDB(t, path)
	if _, err := db.Exec(`CREATE TABLE stations(id INTEGER PRIMARY KEY, name TEXT); CREATE TABLE segments(id INTEGER PRIMARY KEY, x TEXT);
		CREATE TABLE go_backups(id INTEGER PRIMARY KEY AUTOINCREMENT, s TEXT); INSERT INTO stations(name) VALUES('Known Radio')`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestSnapshotWhileWriting(t *testing.T) {
	dir := t.TempDir()
	db := sampleDatabase(t, filepath.Join(dir, "data.db"))
	var before int
	db.QueryRow(`SELECT count(*) FROM segments`).Scan(&before)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				db.Exec(`INSERT INTO segments(x) VALUES('row')`)
			}
		}
	}()
	time.Sleep(20 * time.Millisecond)
	path, sum, size, err := Snapshot(context.Background(), db, filepath.Join(dir, ".backup"))
	close(stop)
	wg.Wait()
	if err != nil || len(sum) != 64 || size == 0 {
		t.Fatalf("snapshot: %v %s %d", err, sum, size)
	}
	var after int
	db.QueryRow(`SELECT count(*) FROM segments`).Scan(&after)
	snap := openDB(t, path)
	var check string
	var count int
	snap.QueryRow(`PRAGMA integrity_check`).Scan(&check)
	snap.QueryRow(`SELECT count(*) FROM segments`).Scan(&count)
	if check != "ok" || count < before || count > after {
		t.Fatalf("snapshot check %q, rows %d not in %d..%d", check, count, before, after)
	}
	if _, _, _, err := Snapshot(context.Background(), db, "relative"); err == nil {
		t.Fatal("relative folder accepted")
	}
}

func TestDigestIgnoresBackupHistory(t *testing.T) {
	dir := t.TempDir()
	db := sampleDatabase(t, filepath.Join(dir, "data.db"))
	snap := func() string {
		path, _, _, err := Snapshot(context.Background(), db, filepath.Join(dir, ".backup"))
		if err != nil {
			t.Fatal(err)
		}
		d, err := Digest(context.Background(), path, "go_backups")
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	first := snap()
	db.Exec(`INSERT INTO go_backups(s) VALUES('verified')`)
	if snap() != first {
		t.Fatal("backup history changed the digest")
	}
	db.Exec(`INSERT INTO stations(name) VALUES('Other')`)
	if snap() == first {
		t.Fatal("a new station did not change the digest")
	}
}

func TestKeys(t *testing.T) {
	key := Key(time.Date(2026, 12, 10, 6, 0, 0, 0, time.FixedZone("x", 3600)))
	if key != "backups/oasa-20261210T050000Z.sqlite.gz.enc" || !IsKey(key) || IsKey("backups/oasa-x.part") {
		t.Fatalf("key %s", key)
	}
	if ConfigKey(key) != "backups/oasa-20261210T050000Z.config.json" || !IsConfigKey(ConfigKey(key)) {
		t.Fatal(ConfigKey(key))
	}
	for value, ok := range map[string]bool{"s3": true, "ftp:" + key: true, "s3:config": true, "s3:" + ConfigKey(key): true,
		"": false, "r2": false, "s3:../x": false, "s3:backups/other.txt": false, "s3:": false} {
		if _, _, err := ParseRestoreFrom(value); (err == nil) != ok {
			t.Errorf("ParseRestoreFrom(%q): %v", value, err)
		}
	}
}

func TestLatestAndPrune(t *testing.T) {
	for name, store := range stores(t) {
		ctx := context.Background()
		if _, err := Latest(ctx, store); !errors.Is(err, ErrNoBackup) {
			t.Fatalf("%s: empty: %v", name, err)
		}
		base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		var keys []string
		for i := 0; i < 4; i++ {
			key := Key(base.Add(time.Duration(i) * time.Hour))
			keys = append(keys, key)
			putBytes(t, store, key, []byte("backup"))
			putBytes(t, store, ConfigKey(key), []byte("{}"))
		}
		putBytes(t, store, "backups/other.txt", []byte("x"))
		putBytes(t, store, "backups/oasa-x.part", []byte("x"))
		latest, err := Latest(ctx, store)
		if err != nil || latest.Key != keys[3] {
			t.Fatalf("%s: latest %v %v", name, latest, err)
		}
		deleted, err := Prune(ctx, store, 2, keys[0])
		if err != nil || len(deleted) != 1 || deleted[0] != keys[1] {
			t.Fatalf("%s: prune %v %v", name, deleted, err)
		}
		left, _ := ListAll(ctx, store, Prefix)
		names := map[string]bool{}
		for _, o := range left {
			names[o.Key] = true
		}
		if !names[keys[0]] || names[keys[1]] || names[ConfigKey(keys[1])] || !names["backups/other.txt"] || !names["backups/oasa-x.part"] {
			t.Fatalf("%s: left %v", name, names)
		}
	}
}

func TestRestore(t *testing.T) {
	ctx := context.Background()
	for name, store := range stores(t) {
		source := t.TempDir()
		sampleDatabase(t, filepath.Join(source, "data.db")).Close()
		var sealed bytes.Buffer
		raw, _ := os.ReadFile(filepath.Join(source, "data.db"))
		if err := Seal(&sealed, bytes.NewReader(raw), testKey); err != nil {
			t.Fatal(err)
		}
		key := Key(time.Now())
		putBytes(t, store, key, sealed.Bytes())

		storage := t.TempDir()
		got, err := Restore(ctx, store, "", storage, testKey)
		if err != nil || got != key {
			t.Fatalf("%s: restore %s %v", name, got, err)
		}
		info, err := os.Stat(filepath.Join(storage, "data.db"))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("%s: restored file %v %v", name, info, err)
		}
		var station string
		openDB(t, filepath.Join(storage, "data.db")).QueryRow(`SELECT name FROM stations`).Scan(&station)
		if station != "Known Radio" {
			t.Fatalf("%s: restored station %q", name, station)
		}
		if _, err := Restore(ctx, store, "", storage, testKey); !errors.Is(err, ErrDatabaseExists) {
			t.Fatalf("%s: existing database: %v", name, err)
		}
		walOnly := t.TempDir()
		os.WriteFile(filepath.Join(walOnly, "data.db-wal"), []byte("x"), 0600)
		if _, err := Restore(ctx, store, "", walOnly, testKey); err == nil {
			t.Fatalf("%s: wal without database accepted", name)
		}
		empty := t.TempDir()
		if _, err := Restore(ctx, store, key, empty, testKey+"wrong"); !errors.Is(err, ErrWrongKey) {
			t.Fatalf("%s: wrong key: %v", name, err)
		}
		if entries, _ := os.ReadDir(empty); len(entries) != 0 {
			t.Fatalf("%s: temp files left: %v", name, entries)
		}
		// A correctly encrypted file that is not gzip.
		var bad bytes.Buffer
		if err := Seal(&bad, bytes.NewReader([]byte("not a database")), testKey); err != nil {
			t.Fatal(err)
		}
		badKey := Key(time.Now().Add(time.Hour))
		putBytes(t, store, badKey, bad.Bytes())
		if _, err := Restore(ctx, store, badKey, empty, testKey); err == nil {
			t.Fatalf("%s: corrupt database accepted", name)
		}
		if entries, _ := os.ReadDir(empty); len(entries) != 0 {
			t.Fatalf("%s: temp files left after corrupt backup: %v", name, entries)
		}
	}
}
