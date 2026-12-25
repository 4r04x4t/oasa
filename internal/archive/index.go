package archive

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrUnreadableMedia marks indexing failures caused by the file itself (it
// cannot be probed, or its length contradicts its manifest), as opposed to
// database errors that a retry may resolve.
var ErrUnreadableMedia = errors.New("segment media cannot be indexed")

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
	return indexFile(ctx, db, stationID, path, start, 0, false, ffprobe)
}

// IndexFileAt indexes a finalized segment with media timing supplied by its
// recorder manifest. The start is an observed UTC estimate, not broadcaster
// transmission time.
func IndexFileAt(ctx context.Context, db *sql.DB, root string, stationID int64, path string, start time.Time, mediaDuration time.Duration) error {
	return IndexFileAtWithProbe(ctx, db, root, stationID, path, start, mediaDuration, "ffprobe")
}

// IndexFileAtWithProbe is IndexFileAt with an explicit ffprobe executable.
func IndexFileAtWithProbe(ctx context.Context, db *sql.DB, root string, stationID int64, path string, start time.Time, mediaDuration time.Duration, ffprobe string) error {
	return IndexManifestSegment(ctx, db, root, stationID, path, start, mediaDuration, false, ffprobe)
}

// IndexManifestSegment is IndexFileAtWithProbe for a segment whose manifest
// span may begin before its first packet: FFmpeg's segment list starts the
// first segment of a run at 0 even when the source's first packet carries a
// later timestamp (an Ogg stream joined mid-chain). With alignEnd, a segment
// that holds less audio than its span is placed at the end of the span,
// where the manifest's cut point is exact, instead of at its start.
func IndexManifestSegment(ctx context.Context, db *sql.DB, root string, stationID int64, path string, start time.Time,
	mediaDuration time.Duration, alignEnd bool, ffprobe string) error {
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
	return indexFile(ctx, db, stationID, path, start.UTC(), mediaDuration, alignEnd, ffprobe)
}

