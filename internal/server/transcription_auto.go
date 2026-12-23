package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// Automatic transcription is opt-in per station and off by default. A
// planner looks at newly archived audio of enabled stations and queues
// "auto" jobs for the parts the station's mode selects:
//   - all: everything inside the daily window;
//   - programmes: programme guide entries whose title or category matches;
//   - speech: parts the local speech heuristic scores as speech.
//
// Jobs are idempotent per range: a range already covered by any job of the
// station is never queued again.

// planMinNew is how much new audio the planner waits for; tests lower it.
var planMinNew = 10 * time.Minute

const (
	autoMaxPending  = 100
	planStep        = time.Hour
	planMinRange    = 5 * time.Second
	speechPiece     = 10 * time.Minute
	titlePenalty    = 0.25
	blankTitleBonus = 0.10
	speechGenre     = 0.20

	// How long speech detection keeps trying audio that it cannot read: a
	// recording on this disk, and one to download from the offload destination.
	planRetryLocal  = time.Hour
	planRetryRemote = 24 * time.Hour
	// planNoteShown is how long the form says which audio was left out.
	planNoteShown = 24 * time.Hour
)

// planTrouble is the audio of a station that speech detection could not read. A
// restart forgets it; reading is then only tried for longer.
type planTrouble struct {
	mark   string         // the plan mark at which reading fails
	since  time.Time      // the first failed pass at mark
	pieces map[int64]bool // the start of the pieces that failed at mark
	note   string         // the audio that was left out last, for the form
	noted  time.Time
}

// speechCategories are programme categories that suggest speech.
var speechCategories = []string{"news", "talk", "speech", "interview", "magazine", "documentary", "podcast",
	"hír", "beszélgetés", "interjú", "magazin", "közélet", "politika", "riport", "dokumentum"}

type autoRule struct {
	StationID   int64    `json:"station_id"`
	Enabled     bool     `json:"enabled"`
	Mode        string   `json:"mode"`
	Titles      []string `json:"titles"`
	Categories  []string `json:"categories"`
	WindowStart string   `json:"window_start"`
	WindowEnd   string   `json:"window_end"`
	// The window in the station's time zone at today's offset, for display.
	WindowStartLocal string `json:"window_start_local"`
	WindowEndLocal   string `json:"window_end_local"`
	TimeZone         string `json:"timezone"`
	Language         string `json:"language"`
	PlannedUntil     string `json:"planned_until"`
	LastError        string `json:"last_error"`
	startMinute      int
	endMinute        int
}

func minuteText(minute int) string { return fmt.Sprintf("%02d:%02d", minute/60, minute%60) }

var clockPattern = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)

func parseMinute(text string) (int, bool) {
	match := clockPattern.FindStringSubmatch(text)
	if match == nil {
		return 0, false
	}
	hours, _ := strconv.Atoi(match[1])
	minutes, _ := strconv.Atoi(match[2])
	return hours*60 + minutes, true
}

// localMinute converts a UTC minute of the day to the station's wall clock
// at today's offset, and back with toUTC.
func localMinute(minute int, loc *time.Location, now time.Time, toUTC bool) int {
	y, m, d := now.In(loc).Date()
	if toUTC {
		t := time.Date(y, m, d, minute/60, minute%60, 0, 0, loc).UTC()
		return t.Hour()*60 + t.Minute()
	}
	t := time.Date(y, m, d, minute/60, minute%60, 0, 0, time.UTC).In(loc)
	return t.Hour()*60 + t.Minute()
}

func loadAutoRule(ctx context.Context, q rowQuerier, station int64, now time.Time) (autoRule, error) {
	rule := autoRule{StationID: station, Mode: "speech", Language: "auto", Titles: []string{}, Categories: []string{}}
	var enabled int
	var titles, categories string
	err := q.QueryRowContext(ctx, `SELECT enabled,mode,titles,categories,window_start,window_end,language,planned_until,last_error
		FROM go_transcribe_auto WHERE station_id=?`, station).Scan(&enabled, &rule.Mode, &titles, &categories,
		&rule.startMinute, &rule.endMinute, &rule.Language, &rule.PlannedUntil, &rule.LastError)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return rule, err
	}
	if err == nil {
		rule.Enabled = enabled == 1
		_ = json.Unmarshal([]byte(titles), &rule.Titles)
		_ = json.Unmarshal([]byte(categories), &rule.Categories)
	}
	zone, loc, err := loadStationZone(ctx, q, station)
	if err != nil {
		return rule, err
	}
	rule.TimeZone = zone
	rule.WindowStart, rule.WindowEnd = minuteText(rule.startMinute), minuteText(rule.endMinute)
	rule.WindowStartLocal = minuteText(localMinute(rule.startMinute, loc, now, false))
	rule.WindowEndLocal = minuteText(localMinute(rule.endMinute, loc, now, false))
	return rule, nil
}

