package transcribe

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Speech detection is a cheap local heuristic, not a classifier. FFmpeg
// measures, for every 32 ms frame of 16 kHz mono audio, the RMS level
// (astats) and the spectral flatness (aspectralstats), and silencedetect
// marks pauses. Each analysis window then gets a 0–1 score from three
// signals that usually separate talk from music on radio:
//
//   - pauses: speech has many short pauses between phrases, music rarely
//     does (share of the window in silences of at least 150 ms);
//   - energy fluctuation: syllables make the level of speech jump, while
//     produced music is compressed and steady (standard deviation of the
//     frame level in dB, over the non-silent frames);
//   - spectral flatness: voiced and unvoiced speech is noisier than tonal
//     music (mean flatness of the non-silent frames).
//
// Speech over a music bed, rap and very dynamic music can be misjudged;
// the thresholds are settings so an administrator can tune them.

// SpeechOptions are the heuristic's thresholds.
type SpeechOptions struct {
	// SilenceDB is the level below which audio counts as silence, in dBFS
	// (default -40).
	SilenceDB float64
	// Window is the analysis window (default 10 s).
	Window time.Duration
}

func (o SpeechOptions) normalized() SpeechOptions {
	if o.SilenceDB == 0 || o.SilenceDB > -10 || o.SilenceDB < -90 {
		o.SilenceDB = -40
	}
	if o.Window < time.Second || o.Window > 5*time.Minute {
		o.Window = 10 * time.Second
	}
	return o
}

// SpeechWindow is the score of one analysis window, relative to the start
// of the analysed audio.
type SpeechWindow struct {
	Start, End time.Duration
	// Score is how likely the window is speech, from 0 to 1.
	Score float64
	// Silent windows contain almost no audio above the silence level.
	Silent bool
	// The measured signals, for diagnostics.
	Pauses, LevelSpread, Flatness float64
}

