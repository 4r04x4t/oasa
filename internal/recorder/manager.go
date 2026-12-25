package recorder

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/useragent"
)

type Status struct {
	State         string          `json:"state"`
	Error         string          `json:"error,omitempty"`
	RecoveryError string          `json:"recovery_error,omitempty"`
	MetadataState string          `json:"metadata_state"`
	MetadataError string          `json:"metadata_error,omitempty"`
	CurrentTrack  *metadata.Track `json:"current_track,omitempty"`
	Source        *SourceInfo     `json:"source,omitempty"`
	Decision      string          `json:"decision,omitempty"`
	// Capture is "metadata" for a station that collects only titles.
	Capture string `json:"capture,omitempty"`
	// MetadataSource is where the titles come from: icy, id3, ogg or hls.
	MetadataSource string `json:"metadata_source,omitempty"`
}

// StateTracking is the state of a running metadata-only station: titles
// are collected, no audio is recorded.
const StateTracking = "tracking"

// titleOptions are a station's title options from go_station_options.
type titleOptions struct {
	capture, logFormat, order string
	ignore                    []string
}

type runningStation struct {
	cancel         context.CancelFunc
	done           chan struct{}
	status         Status
	metaCancel     context.CancelFunc
	metaGeneration uint64
	metaWG         sync.WaitGroup
	proc           processSample
	rules          metadata.Rules
	// observer is an audio station's title store. Every title connection of
	// the run uses it, so titles the database did not take yet stay queued
	// when a capture ends.
	observer *metadata.Observer
	// recovering is set while the older runs are gone through for the first
	// time; the capture runs beside it.
	recovering bool
	// bytes counts the stream bytes of a metadata-only station.
	bytes   *atomic.Int64
	started time.Time
	// titles is set for a metadata-only station whose titles come from an
	// observed status page.
	titles *statusTitles
	// metaBytes counts the bytes of an audio station's separate title
	// connection; lastOut and lastOutAt are the previous progress report.
	metaBytes *atomic.Int64
	lastOut   int64
	lastOutAt time.Time
	// folded is set once the run's byte counters were added to the
	// station's inbound total.
	folded bool
}

// ErrCapReached is returned by StartGate when a data or storage cap
// (usage-caps) refuses new recordings.
var ErrCapReached = errors.New("a data or storage cap is reached")

// InboundBytes returns, per station, the stream bytes received since the
// manager started: what the recorder wrote (or, for a transcoding recorder
// with a known source bit rate, the source rate over the recorded time),
// plus the title connections. The totals only grow, so callers count
// differences between two calls.
func (m *Manager) InboundBytes() map[int64]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[int64]int64, len(m.inbound)+len(m.runs))
	for id, n := range m.inbound {
		out[id] = n
	}
	for id, run := range m.runs {
		if !run.folded {
			out[id] += run.liveBytes()
		}
	}
	return out
}

// liveBytes is what the title connections of a run have read so far.
func (r *runningStation) liveBytes() int64 {
	var n int64
	if r.bytes != nil {
		n += r.bytes.Load()
	}
	if r.metaBytes != nil {
		n += r.metaBytes.Load()
	}
	return n
}

// foldRun adds a finished run's title connection bytes to the station's
// total. m.mu is held.
func (m *Manager) foldRun(id int64, run *runningStation) {
	if run.folded {
		return
	}
	run.folded = true
	if m.inbound == nil {
		m.inbound = map[int64]int64{}
	}
	m.inbound[id] += run.liveBytes()
}

// countProgress turns a progress report (the bytes written in this capture)
// into received bytes. A copying recorder receives what it writes; a
// transcoding one with a known source bit rate receives that rate over the
// time since the last report. m.mu is held.
func (m *Manager) countProgress(id int64, run *runningStation, written int64, now time.Time) {
	delta := written - run.lastOut
	if written < run.lastOut {
		// A new capture started counting from zero.
		delta = written
	}
	if !writtenIsReceived(run.status.Decision) && run.status.Source != nil && run.status.Source.BitRate > 0 &&
		!run.lastOutAt.IsZero() && written >= run.lastOut {
		delta = int64(float64(run.status.Source.BitRate) / 8 * now.Sub(run.lastOutAt).Seconds())
	}
	run.lastOut, run.lastOutAt = written, now
	if delta <= 0 {
		return
	}
	if m.inbound == nil {
		m.inbound = map[int64]int64{}
	}
	m.inbound[id] += delta
}

