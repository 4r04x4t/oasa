package archive

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// IndexFile probes a finalized segment and inserts or refreshes its legacy
// SQLite record. It never removes recordings or guesses an unprobeable duration.
func IndexFile(ctx context.Context, db *sql.DB, root string, stationID int64, path string) error {
	return IndexFileWithProbe(ctx, db, root, stationID, path, "ffprobe")
}

// IndexFileWithProbe is IndexFile with an explicit ffprobe executable.
func IndexFileWithProbe(ctx context.Context, db *sql.DB, root string, stationID int64, path, ffprobe string) error {
	if ffprobe == "" {
		return fmt.Errorf("ffprobe path is required")
	}
	path, err := SafePath(root, path)
	if err != nil {
		return err
	}
	name := filepath.Base(path)
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	if len(stem) < len("20060102_150405") {
		return fmt.Errorf("segment filename has no timestamp: %s", name)
	}
	start, err := time.ParseInLocation("20060102_150405", stem[len(stem)-15:], time.UTC)
	if err != nil {
		return fmt.Errorf("segment filename timestamp: %w", err)
	}
	return indexFile(ctx, db, stationID, path, start, 0, ffprobe)
}

// IndexFileAt indexes a finalized segment with media timing supplied by its
// recorder manifest. The start is an observed UTC estimate, not broadcaster
// transmission time.
func IndexFileAt(ctx context.Context, db *sql.DB, root string, stationID int64, path string, start time.Time, mediaDuration time.Duration) error {
	return IndexFileAtWithProbe(ctx, db, root, stationID, path, start, mediaDuration, "ffprobe")
}

// IndexFileAtWithProbe is IndexFileAt with an explicit ffprobe executable.
func IndexFileAtWithProbe(ctx context.Context, db *sql.DB, root string, stationID int64, path string, start time.Time, mediaDuration time.Duration, ffprobe string) error {
	if start.IsZero() || mediaDuration <= 0 || mediaDuration > 24*time.Hour {
		return fmt.Errorf("invalid segment timing")
	}
	if ffprobe == "" {
		return fmt.Errorf("ffprobe path is required")
	}
	path, err := SafePath(root, path)
	if err != nil {
		return err
	}
	return indexFile(ctx, db, stationID, path, start.UTC(), mediaDuration, ffprobe)
}

func indexFile(ctx context.Context, db *sql.DB, stationID int64, path string, start time.Time, mediaDuration time.Duration, ffprobe string) error {
	release, err := enterIndex(ctx)
	if err != nil {
		return err
	}
	defer release()
	name := filepath.Base(path)
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffprobe %s: %w: %s", name, err, strings.TrimSpace(string(output)))
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(string(output)), 64)
	if ext := strings.ToLower(filepath.Ext(path)); ext == ".flac" || ext == ".aac" || strings.TrimSpace(string(output)) == "N/A" {
		// FFmpeg's segment muxer writes no total sample count into FLAC
		// segments, or, for the last segment of a run, the count since the run
		// started; raw ADTS AAC (including HE-AAC) has no length at all and
		// ffprobe only estimates it from the bit rate. Measure the packets.
		seconds, err = packetDuration(ctx, ffprobe, path)
	}
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 || seconds > (24*time.Hour).Seconds() {
		return fmt.Errorf("invalid duration for %s: %q", name, output)
	}
	if mediaDuration > 0 {
		difference := math.Abs(seconds - mediaDuration.Seconds())
		if difference > math.Max(0.5, mediaDuration.Seconds()*0.05) {
			return fmt.Errorf("segment %s manifest duration differs from probe", name)
		}
		seconds = mediaDuration.Seconds()
	}
	end := start.Add(time.Duration(seconds * float64(time.Second)))
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id, indexedStation int64
	err = tx.QueryRowContext(ctx, "SELECT id, station_id FROM segments WHERE filepath = ? LIMIT 1", path).Scan(&id, &indexedStation)
	switch {
	case err == nil:
		if indexedStation != stationID {
			return fmt.Errorf("segment %s belongs to station %d", name, indexedStation)
		}
		_, err = tx.ExecContext(ctx, `UPDATE segments SET duration_sec=?,size_bytes=?,end_time=?,status='completed' WHERE id=? AND station_id=?`,
			seconds, info.Size(), end.Format(time.RFC3339Nano), id, stationID)
	case err == sql.ErrNoRows:
		_, err = tx.ExecContext(ctx, `INSERT INTO segments (station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
			VALUES (?,?,?,?,?,?,?,?,'completed',?)`, stationID, name, path, start.Format(time.RFC3339Nano), end.Format(time.RFC3339Nano),
			seconds, info.Size(), strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), "."), time.Now().UTC().Format(time.RFC3339Nano))
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// packetDuration is the span from the first audio packet's start to the last
// packet's end. It reads packet headers only, not the decoded audio.
func packetDuration(ctx context.Context, ffprobe, path string) (float64, error) {
	output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "a:0",
		"-show_entries", "packet=pts_time,duration_time", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 0, err
	}
	var first, end float64
	seen := false
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		pts, duration, ok := strings.Cut(strings.TrimSpace(line), ",")
		start, err1 := strconv.ParseFloat(pts, 64)
		length, err2 := strconv.ParseFloat(duration, 64)
		if !ok || err1 != nil || err2 != nil || length < 0 {
			return 0, fmt.Errorf("unreadable packet timing %q", line)
		}
		if !seen {
			first, seen = start, true
		}
		end = max(end, start+length)
	}
	if !seen {
		return 0, fmt.Errorf("no audio packets")
	}
	return end - first, nil
}
