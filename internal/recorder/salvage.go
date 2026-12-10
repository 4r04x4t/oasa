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

// salvageRun makes the tail of an ended run available after an interruption,
// a stream end or a stop. Two cases are handled:
//
//   - segments FFmpeg closed and listed, but which end after the last durable
//     checkpoint (normally the last segment of every run), and
//   - a segment FFmpeg was still writing when it was killed or the host lost
//     power; its readable frames are copied into a separate salvaged-*.ext
//     file, leaving the original untouched.
//
// Both keep the run's anchor and the manifest's media offsets, may extend at
// most salvageSlack past the last checkpoint, and are recorded in
// go_salvaged_segments instead of go_finalized_segments, so they are playable
// and exportable but not offered as attested original segments. Call only after
// FFmpeg for this run has exited. A marker makes repeated calls cheap.
func salvageRun(ctx context.Context, db *sql.DB, root string, stationID int64, dir, ffmpeg, ffprobe string) error {
	marker := filepath.Join(dir, salvageMarker)
	if _, err := os.Stat(marker); err == nil {
		return nil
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
	result := struct {
		Version  int      `json:"version"`
		Salvaged []string `json:"salvaged"`
		Skipped  string   `json:"skipped,omitempty"`
	}{Version: 1}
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
		trusted := time.Duration(anchor.TrustedUS) * time.Microsecond
		limit := trusted + salvageSlack
		last := time.Duration(0)
		complete := true
		for _, row := range rows {
			start := time.Duration(row.start * float64(time.Second))
			end := time.Duration(row.end * float64(time.Second))
			if end <= trusted {
				last = end
				continue
			}
			if removed[row.name] {
				last = end
				result.Salvaged = append(result.Salvaged, row.name)
				continue
			}
			if start > trusted || end > limit {
				result.Skipped = row.name + " extends beyond the trusted media clock"
				complete = false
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
				target := filepath.Join(dir, fmt.Sprintf("salvaged-%09d%s", len(rows), filepath.Ext(name)))
				if removed[filepath.Base(target)] {
					// The salvaged copy was offloaded; it is not made again.
					result.Salvaged = append(result.Salvaged, filepath.Base(target))
				} else if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
					err = remuxPartial(ctx, ffmpeg, filepath.Join(dir, name), target, limit-last)
					if err != nil {
						failures = append(failures, fmt.Errorf("%s: %w", name, err))
					}
				} else if err != nil {
					failures = append(failures, err)
				}
				if len(failures) == 0 && !removed[filepath.Base(target)] {
					finalizer.finalize(ctx, db, ffprobe, target)
					duration, err := probeDuration(ctx, ffprobe, target)
					if err == nil {
						err = indexSalvaged(ctx, db, root, stationID, target, anchor.UTC.Add(last), duration, false, ffprobe,
							"partial segment of an interrupted run")
					}
					if err != nil {
						failures = append(failures, fmt.Errorf("%s: %w", filepath.Base(target), err))
					} else {
						result.Salvaged = append(result.Salvaged, filepath.Base(target))
					}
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