func cleanList(values []string) ([]string, bool) {
	out := []string{}
	if len(values) > 20 {
		return nil, false
	}
	for _, value := range values {
		value = strings.Join(strings.Fields(value), " ")
		if value == "" {
			continue
		}
		if len(value) > 100 {
			return nil, false
		}
		out = append(out, value)
	}
	return out, true
}

func (s *Server) saveAutoRule(w http.ResponseWriter, r *http.Request) {
	var request struct {
		StationID   int64    `json:"station_id"`
		Enabled     bool     `json:"enabled"`
		Mode        string   `json:"mode"`
		Titles      []string `json:"titles"`
		Categories  []string `json:"categories"`
		WindowStart string   `json:"window_start"`
		WindowEnd   string   `json:"window_end"`
		WindowZone  string   `json:"window_zone"`
		Language    string   `json:"language"`
	}
	if err := decodeJSON(w, r, &request); err != nil || request.StationID <= 0 {
		failure(w, http.StatusBadRequest, "Invalid automatic transcription settings")
		return
	}
	titles, ok1 := cleanList(request.Titles)
	categories, ok2 := cleanList(request.Categories)
	start, ok3 := parseMinute(request.WindowStart)
	end, ok4 := parseMinute(request.WindowEnd)
	if request.Language == "" {
		request.Language = "auto"
	}
	if !ok1 || !ok2 || !ok3 || !ok4 || !transcribe.ValidLanguage(request.Language) ||
		(request.Mode != "programmes" && request.Mode != "speech" && request.Mode != "all") ||
		(request.WindowZone != "" && request.WindowZone != "station" && request.WindowZone != "utc") {
		failure(w, http.StatusBadRequest, "Invalid automatic transcription settings")
		return
	}
	if request.Mode == "programmes" && len(titles)+len(categories) == 0 {
		failure(w, http.StatusBadRequest, "Choose at least one programme title or category")
		return
	}
	var exists int
	if err := s.DB.QueryRowContext(r.Context(), `SELECT count(*) FROM stations WHERE id=?`, request.StationID).Scan(&exists); err != nil || exists == 0 {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	now := s.clock()
	if request.WindowZone != "utc" {
		_, loc, err := loadStationZone(r.Context(), s.DB, request.StationID)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The settings cannot be saved")
			return
		}
		start, end = localMinute(start, loc, now, true), localMinute(end, loc, now, true)
	}
	// Turning automatic transcription on starts at the current time:
	// earlier recordings are not transcribed automatically.
	err := upsertAutoRule(r.Context(), s.DB, request.StationID, request.Enabled, request.Mode, titles, categories, start, end,
		request.Language, now)
	if err != nil {
		log.Printf("automatic transcription settings: %v", err)
		failure(w, http.StatusInternalServerError, "The settings cannot be saved")
		return
	}
	rule, err := loadAutoRule(r.Context(), s.DB, request.StationID, now)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The settings cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, rule)
}

// interval is a half-open UTC time range.
type interval struct{ from, to time.Time }

func intersect(a, b []interval) []interval {
	var out []interval
	for _, x := range a {
		for _, y := range b {
			from, to := x.from, x.to
			if y.from.After(from) {
				from = y.from
			}
			if y.to.Before(to) {
				to = y.to
			}
			if to.After(from) {
				out = append(out, interval{from, to})
			}
		}
	}
	return mergeIntervals(out)
}

func mergeIntervals(list []interval) []interval {
	sort.Slice(list, func(i, j int) bool { return list[i].from.Before(list[j].from) })
	var out []interval
	for _, x := range list {
		if n := len(out); n > 0 && !x.from.After(out[n-1].to) {
			if x.to.After(out[n-1].to) {
				out[n-1].to = x.to
			}
			continue
		}
		out = append(out, x)
	}
	return out
}

func subtract(a, b []interval) []interval {
	b = mergeIntervals(append([]interval(nil), b...))
	var out []interval
	for _, x := range a {
		cursor := x.from
		for _, y := range b {
			if !y.to.After(cursor) || !y.from.Before(x.to) {
				continue
			}
			if y.from.After(cursor) {
				out = append(out, interval{cursor, y.from})
			}
			if y.to.After(cursor) {
				cursor = y.to
			}
		}
		if x.to.After(cursor) {
			out = append(out, interval{cursor, x.to})
		}
	}
	return out
}

