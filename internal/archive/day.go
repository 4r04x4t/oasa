package archive

import (
	"context"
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

// dayMuxers maps a segment extension to the FFmpeg muxer that writes the
// same codec when a day is joined without re-encoding.
var dayMuxers = map[string]string{".mp3": "mp3", ".aac": "adts", ".opus": "opus", ".ogg": "ogg", ".flac": "flac"}

// DayExtension returns the output extension of a day rendered in format
// ("flac", or "original" to keep the recorded codec) from spans.
func DayExtension(format string, spans []Span) (string, error) {
	switch format {
	case "flac":
		return ".flac", nil
	case "auto":
		// The cheapest choice: the recorded codec unchanged when the day can
		// be joined that way (no re-encoding, no growth), otherwise FLAC.
		if ext, err := DayExtension("original", spans); err == nil {
			return ext, nil
		}
		return ".flac", nil
	case "original":
		if len(spans) == 0 {
			return "", errors.New("no audio")
		}
		ext := strings.ToLower(filepath.Ext(spans[0].Segment.Path))
		for _, span := range spans {
			if strings.ToLower(filepath.Ext(span.Segment.Path)) != ext {
				return "", errors.New("the day contains recordings in more than one format; use FLAC")
			}
		}
		if dayMuxers[ext] == "" {
			return "", fmt.Errorf("recordings in %s cannot be joined unchanged", ext)
		}
		return ext, nil
	}
	return "", errors.New("unsupported day format")
}

// RenderDay joins spans of one station's recordings, in time order and
// possibly with gaps between them, into one file: FLAC, or the recorded codec
// unchanged ("original"). Gaps are not filled; the caller documents them. It
// uses FFmpeg's concat demuxer, which reads the segments one after another
// instead of opening all of them at once.
func RenderDay(ctx context.Context, root, destination, format string, spans []Span, ffmpeg, ffprobe string) (time.Duration, error) {
	if len(spans) == 0 {
		return 0, errors.New("no audio to render")
	}
	if len(spans) > 20000 {
		return 0, errors.New("too many segments for one day")
	}
	ext, err := DayExtension(format, spans)
	if err != nil {
		return 0, err
	}
	if filepath.Ext(destination) != ext {
		return 0, errors.New("destination extension does not match format")
	}
	var total time.Duration
	var list strings.Builder
	list.WriteString("ffconcat version 1.0\n")
	dir := filepath.Dir(destination)
	cuts := "" // the directory for cut Ogg parts
	starts := map[string]float64{}
	stationID := spans[0].Segment.StationID
	var lastEnd time.Time
	for i, span := range spans {
		if span.Offset < 0 || span.Length <= 0 || span.Offset+span.Length > span.Segment.End.Sub(span.Segment.Start) {
			return 0, errors.New("invalid segment span")
		}
		spanStart := span.Segment.Start.Add(span.Offset)
		if span.Segment.StationID != stationID || i > 0 && spanStart.Before(lastEnd) {
			return 0, errors.New("spans must be in time order, without overlap, from one station")
		}
		lastEnd = spanStart.Add(span.Length)
		total += span.Length
		path, err := SafePath(root, span.Segment.Path)
		if err != nil {
			return 0, fmt.Errorf("segment %d: %w", span.Segment.ID, err)
		}
		ogg := oggExtension(filepath.Ext(path))
		if ogg && span.Offset > 0 {
			// An inpoint makes FFmpeg seek, and after a seek it reads only
			// the first chain of a chained Ogg file: cut the part first.
			if cuts == "" {
				// The concat list needs absolute paths.
				abs, err := filepath.Abs(dir)
				if err != nil {
					return 0, err
				}
				if cuts, err = os.MkdirTemp(abs, ".day-cut-*"); err != nil {
					return 0, err
				}
				defer os.RemoveAll(cuts)
			}
			part := filepath.Join(cuts, fmt.Sprintf("part-%05d%s", i, filepath.Ext(path)))
			ok, err := cutPart(ctx, ffmpeg, ffprobe, path, part, span)
			if err != nil {
				return 0, fmt.Errorf("segment %d: %w", span.Segment.ID, err)
			}
			if !ok {
				continue
			}
			path, span.Offset = part, 0
		}
		// Segments normally start at timestamp 0, but FLAC segments keep the
		// run's timestamps; in- and outpoints are file timestamps.
		start, ok := starts[path]
		if !ok {
			if start, err = startTime(ctx, ffprobe, path); err != nil {
				return 0, fmt.Errorf("segment %d: %w", span.Segment.ID, err)
			}
			starts[path] = start
		}
		fmt.Fprintf(&list, "file '%s'\n", strings.ReplaceAll(path, "'", `'\''`))
		if !ogg {
			fmt.Fprintf(&list, "inpoint %.6f\n", start+span.Offset.Seconds())
		}
		fmt.Fprintf(&list, "outpoint %.6f\n", start+(span.Offset+span.Length).Seconds())
	}
	if total > 25*time.Hour {
		return 0, errors.New("day exceeds 25 hours")
	}
	listFile, err := os.CreateTemp(dir, ".day-*.ffconcat")
	if err != nil {
		return 0, err
	}
	defer os.Remove(listFile.Name())
	if _, err := listFile.WriteString(list.String()); err != nil {
		listFile.Close()
		return 0, err
	}
	if err := listFile.Close(); err != nil {
		return 0, err
	}
	temp, err := os.CreateTemp(dir, ".day-*"+ext)
	if err != nil {
		return 0, err
	}
	tempName := temp.Name()
	temp.Close()
	defer os.Remove(tempName)
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-f", "concat", "-safe", "0", "-i", listFile.Name(), "-map", "0:a:0"}
	codec := ""
	// FFmpeg's concat demuxer ignores in- and outpoints when copying FLAC,
	// and re-encoding FLAC is lossless, so FLAC is always decoded and
	// re-encoded: the samples stay identical.
	decoded := ext == ".flac"
	if decoded {
		args = append(args, "-c:a", "flac", "-compression_level", "8", "-f", "flac")
		args = append(args, threadArgs()...)
		codec = "flac"
	} else {
		args = append(args, "-c:a", "copy", "-f", dayMuxers[ext])
	}
	args = append(args, tempName)
	if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		return 0, fmt.Errorf("ffmpeg day rendering failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	duration, gotCodec, err := probeFile(ctx, ffprobe, tempName)
	if err != nil {
		return 0, err
	}
	// Decoding cuts within a few milliseconds; stream copy cuts at packet
	// boundaries, so allow up to one packet (at most ~120 ms) per span.
	perSpan := 0.03
	if !decoded {
		perSpan = 0.12
	}
	tolerance := math.Max(0.25, total.Seconds()*0.0005) + float64(len(spans))*perSpan
	if codec != "" && gotCodec != codec || math.Abs(duration-total.Seconds()) > tolerance {
		return 0, fmt.Errorf("rendered day has codec %q and %.1f s, expected %.1f s", gotCodec, duration, total.Seconds())
	}
	if err := syncPath(tempName); err != nil {
		return 0, err
	}
	if err := os.Link(tempName, destination); err != nil {
		return 0, fmt.Errorf("publish day: %w", err)
	}
	return total, nil
}

func startTime(ctx context.Context, ffprobe, path string) (float64, error) {
	output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "a:0",
		"-show_entries", "packet=pts_time", "-read_intervals", "%+#1", "-of", "csv=p=0", path).Output()
	if err != nil {
		return 0, errors.New("cannot read the segment's start time")
	}
	value := strings.TrimSpace(strings.SplitN(string(output), "\n", 2)[0])
	start, err := strconv.ParseFloat(strings.TrimSuffix(value, ","), 64)
	// Vorbis and Opus begin with priming audio before 0.
	if err != nil || start < -1 || math.IsNaN(start) {
		return 0, fmt.Errorf("invalid segment start time %q", value)
	}
	return start, nil
}

func probeFile(ctx context.Context, ffprobe, path string) (float64, string, error) {
	output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name:format=duration", "-of", "json", path).Output()
	if err != nil {
		return 0, "", errors.New("cannot probe the rendered day")
	}
	var result struct {
		Streams []struct {
			Codec string `json:"codec_name"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if json.Unmarshal(output, &result) != nil || len(result.Streams) != 1 {
		return 0, "", errors.New("rendered day has no audio stream")
	}
	seconds, err := strconv.ParseFloat(result.Format.Duration, 64)
	if err != nil || lengthNeedsPackets(result.Streams[0].Codec) || strings.EqualFold(filepath.Ext(path), ".flac") && seconds <= 0 {
		if seconds, err = packetDuration(ctx, ffprobe, path); err != nil {
			return 0, "", err
		}
	}
	return seconds, result.Streams[0].Codec, nil
}

func syncPath(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	err = file.Sync()
	return errors.Join(err, file.Close())
}

// joinTolerance is the largest distance between two segments that still
// counts as continuous recording; segment boundaries computed from media
// timestamps may differ by rounding.
const joinTolerance = 50 * time.Millisecond

// Gap is an interval in which nothing was recorded.
type Gap struct {
	Start, End time.Time
}

// DaySpans returns the spans that cover what was recorded in [start, end),
// in time order, and the gaps in between. segments must be sorted by start
// (as Segments returns them); overlapping segments are used once.
func DaySpans(segments []Segment, start, end time.Time) ([]Span, []Gap) {
	var spans []Span
	var gaps []Gap
	cursor := start
	for _, segment := range segments {
		if !segment.End.After(cursor.Add(joinTolerance)) || !segment.Start.Before(end) {
			continue
		}
		from := segment.Start
		if from.Sub(cursor) > joinTolerance {
			gaps = append(gaps, Gap{cursor, from})
		}
		if from.Before(cursor) {
			from = cursor
		}
		to := segment.End
		if to.After(end) {
			to = end
		}
		if !to.After(from) {
			continue
		}
		spans = append(spans, Span{Segment: segment, Offset: from.Sub(segment.Start), Length: to.Sub(from)})
		cursor = to
	}
	if end.Sub(cursor) > joinTolerance {
		gaps = append(gaps, Gap{cursor, end})
	}
	return spans, gaps
}