func indexFile(ctx context.Context, db *sql.DB, stationID int64, path string, start time.Time, mediaDuration time.Duration, alignEnd bool, ffprobe string) error {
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
	seconds, measured, err := measureDuration(ctx, ffprobe, path)
	if err != nil {
		return err
	}
	if mediaDuration > 0 {
		manifest := mediaDuration.Seconds()
		slack := math.Max(0.5, manifest*0.05)
		switch {
		case measured && seconds <= manifest+slack:
			// Measured packets are the audio the file holds; the manifest
			// span only bounds it. A file holding less than its span is not
			// stretched over it (it would claim audio it does not have).
			if oggExtension(filepath.Ext(name)) && manifest-seconds <= joinTolerance.Seconds() {
				// Every chain of an Ogg file adds a padded packet and a
				// priming one; the manifest's cut points are exact.
				seconds = manifest
			}
			if alignEnd && seconds < manifest {
				start = start.Add(time.Duration((manifest - seconds) * float64(time.Second)))
			}
		case measured || math.Abs(seconds-manifest) > slack:
			return fmt.Errorf("%w: segment %s manifest duration differs from probe", ErrUnreadableMedia, name)
		default:
			// An estimated duration (e.g. MP3 without a length header) is
			// less exact than the manifest.
			seconds = manifest
		}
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

// MeasureDuration returns the audio length of a finished segment file the
// way indexing measures it.
func MeasureDuration(ctx context.Context, ffprobe, path string) (time.Duration, error) {
	seconds, _, err := measureDuration(ctx, ffprobe, path)
	if err != nil {
		return 0, err
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

// oggExtension reports whether files with ext are Ogg files (Opus, Vorbis),
// which may hold several chains.
func oggExtension(ext string) bool {
	return strings.EqualFold(ext, ".opus") || strings.EqualFold(ext, ".ogg")
}

// lengthNeedsPackets reports whether a file with codec, written by stream
// copy, must be measured by its packets: raw ADTS AAC has no length (ffprobe
// guesses it from the bit rate of the first frames), and of a chained Ogg
// file ffprobe knows only the last chain's.
func lengthNeedsPackets(codec string) bool {
	return codec == "aac" || codec == "opus" || codec == "vorbis"
}

// measureDuration probes a file's length. measured is true when audio was
// counted, rather than estimated from a header or bit rate.
func measureDuration(ctx context.Context, ffprobe, path string) (seconds float64, measured bool, err error) {
	name := filepath.Base(path)
	// Warnings on stderr (a chained Ogg file causes some) are not part of
	// the number.
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path)
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return 0, false, probeFailure(ctx, path, err, stderr.Bytes())
	}
	seconds, err = strconv.ParseFloat(strings.TrimSpace(string(output)), 64)
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".flac" || ext == ".aac" || oggExtension(ext) || strings.TrimSpace(string(output)) == "N/A" {
		// FFmpeg's segment muxer writes no total sample count into FLAC
		// segments, or, for the last segment of a run, the count since the run
		// started (the recorder now rewrites its segments as standalone files,
		// but older recordings keep these headers); raw ADTS AAC (including
		// HE-AAC) has no length at all and ffprobe only estimates it from the
		// bit rate; of an Ogg file with several chains (Icecast starts one at
		// every title change, and recent FFmpeg versions copy the boundary)
		// ffprobe knows only the last chain's length, or none. Measure the
		// audio.
		container, containerErr := seconds, err
		seconds, err = packetDuration(ctx, ffprobe, path)
		if err != nil && !errors.Is(err, ErrUnreadableMedia) {
			return 0, false, err
		}
		measured = err == nil
		if !measured && oggExtension(ext) && containerErr == nil {
			// Without packet lengths the container's length is what is left.
			seconds, err = container, nil
		}
	}
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 || seconds > (24*time.Hour).Seconds() {
		return 0, false, fmt.Errorf("%w: invalid duration for %s: %q", ErrUnreadableMedia, name, output)
	}
	return seconds, measured, nil
}

// packetDuration measures audio without relying on timestamps, which may
// restart at chain boundaries in FLAC copied from an Ogg stream. Packet
// lengths are added up in the stream's time base: ffprobe rounds
// duration_time to microseconds, which adds up to 56 ms over an hour of AAC
// at 48 kHz.
func packetDuration(ctx context.Context, ffprobe, path string) (float64, error) {
	if strings.EqualFold(filepath.Ext(path), ".flac") {
		return flacDuration(ctx, ffprobe, path)
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "a:0",
		"-show_entries", "packet=duration:stream=codec_name,time_base", "-of", "csv=p=0", path)
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return 0, probeFailure(ctx, path, err, stderr.Bytes())
	}
	var total, num, den int64 // packet lengths, and the time base num/den
	codec := ""
	seen, unknown := false, false
	for _, line := range strings.Split(string(output), "\n") {
		line = strings.TrimSuffix(strings.TrimSpace(line), ",")
		if line == "" {
			continue
		}
		if line == "N/A" {
			unknown = true
			continue
		}
		if name, base, ok := strings.Cut(line, ","); ok {
			codec = name
			if n, err := fmt.Sscanf(base, "%d/%d", &num, &den); n != 2 || err != nil || num <= 0 || den <= 0 {
				return 0, fmt.Errorf("%w: unreadable time base %q", ErrUnreadableMedia, line)
			}
			continue
		}
		length, err := strconv.ParseInt(line, 10, 64)
		if err != nil || length < 0 || total > math.MaxInt64-length {
			return 0, fmt.Errorf("%w: unreadable packet timing %q", ErrUnreadableMedia, line)
		}
		total += length
		seen = true
	}
	if !seen {
		return 0, fmt.Errorf("%w: no audio packets", ErrUnreadableMedia)
	}
	// Older ffprobe versions know no length for the first packets of an Ogg
	// chain, which hold no audio of their own.
	if den == 0 || unknown && codec != "opus" && codec != "vorbis" {
		return 0, fmt.Errorf("%w: unreadable packet timing", ErrUnreadableMedia)
	}
	return float64(total) * float64(num) / float64(den), nil
}

// Older ffprobe versions can report missing or incorrect FLAC packet
// durations. Decoded frame sample counts remain valid across timestamp resets.
func flacDuration(ctx context.Context, ffprobe, path string) (float64, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, ffprobe, "-v", "error", "-err_detect", "explode", "-select_streams", "a:0",
		"-show_entries", "frame=nb_samples:stream=sample_rate", "-of", "json", path)
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		return 0, probeFailure(ctx, path, err, stderr.Bytes())
	}
	if stderr.Len() > 0 {
		text := strings.TrimSpace(stderr.String())
		if len(text) > 300 {
			text = text[:300]
		}
		return 0, fmt.Errorf("ffprobe %s reported decoding errors: %s", filepath.Base(path), text)
	}
	return flacSampleDuration(output)
}