// windowIntervals is the daily window (UTC minutes) within [from, to). An
// equal start and end means the whole day; a start after the end wraps
// past midnight.
func windowIntervals(startMinute, endMinute int, from, to time.Time) []interval {
	if startMinute == endMinute {
		return []interval{{from, to}}
	}
	var list []interval
	day := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -1)
	for ; day.Before(to); day = day.AddDate(0, 0, 1) {
		start := day.Add(time.Duration(startMinute) * time.Minute)
		end := day.Add(time.Duration(endMinute) * time.Minute)
		if endMinute < startMinute {
			end = end.AddDate(0, 0, 1)
		}
		list = append(list, interval{start, end})
	}
	return intersect(list, []interval{{from, to}})
}

func containsFold(list []string, text string) bool {
	text = strings.ToLower(text)
	for _, item := range list {
		if item = strings.ToLower(item); item != "" && strings.Contains(text, item) {
			return true
		}
	}
	return false
}

// RunTranscriptionPlanner queues automatic transcripts for enabled stations.
func (s *Server) RunTranscriptionPlanner(ctx context.Context, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := s.planTranscripts(ctx); err != nil && ctx.Err() == nil {
			log.Printf("automatic transcription: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// planTranscripts plans the enabled stations, the one that is furthest behind
// first: when the engine cannot keep up, the free places of the automatic
// queue then go round instead of all going to one station.
func (s *Server) planTranscripts(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT station_id FROM go_transcribe_auto WHERE enabled=1 ORDER BY planned_until,station_id`)
	if err != nil {
		return err
	}
	var stations []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		stations = append(stations, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, station := range stations {
		message, err := "", s.planTranscriptsFor(ctx, station)
		if trouble := s.planTroubles[station]; s.clock().Sub(trouble.noted) < planNoteShown {
			message = trouble.note
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Printf("automatic transcription, station %d: %v", station, err)
			message = err.Error()
			if len(message) > 300 {
				message = message[:300]
			}
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE go_transcribe_auto SET last_error=? WHERE station_id=?`,
			strings.ToValidUTF8(message, ""), station); err != nil {
			return err
		}
	}
	return nil
}

// planTranscriptsFor queues jobs for the next part of a station's new audio, at
// most planStep at a time, and moves its plan mark forward.
func (s *Server) planTranscriptsFor(ctx context.Context, station int64) error {
	now := s.clock()
	rule, err := loadAutoRule(ctx, s.DB, station, now)
	if err != nil || !rule.Enabled {
		return err
	}
	if len(s.Transcribers) == 0 {
		return errors.New("no transcription engine is configured")
	}
	var pending int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_transcript_jobs WHERE origin='auto' AND status IN ('pending','running')`).
		Scan(&pending); err != nil {
		return err
	}
	if pending >= autoMaxPending {
		return nil
	}
	from, err := time.Parse(time.RFC3339Nano, rule.PlannedUntil)
	if err != nil {
		return errors.New("invalid plan mark")
	}
	segments, err := archive.Segments(ctx, s.DB, station)
	if err != nil {
		return err
	}
	var latest time.Time
	for _, segment := range segments {
		if segment.End.After(latest) {
			latest = segment.End
		}
	}
	to := from.Add(planStep)
	if latest.Before(to) {
		to = latest
	}
	if now.Before(to) {
		to = now
	}
	if to.Sub(from) < planMinNew {
		return nil
	}
	candidates := windowIntervals(rule.startMinute, rule.endMinute, from, to)
	if rule.Mode == "programmes" {
		programmes, _, err := loadProgrammes(ctx, s.DB, station, from, to, true, 500)
		if err != nil {
			return err
		}
		var matching []interval
		for _, p := range programmes {
			if containsFold(rule.Titles, p.Title) || containsFold(rule.Titles, p.Subtitle) || containsFold(rule.Categories, p.Category) {
				matching = append(matching, interval{p.Start, p.End})
			}
		}
		candidates = intersect(candidates, mergeIntervals(matching))
	}
	spans, _ := archive.DaySpans(segments, from, to)
	var recorded []interval
	for _, span := range spans {
		start := span.Segment.Start.Add(span.Offset)
		recorded = append(recorded, interval{start, start.Add(span.Length)})
	}
	candidates = intersect(candidates, mergeIntervals(recorded))
	covered, err := coveredByJobs(ctx, s.DB, station, from, to)
	if err != nil {
		return err
	}
	candidates = subtract(candidates, covered)
	if rule.Mode == "speech" && len(candidates) > 0 {
		if candidates, err = s.speechIntervals(ctx, station, segments, candidates, rule.PlannedUntil); err != nil {
			return err
		}
		// Padding can reach into covered time again.
		candidates = subtract(candidates, covered)
	}
	chunk := s.transcriptChunk
	if chunk <= 0 {
		chunk = transcriptChunk
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range candidates {
		for start := c.from; c.to.Sub(start) >= planMinRange; start = start.Add(transcriptMaxRange) {
			end := start.Add(transcriptMaxRange)
			if end.After(c.to) {
				end = c.to
			}
			if _, err := archive.Resolve(segments, start, end); err != nil {
				continue
			}
			if _, err := insertTranscriptJob(ctx, tx, station, start, end, rule.Language, "auto", "", "auto", chunk); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_transcribe_auto SET planned_until=? WHERE station_id=? AND planned_until=?`,
		to.UTC().Format(time.RFC3339Nano), station, rule.PlannedUntil); err != nil {
		return err
	}
	return tx.Commit()
}

