package recorder

import (
	"errors"
	"time"
)

// Media-clock tolerance. The recorder maps FFmpeg's media clock to UTC with a
// run anchor and checks every progress report against it. Continuous sources
// (Icecast MP3/AAC) deliver audio with every 0.5 s report, so a fixed
// tolerance works. Other sources deliver audio in steps: HLS one media
// segment (typically 6 s, after a playlist reload) at a time, Ogg FLAC whole
// pages of about 0.4 s with network jitter on top. Between two deliveries the
// media clock stands still while real time runs on, so a fixed tolerance of
// 1.5 s made such sources reconnect every few segments.
//
// deliveryClock learns the delivery granularity of the source from the
// progress reports themselves and widens the tolerance accordingly:
//
//   - A report whose media time did not advance is waiting for the next
//     delivery and is not checked; a source that stops delivering entirely is
//     caught by the stall detector instead.
//   - When the media time advances, the granularity sample is the smaller of
//     the media step and the wall time since the previous advance. A connect
//     burst (large steps in quick succession) therefore counts as fine
//     granularity, and a stall followed by no catch-up (small step after a
//     long wait) counts as fine granularity too, so lost audio is still a
//     divergence. A 6 s HLS segment arriving 6 s after the previous one
//     counts as 6 s.
//   - The tolerance is baseClockTolerance plus twice the excess of the
//     largest recent sample over the report period, capped at
//     maxClockTolerance. A continuous source keeps exactly 1.5 s.
//
// A genuinely diverging clock (a source delivering slower than real time,
// or audio lost without catch-up) still drifts by more than the tolerance
// and is detected; only the detection threshold depends on the source.
const (
	progressPeriod = 500 * time.Millisecond
	// checkpointEvery is how often at most a run's progress is written to
	// run.json; salvageSlack must stay larger than it and a report together.
	checkpointEvery    = time.Second
	baseClockTolerance = 1500 * time.Millisecond
	maxClockTolerance  = 30 * time.Second
	granularityWindow  = 16
	// catchUpTime is how long audio may arrive late before the run ends. When
	// this machine or the network is held up for a few seconds, the audio waits
	// in the connection and arrives faster than real time afterwards; the first
	// reports after the pause are still behind.
	catchUpTime = 10 * time.Second
)

type deliveryClock struct {
	have        bool
	lastUS      int64
	lastAdvance time.Time
	samples     [granularityWindow]time.Duration
	next, count int
}

// observe records a progress report. It returns false when the media time
// has not advanced since the previous report (including the first report,
// which only starts the clock).
func (c *deliveryClock) observe(at time.Time, micros int64) bool {
	if !c.have {
		c.have, c.lastUS, c.lastAdvance = true, micros, at
		return true
	}
	if micros <= c.lastUS {
		return micros < c.lastUS // backwards is reported to the caller as a change
	}
	step := time.Duration(micros-c.lastUS) * time.Microsecond
	sample := min(step, at.Sub(c.lastAdvance))
	c.samples[c.next] = max(sample, 0)
	c.next = (c.next + 1) % granularityWindow
	c.count = min(c.count+1, granularityWindow)
	c.lastUS, c.lastAdvance = micros, at
	return true
}

// granularity is the largest recent delivery granularity.
func (c *deliveryClock) granularity() time.Duration {
	var g time.Duration
	for i := 0; i < c.count; i++ {
		g = max(g, c.samples[i])
	}
	return g
}

// tolerance is the allowed difference between the media clock and observed
// UTC for the current delivery granularity.
func (c *deliveryClock) tolerance() time.Duration {
	excess := c.granularity() - progressPeriod
	if excess <= 0 {
		return baseClockTolerance
	}
	return min(baseClockTolerance+2*excess, maxClockTolerance)
}

// runClock is the media-clock state of one capture: the run anchor, whether
// the connect burst has settled, and the source's delivery granularity.
type runClock struct {
	anchor      runAnchor
	ready       bool
	settled     bool
	calm        int
	firstReport time.Time
	delivery    deliveryClock
	lateSince   time.Time // first report that is behind; zero when in time
}

// report checks a progress report and returns the anchor to persist. changed
// is false when there is nothing new to persist: the media time has
// not advanced since the previous report, or it is behind and may still catch
// up, and what is recorded meanwhile is not trusted. The caller persists next and then
// calls commit.
func (c *runClock) report(at time.Time, micros int64) (next runAnchor, changed bool, err error) {
	if !c.delivery.observe(at, micros) {
		return c.anchor, false, nil
	}
	tolerance := c.delivery.tolerance()
	switch {
	case !c.ready:
		next, err = advanceCheckpoint(c.anchor, at, micros)
		c.firstReport = at
	case !c.settled:
		var drift time.Duration
		next, drift, err = absorbBurstWithin(c.anchor, at, micros, tolerance)
		// A report that moved the anchor is still inside the burst, not
		// calm, even though its drift is reported as zero; otherwise a
		// burst spread over more than three reports settled mid-burst and
		// the rest of it failed the settled check.
		if drift <= settleCalm && next.UTC.Equal(c.anchor.UTC) {
			c.calm++
		} else {
			c.calm = 0
		}
		if c.calm >= settleReports || at.Sub(c.firstReport) >= settleDeadline {
			c.settled = true
		}
	default:
		next, err = advanceCheckpointWithin(c.anchor, at, micros, tolerance)
	}
	if errors.Is(err, errClockDiverged) && at.After(c.anchor.UTC.Add(time.Duration(micros)*time.Microsecond)) {
		if c.lateSince.IsZero() {
			c.lateSince = at
		}
		if at.Sub(c.lateSince) < catchUpTime {
			return c.anchor, false, nil
		}
	}
	if err != nil {
		return c.anchor, false, err
	}
	c.lateSince = time.Time{}
	return next, true, nil
}

// commit makes a persisted anchor the current one.
func (c *runClock) commit(next runAnchor) {
	c.anchor, c.ready = next, true
}
