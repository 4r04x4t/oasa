package recorder

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type progressReport struct {
	at     time.Duration
	micros int64
}

// loadProgress reads a progress trace recorded from a real stream with the
// recorder's own FFmpeg arguments: wall-clock seconds since the first report
// and FFmpeg's out_time_us, one report per line.
func loadProgress(t *testing.T, path string) []progressReport {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var reports []progressReport
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		wall, media, ok := strings.Cut(line, "\t")
		seconds, err1 := strconv.ParseFloat(wall, 64)
		micros, err2 := strconv.ParseInt(media, 10, 64)
		if !ok || err1 != nil || err2 != nil {
			t.Fatalf("%s: bad line %q", path, line)
		}
		reports = append(reports, progressReport{at: time.Duration(seconds * float64(time.Second)), micros: micros})
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(reports) < 100 {
		t.Fatalf("%s: only %d reports", path, len(reports))
	}
	return reports
}

// replay feeds reports to a fresh run clock, as the recorder does, and
// returns the index of the first rejected report (-1 if none) and the
// largest tolerance used.
func replay(reports []progressReport) (int, time.Duration) {
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	var clock runClock
	var widest time.Duration
	for i, report := range reports {
		next, changed, err := clock.report(base.Add(report.at), report.micros)
		if err != nil {
			return i, widest
		}
		widest = max(widest, clock.delivery.tolerance())
		if changed {
			clock.commit(next)
		}
	}
	return -1, widest
}

// replayFixed is the recorder before adaptive tolerance: every report was
// checked against a fixed 1.5 s. It includes the settling fix (a report that
// moves the anchor is not calm), so a failure is the tolerance's.
func replayFixed(reports []progressReport) int {
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	var anchor runAnchor
	settled, calm := false, 0
	for i, report := range reports {
		at := base.Add(report.at)
		var err error
		switch {
		case i == 0:
			anchor, err = advanceCheckpoint(anchor, at, report.micros)
		case !settled:
			var drift time.Duration
			previous := anchor
			anchor, drift, err = absorbBurst(anchor, at, report.micros)
			if drift <= settleCalm && anchor.UTC.Equal(previous.UTC) {
				calm++
			} else {
				calm = 0
			}
			settled = calm >= settleReports || report.at-reports[0].at >= settleDeadline
		default:
			anchor, err = advanceCheckpoint(anchor, at, report.micros)
		}
		if err != nil {
			return i
		}
	}
	return -1
}

func progressTraces(t *testing.T) map[string][]progressReport {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", "progress", "*.tsv"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no progress traces: %v", err)
	}
	traces := make(map[string][]progressReport)
	for _, path := range paths {
		traces[filepath.Base(path)] = loadProgress(t, path)
	}
	return traces
}

// Progress patterns recorded from real HLS and Ogg FLAC streams failed the
// fixed 1.5 s tolerance within seconds to minutes; the adaptive tolerance
// accepts them in full, without widening beyond what each source needs.
func TestRecordedProgressPatternsKeepRecording(t *testing.T) {
	for name, reports := range progressTraces(t) {
		failed, widest := replay(reports)
		if failed >= 0 {
			t.Errorf("%s: rejected report %d at %s (media %.3f s)", name, failed, reports[failed].at, float64(reports[failed].micros)/1e6)
		}
		fixed := replayFixed(reports)
		if fixed < 0 {
			t.Errorf("%s: the fixed tolerance accepted the whole trace; it does not reproduce the bug", name)
		}
		limit := 4 * time.Second
		if strings.HasPrefix(name, "hls-") {
			limit = maxClockTolerance
		}
		if widest > limit {
			t.Errorf("%s: tolerance widened to %s, want at most %s", name, widest, limit)
		}
		t.Logf("%s: %d reports, fixed tolerance failed at report %d, adaptive widest %s", name, len(reports), fixed, widest)
	}
}

