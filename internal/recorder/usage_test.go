package recorder

import (
	"errors"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestCheckCapacity(t *testing.T) {
	running := []Usage{{CPUPercent: 150, InputKbps: 128}, {CPUPercent: -1, InputKbps: 64}}
	if err := checkCapacity(Limits{}, running, 320, 4); err != nil {
		t.Fatalf("no limits: %v", err)
	}
	for name, test := range map[string]struct {
		limits    Limits
		candidate int64
		cores     int
		refused   bool
	}{
		"recorder count reached":  {Limits{MaxRecorders: 2}, 0, 4, true},
		"recorder count free":     {Limits{MaxRecorders: 3}, 0, 4, false},
		"cpu share reached":       {Limits{MaxCPUPercent: 30}, 0, 4, true}, // 150% of one core = 37.5% of four
		"cpu share free":          {Limits{MaxCPUPercent: 40}, 0, 4, false},
		"bandwidth would exceed":  {Limits{MaxInputKbps: 400}, 256, 4, true},
		"bandwidth fits":          {Limits{MaxInputKbps: 448}, 256, 4, false},
		"unknown candidate rate":  {Limits{MaxInputKbps: 200}, 0, 4, false},
		"single core cpu reached": {Limits{MaxCPUPercent: 100}, 0, 1, true},
	} {
		err := checkCapacity(test.limits, running, test.candidate, test.cores)
		if refused := errors.Is(err, ErrCapacity); refused != test.refused {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestProcessSample(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process CPU is measured on Linux only")
	}
	// Measure from a baseline taken now: the process CPU since its start
	// includes earlier tests, which run on several cores under -race.
	base, err := processCPU(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	sample := processSample{pid: os.Getpid(), started: time.Now(), sampledAt: time.Now(), cpu: base}
	deadline := time.Now().Add(700 * time.Millisecond)
	for x := 0; time.Now().Before(deadline); x++ {
		_ = x * x
	}
	if percent := sample.sample(time.Now()); percent < 30 || percent > 400 {
		t.Fatalf("busy process measured at %.1f%%", percent)
	}
	if (&processSample{}).sample(time.Now()) != -1 {
		t.Fatal("no process should be unknown")
	}
	now := time.Now()
	out := processSample{outFirst: 0, outFirstT: now, outLast: 80000, outLastT: now.Add(10 * time.Second)}
	if kbps := out.outputKbps(); kbps != 64 {
		t.Fatalf("output rate %d", kbps)
	}
}

// The incoming rate of a copied stream is measured from the bytes written
// over the last minute, so a FLAC stream without a probed bit rate shows a
// rate; a transcoded stream keeps the probed rate, because its received
// bytes are not observable.
func TestMeasuredInputRate(t *testing.T) {
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var p processSample
	if p.measuredKbps() != 0 {
		t.Fatal("no reports: the rate must be unknown")
	}
	// 16 kB a second (128 kbit/s) for 4 seconds: too short.
	for i := 0; i <= 4; i++ {
		p.record(int64(i)*16000, start.Add(time.Duration(i)*time.Second))
	}
	if p.measuredKbps() != 0 {
		t.Fatalf("4 s of reports measured %d kbit/s", p.measuredKbps())
	}
	// Then a burst-free minute at 100 kB a second (800 kbit/s, FLAC-like).
	for i := 5; i <= 120; i++ {
		p.record(64000+int64(i-4)*100000, start.Add(time.Duration(i)*time.Second))
	}
	if kbps := p.measuredKbps(); kbps != 800 {
		t.Fatalf("steady 800 kbit/s measured as %d; window %d samples", kbps, len(p.progress))
	}
	if n := len(p.progress); n < 60 || n > 62 {
		t.Fatalf("the window keeps %d samples", n)
	}
	// A new capture counts from zero: the window restarts.
	p.record(1000, start.Add(121*time.Second))
	if len(p.progress) != 1 || p.measuredKbps() != 0 {
		t.Fatalf("after a restart: %d samples, %d kbit/s", len(p.progress), p.measuredKbps())
	}

	now := start.Add(2 * time.Minute)
	m := &Manager{runs: map[int64]*runningStation{}}
	for id, decision := range map[int64]string{1: flacRecode, 2: "opus 64k", 3: "copy"} {
		run := &runningStation{done: make(chan struct{}), status: Status{State: "recording", Decision: decision}}
		if id == 2 {
			run.status.Source = &SourceInfo{Codec: "mp3", BitRate: 128000}
		}
		for i := 0; i <= 10; i++ {
			run.proc.record(int64(i)*100000, now.Add(time.Duration(i-10)*time.Second))
		}
		m.runs[id] = run
	}
	rates := map[int64]int64{}
	for _, u := range m.usageLocked(now) {
		rates[u.StationID] = u.InputKbps
	}
	if rates[1] != 800 || rates[3] != 800 {
		t.Fatalf("copied streams: %v", rates)
	}
	if rates[2] != 128 {
		t.Fatalf("a transcoded stream keeps the probed rate: %v", rates)
	}
}