func flacSampleDuration(output []byte) (float64, error) {
	var probe struct {
		Frames []struct {
			Samples int64 `json:"nb_samples"`
		} `json:"frames"`
		Streams []struct {
			SampleRate string `json:"sample_rate"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &probe); err != nil {
		return 0, fmt.Errorf("%w: unreadable FLAC frame data: %v", ErrUnreadableMedia, err)
	}
	if len(probe.Streams) != 1 || len(probe.Frames) == 0 {
		return 0, fmt.Errorf("%w: missing FLAC audio frames or stream", ErrUnreadableMedia)
	}
	rate, err := strconv.ParseInt(probe.Streams[0].SampleRate, 10, 32)
	if err != nil || rate <= 0 {
		return 0, fmt.Errorf("%w: invalid FLAC sample rate %q", ErrUnreadableMedia, probe.Streams[0].SampleRate)
	}
	var samples int64
	for _, frame := range probe.Frames {
		if frame.Samples <= 0 || frame.Samples > 65535 || samples > math.MaxInt64-frame.Samples {
			return 0, fmt.Errorf("%w: invalid FLAC frame sample count %d", ErrUnreadableMedia, frame.Samples)
		}
		samples += frame.Samples
	}
	return float64(samples) / float64(rate), nil
}

// transientProbeErrors are system errors in ffprobe's output that say
// nothing about the file's content.
var transientProbeErrors = []string{"Resource temporarily unavailable", "Cannot allocate memory",
	"Too many open files", "Input/output error", "Interrupted system call"}

// probeFailure classifies a failed ffprobe run. Only a run that ended
// normally and blamed the file itself (FFmpeg prefixes such errors with the
// file's path, e.g. "…/segment-000000001.mp3: Invalid data found when
// processing input") is a content failure (ErrUnreadableMedia), which may
// eventually give the segment up. A missing or broken ffprobe (exec errors,
// shared libraries missing during an FFmpeg upgrade: exit status 127, not
// executable: 126), a signal, a timeout and system errors such as EAGAIN are transient: the
// segment is retried with backoff and indexed once ffprobe works again.
func probeFailure(ctx context.Context, path string, err error, output []byte) error {
	name := filepath.Base(path)
	text := strings.TrimSpace(string(output))
	if len(text) > 300 {
		text = text[:300]
	}
	var exit *exec.ExitError
	content := ctx.Err() == nil && errors.As(err, &exit) && exit.Exited() && exit.ExitCode() != 126 && exit.ExitCode() != 127 &&
		(strings.Contains(text, path) || strings.Contains(text, name))
	for _, system := range transientProbeErrors {
		if strings.Contains(text, system) {
			content = false
		}
	}
	if content {
		return fmt.Errorf("%w: ffprobe %s: %v: %s", ErrUnreadableMedia, name, err, text)
	}
	return fmt.Errorf("ffprobe %s (not counted against the file): %v: %s", name, err, text)
}