// A clock that genuinely diverges is still detected on top of the same
// delivery patterns: audio lost without catch-up, and a source delivering
// slower than real time.
func TestRecordedProgressPatternsStillDetectDivergence(t *testing.T) {
	for name, reports := range progressTraces(t) {
		after := 60 * time.Second
		// Lost audio: from 60 s on, the media clock is behind, as if a
		// stretch of audio never arrived: 35 s is beyond every tolerance
		// cap; 20 s is below the cap but beyond the widest adaptive
		// tolerance (HLS: about two 6 s segments); 5 s exceeds the FLAC
		// tolerance. A loss within the HLS tolerance (one media segment)
		// is not detectable from progress reports, because the drift right
		// after a delivery legitimately wanders by up to a segment while
		// FFmpeg's playlist reloads slip; FFmpeg keeps the timestamp gap of
		// a skipped segment instead (TestSkippedHLSSegmentLeavesAGapNotAShift).
		losses := []int64{35_000_000, 20_000_000}
		if !strings.HasPrefix(name, "hls-") {
			losses = append(losses, 5_000_000)
		}
		for _, loss := range losses {
			lost := make([]progressReport, len(reports))
			copy(lost, reports)
			for i := range lost {
				if lost[i].at >= after {
					lost[i].micros -= loss
				}
			}
			// Keep the media clock monotonic: hold it until it passes the
			// last value reported before the loss.
			held := int64(0)
			for i := range lost {
				if lost[i].micros < held {
					lost[i].micros = held
				}
				held = lost[i].micros
			}
			if failed, _ := replay(lost); failed < 0 || reports[failed].at > after+90*time.Second {
				t.Errorf("%s: %d s of lost audio not detected in time (report %d)", name, loss/1_000_000, failed)
			}
		}
		// Slow source: from 60 s on, media advances at 90% of real time.
		slow := make([]progressReport, len(reports))
		copy(slow, reports)
		var pivot int64 = -1
		for i := range slow {
			if slow[i].at >= after {
				if pivot < 0 {
					pivot = slow[i].micros
				}
				slow[i].micros = pivot + (slow[i].micros-pivot)*9/10
			}
		}
		failed, widest := replay(slow)
		// The drift grows by 0.1 s per second, so detection needs about
		// ten times the tolerance plus one delivery step.
		bound := after + 10*widest + 15*time.Second
		if failed < 0 || reports[failed].at > bound {
			t.Errorf("%s: slow clock not detected by %s (report %d)", name, bound, failed)
		}
	}
}

func TestDeliveryClockGranularity(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var c deliveryClock
	feed := func(at time.Duration, micros int64) bool { return c.observe(base.Add(at), micros) }
	feed(0, 20_000_000)
	// A connect burst: large steps every 0.5 s are fine granularity.
	for i := 1; i <= 4; i++ {
		feed(time.Duration(i)*500*time.Millisecond, int64(20_000_000+i*5_000_000))
	}
	if got := c.tolerance(); got != baseClockTolerance {
		t.Fatalf("burst widened the tolerance to %s", got)
	}
	// Continuous delivery keeps the base tolerance.
	at, media := 2*time.Second, int64(40_000_000)
	for i := 0; i < 20; i++ {
		at += 500 * time.Millisecond
		media += 500_000
		feed(at, media)
	}
	if got := c.tolerance(); got != baseClockTolerance {
		t.Fatalf("continuous delivery: tolerance %s", got)
	}
	// Waiting for a delivery is not an advance.
	if feed(at+500*time.Millisecond, media) {
		t.Fatal("unchanged media time counted as an advance")
	}
	// A 6 s HLS segment after 6 s of waiting.
	at += 6 * time.Second
	media += 6_000_000
	feed(at, media)
	if got, want := c.tolerance(), baseClockTolerance+2*(6*time.Second-progressPeriod); got != want {
		t.Fatalf("HLS step: tolerance %s, want %s", got, want)
	}
	// A long wait followed by a small step is lost audio, not coarse
	// granularity: the sample is the small step.
	var d deliveryClock
	d.observe(base, 0)
	d.observe(base.Add(20*time.Second), 500_000)
	if got := d.tolerance(); got != baseClockTolerance {
		t.Fatalf("stall without catch-up widened the tolerance to %s", got)
	}
	// Huge steps are capped.
	var e deliveryClock
	e.observe(base, 0)
	e.observe(base.Add(time.Minute), 60_000_000)
	if got := e.tolerance(); got != maxClockTolerance {
		t.Fatalf("cap: %s", got)
	}
	// The window forgets an old coarse sample.
	at, media = time.Minute, 60_000_000
	for i := 0; i < granularityWindow; i++ {
		at += 500 * time.Millisecond
		media += 500_000
		e.observe(base.Add(at), media)
	}
	if got := e.tolerance(); got != baseClockTolerance {
		t.Fatalf("window kept an old sample: %s", got)
	}
}

