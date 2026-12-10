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

// Export renders a contiguous wall-clock interval from archived segments.
// The destination must not already exist. Only MP3 and Ogg Opus are supported.
func Export(ctx context.Context, root, destination, format string, spans []Span) error {
	return ExportWithFFmpeg(ctx, root, destination, format, spans, "ffmpeg")
}

// ExportWithFFmpeg is Export with an explicit FFmpeg executable.
func ExportWithFFmpeg(ctx context.Context, root, destination, format string, spans []Span, ffmpeg string) error {
	return ExportWithFFmpegPrepared(ctx, root, destination, format, spans, ffmpeg, nil)
}

// ExportWithFFmpegPrepared invokes prepare with the completed temporary file
// before atomic publication. A caller may persist a recovery fingerprint.
func ExportWithFFmpegPrepared(ctx context.Context, root, destination, format string, spans []Span, ffmpeg string, prepare func(string) error) error {
	return ExportWithToolsPrepared(ctx, root, destination, format, spans, ffmpeg, "ffprobe", prepare)
}

// ExportWithToolsPrepared validates the rendered audio before publishing it.
func ExportWithToolsPrepared(ctx context.Context, root, destination, format string, spans []Span, ffmpeg, ffprobe string, prepare func(string) error) error {
	if ffmpeg == "" || ffprobe == "" {
		return errors.New("ffmpeg and ffprobe paths are required")
	}
	if len(spans) == 0 {
		return errors.New("no audio to export")
	}
	if len(spans) > 256 {
		return errors.New("too many segments for one export")
	}
	var codec, muxer, extension string
	switch format {
	case "mp3":
		codec, muxer, extension = "libmp3lame", "mp3", ".mp3"
	case "opus":
		codec, muxer, extension = "libopus", "opus", ".opus"
	case "flac":
		codec, muxer, extension = "flac", "flac", ".flac"
	default:
		return errors.New("unsupported export format")
	}
	if filepath.Ext(destination) != extension {
		return errors.New("destination extension does not match format")
	}
	inputs, filter, total, err := spanGraph(root, spans)
	if err != nil {
		return err
	}
	if total > 12*time.Hour {
		return errors.New("export exceeds 12 hours")
	}
	args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y"}, inputs...)
	temp, err := os.CreateTemp(filepath.Dir(destination), ".archiver-export-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	if err := temp.Close(); err != nil {
		os.Remove(tempName)
		return err
	}
	defer os.Remove(tempName)
	encoding := []string{"-c:a", codec, "-b:a", "192k"}
	if format == "flac" {
		// Lossless: no bit rate; level 8 is a good size/speed balance for a
		// one-off export.
		encoding = []string{"-c:a", codec, "-compression_level", "8"}
	}
	args = append(args, "-filter_complex", filter, "-map", "[out]")
	args = append(args, encoding...)
	args = append(args, "-f", muxer, tempName)
	output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg export failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	info, err := os.Stat(tempName)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return errors.New("ffmpeg produced an empty export")
	}
	if err := validateExport(ctx, ffprobe, tempName, format, total); err != nil {
		return err
	}
	outputFile, err := os.Open(tempName)
	if err != nil {
		return err
	}
	err = outputFile.Sync()
	closeErr := outputFile.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if prepare != nil {
		if err := prepare(tempName); err != nil {
			return err
		}
	}
	// Link is atomic and refuses to replace an existing destination.
	if err := os.Link(tempName, destination); err != nil {
		return fmt.Errorf("publish export: %w", err)
	}
	return nil
}

// spanGraph returns FFmpeg input arguments and a filter graph labelled [out]
// that concatenates contiguous spans of one station's segments.
func spanGraph(root string, spans []Span) ([]string, string, time.Duration, error) {
	var total time.Duration
	var args []string
	filters := make([]string, 0, len(spans)+1)
	var inputs strings.Builder
	var lastEnd time.Time
	stationID := spans[0].Segment.StationID
	seconds := func(d time.Duration) string {
		return strconv.FormatFloat(d.Seconds(), 'f', 9, 64)
	}
	for i, span := range spans {
		if span.Offset < 0 || span.Length <= 0 || span.Offset+span.Length > span.Segment.End.Sub(span.Segment.Start) {
			return nil, "", 0, errors.New("invalid segment span")
		}
		spanStart := span.Segment.Start.Add(span.Offset)
		if span.Segment.StationID != stationID || i > 0 && !spanStart.Equal(lastEnd) {
			return nil, "", 0, errors.New("segment spans must be contiguous and belong to one station")
		}
		lastEnd = spanStart.Add(span.Length)
		total += span.Length
		path, err := SafePath(root, span.Segment.Path)
		if err != nil {
			return nil, "", 0, fmt.Errorf("segment %d: %w", span.Segment.ID, err)
		}
		args = append(args, "-i", path)
		filters = append(filters, fmt.Sprintf("[%d:a:0]atrim=start=%s:duration=%s,asetpts=PTS-STARTPTS[a%d]", i, seconds(span.Offset), seconds(span.Length), i))
		fmt.Fprintf(&inputs, "[a%d]", i)
	}
	filters = append(filters, fmt.Sprintf("%sconcat=n=%d:v=0:a=1[out]", inputs.String(), len(spans)))
	return args, strings.Join(filters, ";"), total, nil
}

// RenderSpeech writes contiguous spans as mono 16 kHz audio for speech
// recognition: "wav" (PCM, for local engines) or "mp3" (32 kbit/s, for
// upload size limits). The destination must not exist. It returns the
// rendered duration.
func RenderSpeech(ctx context.Context, root, destination, format string, spans []Span, ffmpeg string) (time.Duration, error) {
	if ffmpeg == "" || len(spans) == 0 || len(spans) > 256 {
		return 0, errors.New("invalid speech rendering request")
	}
	var encoding []string
	switch format {
	case "wav":
		encoding = []string{"-c:a", "pcm_s16le", "-f", "wav"}
	case "mp3":
		encoding = []string{"-c:a", "libmp3lame", "-b:a", "32k", "-f", "mp3"}
	default:
		return 0, errors.New("unsupported speech format")
	}
	inputs, filter, total, err := spanGraph(root, spans)
	if err != nil {
		return 0, err
	}
	if total > time.Hour {
		return 0, errors.New("speech chunk exceeds one hour")
	}
	args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-n"}, inputs...)
	args = append(args, "-filter_complex", filter, "-map", "[out]", "-ac", "1", "-ar", "16000")
	args = append(args, encoding...)
	args = append(args, destination)
	if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		os.Remove(destination)
		return 0, fmt.Errorf("ffmpeg speech rendering failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return total, nil
}

func validateExport(ctx context.Context, ffprobe, path, format string, duration time.Duration) error {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	output, err := exec.CommandContext(probeCtx, ffprobe, "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name:format=duration", "-of", "json", path).Output()
	if err != nil {
		return fmt.Errorf("probe exported audio: %w", err)
	}
	var result struct {
		Streams []struct {
			Codec string `json:"codec_name"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(output, &result); err != nil || len(result.Streams) != 1 || result.Streams[0].Codec != format {
		return errors.New("exported audio has an invalid codec")
	}
	seconds, err := strconv.ParseFloat(result.Format.Duration, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 ||
		math.Abs(seconds-duration.Seconds()) > math.Max(0.5, duration.Seconds()*0.001) {
		return errors.New("exported audio has an invalid duration")
	}
	return nil
}
