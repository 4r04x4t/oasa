package recorder

import (
	"context"
	"log"
	"sync"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
)

// Title sources of a metadata-only station, as returned by
// Manager.TitleSource.
const (
	TitleSourceStream = "stream"
	TitleSourceStatus = "status"
)

// statusCheckpointEvery is how often a status-sourced station retries
// queued titles, syncs its text log and extends its coverage.
var statusCheckpointEvery = 5 * time.Second

// statusTitles is the state of a metadata-only station whose titles come
// from an observed status page (icecast-observer): no audio connection is
// open unless the status page has no title for the mount, in which case
// the stream tracker runs as a fallback, with the audio discarded.
type statusTitles struct {
	ctx        context.Context
	observer   *metadata.Observer
	newTracker func() (*metadata.Tracker, error)
	// coverage is the open coverage row of the status titles; 0 while the
	// fallback runs or when it could not be stored.
	coverage int64
	fallback bool
	// fallbackDone is closed when the current fallback tracker returns.
	fallbackDone chan struct{}
	// writes serialises everything that decides who writes the titles: a
	// status title, a switch to or from the fallback, and the teardown.
	// It is taken before Manager.mu, never while holding it.
	writes sync.Mutex
	// closed is set (under writes and Manager.mu) when the teardown starts;
	// no title is written after it.
	closed bool
}

func (run *runningStation) finished() bool {
	select {
	case <-run.done:
		return true
	default:
		return false
	}
}

// runStatusTitles runs a status-sourced metadata-only station until ctx
// ends. current is the mount's title known at the start ("" when none).
// recovered waits for the recovery of the station's older runs.
func (m *Manager) runStatusTitles(ctx context.Context, id int64, run *runningStation, textLog *metadata.TextLog, current string,
	recovered func()) {
	titles := run.titles
	m.beginStatus(ctx, id, run, time.Now().UTC())
	if current == "" {
		// No usable title yet: read the stream at once. A poll that is not
		// modified (304), or one far away after errors, would never say so.
		m.StatusTitleMissing(id, true)
	} else {
		if _, err := m.ObserveStatusTitle(ctx, id, current, time.Now().UTC()); err != nil {
			metadata.LogLimited(id, "status title", err)
		}
	}
	ticker := time.NewTicker(statusCheckpointEvery)
	defer ticker.Stop()
	for running := true; running; {
		select {
		case <-ctx.Done():
			running = false
		case now := <-ticker.C:
			m.mu.Lock()
			coverage, fallback := titles.coverage, titles.fallback
			m.mu.Unlock()
			if !fallback {
				if m.statusSourceGone(ctx, id) {
					m.StatusTitleMissing(id, true)
					continue
				}
				titles.observer.Checkpoint(ctx)
				if coverage > 0 {
					if err := metadata.ExtendCoverage(ctx, m.DB, coverage, now.UTC()); err != nil && ctx.Err() == nil {
						metadata.LogLimited(id, "coverage", err)
					}
				}
			}
		}
	}
	titles.writes.Lock()
	defer titles.writes.Unlock()
	m.mu.Lock()
	titles.closed = true
	if run.metaCancel != nil {
		run.metaCancel()
		run.metaCancel = nil
		run.metaGeneration++
	}
	coverage := titles.coverage
	titles.coverage = 0
	m.mu.Unlock()
	run.metaWG.Wait()
	titles.observer.Drain(context.Background())
	recovered()
	if coverage > 0 {
		if err := metadata.ExtendCoverage(context.Background(), m.DB, coverage, time.Now().UTC()); err != nil {
			metadata.LogLimited(id, "coverage", err)
		}
	}
	if err := textLog.Close(); err != nil {
		log.Printf("station %d title log: %v", id, err)
	}
	m.mu.Lock()
	run.status.State = "stopped"
	setMetadataStatus(&run.status, "stopped", nil, nil)
	m.mu.Unlock()
	close(run.done)
}

// beginStatus opens a new coverage row for the status titles.
func (m *Manager) beginStatus(ctx context.Context, id int64, run *runningStation, at time.Time) {
	coverage, err := metadata.StartCoverage(ctx, m.DB, id, at)
	if err != nil {
		metadata.LogLimited(id, "coverage", err)
		coverage = 0
	}
	if err := run.titles.observer.Begin(ctx, coverage, at); err != nil {
		metadata.LogLimited(id, "title storage", err)
	}
	m.mu.Lock()
	// When the title went missing again meanwhile, the fallback owns the
	// titles and this coverage row stays empty.
	if !run.titles.fallback {
		run.titles.coverage = coverage
	}
	m.mu.Unlock()
}

// statusSourceGone reports whether station id no longer takes its titles
// from a polled status page: its server was removed or disabled, or its
// link was removed or uses the stream.
func (m *Manager) statusSourceGone(ctx context.Context, id int64) bool {
	if m.TitleSource == nil {
		return false
	}
	source, _, err := m.TitleSource(ctx, id)
	return err == nil && source != TitleSourceStatus
}

