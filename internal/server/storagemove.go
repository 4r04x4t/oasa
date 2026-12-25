package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Offline move of the data directory (oasa move-storage NEWDIR). The
// service must be stopped: the caller holds the process lock of both
// directories. Files are copied with fsync, the database is snapshotted
// with VACUUM INTO, absolute paths are rewritten in the new database only,
// and every copied file is checked by SHA-256. The old directory gets a
// marker that stops the service from starting on it again.

const (
	movedToMarker    = ".oasa-moved-to.json"
	movedFromMarker  = ".oasa-moved-from.json"
	moveInProgress   = ".oasa-move-in-progress.json"
	storageLockName  = ".oasa-process-lock.db"
	storageDatabase  = "data.db"
	storageBackupDir = ".backup"
)

// StorageMoveReport describes a data directory move.
type StorageMoveReport struct {
	Files            int              `json:"files"`
	Bytes            int64            `json:"bytes"`
	RewrittenRows    map[string]int64 `json:"rewritten_rows"`
	OutsidePrefix    map[string]int64 `json:"outside_prefix"`
	SettingsWarnings []string         `json:"settings_warnings,omitempty"`
}

// MoveMarker is the content of the move marker files.
type MoveMarker struct {
	From  string `json:"from,omitempty"`
	To    string `json:"to,omitempty"`
	At    string `json:"at"`
	Files int    `json:"files"`
	Bytes int64  `json:"bytes"`
}

// skipInStorageCopy reports whether a top-level entry of the data
// directory is not copied: the database (snapshotted separately), the
// process lock, move markers and the temporary backup snapshot.
func skipInStorageCopy(rel string) bool {
	top := strings.Split(filepath.ToSlash(rel), "/")[0]
	return top == storageDatabase || top == storageDatabase+"-wal" || top == storageDatabase+"-shm" || top == storageDatabase+"-journal" ||
		strings.HasPrefix(top, storageLockName) || top == movedToMarker || top == movedFromMarker || top == moveInProgress ||
		strings.HasPrefix(top, ".oasa-move-") || top == storageBackupDir
}

// walkStorage calls fn for every regular file to copy, with its path
// relative to root. Symbolic links and special files are refused.
func walkStorage(root string, fn func(rel string, info fs.FileInfo) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if skipInStorageCopy(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return fn(rel, info)
		case info.Mode().IsRegular():
			return fn(rel, info)
		default:
			return fmt.Errorf("%s is not a regular file or directory; move it away first", rel)
		}
	})
}

// StorageSize returns the number and total size of the files to copy.
func StorageSize(root string) (int, int64, error) {
	files, bytes := 0, int64(0)
	err := walkStorage(root, func(_ string, info fs.FileInfo) error {
		if info.Mode().IsRegular() {
			files++
			bytes += info.Size()
		}
		return nil
	})
	return files, bytes, err
}

// isStorageCopy reports whether dst already is the copy of a file with this
// size and modification time, so that a resumed copy keeps it.
func isStorageCopy(dst string, info fs.FileInfo) bool {
	existing, err := os.Lstat(dst)
	return err == nil && existing.Mode().IsRegular() && existing.Size() == info.Size() && existing.ModTime().Equal(info.ModTime())
}

// StorageBytesToCopy returns the size of the files that CopyStorageTree
// still has to write; an interrupted copy left the others in newRoot.
func StorageBytesToCopy(oldRoot, newRoot string) (int64, error) {
	bytes := int64(0)
	err := walkStorage(oldRoot, func(rel string, info fs.FileInfo) error {
		if info.Mode().IsRegular() && !isStorageCopy(filepath.Join(newRoot, rel), info) {
			bytes += info.Size()
		}
		return nil
	})
	return bytes, err
}

