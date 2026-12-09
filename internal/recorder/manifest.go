package recorder

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

var segmentName = regexp.MustCompile(`^segment-[0-9]{9}\.(mp3|aac|opus|ogg|m4a|flac)$`)

type runAnchor struct {
	Version   int       `json:"version"`
	UTC       time.Time `json:"observed_utc_anchor"`
	TrustedUS int64     `json:"trusted_media_us"`
}

func advanceCheckpoint(previous runAnchor, observed time.Time, micros int64) (runAnchor, error) {
	if observed.IsZero() || micros < 0 || micros > (30*24*time.Hour).Microseconds() {
		return previous, errors.New("invalid progress timestamp")
	}
	if previous.Version == 0 {
		return runAnchor{Version: 1, UTC: observed.UTC().Add(-time.Duration(micros) * time.Microsecond), TrustedUS: micros}, nil
	}
	if micros < previous.TrustedUS {
		return previous, errors.New("media clock moved backwards")
	}
	drift := observed.Sub(previous.UTC.Add(time.Duration(micros) * time.Microsecond))
	if drift < -1500*time.Millisecond || drift > 1500*time.Millisecond {
		return previous, errors.New("media clock diverged from observed UTC; later segments are unindexed")
	}
	previous.TrustedUS = micros
	return previous, nil
}

func saveCheckpoint(dir string, anchor runAnchor, first bool) error {
	f, err := os.CreateTemp(dir, ".anchor-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err := json.NewEncoder(f).Encode(anchor); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	target := filepath.Join(dir, "run.json")
	if first {
		err = os.Link(name, target)
	} else {
		err = os.Rename(name, target)
	}
	if err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// indexManifest indexes only entries FFmpeg has written as complete. In the
// absence of a durable anchor no UTC timestamp is invented.
func indexManifest(ctx context.Context, db *sql.DB, root string, stationID int64, dir, ffprobe string, seen map[string]bool) error {
	data, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		return fmt.Errorf("run anchor unavailable: %w", err)
	}
	var anchor runAnchor
	if err := json.Unmarshal(data, &anchor); err != nil || anchor.Version != 1 || anchor.UTC.IsZero() || anchor.TrustedUS < 0 {
		return errors.New("invalid run anchor")
	}
	list, err := os.Open(filepath.Join(dir, "segments.csv"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer list.Close()
	info, err := list.Stat()
	if err != nil {
		return err
	}
	if info.Size() > 16*1024*1024 {
		return errors.New("segment manifest exceeds 16 MiB")
	}
	reader := csv.NewReader(io.LimitReader(list, 16*1024*1024))
	reader.FieldsPerRecord = 3
	var failures []error
	for {
		row, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.Join(append(failures, fmt.Errorf("invalid segment manifest: %w", err))...)
		}
		if !segmentName.MatchString(row[0]) {
			return errors.Join(append(failures, errors.New("unsafe segment manifest filename"))...)
		}
		start, err1 := strconv.ParseFloat(strings.TrimSpace(row[1]), 64)
		end, err2 := strconv.ParseFloat(strings.TrimSpace(row[2]), 64)
		if err1 != nil || err2 != nil || math.IsNaN(start) || math.IsNaN(end) || math.IsInf(start, 0) || math.IsInf(end, 0) || start < 0 || end <= start || end > (30*24*time.Hour).Seconds() {
			return errors.Join(append(failures, fmt.Errorf("invalid media timestamps for %s", row[0]))...)
		}
		if end > float64(anchor.TrustedUS)/1e6 {
			continue
		}
		startOffset := time.Duration(start * float64(time.Second))
		duration := time.Duration((end - start) * float64(time.Second))
		path := filepath.Join(dir, row[0])
		if seen[row[0]] {
			continue
		}
		if err := archive.IndexFileAtWithProbe(ctx, db, root, stationID, path, anchor.UTC.Add(startOffset), duration, ffprobe); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", row[0], err))
			continue
		}
		if err := markFinalized(ctx, db, stationID, path); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", row[0], err))
		} else if seen != nil {
			seen[row[0]] = true
		}
	}
	return errors.Join(failures...)
}

func markFinalized(ctx context.Context, db *sql.DB, stationID int64, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns)
			SELECT id,?,? FROM segments WHERE station_id=? AND filepath=? AND status='completed'
			ON CONFLICT(segment_id) DO NOTHING`, info.Size(), info.ModTime().UnixNano(), stationID, path)
	if err != nil {
		return err
	}
	if _, err := result.RowsAffected(); err != nil {
		return err
	}
	var size, modified int64
	if err := db.QueryRowContext(ctx, `SELECT f.size_bytes,f.mtime_ns FROM go_finalized_segments f
			JOIN segments s ON s.id=f.segment_id WHERE s.station_id=? AND s.filepath=?`, stationID, path).Scan(&size, &modified); err != nil {
		return err
	}
	if info.Size() != size || info.ModTime().UnixNano() != modified {
		return errors.New("finalized segment changed after indexing")
	}
	return nil
}
