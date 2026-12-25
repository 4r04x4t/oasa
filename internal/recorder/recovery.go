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
	"sync"
	"sync/atomic"
)

// Recover indexes trusted completed segments from Go recording manifests and
// salvages the readable end of runs interrupted by a crash, kill or power
// loss. Call only while no recorder for this station is running.
func (w *Worker) Recover(ctx context.Context, station Station) error {
	root, dirs, listErr := w.runDirs(station)
	var failures []error
	missing := 0
	for _, dir := range dirs {
		if ctx.Err() != nil {
			break
		}
		gone, err := w.recoverRun(ctx, root, station.ID, dir)
		missing += gone
		failures = append(failures, err)
	}
	w.logMissing(station.ID, missing)
	return errors.Join(append(failures, listErr, ctx.Err())...)
}

// runDirs lists the directories of the station's runs.
func (w *Worker) runDirs(station Station) (root string, dirs []string, err error) {
	if w.DB == nil || station.ID <= 0 || !safeSlug.MatchString(station.Slug) {
		return "", nil, errors.New("invalid worker or station")
	}
	root, err = filepath.Abs(w.Root)
	if err != nil {
		return "", nil, err
	}
	if _, err := os.Stat(filepath.Join(root, station.Slug)); errors.Is(err, os.ErrNotExist) {
		return root, nil, nil
	} else if err != nil {
		return "", nil, err
	}
	dir, err := archiveRoot(root, station.Slug)
	if err != nil {
		return "", nil, err
	}
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() && path != dir && strings.HasPrefix(entry.Name(), "run-") {
			dirs = append(dirs, path)
			return filepath.SkipDir
		}
		return nil
	})
	return root, dirs, err
}

// recoverRun recovers one ended run and counts its segments that have no file.
func (w *Worker) recoverRun(ctx context.Context, root string, stationID int64, path string) (missing int, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%s: %w", filepath.Base(path), w.panicked(stationID, "recovery", p))
		}
	}()
	name := filepath.Base(path)
	var failures []error
	if empty, err := removeEmptyRun(path); err != nil {
		failures = append(failures, fmt.Errorf("%s: %w", name, err))
	} else if empty {
		return 0, nil
	}
	if indexed, err := onlyIndexedAudio(ctx, w.DB, path); err != nil {
		failures = append(failures, fmt.Errorf("%s: %w", name, err))
	} else if indexed {
		return 0, errors.Join(failures...)
	}
	missing, err = withoutMissing(indexManifest(ctx, w.DB, root, stationID, path, w.ffprobe(), nil, w.finalizer(nil)))
	if err != nil {
		failures = append(failures, fmt.Errorf("%s: %w", name, err))
	}
	if err := salvageRun(ctx, w.DB, root, stationID, path, w.ffmpeg(), w.ffprobe()); err != nil {
		failures = append(failures, fmt.Errorf("%s salvage: %w", name, err))
	}
	return missing, errors.Join(failures...)
}

func (w *Worker) logMissing(stationID int64, missing int) {
	if missing > 0 {
		w.logf("station %d recovery: %d recorded segments no longer have a file; there is nothing to index for them", stationID, missing)
	}
}

// recoverListed recovers the runs runDirs listed, beside a capture that may
// run meanwhile in a newer directory. report is told the outcome of the first
// pass. Runs that failed and have a time anchor are then retried like ended
// runs until they are indexed or retries ends; report(nil) follows when that
// leaves no failure.
func (w *Worker) recoverListed(ctx, retries context.Context, station Station, root string, dirs []string,
	listErr error, report func(error)) {
	var failures []error
	var again []string
	missing := 0
	for _, dir := range dirs {
		if ctx.Err() != nil {
			break
		}
		gone, err := w.recoverRun(ctx, root, station.ID, dir)
		missing += gone
		if err == nil {
			continue
		}
		failures = append(failures, err)
		if _, err := os.Lstat(filepath.Join(dir, "run.json")); err == nil {
			again = append(again, dir)
		}
	}
	w.logMissing(station.ID, missing)
	allRetried := listErr == nil && len(again) == len(failures)
	report(errors.Join(append(failures, listErr, ctx.Err())...))
	var wait sync.WaitGroup
	var left atomic.Int64
	left.Store(int64(len(again)))
	slot := make(chan struct{}, 1)
	for _, dir := range again {
		wait.Add(1)
		go func() {
			defer wait.Done()
			if w.retryEndedRun(retries, slot, root, station.ID, dir) && left.Add(-1) == 0 && allRetried {
				report(nil)
			}
		}()
	}
	wait.Wait()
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