// CopyStorageTree copies the data directory except the database. A file
// that already exists with the same size and modification time is kept,
// so an interrupted copy resumes.
func CopyStorageTree(ctx context.Context, oldRoot, newRoot string, progress func(path string, bytes int64)) (StorageMoveReport, error) {
	report := StorageMoveReport{RewrittenRows: map[string]int64{}, OutsidePrefix: map[string]int64{}}
	var dirs []string
	err := walkStorage(oldRoot, func(rel string, info fs.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		dst := filepath.Join(newRoot, rel)
		if info.IsDir() {
			dirs = append(dirs, rel)
			return os.MkdirAll(dst, 0700)
		}
		if isStorageCopy(dst, info) {
			report.Files++
			report.Bytes += info.Size()
			return nil
		}
		if err := copyFileSynced(filepath.Join(oldRoot, rel), dst); err != nil {
			return err
		}
		report.Files++
		report.Bytes += info.Size()
		if progress != nil {
			progress(rel, info.Size())
		}
		return nil
	})
	if err != nil {
		return report, err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncDirectory(filepath.Join(newRoot, dirs[i])); err != nil {
			return report, err
		}
	}
	return report, syncDirectory(newRoot)
}

// SnapshotDatabase writes a consistent copy of the database to newPath.
func SnapshotDatabase(ctx context.Context, oldDB *sql.DB, newPath string) error {
	if err := os.Remove(newPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(newPath + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if _, err := oldDB.ExecContext(ctx, `VACUUM INTO ?`, newPath); err != nil {
		return fmt.Errorf("database snapshot: %w", err)
	}
	return nil
}

// rootPrefixes are the forms of a directory as stored paths may use it: as
// configured, absolute, and with symbolic links resolved (always the last).
func rootPrefixes(root string) []string {
	var out []string
	seen := map[string]bool{}
	configured := func(path string) (string, error) { return filepath.Clean(path), nil }
	resolved := func(path string) (string, error) {
		path, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(path)
	}
	for _, f := range []func(string) (string, error){configured, filepath.Abs, resolved} {
		if p, err := f(root); err == nil {
			p = strings.TrimSuffix(p, string(filepath.Separator)) + string(filepath.Separator)
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// movedPathColumns are the absolute path columns of the database.
var movedPathColumns = []struct{ table, column string }{
	{"segments", "filepath"}, {"export_jobs", "output_path"}, {"go_daily_archive_files", "path"},
	{"go_retention_deletions", "filepath"}, {"go_destination_uploads", "path"}, {"go_archive_index_files", "path"},
	{"go_telegram_documents", "path"},
}

// RewriteStoragePaths rewrites absolute paths under oldRoot to newRoot in
// one transaction and counts the rows outside oldRoot, which are left as
// they are. oldRoot is the directory as it was configured, because some
// paths are stored in that form.
func RewriteStoragePaths(ctx context.Context, db *sql.DB, oldRoot, newRoot string) (map[string]int64, map[string]int64, error) {
	rewritten, outside := map[string]int64{}, map[string]int64{}
	newPrefix := rootPrefixes(newRoot)
	if len(newPrefix) == 0 {
		return nil, nil, errors.New("the new directory cannot be resolved")
	}
	target := newPrefix[len(newPrefix)-1]
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	olds := rootPrefixes(oldRoot)
	for _, c := range movedPathColumns {
		if exists, err := tableExists(ctx, tx, c.table); err != nil {
			return nil, nil, err
		} else if !exists {
			continue
		}
		for _, old := range olds {
			n, err := rewritePrefix(ctx, tx, c.table, c.column, "1=1", old, target)
			if err != nil {
				return nil, nil, err
			}
			rewritten[c.table] += n
		}
		var n int64
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE COALESCE(%s,'')!='' AND substr(%s,1,length(?))!=?`,
			c.table, c.column, c.column), target, target).Scan(&n); err != nil {
			return nil, nil, err
		}
		if n > 0 {
			outside[c.table] = n
		}
	}
	return rewritten, outside, tx.Commit()
}

func fileSHA256(path string) ([32]byte, error) {
	var out [32]byte
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return out, err
	}
	copy(out[:], h.Sum(nil))
	return out, nil
}

// VerifyStorageCopy checks the copy: every file has the same SHA-256, the
// new database passes integrity_check and has no path below oldRoot (as
// configured) left, and every completed segment of the new database exists
// under newRoot with its indexed size.
func VerifyStorageCopy(ctx context.Context, oldRoot, newRoot string, db *sql.DB, progress func(path string, bytes int64)) error {
	olds := rootPrefixes(oldRoot)
	err := walkStorage(olds[len(olds)-1], func(rel string, info fs.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		a, err := fileSHA256(filepath.Join(olds[len(olds)-1], rel))
		if err != nil {
			return err
		}
		b, err := fileSHA256(filepath.Join(newRoot, rel))
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		if a != b {
			return fmt.Errorf("%s differs from the original", rel)
		}
		if progress != nil {
			progress(rel, info.Size())
		}
		return nil
	})
	if err != nil {
		return err
	}
	var check string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return fmt.Errorf("database integrity check: %s", check)
	}
	for _, c := range movedPathColumns {
		if err := noPathUnder(ctx, db, c.table, c.column, olds); err != nil {
			return err
		}
	}
	return checkIndexedRecordings(ctx, newRoot, db, nil)
}

// checkIndexedRecordings checks that every completed segment of the database
// that lies under root exists with its indexed size. ignore, when given,
// decides about a file that does not, by its path relative to root.
func checkIndexedRecordings(ctx context.Context, root string, db *sql.DB, ignore func(rel string, size int64) bool) error {
	prefixes := rootPrefixes(root)
	target := prefixes[len(prefixes)-1]
	rows, err := db.QueryContext(ctx, `SELECT g.filepath,COALESCE(g.size_bytes,0) FROM segments g
		LEFT JOIN go_segment_offloads o ON o.segment_id=g.id
		WHERE g.status='completed' AND COALESCE(o.local_state,'present') NOT IN ('removed','removing')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		var size int64
		if err := rows.Scan(&path, &size); err != nil {
			return err
		}
		if !strings.HasPrefix(path, target) {
			continue
		}
		info, err := os.Stat(path)
		if err == nil && (size <= 0 || info.Size() == size) || ignore != nil && ignore(strings.TrimPrefix(path, target), size) {
			continue
		}
		if err != nil {
			return fmt.Errorf("recording %s is missing in %s", filepath.Base(path), root)
		}
		return fmt.Errorf("recording %s has another size in %s", filepath.Base(path), root)
	}
	return rows.Err()
}

// noPathUnder fails when a stored path starts with one of the prefixes. The
// paths are compared here and not by SQLite, so that this check does not
// share an error with the rewrite.
func noPathUnder(ctx context.Context, db *sql.DB, table, column string, prefixes []string) error {
	if exists, err := tableExists(ctx, db, table); err != nil || !exists {
		return err
	}
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT COALESCE(%s,'') FROM %s`, column, table))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return err
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(path, prefix) {
				return fmt.Errorf("a path of %s in the new database still points to the old directory", table)
			}
		}
	}
	return rows.Err()
}

func writeMarker(path string, marker MoveMarker) error {
	data, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(data, '\n'))
}

// ReadMoveMarker reads a marker file.
func ReadMoveMarker(path string) (MoveMarker, bool, error) {
	var marker MoveMarker
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return marker, false, nil
	}
	if err != nil {
		return marker, false, err
	}
	if err := json.Unmarshal(data, &marker); err != nil {
		return marker, false, fmt.Errorf("%s is not readable: %w", filepath.Base(path), err)
	}
	return marker, true, nil
}

// WriteMoveInProgress marks newRoot as the target of an unfinished move.
func WriteMoveInProgress(oldRoot, newRoot string) error {
	return writeMarker(filepath.Join(newRoot, moveInProgress), MoveMarker{From: oldRoot, At: time.Now().UTC().Format(time.RFC3339)})
}

// MoveInProgress returns the source of an unfinished move into root.
func MoveInProgress(root string) (string, bool, error) {
	marker, ok, err := ReadMoveMarker(filepath.Join(root, moveInProgress))
	return marker.From, ok, err
}

// WriteMoveMarkers finishes a move: the old directory points to the new
// one (and refuses to start), the new one remembers where it came from.
func WriteMoveMarkers(oldRoot, newRoot string, report StorageMoveReport) error {
	at := time.Now().UTC().Format(time.RFC3339)
	if err := writeMarker(filepath.Join(newRoot, movedFromMarker), MoveMarker{From: oldRoot, At: at, Files: report.Files, Bytes: report.Bytes}); err != nil {
		return err
	}
	if err := writeMarker(filepath.Join(oldRoot, movedToMarker), MoveMarker{To: newRoot, At: at, Files: report.Files, Bytes: report.Bytes}); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(newRoot, moveInProgress)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncDirectory(newRoot)
}

// MovedTo reports whether storage was moved away by move-storage.
func MovedTo(storage string) (string, bool, error) {
	marker, ok, err := ReadMoveMarker(filepath.Join(storage, movedToMarker))
	return marker.To, ok, err
}

// MovedFrom returns where storage was moved from.
func MovedFrom(storage string) (string, bool, error) {
	marker, ok, err := ReadMoveMarker(filepath.Join(storage, movedFromMarker))
	return marker.From, ok, err
}

// CheckOldStorage returns why the old copy of a finished move must be kept.
// The service may have changed and removed files in newRoot since the move,
// so the two trees are not compared: the old copy was verified by the move
// and must only have nothing added since, and a recording that the database
// of newRoot (db) lists must not be left in the old copy alone.
func CheckOldStorage(ctx context.Context, oldRoot, newRoot string, db *sql.DB) error {
	marker, ok, err := ReadMoveMarker(filepath.Join(oldRoot, movedToMarker))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s has no move marker", oldRoot)
	}
	files, bytes, err := StorageSize(oldRoot)
	if err != nil {
		return err
	}
	// An interrupted deletion leaves fewer files.
	if files > marker.Files || bytes > marker.Bytes {
		return fmt.Errorf("%s has %d files (%d bytes), but %d (%d bytes) were moved", oldRoot, files, bytes, marker.Files, marker.Bytes)
	}
	return checkIndexedRecordings(ctx, newRoot, db, func(rel string, size int64) bool {
		info, err := os.Lstat(filepath.Join(oldRoot, rel))
		return err != nil || !info.Mode().IsRegular() || size > 0 && info.Size() != size
	})
}

// DeleteOldStorage deletes the contents of a moved data directory. The move
// marker goes last, so the service never starts on a half-deleted copy and
// an interrupted deletion can be repeated. It reports whether the directory
// itself is gone too: it stays when its parent is not writable or when it is
// a mount point.
func DeleteOldStorage(oldRoot string) (bool, error) {
	entries, err := os.ReadDir(oldRoot)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.Name() == movedToMarker {
			continue
		}
		if err := os.RemoveAll(filepath.Join(oldRoot, entry.Name())); err != nil {
			return false, err
		}
	}
	if err := os.Remove(filepath.Join(oldRoot, movedToMarker)); err != nil {
		return false, err
	}
	return os.Remove(oldRoot) == nil, nil
}

// FreeSpace is the free space of the file system holding path.
func FreeSpace(path string) (uint64, error) {
	free, _, err := diskSpace(path)
	return free, err
}

// cliActor names the machine a command was run on in the audit log.
func cliActor() string {
	if name, err := os.Hostname(); err == nil && name != "" {
		return "cli@" + name
	}
	return "cli"
}

// WriteCLIAudit appends a 'cli' audit row.
func WriteCLIAudit(ctx context.Context, db *sql.DB, action, object string, details map[string]any) error {
	return writeAudit(ctx, db, time.Now(), auditEntry{ActorKind: "cli", Actor: cliActor(), Action: action, ObjectKind: "storage",
		ObjectID: object, Outcome: "completed", Details: details})
}