// A connect burst spread over several progress reports (Danubius MP3 sent
// 25 s of audio over about 4 s) is absorbed; before, three reports inside the
// burst counted as calm, the run settled mid-burst and the rest of the burst
// failed the settled check 4 s after the start.
func TestLongBurstDoesNotSettleEarly(t *testing.T) {
	var reports []progressReport
	media := int64(0)
	for i := 0; i < 9; i++ { // 25 s of audio in 4 s
		media += 2_800_000
		reports = append(reports, progressReport{at: time.Duration(i) * 500 * time.Millisecond, micros: media})
	}
	for i := 9; i < 200; i++ {
		media += 500_000
		reports = append(reports, progressReport{at: time.Duration(i) * 500 * time.Millisecond, micros: media})
	}
	if failed, _ := replay(reports); failed >= 0 {
		t.Fatalf("rejected report %d", failed)
	}
}

// steady returns reports of a continuous source every 0.5 s until end; media
// maps the wall time to the media time.
func steady(end time.Duration, media func(time.Duration) time.Duration) []progressReport {
	var reports []progressReport
	for at := time.Duration(0); at <= end; at += progressPeriod {
		reports = append(reports, progressReport{at: at, micros: media(at).Microseconds()})
	}
	return reports
}

// A pause of this machine or the network delays the audio but does not lose
// it: the first reports afterwards are behind and the next ones catch up. Such
// pauses ended every recording of a small server at the same moment.
func TestLateAudioThatCatchesUpKeepsRecording(t *testing.T) {
	for _, from := range []time.Duration{time.Second, 60 * time.Second} {
		late := steady(90*time.Second, func(at time.Duration) time.Duration {
			switch behind := at - from; {
			case behind <= 0:
				return at
			case behind < 5*time.Second:
				return from + behind/10 // hardly anything arrives
			case behind < 8*time.Second:
				return at - (8*time.Second-behind)*3/2 // catching up
			}
			return at
		})
		if failed, _ := replay(late); failed >= 0 {
			t.Errorf("pause at %s: rejected the report at %s", from, late[failed].at)
		}
	}
}

// While the audio is late nothing is trusted, so what was lost in a pause
// never gets a wrong time on the timeline.
func TestLateAudioIsNotTrustedUntilItCatchesUp(t *testing.T) {
	base := time.Date(2026, 12, 25, 1, 0, 0, 0, time.UTC)
	var clock runClock
	report := func(at, media time.Duration) (bool, error) {
		next, changed, err := clock.report(base.Add(at), media.Microseconds())
		if err == nil && changed {
			clock.commit(next)
		}
		return changed, err
	}
	for at := time.Duration(0); at <= 20*time.Second; at += progressPeriod {
		if _, err := report(at, at); err != nil {
			t.Fatal(err)
		}
	}
	trusted := clock.anchor
	if changed, err := report(24*time.Second, 21*time.Second); changed || err != nil {
		t.Fatalf("late report: changed %v, error %v", changed, err)
	}
	if clock.anchor != trusted {
		t.Fatalf("trusted %+v while the audio was late, want %+v", clock.anchor, trusted)
	}
	if changed, err := report(25*time.Second, 25*time.Second); !changed || err != nil {
		t.Fatalf("after catching up: changed %v, error %v", changed, err)
	}
	// Media ahead of real time cannot be waiting audio.
	if _, err := report(26*time.Second, 30*time.Second); err == nil {
		t.Fatal("a media clock that jumps ahead was accepted")
	}
}

func TestLostAudioStillEndsTheRunAfterTheCatchUpTime(t *testing.T) {
	const at = 60 * time.Second
	lost := steady(120*time.Second, func(now time.Duration) time.Duration {
		if now < at {
			return now
		}
		return max(at, now-3*time.Second)
	})
	failed, _ := replay(lost)
	if failed < 0 {
		t.Fatal("3 s of lost audio were not detected")
	}
	if got := lost[failed].at; got < at+catchUpTime || got > at+catchUpTime+5*time.Second {
		t.Errorf("detected at %s, want soon after %s", got, at+catchUpTime)
	}
}