// StatusTitleMissing switches a status-sourced metadata-only station to the
// stream fallback (missing) or back to the status titles. Calls for other
// stations, and repeated calls, are ignored.
func (m *Manager) StatusTitleMissing(id int64, missing bool) {
	m.mu.Lock()
	run := m.runs[id]
	m.mu.Unlock()
	if run == nil || run.titles == nil || !missing && m.statusSourceGone(m.Context, id) {
		return
	}
	run.titles.writes.Lock()
	defer run.titles.writes.Unlock()
	m.switchStatusTitles(id, run, missing)
}

// switchStatusTitles does the work of StatusTitleMissing; the caller holds
// run.titles.writes.
func (m *Manager) switchStatusTitles(id int64, run *runningStation, missing bool) {
	titles := run.titles
	m.mu.Lock()
	if m.runs[id] != run || titles.closed || run.finished() || titles.fallback == missing || titles.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	if missing {
		titles.fallback = true
		coverage := titles.coverage
		titles.coverage = 0
		run.status.CurrentTrack = nil
		run.status.MetadataSource = ""
		m.mu.Unlock()
		if coverage > 0 {
			if err := metadata.ExtendCoverage(titles.ctx, m.DB, coverage, now); err != nil {
				metadata.LogLimited(id, "coverage", err)
			}
		}
		m.startFallback(id, run)
		return
	}
	titles.fallback = false
	if run.metaCancel != nil {
		run.metaCancel()
		run.metaCancel = nil
		run.metaGeneration++
	}
	done := titles.fallbackDone
	titles.fallbackDone = nil
	setMetadataStatus(&run.status, "connected", nil, nil)
	run.status.MetadataSource = metadata.SourceStatus
	m.mu.Unlock()
	if done != nil {
		<-done
	}
	m.beginStatus(titles.ctx, id, run, now)
}

// startFallback starts the stream tracker of a status-sourced station: the
// stream is read for its titles and the audio is discarded.
func (m *Manager) startFallback(id int64, run *runningStation) {
	titles := run.titles
	tracker, err := titles.newTracker()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !titles.fallback || run.metaCancel != nil || titles.ctx.Err() != nil {
		return
	}
	if err != nil {
		setMetadataStatus(&run.status, "unavailable", nil, err)
		return
	}
	ctx, cancel := context.WithCancel(titles.ctx)
	run.metaGeneration++
	generation := run.metaGeneration
	run.metaCancel = cancel
	done := make(chan struct{})
	titles.fallbackDone = done
	setMetadataStatus(&run.status, "connecting", nil, nil)
	tracker.OnStatus = func(state string, track *metadata.Track, cause error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if run.metaGeneration == generation && state != "stopped" {
			setMetadataStatus(&run.status, state, track, cause)
		}
	}
	tracker.OnSource = func(source string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if run.metaGeneration == generation {
			run.status.MetadataSource = source
		}
	}
	run.metaWG.Add(1)
	go func() {
		defer run.metaWG.Done()
		defer close(done)
		tracker.Run(ctx)
	}()
	log.Printf("station %d: the status page has no title; reading the stream for titles", id)
}

// ObserveStatusTitle stores a title read from the status page of the
// station's linked mount. It reports false when the station is not running
// here, so the caller stores the title itself. A running station whose
// titles come from its own stream connection ignores it (true): the stream
// titles are more precise.
func (m *Manager) ObserveStatusTitle(ctx context.Context, id int64, title string, at time.Time) (handled bool, err error) {
	// The title is untrusted text of another server; a panic over it costs the
	// title, not the process.
	defer func() {
		if p := recover(); p != nil {
			metadata.LogPanic(id, "status title", p)
			handled, err = true, nil
		}
	}()
	m.mu.Lock()
	run := m.runs[id]
	if run == nil || run.finished() {
		m.mu.Unlock()
		return false, nil
	}
	if run.titles == nil {
		m.mu.Unlock()
		return true, nil
	}
	titles := run.titles
	m.mu.Unlock()
	// Held while writing, so the teardown (which closes the text log) and
	// the fallback tracker never write at the same time as this.
	titles.writes.Lock()
	defer titles.writes.Unlock()
	m.mu.Lock()
	closed, fallback := titles.closed || run.finished(), titles.fallback
	m.mu.Unlock()
	if closed {
		// The teardown holds writes until the station is finished.
		return false, nil
	}
	if fallback {
		if m.statusSourceGone(ctx, id) {
			return true, nil
		}
		m.switchStatusTitles(id, run, false)
		m.mu.Lock()
		fallback = titles.fallback || titles.closed
		m.mu.Unlock()
		if fallback {
			return true, nil
		}
	}
	track, _, err := titles.observer.Observe(ctx, metadata.Observation{At: at, Raw: title, Source: metadata.SourceStatus})
	if err != nil {
		return true, err
	}
	m.mu.Lock()
	if !run.titles.fallback && !run.finished() {
		setMetadataStatus(&run.status, "connected", &track, nil)
		run.status.MetadataSource = metadata.SourceStatus
	}
	m.mu.Unlock()
	return true, nil
}
