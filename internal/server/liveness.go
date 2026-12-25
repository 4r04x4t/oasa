package server

import (
	"context"
	"database/sql"
	"log"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/i18n"
)

// StationLiveness is an observation of recording progress, not proof of
// audio quality or of continuous capture between finalized segments.
type StationLiveness struct {
	ID                int64      `json:"id"`
	Name              string     `json:"name"`
	State             string     `json:"state"`
	RecorderState     string     `json:"recorder_state"`
	LastSegmentAt     *time.Time `json:"last_segment_at,omitempty"`
	StaleAfterSeconds int64      `json:"stale_after_seconds"`
	// Capture is "metadata" for a titles-only station: it records no
	// audio, so its progress is the metadata connection's verified
	// coverage (LastMetadataAt), never "no audio".
	Capture        string     `json:"capture,omitempty"`
	LastMetadataAt *time.Time `json:"last_metadata_at,omitempty"`
}

// metadataLivenessBase is how long a titles-only station may go, besides the
// grace, without a verified metadata connection before it is reported stale.
// The tracker confirms its connection at least every 30 seconds.
const metadataLivenessBase = 2 * time.Minute

// LivenessNotifier delivers operator alerts. Implementations must not retry
// blindly when delivery is uncertain.
type LivenessNotifier interface {
	Notify(context.Context, string) error
}

// The kinds of OASA_TELEGRAM_ALERTS.
const (
	alertRecording = "recording"
	alertTitles    = "titles"
	alertStorage   = "storage"
	alertBackup    = "backup"
	alertOffload   = "offload"
	alertCaps      = "caps"
)

// loggedAlerts writes the alerts of its kind to the server log only.
type loggedAlerts string

func (kind loggedAlerts) Notify(_ context.Context, text string) error {
	log.Printf("%s alert, not sent to Telegram: %s", string(kind), text)
	return nil
}

// alerts returns the receiver of the alerts of a kind: notifier, unless
// TelegramAlerts leaves the kind out.
func (s *Server) alerts(kind string, notifier LivenessNotifier) LivenessNotifier {
	if notifier == nil || s.TelegramAlerts == nil || slices.Contains(s.TelegramAlerts, kind) {
		return notifier
	}
	return loggedAlerts(kind)
}

// livenessThreshold is how long a station that should be recording may go
// without a newly indexed segment before it is reported stale.
func livenessThreshold(segmentMinutes int64, grace time.Duration) time.Duration {
	if segmentMinutes < 1 {
		segmentMinutes = 1
	}
	if segmentMinutes > 60 {
		segmentMinutes = 60
	}
	return 2*time.Duration(segmentMinutes)*time.Minute + grace
}

func (s *Server) clock() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// parseStoredTime accepts Go RFC3339 timestamps and legacy Python ISO values.
func parseStoredTime(value string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC(), true
		}
	}
	return time.Time{}, false
}

// livenessQuery reads every station with its newest indexed segment. Every
// open page asks for it every 10 seconds, so it must not read all segments
// of a station (idx_segments_station gives the newest one directly).
const livenessQuery = `SELECT s.id,s.name,s.segment_minutes,i.desired,
	(SELECT g.created_at FROM segments g WHERE g.station_id=s.id
		AND g.id NOT IN (SELECT segment_id FROM go_salvaged_segments) ORDER BY g.id DESC LIMIT 1),
	COALESCE(o.capture,'audio'),(SELECT max(c.end_epoch) FROM go_metadata_coverage c WHERE c.station_id=s.id)
	FROM stations s LEFT JOIN go_station_intents i ON i.station_id=s.id
	LEFT JOIN go_station_options o ON o.station_id=s.id ORDER BY s.id`