// coveredByJobs returns the ranges of every job of a station overlapping
// [from, to), whatever its status: a range is never transcribed twice
// automatically (failed jobs are resumed by an administrator instead).
func coveredByJobs(ctx context.Context, q rowQuerier, station int64, from, to time.Time) ([]interval, error) {
	// The text bounds are a superset (see the one-second margin); exact
	// filtering is done after parsing.
	rows, err := q.QueryContext(ctx, `SELECT start_time,end_time FROM go_transcript_jobs WHERE station_id=? AND start_time<? AND end_time>?`,
		station, to.Add(time.Second).UTC().Truncate(time.Second).Format(time.RFC3339),
		from.Add(-time.Second).UTC().Truncate(time.Second).Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []interval
	for rows.Next() {
		var start, end string
		if err := rows.Scan(&start, &end); err != nil {
			return nil, err
		}
		a, err1 := time.Parse(time.RFC3339Nano, start)
		b, err2 := time.Parse(time.RFC3339Nano, end)
		if err1 == nil && err2 == nil && a.Before(to) && b.After(from) {
			list = append(list, interval{a, b})
		}
	}
	return list, rows.Err()
}

// speechIntervals keeps the parts of candidates that the local heuristic
// scores as speech. Audio is analysed in pieces of up to 10 minutes; the
// station's titles and programme categories adjust the scores. A piece that
// cannot be read is an error at first and is left out when planning has failed
// at the same plan mark for a while (planRetryLocal, planRetryRemote). The age of
// the audio does not count: a planner that is behind tries it as long.
func (s *Server) speechIntervals(ctx context.Context, station int64, segments []archive.Segment, candidates []interval,
	mark string) ([]interval, error) {
	cfg := s.transcriptionConfig()
	workDir := filepath.Join(s.Exports, ".transcribe-plan")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		return nil, err
	}
	signals, err := loadSpeechSignals(ctx, s.DB, station, candidates[0].from, candidates[len(candidates)-1].to)
	if err != nil {
		return nil, err
	}
	var out []interval
	var skipped interval
	for _, c := range candidates {
		for start := c.from; start.Before(c.to); start = start.Add(speechPiece) {
			end := start.Add(speechPiece)
			if end.After(c.to) {
				end = c.to
			}
			if end.Sub(start) < planMinRange {
				continue
			}
			spans, err := archive.Resolve(segments, start, end)
			if err != nil {
				continue
			}
			// Offloaded segments are downloaded, as for the transcription.
			var windows []transcribe.SpeechWindow
			retry := planRetryRemote
			release, err := s.materializeSpans(ctx, spans)
			if err == nil {
				retry = planRetryLocal
				windows, err = s.analyzePiece(ctx, workDir, spans, cfg.Speech)
				release()
			}
			if err != nil {
				// The next pass tries again. A piece that stays unreadable is
				// skipped, so it does not stop the station's planning.
				if ctx.Err() != nil || s.planFailingFor(station, mark, start) < retry {
					return nil, err
				}
				log.Printf("automatic transcription, station %d: %s to %s is skipped: %v", station,
					start.Format(time.RFC3339), end.Format(time.RFC3339), err)
				if skipped.from.IsZero() {
					skipped.from = start
				}
				skipped.to = end
				continue
			}
			for i := range windows {
				windows[i].Score = signals.adjust(windows[i].Score, start.Add(windows[i].Start), start.Add(windows[i].End))
			}
			for _, r := range transcribe.SpeechRanges(windows, cfg.MinScore, 10*time.Second, 2*time.Second, 15*time.Second) {
				out = append(out, interval{start.Add(r.Start), start.Add(r.End)})
			}
		}
	}
	if trouble := s.planTroubles[station]; !skipped.from.IsZero() {
		trouble.note = fmt.Sprintf("Speech detection left out audio that it could not read, between %s and %s (UTC)",
			skipped.from.UTC().Format("2006-01-02 15:04"), skipped.to.UTC().Format("2006-01-02 15:04"))
		trouble.noted = s.clock()
		s.planTroubles[station] = trouble
	}
	return mergeIntervals(out), nil
}

