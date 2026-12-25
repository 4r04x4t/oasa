package recorder

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// salvageSlack bounds how far past the last durable media checkpoint a
// salvaged segment may extend. FFmpeg reports progress every 0.5 s, so the
// audio written after the last checkpoint is short; anything longer is not
// trusted for timing.
const salvageSlack = 2 * time.Second

const salvageMarker = "salvaged.json"

var salvageMuxers = map[string]string{".mp3": "mp3", ".aac": "adts", ".opus": "opus", ".ogg": "ogg", ".flac": "flac"}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}

func probeDuration(ctx context.Context, ffprobe, path string) (time.Duration, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	duration, err := archive.MeasureDuration(probeCtx, ffprobe, path)
	if err != nil {
		return 0, errors.New("salvaged segment has no valid duration")
	}
	return duration, nil
}

// remuxPartial copies the readable frames of an interrupted segment into a
// new, properly terminated file. The interrupted original is not modified.
func remuxPartial(ctx context.Context, ffmpeg, source, target string, limit time.Duration) error {
	muxer, ok := salvageMuxers[filepath.Ext(target)]
	if !ok {
		return fmt.Errorf("%s segments cannot be salvaged after an interruption", filepath.Ext(target))
	}
	temp := target + ".partial"
	defer os.Remove(temp)
	remuxCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(remuxCtx, ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-i", source, "-map", "0:a:0", "-c:a", "copy", "-t", strconv.FormatFloat(limit.Seconds(), 'f', 3, 64), "-f", muxer, temp)
	if err := cmd.Run(); err != nil {
		return errors.New("interrupted segment has no readable audio")
	}
	if err := syncFile(temp); err != nil {
		return err
	}
	if err := os.Link(temp, target); err != nil {
		return err
	}
	return syncDir(filepath.Dir(target))
}

func indexSalvaged(ctx context.Context, db *sql.DB, root string, stationID int64, path string, start time.Time,
	duration time.Duration, alignEnd bool, ffprobe, reason string) error {
	if err := syncFile(path); err != nil {
		return err
	}
	if err := archive.IndexManifestSegment(ctx, db, root, stationID, path, start, duration, alignEnd, ffprobe); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `INSERT INTO go_salvaged_segments(segment_id,reason,created_at)
		SELECT id,?,? FROM segments WHERE station_id=? AND filepath=? ON CONFLICT(segment_id) DO NOTHING`,
		reason, time.Now().UTC().Format(time.RFC3339Nano), stationID, path)
	if err != nil {
		return err
	}
	return errors.Join(clearIndexFailure(ctx, db, path), resolveDuplicate(ctx, db, stationID, path))
}

// salvageResult is the content of the marker of a salvaged run.
type salvageResult struct {
	Version  int      `json:"version"`
	Salvaged []string `json:"salvaged"`
	Skipped  string   `json:"skipped,omitempty"`
}

