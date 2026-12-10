package recorder

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"time"
)

// Effort is the encoders' compression level. A higher level gives smaller
// files or better quality at the same bit rate for more CPU time; it never
// changes the chosen bit rate or codec.
type Effort struct {
	// Opus is libopus' compression_level, 0 (fastest) to 10 (best).
	Opus int `json:"opus"`
	// FLAC is the FLAC compression_level, 0 (fastest) to 12 (smallest).
	FLAC int `json:"flac"`
	// Reason explains how the level was chosen, for the operator.
	Reason string `json:"reason"`
	set    bool
}

// DefaultEffort is used when no measurement is available: the best Opus
// level and FLAC level 8, which suit any machine that can run FFmpeg for a
// handful of stations.
func DefaultEffort() Effort {
	return Effort{Opus: 10, FLAC: 8, Reason: "default", set: true}
}

func (e Effort) opus() int {
	if !e.set {
		return 10
	}
	return min(max(e.Opus, 0), 10)
}

func (e Effort) flac() int {
	if !e.set {
		return 8
	}
	return min(max(e.FLAC, 0), 12)
}

// FixedEffort is an operator-chosen Opus level (0–10); FLAC follows it.
func FixedEffort(level int) (Effort, error) {
	if level < 0 || level > 10 {
		return Effort{}, errors.New("encoder effort must be between 0 and 10")
	}
	return Effort{Opus: level, FLAC: min(level, 8), Reason: fmt.Sprintf("fixed level %d", level), set: true}, nil
}

// cpuBudget is the share of all cores the encoders together may plan to use,
// leaving room for FFmpeg's demuxing, the web server, exports and the OS.
const cpuBudget = 0.25

// opusCost approximates libopus' CPU cost at a level relative to level 10;
// level 0 still costs about a third of level 10.
func opusCost(level int) float64 {
	return 0.35 + 0.065*float64(level)
}

// ChooseEffort picks the highest Opus level at which encoders concurrent
// encoders stay within cpuBudget of cores. speed is how many times faster
// than real time one core encodes stereo Opus at level 10 (0 = unknown).
func ChooseEffort(cores int, speed float64, encoders int) Effort {
	if cores < 1 {
		cores = 1
	}
	if encoders < 1 {
		encoders = 1
	}
	if speed <= 0 {
		// Without a measurement, assume a slow single-board computer.
		speed = 40
	}
	budget := cpuBudget * float64(cores)
	level := 0
	for candidate := 10; candidate >= 0; candidate-- {
		if float64(encoders)*opusCost(candidate)/speed <= budget {
			level = candidate
			break
		}
	}
	flac := 8
	switch {
	case level < 5:
		flac = 2
	case level < 8:
		flac = 5
	}
	return Effort{Opus: level, FLAC: flac, set: true,
		Reason: fmt.Sprintf("auto: %d cores, Opus %.0fx real time per core, %d encoders", cores, speed, encoders)}
}

// MeasureOpusSpeed encodes 20 seconds of a generated stereo signal at the
// highest Opus level on one thread and returns the real-time factor.
func MeasureOpusSpeed(ctx context.Context, ffmpeg string) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	const seconds = 20
	start := time.Now()
	cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-threads", "1",
		"-f", "lavfi", "-i", fmt.Sprintf("anoisesrc=d=%d:c=pink:r=48000:a=0.3,aformat=channel_layouts=stereo", seconds),
		"-c:a", "libopus", "-b:a", "128k", "-compression_level", "10", "-f", "null", "-")
	if output, err := cmd.CombinedOutput(); err != nil {
		return 0, fmt.Errorf("encoder benchmark failed: %w: %s", err, output)
	}
	elapsed := time.Since(start).Seconds()
	if elapsed <= 0 {
		return 0, errors.New("encoder benchmark took no time")
	}
	return seconds / elapsed, nil
}

// AdaptiveEffort measures this machine once and then chooses the effort for
// the number of encoders running at the time a recording starts.
type AdaptiveEffort struct {
	Cores int
	Speed float64
}

// NewAdaptiveEffort runs the benchmark; on failure the speed stays unknown
// and ChooseEffort's conservative assumption applies.
func NewAdaptiveEffort(ctx context.Context, ffmpeg string) (AdaptiveEffort, error) {
	speed, err := MeasureOpusSpeed(ctx, ffmpeg)
	return AdaptiveEffort{Cores: runtime.NumCPU(), Speed: speed}, err
}

func (a AdaptiveEffort) For(encoders int) Effort {
	return ChooseEffort(a.Cores, a.Speed, encoders)
}
