package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"onlineaudiostreamarchiver/internal/server"
)

// resolveDir returns the absolute path of dir with symbolic links
// resolved; a directory that does not exist yet is resolved through its
// parent.
func resolveDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("the parent directory of %s does not exist", abs)
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}

// inside reports whether path is dir or below it.
func inside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// moveStorage copies the stopped service's data directory to newDir and
// verifies the copy (oasa move-storage NEWDIR).
func moveStorage(ctx context.Context, cfg config, newDir string, out io.Writer) (result error) {
	oldRoot, err := resolveDir(cfg.storage)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(oldRoot, "data.db")); err != nil {
		return fmt.Errorf("%s has no OASA database", oldRoot)
	}
	if to, moved, err := server.MovedTo(oldRoot); err != nil {
		return err
	} else if moved {
		return fmt.Errorf("%s was already moved to %s", oldRoot, to)
	}
	newRoot, err := resolveDir(newDir)
	if err != nil {
		return err
	}
	if newRoot == oldRoot || inside(newRoot, oldRoot) || inside(oldRoot, newRoot) {
		return errors.New("the new directory must not be the old one, inside it, or contain it")
	}
	if entries, err := os.ReadDir(newRoot); err == nil {
		from, resuming, err := server.MoveInProgress(newRoot)
		if err != nil {
			return err
		}
		if resuming && from != oldRoot {
			return fmt.Errorf("%s holds an unfinished move from %s", newRoot, from)
		}
		if !resuming {
			for _, entry := range entries {
				if !strings.HasPrefix(entry.Name(), ".oasa-process-lock.db") {
					return fmt.Errorf("%s is not empty", newRoot)
				}
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	oldLock, err := server.AcquireLock(oldRoot)
	if err != nil {
		return fmt.Errorf("stop the service first: %w", err)
	}
	defer func() { result = errors.Join(result, server.ReleaseLock(oldLock)) }()
	newLock, err := server.AcquireLock(newRoot)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, server.ReleaseLock(newLock)) }()
	files, bytes, err := server.StorageSize(oldRoot)
	if err != nil {
		return err
	}
	dbInfo, err := os.Stat(filepath.Join(oldRoot, "data.db"))
	if err != nil {
		return err
	}
	need := uint64(float64(bytes)*1.05) + uint64(dbInfo.Size())
	if free, err := server.FreeSpace(newRoot); err == nil && free < need {
		return fmt.Errorf("not enough free space in %s: %d bytes needed, %d free", newRoot, need, free)
	}
	fmt.Fprintf(out, "Copying %d files (%d bytes) from %s to %s\n", files, bytes, oldRoot, newRoot)
	if err := server.WriteMoveInProgress(oldRoot, newRoot); err != nil {
		return err
	}
	copied := 0
	report, err := server.CopyStorageTree(ctx, oldRoot, newRoot, func(path string, _ int64) {
		copied++
		if copied%500 == 0 {
			fmt.Fprintf(out, "  copied %d files\n", copied)
		}
	})
	if err != nil {
		return fmt.Errorf("copy: %w (run the command again to resume)", err)
	}
	oldDB, err := server.OpenDatabase(ctx, oldRoot)
	if err != nil {
		return err
	}
	err = server.SnapshotDatabase(ctx, oldDB, filepath.Join(newRoot, "data.db"))
	err = errors.Join(err, oldDB.Close())
	if err != nil {
		return err
	}
	newDB, err := server.OpenDatabase(ctx, newRoot)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, newDB.Close()) }()
	// The configured path, not oldRoot: some stored paths have that form.
	if report.RewrittenRows, report.OutsidePrefix, err = server.RewriteStoragePaths(ctx, newDB, cfg.storage, newRoot); err != nil {
		return err
	}
	fmt.Fprintf(out, "Verifying the copy (SHA-256 of every file)\n")
	verified := 0
	if err := server.VerifyStorageCopy(ctx, cfg.storage, newRoot, newDB, func(string, int64) {
		verified++
		if verified%500 == 0 {
			fmt.Fprintf(out, "  verified %d files\n", verified)
		}
	}); err != nil {
		return fmt.Errorf("verification failed, the old directory is unchanged: %w", err)
	}
	for table, n := range report.OutsidePrefix {
		fmt.Fprintf(out, "Note: %d rows of %s point outside the old directory and were not changed\n", n, table)
	}
	if err := server.WriteCLIAudit(ctx, newDB, "storage.move", newRoot, map[string]any{"from": oldRoot, "to": newRoot,
		"files": report.Files, "bytes": report.Bytes, "rewritten_rows": report.RewrittenRows, "outside_prefix": report.OutsidePrefix}); err != nil {
		return err
	}
	if err := server.WriteMoveMarkers(oldRoot, newRoot, report); err != nil {
		return err
	}
	fmt.Fprintf(out, `The data directory was copied and verified.
Next steps:
  1. Set OASA_STORAGE=%s (for example in oasa.env).
  2. Start the service and check the archive.
  3. Delete the old copy with: oasa delete-old-storage %s
The old directory refuses to start until it is deleted.
`, newRoot, oldRoot)
	return nil
}

