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