// AnalyzeSpeech scores audio in windows with FFmpeg's silencedetect, astats
// and aspectralstats filters. Nothing leaves the machine.
func AnalyzeSpeech(ctx context.Context, ffmpeg, path string, opts SpeechOptions) ([]SpeechWindow, error) {
	opts = opts.normalized()
	filter := fmt.Sprintf("aformat=sample_rates=16000:channel_layouts=mono,silencedetect=n=%.1fdB:d=0.15,"+
		"aspectralstats=win_size=1024:measure=flatness,"+
		"astats=metadata=1:reset=1:measure_overall=none:measure_perchannel=RMS_level,ametadata=mode=print:file=-", opts.SilenceDB)
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(runCtx, ffmpeg, "-nostdin", "-hide_banner", "-nostats", "-loglevel", "error", "-i", path,
		"-af", filter, "-f", "null", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{buffer: &stderr, limit: 4096}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("speech analysis: %w", err)
	}
	windows, parseErr := ParseSpeechStats(stdout, opts)
	_, _ = io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("speech analysis failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return windows, parseErr
}

type speechFrame struct {
	at       float64
	level    float64
	flatness float64
}

// ParseSpeechStats reads FFmpeg ametadata output and scores it in windows.
func ParseSpeechStats(r io.Reader, opts SpeechOptions) ([]SpeechWindow, error) {
	opts = opts.normalized()
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	var frames []speechFrame
	type silence struct{ start, end float64 }
	var silences []silence
	openSilence := math.NaN()
	seenStart, seenEnd := map[string]bool{}, map[string]bool{}
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "frame:"):
			_, after, ok := strings.Cut(line, "pts_time:")
			if !ok {
				continue
			}
			at, err := strconv.ParseFloat(strings.Fields(after)[0], 64)
			if err != nil || math.IsNaN(at) || at < 0 {
				continue
			}
			frames = append(frames, speechFrame{at: at, level: math.Inf(-1)})
			if len(frames) > 2_000_000 {
				return nil, errors.New("speech analysis output is too long")
			}
		case len(frames) == 0:
		case strings.HasPrefix(line, "lavfi.astats.1.RMS_level="):
			value := strings.TrimPrefix(line, "lavfi.astats.1.RMS_level=")
			if level, err := strconv.ParseFloat(value, 64); err == nil {
				frames[len(frames)-1].level = level
			}
		case strings.HasPrefix(line, "lavfi.aspectralstats.1.flatness="):
			if flat, err := strconv.ParseFloat(strings.TrimPrefix(line, "lavfi.aspectralstats.1.flatness="), 64); err == nil &&
				!math.IsNaN(flat) {
				frames[len(frames)-1].flatness = flat
			}
		case strings.HasPrefix(line, "lavfi.silence_start="):
			value := strings.TrimPrefix(line, "lavfi.silence_start=")
			if start, err := strconv.ParseFloat(value, 64); err == nil && !seenStart[value] {
				seenStart[value] = true
				openSilence = math.Max(0, start)
			}
		case strings.HasPrefix(line, "lavfi.silence_end="):
			value := strings.TrimPrefix(line, "lavfi.silence_end=")
			if end, err := strconv.ParseFloat(value, 64); err == nil && !seenEnd[value] && !math.IsNaN(openSilence) {
				seenEnd[value] = true
				silences = append(silences, silence{openSilence, end})
				openSilence = math.NaN()
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(frames) == 0 {
		return nil, nil
	}
	sort.SliceStable(frames, func(i, j int) bool { return frames[i].at < frames[j].at })
	total := frames[len(frames)-1].at + 0.032
	if !math.IsNaN(openSilence) {
		silences = append(silences, silence{openSilence, total})
	}
	window := opts.Window.Seconds()
	var out []SpeechWindow
	next := 0
	for start := 0.0; start < total; start += window {
		end := math.Min(start+window, total)
		if end-start < 1 && len(out) > 0 {
			// Fold a short tail into the previous window's range.
			out[len(out)-1].End = time.Duration(end * float64(time.Second))
			break
		}
		var levels, flats []float64
		for next < len(frames) && frames[next].at < end {
			if frames[next].level > opts.SilenceDB {
				levels = append(levels, frames[next].level)
				flats = append(flats, frames[next].flatness)
			}
			next++
		}
		var paused float64
		for _, s := range silences {
			paused += math.Max(0, math.Min(s.end, end)-math.Max(s.start, start))
		}
		w := SpeechWindow{Start: time.Duration(start * float64(time.Second)), End: time.Duration(end * float64(time.Second))}
		frameCount := math.Max(1, (end-start)/0.032)
		if float64(len(levels)) < 0.1*frameCount {
			w.Silent = true
			out = append(out, w)
			continue
		}
		w.Pauses = paused / (end - start)
		w.LevelSpread = stddev(levels)
		w.Flatness = mean(flats)
		w.Score = SpeechScore(w.Pauses, w.LevelSpread, w.Flatness)
		out = append(out, w)
	}
	return out, nil
}

// SpeechScore combines the three signals into a 0–1 score: 45 % level
// spread (3 dB → 0, 9 dB → 1), 35 % pauses (0 → 0, 15 % of the window or
// more → 1) and 20 % flatness (0.05 → 0, 0.30 → 1).
func SpeechScore(pauses, levelSpread, flatness float64) float64 {
	clamp := func(v float64) float64 { return math.Max(0, math.Min(1, v)) }
	score := 0.45*clamp((levelSpread-3)/6) + 0.35*clamp(pauses/0.15) + 0.20*clamp((flatness-0.05)/0.25)
	return math.Round(score*1000) / 1000
}

func mean(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	var sum float64
	for _, v := range values {
		sum += v
	}
	return sum / float64(len(values))
}

func stddev(values []float64) float64 {
	if len(values) < 2 {
		return 0
	}
	m := mean(values)
	var sum float64
	for _, v := range values {
		sum += (v - m) * (v - m)
	}
	return math.Sqrt(sum / float64(len(values)))
}

// Range is a time range relative to the analysed audio.
type Range struct{ Start, End time.Duration }

// SpeechRanges merges windows scoring at least minScore into ranges. Ranges
// closer than join are merged, each is padded by pad on both sides
// (clamped to the audio), and ranges shorter than minLength are dropped.
func SpeechRanges(windows []SpeechWindow, minScore float64, join, pad, minLength time.Duration) []Range {
	var ranges []Range
	var limit time.Duration
	for _, w := range windows {
		limit = max(limit, w.End)
		if w.Silent || w.Score < minScore {
			continue
		}
		if n := len(ranges); n > 0 && w.Start-ranges[n-1].End <= join {
			ranges[n-1].End = w.End
			continue
		}
		ranges = append(ranges, Range{w.Start, w.End})
	}
	out := ranges[:0]
	for _, r := range ranges {
		r.Start, r.End = max(0, r.Start-pad), min(limit, r.End+pad)
		if n := len(out); n > 0 && r.Start <= out[n-1].End {
			out[n-1].End = r.End
			continue
		}
		out = append(out, r)
	}
	result := out[:0]
	for _, r := range out {
		if r.End-r.Start >= minLength {
			result = append(result, r)
		}
	}
	return result
}
