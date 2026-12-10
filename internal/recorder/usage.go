package recorder

import (
	"errors"
	"fmt"
	"runtime"
	"time"
)

// ErrCapacity is returned when starting another recorder would exceed a
// configured limit. Running recorders are never stopped because of a limit.
var ErrCapacity = errors.New("recorder capacity limit reached")

// Limits bound how many recorders may run. Zero means no limit.
type Limits struct {
	// MaxRecorders is the most recorders running at the same time.
	MaxRecorders int `json:"max_recorders"`
	// MaxCPUPercent is the measured CPU share of all cores the running
	// recorders may use before no further recorder starts (1–100).
	MaxCPUPercent float64 `json:"max_cpu_percent"`
	// MaxInputKbps is the most incoming stream bandwidth, from the probed
	// source bit rates, in kbit/s.
	MaxInputKbps int64 `json:"max_input_kbps"`
}

// Usage is the measured load of one running recorder.
type Usage struct {
	StationID int64  `json:"station_id"`
	State     string `json:"state"`
	Decision  string `json:"decision,omitempty"`
	// CPUPercent is the FFmpeg process' CPU use as a share of one core;
	// -1 when it is not known yet or not measurable on this platform.
	CPUPercent float64 `json:"cpu_percent"`
	// InputKbps is the incoming rate in kbit/s: for a copied (or losslessly
	// re-encoded) stream the bytes written over the last minute, otherwise
	// the probed source bit rate (nominal); 0 if unknown.
	InputKbps int64 `json:"input_kbps"`
	// OutputKbps is what FFmpeg has written per second since this capture
	// started; 0 until it has written for a few seconds.
	OutputKbps int64 `json:"output_kbps"`
}

// processSample is the CPU measurement state of one FFmpeg process.
type processSample struct {
	pid       int
	started   time.Time
	cpu       time.Duration
	sampledAt time.Time
	percent   float64
	outFirst  int64
	outFirstT time.Time
	outLast   int64
	outLastT  time.Time
	// progress is the recent (time, bytes written) reports, about one a
	// second, for the incoming rate over the last progressWindow.
	progress []progressSample
}

// progressSample is one OnProgress report.
type progressSample struct {
	at    time.Time
	bytes int64
}

// progressWindow is how far back the measured incoming rate looks.
const progressWindow = 60 * time.Second

// record keeps a progress report for the windowed rate. A report below the
// previous one is a new capture counting from zero; the window restarts.
func (p *processSample) record(bytes int64, now time.Time) {
	if n := len(p.progress); n > 0 && bytes < p.progress[n-1].bytes {
		p.progress = p.progress[:0]
	}
	p.progress = append(p.progress, progressSample{at: now, bytes: bytes})
	for len(p.progress) > 1 && now.Sub(p.progress[1].at) >= progressWindow {
		p.progress = p.progress[1:]
	}
	if len(p.progress) > 2*int(progressWindow/time.Second) {
		// Reports came faster than once a second: keep the window's worth.
		p.progress = append(p.progress[:0], p.progress[len(p.progress)-int(progressWindow/time.Second):]...)
	}
}

// measuredKbps is the rate of bytes written over the last progressWindow,
// in kbit/s; 0 until the window holds at least 5 seconds of reports.
func (p *processSample) measuredKbps() int64 {
	n := len(p.progress)
	if n < 2 {
		return 0
	}
	first, last := p.progress[0], p.progress[n-1]
	elapsed := last.at.Sub(first.at).Seconds()
	if elapsed < 5 || last.bytes < first.bytes {
		return 0
	}
	return int64(float64(last.bytes-first.bytes) * 8 / 1000 / elapsed)
}

// writtenIsReceived reports whether a recorder's written bytes are its
// received bytes: an unchanged copy, or FLAC re-encoded losslessly to FLAC
// (about the same size). FFmpeg reads the source itself, so a transcoded
// stream's received bytes are not observable; its rate stays the probed
// one.
func writtenIsReceived(decision string) bool {
	return decision == "" || decision == "copy" || decision == flacRecode
}

// sample updates the CPU share since the previous sample (or since the
// process started) and returns it.
func (p *processSample) sample(now time.Time) float64 {
	if p.pid <= 0 {
		return -1
	}
	cpu, err := processCPU(p.pid)
	if err != nil {
		return -1
	}
	from, previous := p.started, time.Duration(0)
	if !p.sampledAt.IsZero() {
		from, previous = p.sampledAt, p.cpu
	}
	if elapsed := now.Sub(from); elapsed >= 500*time.Millisecond {
		p.percent = 100 * (cpu - previous).Seconds() / elapsed.Seconds()
		p.cpu, p.sampledAt = cpu, now
	} else if p.sampledAt.IsZero() {
		return -1
	}
	return p.percent
}

func (p *processSample) outputKbps() int64 {
	elapsed := p.outLastT.Sub(p.outFirstT).Seconds()
	if elapsed < 5 || p.outLast < p.outFirst {
		return 0
	}
	return int64(float64(p.outLast-p.outFirst) * 8 / 1000 / elapsed)
}

// Cores is the number of CPUs the limits refer to.
func Cores() int { return runtime.NumCPU() }

// checkCapacity decides whether another recorder may start, given the
// running recorders' usage and the candidate's last known input rate.
func checkCapacity(limits Limits, running []Usage, candidateKbps int64, cores int) error {
	if limits.MaxRecorders > 0 && len(running) >= limits.MaxRecorders {
		return fmt.Errorf("%w: %d of %d recorders running", ErrCapacity, len(running), limits.MaxRecorders)
	}
	var cpu float64
	var input int64
	for _, usage := range running {
		if usage.CPUPercent > 0 {
			cpu += usage.CPUPercent
		}
		input += usage.InputKbps
	}
	if cores < 1 {
		cores = 1
	}
	if share := cpu / float64(cores); limits.MaxCPUPercent > 0 && share >= limits.MaxCPUPercent {
		return fmt.Errorf("%w: recorders use %.0f%% of all CPU cores (limit %.0f%%)", ErrCapacity, share, limits.MaxCPUPercent)
	}
	if limits.MaxInputKbps > 0 && input+candidateKbps > limits.MaxInputKbps {
		return fmt.Errorf("%w: %d kbit/s incoming plus %d kbit/s exceeds %d kbit/s", ErrCapacity, input, candidateKbps, limits.MaxInputKbps)
	}
	return nil
}