// Manager ensures only one worker is started for each station in this process.
type Manager struct {
	Context context.Context
	DB      *sql.DB
	Root    string
	FFmpeg  string
	FFprobe string
	// Effort chooses the encoder effort for the number of stations currently
	// recording; nil means DefaultEffort.
	Effort func(recording int) Effort
	// Limits refuse new recorder starts when reached; zero values disable
	// a limit.
	Limits Limits
	// AllowPrivate lets the title connections reach loopback, private and
	// link-local addresses (OASA_STREAM_FINDER_ALLOW_PRIVATE); see
	// metadata.Tracker.AllowPrivate. Recording itself is not affected.
	AllowPrivate bool
	// TitleSource, when set, tells where a metadata-only station gets its
	// titles: TitleSourceStatus (with the linked mount's current title, ""
	// when none) opens no audio connection and takes the titles from
	// ObserveStatusTitle; anything else reads the stream. It is consulted
	// at every start and every few seconds while such a station runs.
	TitleSource func(ctx context.Context, stationID int64) (source, current string, err error)
	// TitlesOff leaves out the separate title connection of a recorded stream
	// (OASA_TITLE_TRACKING). Titles-only stations are not affected.
	TitlesOff bool
	// StallAfter is Worker.StallAfter of every worker.
	StallAfter time.Duration
	// OnIndexed is passed to every worker: it is called after new segments
	// were indexed.
	OnIndexed func(stationID int64)
	// StartGate, when set, may refuse a start with an error wrapping
	// ErrCapReached (usage-caps). Running recorders are not affected.
	StartGate func(stationID int64) error
	mu        sync.Mutex
	runs      map[int64]*runningStation
	// inbound is the received bytes of finished runs and recorder
	// progress, per station (InboundBytes).
	inbound map[int64]int64
}

func NewManager(ctx context.Context, db *sql.DB, root, ffmpeg, ffprobe string) *Manager {
	return &Manager{Context: ctx, DB: db, Root: root, FFmpeg: ffmpeg, FFprobe: ffprobe, runs: make(map[int64]*runningStation)}
}

