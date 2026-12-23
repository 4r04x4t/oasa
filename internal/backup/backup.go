package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/destination"

	_ "github.com/mattn/go-sqlite3"
)

// Prefix is the folder of the backups under a destination's own prefix.
const Prefix = "backups/"

var (
	keyPattern       = regexp.MustCompile(`^backups/oasa-[0-9]{8}T[0-9]{6}Z\.sqlite\.gz\.enc$`)
	configKeyPattern = regexp.MustCompile(`^backups/oasa-[0-9]{8}T[0-9]{6}Z\.config\.json$`)
)

// ErrNoBackup is returned when the destination holds no backup.
var ErrNoBackup = errors.New("no backup found")

// ErrDatabaseExists is returned when a restore would replace a database.
var ErrDatabaseExists = errors.New("a database already exists; it is never replaced by a restore")

// Key is the object name of a backup made at t.
func Key(t time.Time) string {
	return "backups/oasa-" + t.UTC().Format("20060102T150405Z") + ".sqlite.gz.enc"
}

// ConfigKey is the configuration export stored next to the backup key.
func ConfigKey(key string) string {
	return strings.TrimSuffix(key, ".sqlite.gz.enc") + ".config.json"
}

// IsKey reports whether key names a database backup.
func IsKey(key string) bool { return keyPattern.MatchString(key) }

// IsConfigKey reports whether key names a configuration export.
func IsConfigKey(key string) bool { return configKeyPattern.MatchString(key) }