// salvageDone reports whether dir has been salvaged and the database knows
// what was salvaged. It does not know it after a restore from a backup made
// before the run ended, or when it is new: then the run is salvaged again,
// except for the files in gone, which were deleted since.
func salvageDone(ctx context.Context, db *sql.DB, dir string) (done bool, gone map[string]bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, salvageMarker))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	var result salvageResult
	if json.Unmarshal(data, &result) != nil {
		return false, nil, nil
	}
	gone = make(map[string]bool)
	unknown := false
	for _, name := range result.Salvaged {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			gone[name] = true
			continue
		} else if err != nil {
			return false, nil, err
		}
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM segments WHERE filepath=?`, path).Scan(&rows); err != nil {
			return false, nil, err
		}
		if rows > 0 {
			continue
		}
		removed, err := retentionRemoved(ctx, db, dir)
		if err != nil {
			return false, nil, err
		}
		unknown = unknown || !removed[name]
	}
	return !unknown, gone, nil
}

// salvageRun makes the tail of an ended run available after an interruption,
// a stream end or a stop. Three cases are handled:
//
//   - segments FFmpeg closed and listed, but which end after the last durable
//     checkpoint (normally the last segment of every run),
//   - a segment that ends further beyond the checkpoint, because the media
//     clock was no longer trusted (an HLS source that paused goes on with a
//     whole media segment): the audio up to the checkpoint is copied into a
//     separate salvaged-*.ext file, and
//   - a segment FFmpeg was still writing when it was killed or the host lost
//     power; its readable frames are copied into such a file too.
//
// The originals are left untouched. All keep the run's anchor and the
// manifest's media offsets, may extend at most salvageSlack past the last
// checkpoint, and are recorded in go_salvaged_segments instead of
// go_finalized_segments, so they are playable and exportable but not offered
// as attested original segments. Call only after FFmpeg for this run has
// exited. A marker makes repeated calls cheap.
func salvageRun(ctx context.Context, db *sql.DB, root string, stationID int64, dir, ffmpeg, ffprobe string) error {
	done, gone, err := salvageDone(ctx, db, dir)
	if err != nil || done {
		return err
	}
	// Databases without the salvage table (only minimal test schemas) are
	// left untouched; the server schema always creates it.
	var tables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='go_salvaged_segments'`).Scan(&tables); err != nil {
		return err
	}
	if tables == 0 {
		return nil
	}
	result := salvageResult{Version: 1}
	finalizer := &segmentFinalizer{ffmpeg: ffmpeg}
	var failures []error
	anchor, err := readAnchor(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// FFmpeg never reported progress: no timing can be derived.
		result.Skipped = "no run anchor"
	case err != nil:
		return err
	default:
		rows, err := readManifest(dir)
		if err != nil {
			return err
		}
		// Offloaded (or retention-deleted) files are already handled.
		removed, err := retentionRemoved(ctx, db, dir)
		if err != nil {
			return err
		}
		isRemoved := func(name string) bool { return removed[name] || gone[name] }
		trusted := time.Duration(anchor.TrustedUS) * time.Microsecond
		limit := trusted + salvageSlack
		last := time.Duration(0)
		complete := true
		// salvageCopy copies at most length of segment index, called name,
		// which starts at offset, into a salvaged file and indexes that.
		salvageCopy := func(name string, index int, offset, length time.Duration, reason string) error {
			target := filepath.Join(dir, fmt.Sprintf("salvaged-%09d%s", index, filepath.Ext(name)))
			if !isRemoved(filepath.Base(target)) {
				if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
					if err := remuxPartial(ctx, ffmpeg, filepath.Join(dir, name), target, length); err != nil {
						return fmt.Errorf("%s: %w", name, err)
					}
				} else if err != nil {
					return err
				}
				finalizer.finalize(ctx, db, ffprobe, target)
				duration, err := probeDuration(ctx, ffprobe, target)
				if err == nil {
					err = indexSalvaged(ctx, db, root, stationID, target, anchor.UTC.Add(offset), duration, false, ffprobe, reason)
				}
				if err != nil {
					return fmt.Errorf("%s: %w", filepath.Base(target), err)
				}
			}
			// A copy that was offloaded is not made again.
			result.Salvaged = append(result.Salvaged, filepath.Base(target))
			return nil
		}
		for i, row := range rows {
			start := time.Duration(row.start * float64(time.Second))
			end := time.Duration(row.end * float64(time.Second))
			if end <= trusted {
				last = end
				continue
			}
			if isRemoved(row.name) {
				last = end
				result.Salvaged = append(result.Salvaged, row.name)
				continue
			}
			if start > trusted || end > limit {
				result.Skipped = row.name + " extends beyond the trusted media clock"
				complete = false
				// The overrun shows that the clock is wrong after the
				// checkpoint, so the copy ends there, without slack.
				if trusted-start >= 500*time.Millisecond && salvageMuxers[filepath.Ext(row.name)] != "" {
					if err := salvageCopy(row.name, i, start, trusted-start, "closed beyond the trusted media clock"); err != nil {
						failures = append(failures, err)
					}
				}
				break
			}
			path := filepath.Join(dir, row.name)
			if knownUnindexable(ctx, db, path) {
				result.Skipped = row.name + " cannot be indexed"
				last = end
				continue
			}
			finalizer.finalize(ctx, db, ffprobe, path)
			if err := indexSalvaged(ctx, db, root, stationID, path, anchor.UTC.Add(start), end-start, manifestStart(row), ffprobe,
				"closed after the last media checkpoint"); err != nil {
				failures = append(failures, segmentFailure(ctx, db, stationID, path, anchor.UTC.Add(start), anchor.UTC.Add(end), err, nil))
				complete = false
				break
			}
			result.Salvaged = append(result.Salvaged, row.name)
			last = end
		}
		if complete {
			name, err := partialSegment(dir, len(rows))
			if err != nil {
				failures = append(failures, err)
			} else if name != "" && limit-last >= 500*time.Millisecond {
				if err := salvageCopy(name, len(rows), last, limit-last, "partial segment of an interrupted run"); err != nil {
					failures = append(failures, err)
				}
			}
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	marker := filepath.Join(dir, salvageMarker)
	temp := marker + ".tmp"
	if err := os.WriteFile(temp, data, 0600); err != nil {
		return err
	}
	if err := syncFile(temp); err != nil {
		return err
	}
	if err := os.Rename(temp, marker); err != nil {
		return err
	}
	return syncDir(dir)
}

// partialSegment returns the name of the segment FFmpeg had opened but not yet
// listed, if any. Segments are numbered consecutively from zero.
func partialSegment(dir string, index int) (string, error) {
	matches, err := filepath.Glob(filepath.Join(dir, fmt.Sprintf("segment-%09d.*", index)))
	if err != nil {
		return "", err
	}
	var names []string
	for _, match := range matches {
		if name := filepath.Base(match); segmentName.MatchString(name) {
			names = append(names, name)
		}
	}
	switch len(names) {
	case 0:
		return "", nil
	case 1:
		info, err := os.Stat(filepath.Join(dir, names[0]))
		if err != nil {
			return "", err
		}
		if info.Size() == 0 {
			return "", nil
		}
		return names[0], nil
	default:
		return "", errors.New("ambiguous partial segment")
	}
}
