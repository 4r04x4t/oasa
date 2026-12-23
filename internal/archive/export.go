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
// It renders format ("mp3", "opus" or "flac") at the historical 192 kbit/s.
func ExportWithToolsPrepared(ctx context.Context, root, destination, format string, spans []Span, ffmpeg, ffprobe string, prepare func(string) error) error {
	bitrate := 192
	if format == "flac" {
		bitrate = 0
	}
	return ExportWithOptions(ctx, root, destination, ExportOptions{Format: format, BitrateK: bitrate}, spans, ffmpeg, ffprobe, prepare)
}

// ExportWithOptions renders spans with the clip options opts into
// destination, which must not exist and must have the extension the options
// produce. The audio is validated before prepare is called with the
// completed temporary file and the file is published atomically.
func ExportWithOptions(ctx context.Context, root, destination string, opts ExportOptions, spans []Span, ffmpeg, ffprobe string, prepare func(string) error) error {
	if ffmpeg == "" || ffprobe == "" {
		return errors.New("ffmpeg and ffprobe paths are required")
	}
	if len(spans) == 0 {
		return errors.New("no audio to export")
	}
	if len(spans) > 256 {
		return errors.New("too many segments for one export")
	}
	opts, err := opts.Normalize()
	if err != nil {
		return err
	}
	extension, err := opts.Extension(spans)
	if err != nil {
		return err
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
	sourceCodec := ""
	streamCopy := opts.Format == "copy" && extension != ".flac"
	switch {
	case streamCopy:
		params, err := checkCopySources(ctx, root, ffprobe, spans)
		if err != nil {
			return err
		}
		sourceCodec = params.codec
		if err := exportCopy(ctx, root, tempName, extension, spans, ffmpeg, ffprobe); err != nil {
			return err
		}
	default:
		encoding := opts.encodingArgs()
		muxer := opts.Format
		if opts.Format == "copy" {
			// FLAC is decoded and re-encoded losslessly: the samples stay
			// identical, and FFmpeg cannot cut FLAC exactly by stream copy.
			params, err := checkCopySources(ctx, root, ffprobe, spans)
			if err != nil {
				return err
			}
			sourceCodec = params.codec
			encoding = []string{"-c:a", "flac", "-compression_level", "8"}
			muxer = "flac"
		}
		args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y"}, inputs...)
		args = append(args, "-filter_complex", filter, "-map", "[out]")
		args = append(args, encoding...)
		args = append(args, threadArgs()...)
		args = append(args, "-f", muxer, tempName)
		output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("ffmpeg export failed: %w: %s", err, strings.TrimSpace(string(output)))
		}
	}
	info, err := os.Stat(tempName)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return errors.New("ffmpeg produced an empty export")
	}
	if err := validateExport(ctx, ffprobe, tempName, opts, sourceCodec, streamCopy, total, len(spans)); err != nil {
		return err
	}
	if err := syncPath(tempName); err != nil {
		return err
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

// audioParams identify the stream settings that must match for recordings
// to be joined without re-encoding.
type audioParams struct {
	codec, profile, sampleRate string
	channels                   int
	extradataHash              string
}

// sourceParams probes the first audio stream of path.
func sourceParams(ctx context.Context, ffprobe, path string) (audioParams, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	output, err := exec.CommandContext(probeCtx, ffprobe, "-v", "error", "-show_data_hash", "sha256", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name,profile,sample_rate,channels,extradata_hash", "-of", "json", path).Output()
	if err != nil {
		return audioParams{}, fmt.Errorf("probe source audio: %w", err)
	}
	var result struct {
		Streams []struct {
			Codec         string `json:"codec_name"`
			Profile       string `json:"profile"`
			SampleRate    string `json:"sample_rate"`
			Channels      int    `json:"channels"`
			ExtradataHash string `json:"extradata_hash"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &result); err != nil || len(result.Streams) != 1 || result.Streams[0].Codec == "" {
		return audioParams{}, errors.New("source has no audio stream")
	}
	stream := result.Streams[0]
	return audioParams{codec: stream.Codec, profile: stream.Profile, sampleRate: stream.SampleRate,
		channels: stream.Channels, extradataHash: stream.ExtradataHash}, nil
}

// checkCopySources requires every source file of spans to have the same
// codec, profile, sample rate, channels and codec headers (extradata). FLAC
// headers hold per-file sample counts and checksums, so they are not
// compared; FLAC is re-encoded anyway. Streams without extradata (MP3, ADTS
// AAC) compare as equal.
func checkCopySources(ctx context.Context, root, ffprobe string, spans []Span) (audioParams, error) {
	cache := make(map[string]audioParams)
	var first audioParams
	for i, span := range spans {
		path, err := SafePath(root, span.Segment.Path)
		if err != nil {
			return audioParams{}, fmt.Errorf("segment %d: %w", span.Segment.ID, err)
		}
		params, ok := cache[path]
		if !ok {
			if params, err = sourceParams(ctx, ffprobe, path); err != nil {
				return audioParams{}, fmt.Errorf("segment %d: %w", span.Segment.ID, err)
			}
			if params.codec == "flac" {
				params.extradataHash = ""
			}
			cache[path] = params
		}
		if i == 0 {
			first = params
		} else if params != first {
			return audioParams{}, fmt.Errorf("%w: segment %d", ErrMixedSources, span.Segment.ID)
		}
	}
	return first, nil
}

// shortCut bounds the parts that may hold too few packets to be read.
const shortCut = 250 * time.Millisecond

// cutPart copies a span out of path, its segment's file, into the new file
// part without re-encoding. The cut uses output-side -ss/-t, which drops
// whole packets by timestamp. A span shorter than a few packets (a clip that
// starts just before a segment boundary) can leave a part without audio, or
// one FFmpeg cannot open again; cutPart then reports false.
func cutPart(ctx context.Context, ffmpeg, ffprobe, path, part string, span Span) (bool, error) {
	seconds := func(d time.Duration) string {
		return strconv.FormatFloat(d.Seconds(), 'f', 9, 64)
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-n", "-i", path,
		"-ss", seconds(span.Offset), "-t", seconds(span.Length), "-map", "0:a:0", "-c:a", "copy",
		"-f", dayMuxers[strings.ToLower(filepath.Ext(part))], part}
	if out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		return false, fmt.Errorf("ffmpeg copy cut failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	info, err := os.Stat(part)
	if err != nil {
		return false, err
	}
	if span.Length >= shortCut {
		if info.Size() == 0 {
			return false, fmt.Errorf("segment %d: the cut is empty", span.Segment.ID)
		}
		return true, nil
	}
	if _, err := packetDuration(ctx, ffprobe, part); errors.Is(err, ErrUnreadableMedia) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, nil
}

// exportCopy cuts every span without re-encoding and joins the parts into
// output. The concat demuxer's in- and outpoints are not used because FFmpeg
// ignores them when stream copying Ogg and FLAC. Spans too short to hold
// readable audio are left out.
func exportCopy(ctx context.Context, root, output, ext string, spans []Span, ffmpeg, ffprobe string) error {
	muxer := dayMuxers[ext]
	if muxer == "" {
		return ErrNotCopyable
	}
	dir, err := os.MkdirTemp(filepath.Dir(output), ".archiver-copy-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	var list strings.Builder
	list.WriteString("ffconcat version 1.0\n")
	var parts []string
	for i, span := range spans {
		path, err := SafePath(root, span.Segment.Path)
		if err != nil {
			return fmt.Errorf("segment %d: %w", span.Segment.ID, err)
		}
		name := fmt.Sprintf("part-%04d%s", i, ext)
		part := filepath.Join(dir, name)
		ok, err := cutPart(ctx, ffmpeg, ffprobe, path, part, span)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		parts = append(parts, part)
		fmt.Fprintf(&list, "file '%s'\n", name)
	}
	if len(parts) == 0 {
		return errors.New("the cut is empty")
	}
	if len(parts) == 1 {
		return os.Rename(parts[0], output)
	}
	listName := filepath.Join(dir, "parts.ffconcat")
	if err := os.WriteFile(listName, []byte(list.String()), 0600); err != nil {
		return err
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y", "-f", "concat", "-safe", "0", "-i", listName,
		"-map", "0:a:0", "-c:a", "copy", "-f", muxer, output}
	if out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg copy join failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// spanGraph returns FFmpeg input arguments and a filter graph labelled [out]
// that concatenates contiguous spans (as Resolve returns them) of one
// station's segments.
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
		if span.Segment.StationID != stationID || i > 0 && (spanStart.Before(lastEnd) || spanStart.Sub(lastEnd) > joinTolerance) {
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
	args = append(args, threadArgs()...)
	args = append(args, destination)
	if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		os.Remove(destination)
		return 0, fmt.Errorf("ffmpeg speech rendering failed: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return total, nil
}

// validateExport probes a rendered clip: the codec (the format, or the source
// codec for copy), the channels and sample rate a conversion asked for, and
// the duration. Stream copy cuts at packet boundaries, so it allows up to one
// packet (about 120 ms) per span.
func validateExport(ctx context.Context, ffprobe, path string, opts ExportOptions, sourceCodec string, streamCopy bool, duration time.Duration, spans int) error {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	output, err := exec.CommandContext(probeCtx, ffprobe, "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name,sample_rate,channels:format=duration", "-of", "json", path).Output()
	if err != nil {
		return fmt.Errorf("probe exported audio: %w", err)
	}
	var result struct {
		Streams []struct {
			Codec      string `json:"codec_name"`
			SampleRate string `json:"sample_rate"`
			Channels   int    `json:"channels"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	want := opts.Format
	if opts.Format == "copy" {
		want = sourceCodec
	}
	if err := json.Unmarshal(output, &result); err != nil || len(result.Streams) != 1 || want == "" || result.Streams[0].Codec != want {
		return errors.New("exported audio has an invalid codec")
	}
	stream := result.Streams[0]
	if opts.Channels == "mono" && stream.Channels != 1 || opts.Channels == "stereo" && stream.Channels != 2 {
		return errors.New("exported audio has the wrong number of channels")
	}
	if opts.SampleRate > 0 && (opts.Format == "mp3" || opts.Format == "flac") && stream.SampleRate != strconv.Itoa(opts.SampleRate) {
		return errors.New("exported audio has the wrong sample rate")
	}
	seconds, err := strconv.ParseFloat(result.Format.Duration, 64)
	if err != nil || streamCopy && lengthNeedsPackets(want) || want == "flac" && seconds <= 0 {
		// Listing the packets of a long clip takes longer than the probe.
		if seconds, err = packetDuration(ctx, ffprobe, path); err != nil {
			return errors.New("exported audio has an invalid duration")
		}
	}
	tolerance := math.Max(0.5, duration.Seconds()*0.001)
	if streamCopy {
		tolerance = math.Max(0.25, duration.Seconds()*0.0005) + 0.12*float64(spans)
	}
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 || math.Abs(seconds-duration.Seconds()) > tolerance {
		return errors.New("exported audio has an invalid duration")
	}
	return nil
}
