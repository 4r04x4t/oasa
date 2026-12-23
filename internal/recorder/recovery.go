package recorder

import (
	"context"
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
			if err := indexManifest(ctx, w.DB, root, station.ID, path, w.ffprobe(), nil, w.finalizer(nil)); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", entry.Name(), err))
			}
			if err := salvageRun(ctx, w.DB, root, station.ID, path, w.ffmpeg(), w.ffprobe()); err != nil {
				failures = append(failures, fmt.Errorf("%s salvage: %w", entry.Name(), err))
			}
			return filepath.SkipDir
		}
		return nil
	})
	return errors.Join(append(failures, err)...)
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
