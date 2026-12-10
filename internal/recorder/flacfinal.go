package recorder

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// FLAC segments and FFmpeg's segment muxer. The recorder re-encodes FLAC
// sources with one FFmpeg process whose segment muxer closes a new .flac
// file every segment. The encoder, however, runs once for the whole run:
// its frame numbers continue across the files, STREAMINFO is written once
// at the start (total_samples 0, MD5 unset) and once at the end (the whole
// run's sample count and MD5, into the last file only). Players show the
// wrong length or none, ffprobe reports a start time of minutes or hours and
// no duration, and `flac -t` finds an MD5 mismatch in the last file.
//
// finalizeFLAC rewrites a finished segment into a correct standalone file
// before it is indexed: FFmpeg decodes and encodes it again (lossless; the
// frame numbers restart at 0, and the encoder writes total_samples and the
// MD5 because the output is seekable), the copy is verified with ffprobe
// (a duration, a start time of 0, the same audio length) and, when the
// reference `flac` tool is installed, with `flac -t`, and only then renamed
// over the original. If anything fails the original stays and is indexed
// as it is. The index, the upload fingerprint and the tags are computed
// afterwards, never from the unrewritten file, and a file the index already
// knows (indexed, perhaps uploaded and verified) is never touched.
type segmentFinalizer struct {
	ffmpeg string
	// encoding is the capture's encoder arguments ("-c:a flac
	// -compression_level N ..."); nil uses the default FLAC effort.
	encoding []string
	logf     func(format string, args ...any)
}

// flacRewriteTimeout bounds one rewrite. A segment of at most an hour is
// decoded and encoded in a few seconds on any recent machine.
const flacRewriteTimeout = 2 * time.Minute

// finalize rewrites path when it is a FLAC segment that needs it. Failures
// are logged, not returned: the original file is indexed instead.
func (f *segmentFinalizer) finalize(ctx context.Context, db *sql.DB, ffprobe, path string) {
	if f == nil || strings.ToLower(filepath.Ext(path)) != ".flac" {
		return
	}
	rewritten, err := finalizeFLAC(ctx, db, f.ffmpeg, ffprobe, f.encoding, path)
	if err != nil && f.logf != nil {
		f.logf("%s: keeping the FLAC segment as FFmpeg wrote it: %v", filepath.Base(path), err)
	}
	_ = rewritten
}

// standaloneFLAC reports whether ffprobe sees a complete standalone FLAC
// file: a duration and a start time of 0.
func standaloneFLAC(ctx context.Context, ffprobe, path string) (bool, error) {
	output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries", "format=start_time,duration",
		"-of", "default=noprint_wrappers=1", path).Output()
	if err != nil {
		return false, fmt.Errorf("ffprobe: %w", err)
	}
	start, duration := "", ""
	for _, line := range strings.Split(string(output), "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "start_time":
			start = value
		case "duration":
			duration = value
		}
	}
	seconds, err := strconv.ParseFloat(duration, 64)
	if err != nil || math.IsNaN(seconds) || seconds <= 0 {
		return false, nil
	}
	first, err := strconv.ParseFloat(start, 64)
	if err != nil {
		return false, nil
	}
	return math.Abs(first) < 0.001, nil
}

// finalizeFLAC rewrites the FLAC segment at path into a standalone file (see
// segmentFinalizer) and reports whether it did. A file the segments table
// already knows is left alone, as is a file that is already standalone.
func finalizeFLAC(ctx context.Context, db *sql.DB, ffmpeg, ffprobe string, encoding []string, path string) (bool, error) {
	if db != nil {
		var known int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM segments WHERE filepath=?`, path).Scan(&known); err != nil {
			return false, err
		}
		if known > 0 {
			return false, nil
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flacRewriteTimeout)
	defer cancel()
	if ok, err := standaloneFLAC(ctx, ffprobe, path); err != nil || ok {
		return false, err
	}
	before, err := archive.MeasureDuration(ctx, ffprobe, path)
	if err != nil {
		return false, err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".final-*.flac")
	if err != nil {
		return false, err
	}
	tempName := temp.Name()
	temp.Close()
	defer os.Remove(tempName)
	if len(encoding) == 0 {
		encoding = flacArgs(DefaultEffort())
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-i", path, "-map", "0:a:0", "-vn", "-map_metadata", "-1"}
	args = append(args, encoding...)
	args = append(args, "-f", "flac", tempName)
	if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		return false, fmt.Errorf("ffmpeg rewrite failed: %v: %s", err, strings.TrimSpace(string(output)))
	}
	if ok, err := standaloneFLAC(ctx, ffprobe, tempName); err != nil {
		return false, err
	} else if !ok {
		return false, errors.New("the rewritten file has no duration or does not start at 0")
	}
	after, err := archive.MeasureDuration(ctx, ffprobe, tempName)
	if err != nil {
		return false, err
	}
	// Lossless: the same samples, at most one FLAC frame of rounding.
	if diff := (after - before).Abs(); diff > 100*time.Millisecond {
		return false, fmt.Errorf("the rewritten file holds %s of audio, the original %s", after, before)
	}
	if flac, err := exec.LookPath("flac"); err == nil {
		if output, err := exec.CommandContext(ctx, flac, "-t", "-s", tempName).CombinedOutput(); err != nil {
			return false, fmt.Errorf("flac -t: %v: %s", err, strings.TrimSpace(string(output)))
		}
	}
	if err := syncFile(tempName); err != nil {
		return false, err
	}
	if err := os.Rename(tempName, path); err != nil {
		return false, err
	}
	return true, syncDir(filepath.Dir(path))
}

// finalizer returns the FLAC segment finalizer of a capture whose encoder
// arguments are encoding (nil for recovery, which uses the default effort).
func (w *Worker) finalizer(encoding []string) *segmentFinalizer {
	return &segmentFinalizer{ffmpeg: w.ffmpeg(), encoding: encoding, logf: w.logf}
}