// planFailingFor notes that a piece of audio at the plan mark of a station
// cannot be read, and returns for how long planning has failed there; 0 when it
// is the piece's first failure.
func (s *Server) planFailingFor(station int64, mark string, piece time.Time) time.Duration {
	now, trouble := s.clock(), s.planTroubles[station]
	if trouble.mark != mark {
		trouble.mark, trouble.since, trouble.pieces = mark, now, map[int64]bool{}
	}
	if trouble.pieces[piece.UnixNano()] {
		return now.Sub(trouble.since)
	}
	trouble.pieces[piece.UnixNano()] = true
	if s.planTroubles == nil {
		s.planTroubles = map[int64]planTrouble{}
	}
	s.planTroubles[station] = trouble
	return 0
}

func (s *Server) analyzePiece(ctx context.Context, workDir string, spans []archive.Span, opts transcribe.SpeechOptions) ([]transcribe.SpeechWindow, error) {
	dir, err := os.MkdirTemp(workDir, "piece-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	audio := filepath.Join(dir, "audio.wav")
	if _, err := archive.RenderSpeech(ctx, s.Recordings, audio, "wav", spans, s.FFmpeg); err != nil {
		return nil, err
	}
	return transcribe.AnalyzeSpeech(ctx, s.FFmpeg, audio, opts)
}

// speechSignals are the metadata hints of a station for speech scoring.
type speechSignals struct {
	// titles are title changes: when, and whether a real title was sent.
	titles []struct {
		at     time.Time
		titled bool
	}
	speechProgrammes []interval
}

func loadSpeechSignals(ctx context.Context, q rowQuerier, station int64, from, to time.Time) (speechSignals, error) {
	var signals speechSignals
	rows, err := q.QueryContext(ctx, `SELECT timestamp_epoch,raw_text<>'' AND no_title=0 FROM metadata_logs
		WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<? AND ignored=0 ORDER BY timestamp_epoch,id LIMIT 20000`,
		station, epochSeconds(from.Add(-6*time.Hour)), epochSeconds(to))
	if err != nil {
		return signals, err
	}
	for rows.Next() {
		var epoch float64
		var titled bool
		if err := rows.Scan(&epoch, &titled); err != nil {
			rows.Close()
			return signals, err
		}
		signals.titles = append(signals.titles, struct {
			at     time.Time
			titled bool
		}{epochTime(epoch), titled})
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return signals, err
	}
	programmes, _, err := loadProgrammes(ctx, q, station, from, to, true, 500)
	if err != nil {
		return signals, err
	}
	for _, p := range programmes {
		if containsFold(speechCategories, p.Category) {
			signals.speechProgrammes = append(signals.speechProgrammes, interval{p.Start, p.End})
		}
	}
	return signals, nil
}

// adjust applies the metadata hints to a window's acoustic score: a track
// title playing lowers it, a blank title (no title, as during talk) raises
// it, and a programme in a speech-like category raises it.
func (s speechSignals) adjust(score float64, from, to time.Time) float64 {
	middle := from.Add(to.Sub(from) / 2)
	known := false
	titled := false
	for _, t := range s.titles {
		if t.at.After(middle) {
			break
		}
		known, titled = true, t.titled
	}
	switch {
	case known && titled:
		score -= titlePenalty
	case known:
		score += blankTitleBonus
	}
	for _, p := range s.speechProgrammes {
		if !middle.Before(p.from) && middle.Before(p.to) {
			score += speechGenre
			break
		}
	}
	return max(0, min(1, score))
}