// deleteOldStorage deletes the old copy after a move, once its path is
// typed again (oasa delete-old-storage OLDDIR).
func deleteOldStorage(ctx context.Context, cfg config, oldDir string, in io.Reader, out io.Writer) (result error) {
	newRoot, err := resolveDir(cfg.storage)
	if err != nil {
		return err
	}
	oldRoot, err := resolveDir(oldDir)
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	if oldRoot == "/" || oldRoot == filepath.Clean(home) || oldRoot == newRoot || inside(newRoot, oldRoot) {
		return errors.New("refusing to delete this directory")
	}
	from, ok, err := server.MovedFrom(newRoot)
	if err != nil {
		return err
	}
	if !ok || from != oldRoot {
		return fmt.Errorf("OASA_STORAGE (%s) was not moved from %s", newRoot, oldRoot)
	}
	to, ok, err := server.MovedTo(oldRoot)
	if err != nil {
		return err
	}
	if !ok || to != newRoot {
		return fmt.Errorf("%s was not moved to %s", oldRoot, newRoot)
	}
	newLock, err := server.AcquireLock(newRoot)
	if err != nil {
		return fmt.Errorf("stop the service first: %w", err)
	}
	defer func() { result = errors.Join(result, server.ReleaseLock(newLock)) }()
	oldLock, err := server.AcquireLock(oldRoot)
	if err != nil {
		return err
	}
	locked := true
	defer func() {
		if locked {
			result = errors.Join(result, server.ReleaseLock(oldLock))
		}
	}()
	// Quick check: every file of the old copy is in the new one.
	err = filepath.WalkDir(oldRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(oldRoot, path)
		top := strings.Split(filepath.ToSlash(rel), "/")[0]
		if strings.HasPrefix(top, "data.db") || strings.HasPrefix(top, ".oasa-") || top == ".backup" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		copyInfo, err := os.Stat(filepath.Join(newRoot, rel))
		if err != nil || copyInfo.Size() != info.Size() {
			return fmt.Errorf("%s is missing or different in %s; the old copy is kept", rel, newRoot)
		}
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Type the full old directory path to delete it permanently: ")
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	typed := strings.TrimRight(line, "\r\n")
	if typed != oldDir && typed != oldRoot {
		return errors.New("the typed path does not match; nothing was deleted")
	}
	locked = false
	if err := server.ReleaseLock(oldLock); err != nil {
		return err
	}
	doomed := oldRoot + ".oasa-deleting"
	if err := os.Rename(oldRoot, doomed); err != nil {
		return err
	}
	if err := os.RemoveAll(doomed); err != nil {
		return err
	}
	db, err := server.OpenDatabase(ctx, newRoot)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	fmt.Fprintf(out, "Deleted %s\n", oldRoot)
	return server.WriteCLIAudit(ctx, db, "storage.delete_old", oldRoot, map[string]any{"deleted": oldRoot})
}