func randomName() (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// Snapshot writes a consistent copy of the live database with VACUUM INTO
// into dir, which must be absolute. It returns the copy's path, SHA-256 and
// size. WAL writers continue meanwhile.
func Snapshot(ctx context.Context, db *sql.DB, dir string) (string, string, int64, error) {
	if !filepath.IsAbs(dir) {
		return "", "", 0, errors.New("the snapshot folder must be absolute")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", 0, err
	}
	name, err := randomName()
	if err != nil {
		return "", "", 0, err
	}
	path := filepath.Join(dir, "snap-"+name+".db")
	if filepath.Dir(path) != filepath.Clean(dir) {
		return "", "", 0, errors.New("invalid snapshot path")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", "", 0, err
	}
	_, err = conn.ExecContext(ctx, "VACUUM INTO '"+strings.ReplaceAll(path, "'", "''")+"'")
	conn.Close()
	if err != nil {
		os.Remove(path)
		return "", "", 0, fmt.Errorf("snapshot: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		os.Remove(path)
		return "", "", 0, err
	}
	sum, size, err := FileSHA256(path)
	if err != nil {
		os.Remove(path)
		return "", "", 0, err
	}
	return path, sum, size, nil
}

// FileSHA256 returns the SHA-256 and size of a file.
func FileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func openReadOnly(path string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	return sql.Open("sqlite3", u.String()+"?mode=ro&_query_only=1")
}

// Digest is a SHA-256 over the contents of every table of the database
// file at path, except the excluded tables, sqlite_sequence and the full-text
// index (it is derived, and an FTS5 table cannot be read by a binary built
// without FTS5). It decides whether a database changed since the last backup,
// ignoring the backup history itself.
func Digest(ctx context.Context, path string, exclude ...string) (string, error) {
	db, err := openReadOnly(path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	skip := map[string]bool{"sqlite_sequence": true}
	for _, name := range exclude {
		skip[name] = true
	}
	rows, err := db.QueryContext(ctx, `SELECT name,sql FROM sqlite_master WHERE type='table' ORDER BY name`)
	if err != nil {
		return "", err
	}
	type table struct{ name, sql string }
	var tables []table
	for rows.Next() {
		var t table
		var ddl sql.NullString
		if err := rows.Scan(&t.name, &ddl); err != nil {
			rows.Close()
			return "", err
		}
		t.sql = ddl.String
		if !skip[t.name] && !strings.HasPrefix(t.name, "go_search_fts") {
			tables = append(tables, t)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", err
	}
	h := sha256.New()
	for _, t := range tables {
		fmt.Fprintf(h, "table %q %q\n", t.name, t.sql)
		quoted := `"` + strings.ReplaceAll(t.name, `"`, `""`) + `"`
		order := " ORDER BY rowid"
		if strings.Contains(strings.ToUpper(t.sql), "WITHOUT ROWID") {
			order = " ORDER BY 1"
		}
		data, err := db.QueryContext(ctx, "SELECT * FROM "+quoted+order)
		if err != nil {
			return "", err
		}
		columns, err := data.Columns()
		if err != nil {
			data.Close()
			return "", err
		}
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		for data.Next() {
			if err := data.Scan(pointers...); err != nil {
				data.Close()
				return "", err
			}
			for _, v := range values {
				switch v := v.(type) {
				case []byte:
					fmt.Fprintf(h, "b%d:%x;", len(v), v)
				case string:
					fmt.Fprintf(h, "s%d:%s;", len(v), v)
				case nil:
					h.Write([]byte("n;"))
				default:
					fmt.Fprintf(h, "%T:%v;", v, v)
				}
			}
			h.Write([]byte("\n"))
		}
		if err := errors.Join(data.Err(), data.Close()); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ListAll returns every object under prefix, following pages.
func ListAll(ctx context.Context, store destination.Store, prefix string) ([]destination.Object, error) {
	var all []destination.Object
	after := ""
	for page := 0; page < 10000; page++ {
		objects, next, err := store.List(ctx, prefix, after, 1000)
		if err != nil {
			return nil, err
		}
		all = append(all, objects...)
		if next == "" {
			return all, nil
		}
		after = next
	}
	return nil, errors.New("too many objects")
}

func newest(ctx context.Context, store destination.Store, match func(string) bool) (destination.Object, error) {
	objects, err := ListAll(ctx, store, Prefix)
	if err != nil {
		return destination.Object{}, err
	}
	var best destination.Object
	for _, o := range objects {
		if match(o.Key) && o.Key > best.Key {
			best = o
		}
	}
	if best.Key == "" {
		return best, ErrNoBackup
	}
	return best, nil
}

// Latest returns the newest database backup at the destination; other
// objects under backups/ are ignored.
func Latest(ctx context.Context, store destination.Store) (destination.Object, error) {
	return newest(ctx, store, IsKey)
}

// LatestConfig returns the newest configuration export.
func LatestConfig(ctx context.Context, store destination.Store) (destination.Object, error) {
	return newest(ctx, store, IsConfigKey)
}

// Prune deletes all but the newest keep backups (at least 2), never the
// protect key and never objects that are not OASA backups. The
// configuration export of a deleted backup is deleted with it.
func Prune(ctx context.Context, store destination.Store, keep int, protect string) ([]string, error) {
	keep = max(keep, 2)
	objects, err := ListAll(ctx, store, Prefix)
	if err != nil {
		return nil, err
	}
	var keys []string
	configs := map[string]bool{}
	for _, o := range objects {
		switch {
		case IsKey(o.Key):
			keys = append(keys, o.Key)
		case IsConfigKey(o.Key):
			configs[o.Key] = true
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	var deleted []string
	var failures []error
	for i, key := range keys {
		if i < keep || key == protect {
			continue
		}
		if err := store.Delete(ctx, key); err != nil {
			failures = append(failures, err)
			continue
		}
		deleted = append(deleted, key)
		if config := ConfigKey(key); configs[config] {
			if err := store.Delete(ctx, config); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return deleted, errors.Join(failures...)
}

// ParseRestoreFrom reads OASA_RESTORE_FROM: "<destination>" (the newest
// backup), "<destination>:<backups/... key>", or "<destination>:config"
// (only the newest configuration export). Destinations are s3 or ftp.
func ParseRestoreFrom(value string) (string, string, error) {
	value = strings.TrimSpace(value)
	dest, key, hasKey := strings.Cut(value, ":")
	if dest != destination.NameS3 && dest != destination.NameFTP {
		return "", "", errors.New("OASA_RESTORE_FROM must be s3 or ftp, optionally followed by :backups/oasa-….sqlite.gz.enc, a .config.json key or :config")
	}
	if !hasKey {
		return dest, "", nil
	}
	if key != "config" && !IsKey(key) && !IsConfigKey(key) {
		return "", "", errors.New("OASA_RESTORE_FROM must be s3 or ftp, optionally followed by :backups/oasa-….sqlite.gz.enc, a .config.json key or :config")
	}
	return dest, key, nil
}

// FetchConfig downloads a configuration export (at most 16 MiB). key ""
// or "config" means the newest.
func FetchConfig(ctx context.Context, store destination.Store, key string) ([]byte, string, error) {
	if key == "" || key == "config" {
		o, err := LatestConfig(ctx, store)
		if err != nil {
			return nil, "", err
		}
		key = o.Key
	}
	if !IsConfigKey(key) {
		return nil, "", errors.New("not a configuration export")
	}
	var buf limitedBuffer
	buf.limit = 16 << 20
	if _, err := store.Get(ctx, key, &buf); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), key, nil
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		return 0, errors.New("the configuration export is too large")
	}
	return b.Buffer.Write(p)
}

// DatabaseMissing reports whether storage has no database file. An empty
// file or a WAL or shared-memory file without a database is refused, because
// it may be in use or belong to a database that was moved away.
func DatabaseMissing(storage string) (bool, error) {
	path := filepath.Join(storage, "data.db")
	info, err := os.Stat(path)
	switch {
	case err == nil && info.Size() > 0:
		return false, nil
	case err == nil:
		return false, errors.New("empty data.db exists; inspect it before restoring")
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return false, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); err == nil {
			return false, fmt.Errorf("data.db%s exists without a database; move it away before restoring", suffix)
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("inspect data.db%s: %w", suffix, err)
		}
	}
	return true, nil
}

// Restore downloads the backup key (the newest when key is ""), decrypts
// it, checks it and moves it into place as <storage>/data.db. It never
// replaces an existing database and does not open the server schema; the
// caller applies its own fixups.
func Restore(ctx context.Context, store destination.Store, key, storage, passphrase string) (string, error) {
	storage, err := filepath.Abs(storage)
	if err != nil {
		return "", err
	}
	missing, err := DatabaseMissing(storage)
	if err != nil {
		return "", err
	}
	if !missing {
		return "", ErrDatabaseExists
	}
	if key == "" {
		o, err := Latest(ctx, store)
		if err != nil {
			return "", err
		}
		key = o.Key
	}
	if !IsKey(key) {
		return "", errors.New("not a database backup")
	}
	if err := os.MkdirAll(storage, 0700); err != nil {
		return "", err
	}
	name, err := randomName()
	if err != nil {
		return "", err
	}
	sealed := filepath.Join(storage, ".restore-"+name+".enc")
	plain := filepath.Join(storage, ".restore-"+name+".db")
	defer os.Remove(sealed)
	ok := false
	defer func() {
		if !ok {
			os.Remove(plain)
		}
	}()
	if err := download(ctx, store, key, sealed); err != nil {
		return "", err
	}
	in, err := os.Open(sealed)
	if err != nil {
		return "", err
	}
	out, err := os.OpenFile(plain, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		in.Close()
		return "", err
	}
	err = Unseal(out, in, passphrase)
	in.Close()
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if err := ValidateDatabase(ctx, plain); err != nil {
		return "", err
	}
	// Check again just before moving it into place.
	if missing, err := DatabaseMissing(storage); err != nil || !missing {
		if err == nil {
			err = ErrDatabaseExists
		}
		return "", err
	}
	if err := PublishRestoredDatabase(plain, filepath.Join(storage, "data.db")); err != nil {
		return "", err
	}
	ok = true
	return key, syncDir(storage)
}

// PublishRestoredDatabase publishes a staged database without replacing a
// destination. Both paths must be on the same filesystem.
func PublishRestoredDatabase(plain, target string) error {
	if err := os.Link(plain, target); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrDatabaseExists
		}
		return fmt.Errorf("publish restored database without overwrite: %w", err)
	}
	if err := os.Remove(plain); err != nil {
		return fmt.Errorf("database published but staging cleanup failed: %w", err)
	}
	return nil
}

func download(ctx context.Context, store destination.Store, key, path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = store.Get(ctx, key, f)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// ValidateDatabase checks SQLite integrity and requires the core OASA tables.
func ValidateDatabase(ctx context.Context, path string) error {
	db, err := openReadOnly(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&result); err != nil {
		return fmt.Errorf("the backup is not a readable database: %w", err)
	}
	if result != "ok" {
		return errors.New("the backup failed the database integrity check")
	}
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('segments','stations')`).Scan(&tables); err != nil {
		return err
	}
	if tables != 2 {
		return errors.New("the backup is not an OASA database")
	}
	return nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
