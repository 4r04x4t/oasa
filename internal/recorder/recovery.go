package recorder

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Recover indexes trusted completed segments from Go recording manifests and
// salvages the readable end of runs interrupted by a crash, kill or power
// loss. Call only while no recorder for this station is running.
func (w *Worker) Recover(ctx context.Context, station Station) error {
	if w.DB == nil || station.ID <= 0 || !safeSlug.MatchString(station.Slug) {
		return errors.New("invalid worker or station")
	}
	root, err := filepath.Abs(w.Root)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(root, station.Slug)); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	dir, err := archiveRoot(root, station.Slug)
	if err != nil {
		return err
	}
	var failures []error
	missing := 0
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() && path != dir && strings.HasPrefix(entry.Name(), "run-") {
			if empty, err := removeEmptyRun(path); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", entry.Name(), err))
			} else if empty {
				return filepath.SkipDir
			}
			if indexed, err := onlyIndexedAudio(ctx, w.DB, path); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", entry.Name(), err))
			} else if indexed {
				return filepath.SkipDir
			}
			gone, err := withoutMissing(indexManifest(ctx, w.DB, root, station.ID, path, w.ffprobe(), nil, w.finalizer(nil)))
			missing += gone
			if err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", entry.Name(), err))
			}
			if err := salvageRun(ctx, w.DB, root, station.ID, path, w.ffmpeg(), w.ffprobe()); err != nil {
				failures = append(failures, fmt.Errorf("%s salvage: %w", entry.Name(), err))
			}
			return filepath.SkipDir
		}
		return nil
	})
	if missing > 0 {
		w.logf("station %d recovery: %d recorded segments no longer have a file; there is nothing to index for them", station.ID, missing)
	}
	return errors.Join(append(failures, err)...)
}

// withoutMissing takes the segments that have no file out of an error of
// indexManifest and counts them. Such a segment was deleted, and a database
// that is new or was restored from an older backup does not know that: there
// is nothing left to index or to review.
func withoutMissing(err error) (int, error) {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return 0, err
	}
	missing := 0
	var others []error
	for _, failure := range joined.Unwrap() {
		if errors.Is(failure, errSegmentMissing) {
			missing++
		} else {
			others = append(others, failure)
		}
	}
	return missing, errors.Join(others...)
}

// onlyIndexedAudio reports whether dir has neither a time anchor nor audio
// that the database does not know. After a restore onto a new disk, segments
// downloaded from the offload storage lie like this in the directory of their
// run: there is nothing to recover from them.
func onlyIndexedAudio(ctx context.Context, db *sql.DB, dir string) (bool, error) {
	if _, err := os.Lstat(filepath.Join(dir, "run.json")); !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == salvageMarker || name == "segments.csv" || strings.HasPrefix(name, ".") {
			continue
		}
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM segments WHERE filepath=?`, filepath.Join(dir, name)).Scan(&rows); err != nil {
			return false, err
		}
		if rows == 0 {
			return false, nil
		}
	}
	return true, nil
}

// removeEmptyRun removes the directory of a run that never received audio (the
// stream was unreachable, so FFmpeg wrote nothing) and reports whether it did.
// A run with a time anchor, with audio or with any file it does not know is
// kept.
func removeEmptyRun(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return false, err
		}
		name := entry.Name()
		empty := info.Mode().IsRegular() && info.Size() == 0 && (name == "segments.csv" || segmentName.MatchString(name))
		if name != salvageMarker && !empty {
			return false, nil
		}
	}
	for _, entry := range entries {
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return false, err
		}
	}
	return true, os.Remove(dir)
}