func (m *Manager) Start(id int64) error {
	if id <= 0 || m.Context == nil || m.DB == nil {
		return errors.New("invalid recorder manager or station")
	}
	if err := m.Context.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if current := m.runs[id]; current != nil {
		select {
		case <-current.done:
		default:
			return errors.New("station recorder already started")
		}
	}
	if m.StartGate != nil {
		if err := m.StartGate(id); err != nil {
			return err
		}
	}
	var station Station
	var minutes int
	var profile, name, ignoreJSON string
	var options titleOptions
	err := m.DB.QueryRowContext(m.Context, `SELECT s.id,s.slug,s.stream_url,COALESCE(s.mode,''),COALESCE(s.transcode_codec,''),
		COALESCE(s.bitrate,''),s.segment_minutes,COALESCE(p.profile,''),COALESCE(o.user_agent,''),COALESCE(s.name,''),
		COALESCE(o.capture,'audio'),COALESCE(o.metadata_log,'timestamps'),COALESCE(o.title_order,'artist-title'),COALESCE(o.title_ignore,'[]'),
		COALESCE(o.rate_mode,''),COALESCE(o.channels,''),COALESCE(o.sample_rate,0),COALESCE(o.effort,'')
		FROM stations s LEFT JOIN station_profiles p ON p.station_id=s.id
		LEFT JOIN go_station_options o ON o.station_id=s.id WHERE s.id=?`, id).
		Scan(&station.ID, &station.Slug, &station.URL, &station.Mode, &station.Codec, &station.Bitrate, &minutes, &profile, &station.UserAgent,
			&name, &options.capture, &options.logFormat, &options.order, &ignoreJSON,
			&station.Sound.RateMode, &station.Sound.Channels, &station.Sound.SampleRate, &station.Sound.Effort)
	if err != nil {
		return err
	}
	if json.Unmarshal([]byte(ignoreJSON), &options.ignore) != nil {
		options.ignore = nil
	}
	rules := metadata.Rules{Order: options.order}
	if rules.Ignore, err = metadata.CompileIgnore(options.ignore); err != nil {
		log.Printf("station %d title ignore list: %v", id, err)
		rules.Ignore = nil
	}
	station.SegmentSeconds = minutes * 60
	station.Profile = Profile(profile)
	if station.SegmentSeconds < 60 || station.SegmentSeconds > 3600 || !safeSlug.MatchString(station.Slug) ||
		!useragent.Valid(station.UserAgent) {
		return errors.New("invalid stored station configuration")
	}
	if options.capture == "metadata" {
		return m.startTitlesOnly(id, station, name, options.logFormat, rules)
	}
	source := "mp3"
	if _, _, err := station.encoding(source); err != nil {
		return err
	}
	var candidateRate int64
	_ = m.DB.QueryRowContext(m.Context, `SELECT bit_rate FROM go_station_sources WHERE station_id=?`, id).Scan(&candidateRate)
	if err := checkCapacity(m.Limits, m.usageLocked(time.Now()), candidateRate/1000, Cores()); err != nil {
		return err
	}
	worker := &Worker{DB: m.DB, Root: m.Root, FFmpeg: m.FFmpeg, FFprobe: m.FFprobe, OnIndexed: m.OnIndexed, StallAfter: m.StallAfter}
	if m.Effort != nil {
		worker.Effort = func() Effort {
			m.mu.Lock()
			recording := 0
			for _, other := range m.runs {
				select {
				case <-other.done:
				default:
					recording++
				}
			}
			m.mu.Unlock()
			return m.Effort(recording)
		}
	}
	runCtx, cancel := context.WithCancel(m.Context)
	run := &runningStation{cancel: cancel, done: make(chan struct{}), status: Status{State: "recovering"}, rules: rules,
		recovering: true, metaBytes: &atomic.Int64{}}
	if m.TitlesOff {
		run.status.MetadataState = "off"
	}
	if previous := m.runs[id]; previous != nil {
		m.foldRun(id, previous)
	}
	m.runs[id] = run
	worker.OnProcess = func(pid int) {
		m.mu.Lock()
		if m.runs[id] == run {
			run.proc = processSample{pid: pid, started: time.Now()}
		}
		m.mu.Unlock()
	}
	worker.OnProgress = func(bytes int64) {
		now := time.Now()
		m.mu.Lock()
		// Deferred: a panic recovered by the worker must not leave the manager
		// locked.
		defer m.mu.Unlock()
		if m.runs[id] == run {
			if run.proc.outFirstT.IsZero() || bytes < run.proc.outLast {
				run.proc.outFirst, run.proc.outFirstT = bytes, now
			}
			run.proc.outLast, run.proc.outLastT = bytes, now
			run.proc.record(bytes, now)
			m.countProgress(id, run, bytes, now)
		}
	}
	worker.OnSource = func(info SourceInfo, decision string) {
		m.mu.Lock()
		if m.runs[id] == run {
			source := info
			run.status.Source, run.status.Decision = &source, decision
		}
		m.mu.Unlock()
		if _, err := m.DB.ExecContext(context.Background(), `INSERT INTO go_station_sources
			(station_id,codec,profile,bit_rate,channels,sample_rate,decision,probed_at) VALUES(?,?,?,?,?,?,?,?)
			ON CONFLICT(station_id) DO UPDATE SET codec=excluded.codec,profile=excluded.profile,bit_rate=excluded.bit_rate,
			channels=excluded.channels,sample_rate=excluded.sample_rate,decision=excluded.decision,probed_at=excluded.probed_at`,
			id, info.Codec, info.Profile, info.BitRate, info.Channels, info.SampleRate, decision, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			log.Printf("station %d source format update: %v", id, err)
		}
	}
	worker.OnEvent = func(state string, cause error) {
		m.mu.Lock()
		if m.runs[id] == run {
			run.status.State = state
			if cause == nil {
				run.status.Error = ""
			} else {
				run.status.Error = cause.Error()
			}
			if run.metaCancel != nil && state != "recording" {
				run.metaCancel()
				run.metaCancel = nil
				run.metaGeneration++
				run.status.MetadataState = "stopped"
				run.status.CurrentTrack = nil
			}
		}
		m.mu.Unlock()
		if state == "recording" && !m.TitlesOff {
			m.startMetadata(runCtx, id, station.URL, station.UserAgent, run)
		}
		value := 0
		if state == "recording" {
			value = 1
		}
		if _, err := m.DB.ExecContext(context.Background(), "UPDATE stations SET is_recording=? WHERE id=?", value, id); err != nil {
			log.Printf("station %d status update: %v", id, err)
		}
	}
	go func() {
		recovered := m.recoverBeside(runCtx, id, run, worker, station)
		err := worker.Run(runCtx, station)
		m.mu.Lock()
		if run.metaCancel != nil {
			run.metaCancel()
			run.metaCancel = nil
			run.metaGeneration++
		}
		m.mu.Unlock()
		run.metaWG.Wait()
		// Titles an earlier connection could not store are tried once more.
		m.mu.Lock()
		observer := run.observer
		m.mu.Unlock()
		if observer != nil && observer.Pending() > 0 {
			observer.Drain(context.Background())
		}
		recovered()
		m.mu.Lock()
		run.status.MetadataState = "stopped"
		run.status.CurrentTrack = nil
		if err != nil && runCtx.Err() == nil {
			run.status.State = "failed"
			run.status.Error = err.Error()
		} else {
			// A stop is not a failure: the last capture error is history.
			run.status.State = "stopped"
			run.status.Error = ""
		}
		m.mu.Unlock()
		if _, updateErr := m.DB.ExecContext(context.Background(), "UPDATE stations SET is_recording=0 WHERE id=?", id); updateErr != nil {
			log.Printf("station %d stop status update: %v", id, updateErr)
		}
		close(run.done)
	}()
	return nil
}

