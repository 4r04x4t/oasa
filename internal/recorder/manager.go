package recorder

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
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
}

type runningStation struct {
	cancel         context.CancelFunc
	done           chan struct{}
	status         Status
	metaCancel     context.CancelFunc
	metaGeneration uint64
	metaWG         sync.WaitGroup
	proc           processSample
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
	mu     sync.Mutex
	runs   map[int64]*runningStation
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
	var station Station
	var minutes int
	var profile string
	err := m.DB.QueryRowContext(m.Context, `SELECT s.id,s.slug,s.stream_url,COALESCE(s.mode,''),COALESCE(s.transcode_codec,''),
		COALESCE(s.bitrate,''),s.segment_minutes,COALESCE(p.profile,''),COALESCE(o.user_agent,'')
		FROM stations s LEFT JOIN station_profiles p ON p.station_id=s.id
		LEFT JOIN go_station_options o ON o.station_id=s.id WHERE s.id=?`, id).
		Scan(&station.ID, &station.Slug, &station.URL, &station.Mode, &station.Codec, &station.Bitrate, &minutes, &profile, &station.UserAgent)
	if err != nil {
		return err
	}
	station.SegmentSeconds = minutes * 60
	station.Profile = Profile(profile)
	if station.SegmentSeconds < 60 || station.SegmentSeconds > 3600 || !safeSlug.MatchString(station.Slug) ||
		!useragent.Valid(station.UserAgent) {
		return errors.New("invalid stored station configuration")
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
	worker := &Worker{DB: m.DB, Root: m.Root, FFmpeg: m.FFmpeg, FFprobe: m.FFprobe}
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
	run := &runningStation{cancel: cancel, done: make(chan struct{}), status: Status{State: "recovering"}}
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
		if m.runs[id] == run {
			if run.proc.outFirstT.IsZero() || bytes < run.proc.outLast {
				run.proc.outFirst, run.proc.outFirstT = bytes, now
			}
			run.proc.outLast, run.proc.outLastT = bytes, now
		}
		m.mu.Unlock()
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
		if state == "recording" {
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
		if recoveryErr := worker.Recover(runCtx, station); recoveryErr != nil {
			m.mu.Lock()
			run.status.RecoveryError = "Incomplete recordings need review; details in the server log"
			m.mu.Unlock()
			log.Printf("station %d recovery: %v", id, recoveryErr)
		}
		err := worker.Run(runCtx, station)
		m.mu.Lock()
		if run.metaCancel != nil {
			run.metaCancel()
			run.metaCancel = nil
			run.metaGeneration++
		}
		m.mu.Unlock()
		run.metaWG.Wait()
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

func (m *Manager) startMetadata(parent context.Context, id int64, source, userAgent string, run *runningStation) {
	tracker, err := metadata.NewTracker(m.DB, id, source)
	if err == nil {
		tracker.UserAgent = userAgent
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
		run.status.MetadataState = state
		run.status.CurrentTrack = track
		if cause == nil {
			run.status.MetadataError = ""
		} else {
			run.status.MetadataError = cause.Error()
		}
	}
	go func() {
		defer run.metaWG.Done()
		tracker.Run(ctx)
	}()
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
		usage = append(usage, u)
	}
	return usage
}

func (m *Manager) Status(id int64) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if run := m.runs[id]; run != nil {
		return run.status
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

func (m *Manager) StopAll(ctx context.Context) error {
	m.mu.Lock()
	runs := make([]*runningStation, 0, len(m.runs))
	for _, run := range m.runs {
		run.cancel()
		runs = append(runs, run)
	}
	m.mu.Unlock()
	for _, run := range runs {
		select {
		case <-run.done:
		case <-ctx.Done():
			return fmt.Errorf("stop recorders: %w", ctx.Err())
		}
	}
	return nil
}