// RecordingLiveness evaluates every station. A station is expected to record
// when its durable intent is to record or, without an intent, when this
// process has a recorder for it that has not been stopped. The newest indexed
// segment row is the progress signal; the in-process recorder state alone is
// not trusted. Salvaged segments are excluded: they are indexed when an
// earlier, interrupted run is recovered, not because recording progresses. Each process starts a fresh grace period for every expected
// station, so downtime of the process itself is not reported here.
func (s *Server) RecordingLiveness(ctx context.Context) ([]StationLiveness, error) {
	now := s.clock()
	rows, err := s.DB.QueryContext(ctx, livenessQuery)
	if err != nil {
		return nil, err
	}
	type row struct {
		id      int64
		name    string
		minutes sql.NullInt64
		desired sql.NullBool
		last    sql.NullString
		capture string
		meta    sql.NullFloat64
	}
	var stations []row
	for rows.Next() {
		var item row
		if err := rows.Scan(&item.id, &item.name, &item.minutes, &item.desired, &item.last, &item.capture, &item.meta); err != nil {
			rows.Close()
			return nil, err
		}
		stations = append(stations, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	grace := orDefault(s.AlertGrace, 2*time.Minute)
	result := make([]StationLiveness, 0, len(stations))
	s.livenessMu.Lock()
	defer s.livenessMu.Unlock()
	watching := make(map[int64]time.Time, len(stations))
	for _, item := range stations {
		recorderState := "unavailable"
		if s.Recorders != nil {
			recorderState, _, _ = s.Recorders.Snapshot(item.id)
		}
		expected := item.desired.Valid && item.desired.Bool ||
			!item.desired.Valid && recorderState != "stopped" && recorderState != "unavailable"
		minutes := int64(5)
		if item.minutes.Valid {
			minutes = item.minutes.Int64
		}
		threshold := livenessThreshold(minutes, grace)
		status := StationLiveness{ID: item.id, Name: item.name, State: "idle", RecorderState: recorderState,
			StaleAfterSeconds: int64(threshold / time.Second)}
		var last time.Time
		haveLast := false
		if item.capture == "metadata" {
			status.Capture = "metadata"
			threshold = metadataLivenessBase + grace
			status.StaleAfterSeconds = int64(threshold / time.Second)
			if item.meta.Valid {
				last, haveLast = epochTime(item.meta.Float64), true
				if last.After(now) {
					last = now
				}
				status.LastMetadataAt = &last
			}
		} else if item.last.Valid {
			if last, haveLast = parseStoredTime(item.last.String); haveLast {
				if last.After(now) {
					last = now
				}
				status.LastSegmentAt = &last
			}
		}
		if expected {
			since, ok := s.watching[item.id]
			if !ok {
				since = now
			}
			watching[item.id] = since
			switch {
			case haveLast && now.Sub(last) <= threshold:
				status.State = "ok"
			case now.Sub(since) <= threshold:
				status.State = "waiting"
			default:
				status.State = "stale"
			}
		}
		result = append(result, status)
	}
	s.watching = watching
	return result, nil
}

func summarizeLiveness(stations []StationLiveness) string {
	summary := "idle"
	for _, station := range stations {
		switch station.State {
		case "stale":
			return "degraded"
		case "waiting":
			summary = "starting"
		case "ok":
			if summary == "idle" {
				summary = "ok"
			}
		}
	}
	return summary
}

func shortName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if utf8.RuneCountInString(name) <= 80 {
		return name
	}
	runes := []rune(name)
	return string(runes[:80]) + "…"
}

func livenessMessage(lang string, station StationLiveness, recovered bool) string {
	if station.Capture == "metadata" {
		last := i18n.T(lang, "no verified title connection yet")
		if station.LastMetadataAt != nil {
			last = i18n.Tf(lang, "last verified title connection: %s UTC", station.LastMetadataAt.Format("2006-01-02 15:04:05"))
		}
		if recovered {
			return i18n.Tf(lang, "Title collection recovered – %d: %s (%s).", station.ID, shortName(station.Name), last)
		}
		return i18n.Tf(lang, "Title collection warning – %d: %s: no title connection for %d minutes (%s, state: %s). Check the log.",
			station.ID, shortName(station.Name), station.StaleAfterSeconds/60, last, station.RecorderState)
	}
	last := i18n.T(lang, "no known finalized segment")
	if station.LastSegmentAt != nil {
		last = i18n.Tf(lang, "last finalized segment: %s UTC", station.LastSegmentAt.Format("2006-01-02 15:04:05"))
	}
	if recovered {
		return i18n.Tf(lang, "Recording recovered – %d: %s (%s).", station.ID, shortName(station.Name), last)
	}
	return i18n.Tf(lang, "Recording warning – %d: %s: no new finalized segment for %d minutes (%s, state: %s). Check the log.",
		station.ID, shortName(station.Name), station.StaleAfterSeconds/60, last, station.RecorderState)
}

// RunLiveness periodically evaluates recording progress, logs transitions and
// optionally notifies operators once per transition. It does not restart,
// stop or modify recorders or recordings.
func (s *Server) RunLiveness(ctx context.Context, interval time.Duration, notifier LivenessNotifier) error {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	alerted := make(map[int64]bool)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.checkLiveness(ctx, notifier, alerted)
		s.checkStorage(ctx, notifier)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *Server) checkLiveness(ctx context.Context, notifier LivenessNotifier, alerted map[int64]bool) {
	stations, err := s.RecordingLiveness(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("recording liveness: %v", err)
		}
		return
	}
	seen := make(map[int64]bool, len(stations))
	for _, station := range stations {
		seen[station.ID] = true
		var message string
		switch {
		case station.State == "stale" && !alerted[station.ID]:
			alerted[station.ID] = true
			log.Printf("station %d recording liveness: stale (recorder state %s)", station.ID, station.RecorderState)
			message = livenessMessage(s.Language, station, false)
		case station.State == "ok" && alerted[station.ID]:
			delete(alerted, station.ID)
			log.Printf("station %d recording liveness: recovered", station.ID)
			message = livenessMessage(s.Language, station, true)
		case station.State == "idle" && alerted[station.ID]:
			delete(alerted, station.ID)
			log.Printf("station %d recording liveness: no longer expected to record", station.ID)
		}
		kind := alertRecording
		if station.Capture == "metadata" {
			kind = alertTitles
		}
		if receiver := s.alerts(kind, notifier); message != "" && receiver != nil {
			if err := receiver.Notify(ctx, message); err != nil && ctx.Err() == nil {
				log.Printf("station %d liveness alert not delivered: %v", station.ID, err)
			}
		}
	}
	for id := range alerted {
		if !seen[id] {
			delete(alerted, id)
		}
	}
}