// recoverBeside recovers the station's older runs while it captures, and
// retries the ones that fail. It lists them before it returns, so it must be
// called before a capture creates its run directory. wait ends the retries and
// returns once nothing works on those runs any more; ctx cuts the first pass.
func (m *Manager) recoverBeside(ctx context.Context, id int64, run *runningStation, worker *Worker, station Station) (wait func()) {
	root, dirs, listErr := worker.runDirs(station)
	if len(dirs) > 0 {
		m.mu.Lock()
		run.recovering = true
		m.mu.Unlock()
	}
	report := func(recoveryErr error) {
		m.mu.Lock()
		run.recovering = false
		switch {
		case recoveryErr == nil:
			run.status.RecoveryError = ""
		case ctx.Err() == nil: // a recovery cut short by a stop is no problem
			run.status.RecoveryError = "Incomplete recordings need review; details in the server log"
		}
		m.mu.Unlock()
		if recoveryErr != nil {
			log.Printf("station %d recovery: %v", id, recoveryErr)
		}
	}
	retries, stopRetries := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.recoverListed(ctx, retries, station, root, dirs, listErr, report)
	}()
	return func() {
		stopRetries()
		<-done
	}
}

func (m *Manager) startMetadata(parent context.Context, id int64, source, userAgent string, run *runningStation) {
	tracker, err := metadata.NewTracker(m.DB, id, source)
	if err == nil {
		tracker.UserAgent = userAgent
		tracker.AllowPrivate = m.AllowPrivate
		// An audio station's separate title connection stops reading a
		// stream that carries no title tags for a while.
		tracker.GiveUp = 15 * time.Minute
		tracker.Bytes = run.metaBytes
	}
	if err != nil {
		m.mu.Lock()
		run.status.MetadataState = "unavailable"
		run.status.MetadataError = err.Error()
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	m.mu.Lock()
	if run.metaCancel != nil || parent.Err() != nil {
		m.mu.Unlock()
		cancel()
		return
	}
	if run.observer == nil {
		run.observer = tracker.Observer
		run.observer.Rules = run.rules
	}
	tracker.Observer = run.observer
	run.metaGeneration++
	generation := run.metaGeneration
	run.metaCancel = cancel
	run.status.MetadataState = "connecting"
	run.status.MetadataError = ""
	run.metaWG.Add(1)
	m.mu.Unlock()
	tracker.OnStatus = func(state string, track *metadata.Track, cause error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if run.metaGeneration != generation {
			return
		}
		setMetadataStatus(&run.status, state, track, cause)
	}
	tracker.OnSource = func(source string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if run.metaGeneration == generation {
			run.status.MetadataSource = source
		}
	}
	go func() {
		defer run.metaWG.Done()
		tracker.Run(ctx)
	}()
}

// setMetadataStatus records a tracker status; an unknown title (nil or no
// title) is a nil current track.
func setMetadataStatus(status *Status, state string, track *metadata.Track, cause error) {
	status.MetadataState = state
	if track != nil && track.Raw == "" {
		track = nil
	}
	if track != nil {
		copied := *track
		track = &copied
	}
	status.CurrentTrack = track
	if state != "connected" {
		status.MetadataSource = ""
	}
	if cause == nil {
		status.MetadataError = ""
	} else {
		status.MetadataError = cause.Error()
	}
}

// startTitlesOnly runs a metadata-only station: the title tracker reads the
// stream and discards the audio as it arrives; no FFmpeg capture runs and no
// segment is written. Titles go to the database and to the plain-text log
// <root>/<slug>/metadata/YYYY-MM-DD.txt. When TitleSource says "status",
// no audio connection is opened at all: the titles come from the observed
// status page, and the stream is read only while the page has no title.
// m.mu is held.
func (m *Manager) startTitlesOnly(id int64, station Station, name, logFormat string, rules metadata.Rules) error {
	if err := checkCapacity(m.Limits, m.usageLocked(time.Now()), 0, Cores()); err != nil {
		return err
	}
	root, err := filepath.Abs(m.Root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(root, station.Slug), 0700); err != nil {
		return err
	}
	stationDir, err := archiveRoot(root, station.Slug)
	if err != nil {
		return err
	}
	// The address is checked before anything is opened.
	if _, err := metadata.NewTracker(m.DB, id, station.URL); err != nil {
		return err
	}
	source, current := TitleSourceStream, ""
	if m.TitleSource != nil {
		if source, current, err = m.TitleSource(m.Context, id); err != nil {
			log.Printf("station %d title source: %v", id, err)
			source, current = TitleSourceStream, ""
		}
	}
	textLog, err := metadata.OpenTextLog(filepath.Join(stationDir, "metadata"), name, station.URL, logFormat)
	if err != nil {
		return err
	}
	observer := &metadata.Observer{DB: m.DB, Station: id, Rules: rules, Log: textLog}
	runCtx, cancel := context.WithCancel(m.Context)
	run := &runningStation{cancel: cancel, done: make(chan struct{}), rules: rules, bytes: &atomic.Int64{}, started: time.Now(),
		status: Status{State: StateTracking, Capture: "metadata", MetadataState: "connecting"}}
	newTracker := func() (*metadata.Tracker, error) {
		tracker, err := metadata.NewTracker(m.DB, id, station.URL)
		if err != nil {
			return nil, err
		}
		tracker.UserAgent = station.UserAgent
		tracker.Observer = observer
		tracker.AllowPrivate = m.AllowPrivate
		tracker.Bytes = run.bytes
		return tracker, nil
	}
	if _, err := m.DB.ExecContext(m.Context, "UPDATE stations SET is_recording=0 WHERE id=?", id); err != nil {
		log.Printf("station %d status update: %v", id, err)
	}
	// The station may have recorded audio before.
	worker := &Worker{DB: m.DB, Root: m.Root, FFmpeg: m.FFmpeg, FFprobe: m.FFprobe, OnIndexed: m.OnIndexed}
	if source == TitleSourceStatus {
		run.titles = &statusTitles{ctx: runCtx, observer: observer, newTracker: newTracker}
		run.status.MetadataState, run.status.MetadataSource = "connected", metadata.SourceStatus
		if previous := m.runs[id]; previous != nil {
			m.foldRun(id, previous)
		}
		m.runs[id] = run
		go func() {
			recovered := m.recoverBeside(runCtx, id, run, worker, station)
			m.runStatusTitles(runCtx, id, run, textLog, current, recovered)
		}()
		return nil
	}
	tracker, err := newTracker()
	if err != nil {
		cancel()
		textLog.Close()
		return err
	}
	if previous := m.runs[id]; previous != nil {
		m.foldRun(id, previous)
	}
	m.runs[id] = run
	tracker.OnStatus = func(state string, track *metadata.Track, cause error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if state == "stopped" {
			return
		}
		setMetadataStatus(&run.status, state, track, cause)
	}
	tracker.OnSource = func(source string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		run.status.MetadataSource = source
	}
	go func() {
		recovered := m.recoverBeside(runCtx, id, run, worker, station)
		tracker.Run(runCtx)
		recovered()
		if err := textLog.Close(); err != nil {
			log.Printf("station %d title log: %v", id, err)
		}
		m.mu.Lock()
		run.status.State = "stopped"
		setMetadataStatus(&run.status, "stopped", nil, nil)
		m.mu.Unlock()
		close(run.done)
	}()
	return nil
}

// MetadataSource returns a station's capture mode ("metadata" or "") and
// where its titles come from now.
func (m *Manager) MetadataSource(id int64) (string, string) {
	status := m.Status(id)
	return status.Capture, status.MetadataSource
}

func (m *Manager) Stop(ctx context.Context, id int64) error {
	m.mu.Lock()
	run := m.runs[id]
	if run == nil {
		m.mu.Unlock()
		return errors.New("station recorder is not running")
	}
	run.cancel()
	m.mu.Unlock()
	select {
	case <-run.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Usage measures every running recorder.
func (m *Manager) Usage() []Usage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.usageLocked(time.Now())
}

// RecorderLimits returns the configured limits.
func (m *Manager) RecorderLimits() Limits { return m.Limits }

func (m *Manager) usageLocked(now time.Time) []Usage {
	usage := []Usage{}
	for id, run := range m.runs {
		select {
		case <-run.done:
			continue
		default:
		}
		u := Usage{StationID: id, State: run.status.State, Decision: run.status.Decision,
			CPUPercent: run.proc.sample(now), OutputKbps: run.proc.outputKbps()}
		if run.status.Source != nil && run.status.Source.BitRate > 0 {
			u.InputKbps = run.status.Source.BitRate / 1000
		}
		if writtenIsReceived(run.status.Decision) {
			// The bytes written over the last minute are the bytes received;
			// a FLAC stream, whose probed bit rate is unknown, gets a rate
			// this way. Before five seconds of reports the probed rate stays.
			if kbps := run.proc.measuredKbps(); kbps > 0 {
				u.InputKbps = kbps
			}
		}
		if run.bytes != nil {
			// A metadata-only station: the measured stream bandwidth; the
			// tracker runs inside this process, so there is no process CPU.
			if elapsed := now.Sub(run.started).Seconds(); elapsed >= 5 {
				u.InputKbps = int64(float64(run.bytes.Load()) * 8 / 1000 / elapsed)
			}
		}
		usage = append(usage, u)
	}
	return usage
}

func (m *Manager) Status(id int64) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if run := m.runs[id]; run != nil {
		status := run.status
		// A capture may run beside the first recovery pass, but the station
		// still says "recovering": the server's daily jobs wait for that, so a
		// day is not rendered before recovery has indexed its recordings.
		if run.recovering {
			status.State = "recovering"
		}
		return status
	}
	return Status{State: "stopped", MetadataState: "stopped"}
}

func (m *Manager) Snapshot(id int64) (string, string, string) {
	status := m.Status(id)
	return status.State, status.Error, status.RecoveryError
}

func (m *Manager) CurrentTrack(id int64) (string, *metadata.Track, string) {
	status := m.Status(id)
	return status.MetadataState, status.CurrentTrack, status.MetadataError
}

// SetProfile changes only the explicit profile override; legacy settings are
// retained. A running recorder must be stopped before changing its profile.
func (m *Manager) SetProfile(ctx context.Context, id int64, profile string) error {
	if id <= 0 {
		return errors.New("invalid station")
	}
	if profile != "legacy" {
		if _, _, err := Profile(profile).Encoding("mp3"); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if run := m.runs[id]; run != nil {
		select {
		case <-run.done:
		default:
			return errors.New("stop recording before changing its profile")
		}
	}
	var exists int
	if err := m.DB.QueryRowContext(ctx, "SELECT 1 FROM stations WHERE id=?", id).Scan(&exists); err != nil {
		return err
	}
	if profile == "legacy" {
		_, err := m.DB.ExecContext(ctx, "DELETE FROM station_profiles WHERE station_id=?", id)
		return err
	}
	_, err := m.DB.ExecContext(ctx, `INSERT INTO station_profiles(station_id,profile) VALUES(?,?)
		ON CONFLICT(station_id) DO UPDATE SET profile=excluded.profile`, id, profile)
	return err
}

// StopAll stops every station and waits for the stops until ctx ends. Its
// error then names the stations still stopping, so a slow shutdown can be
// traced to a station. Calling it again keeps waiting for the same stops.
func (m *Manager) StopAll(ctx context.Context) error {
	m.mu.Lock()
	ids := make([]int64, 0, len(m.runs))
	runs := make([]*runningStation, 0, len(m.runs))
	for id, run := range m.runs {
		run.cancel()
		ids = append(ids, id)
		runs = append(runs, run)
	}
	m.mu.Unlock()
	var slow []int64
	for i, run := range runs {
		select {
		case <-run.done:
			continue
		case <-ctx.Done():
		}
		select {
		case <-run.done:
		default:
			slow = append(slow, ids[i])
		}
	}
	if len(slow) > 0 {
		slices.Sort(slow)
		names := make([]string, len(slow))
		for i, id := range slow {
			names[i] = strconv.FormatInt(id, 10)
		}
		return fmt.Errorf("stop recorders: %w (stations still stopping: %s)", ctx.Err(), strings.Join(names, ", "))
	}
	return nil
}
