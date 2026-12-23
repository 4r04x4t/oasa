package server

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/llm"
)

// llmAutoRule is a station's automatic summaries and translations. Both are
// off by default.
type llmAutoRule struct {
	StationID       int64    `json:"station_id"`
	SummarizeDay    bool     `json:"summarize_day"`
	TranslateTo     []string `json:"translate_to"`
	SummaryLanguage string   `json:"summary_language"`
	InNotes         bool     `json:"in_notes"`
}

func loadLLMAutoRule(ctx context.Context, q rowQuerier, station int64) (llmAutoRule, error) {
	rule := llmAutoRule{StationID: station, TranslateTo: []string{}}
	var summarize, notes int
	var targets string
	err := q.QueryRowContext(ctx, `SELECT summarize_day,translate_to,summary_language,in_notes FROM go_llm_auto WHERE station_id=?`, station).
		Scan(&summarize, &targets, &rule.SummaryLanguage, &notes)
	if errors.Is(err, sql.ErrNoRows) {
		return rule, nil
	}
	if err != nil {
		return rule, err
	}
	rule.SummarizeDay, rule.InNotes = summarize == 1, notes == 1
	if list, err := llm.ParseLanguages(targets); err == nil && list != nil {
		rule.TranslateTo = list
	}
	return rule, nil
}

// summaryLanguage is a station's summary language: its setting, or the
// interface default.
func summaryLanguage(ctx context.Context, q rowQuerier, station int64, fallback string) string {
	rule, err := loadLLMAutoRule(ctx, q, station)
	if err == nil && llm.ValidLanguage(rule.SummaryLanguage) {
		return rule.SummaryLanguage
	}
	if llm.ValidLanguage(fallback) {
		return fallback
	}
	return "en"
}

// RunLLMPlanner queues the automatic summaries and translations of stations
// that opted in, after their transcripts exist.
func (s *Server) RunLLMPlanner(ctx context.Context, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := s.planLLM(ctx); err != nil && ctx.Err() == nil {
			log.Printf("automatic summaries: %v", err)
		}
		if err := s.cleanupLLMResults(ctx); err != nil && ctx.Err() == nil {
			log.Printf("language model results: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// cleanupLLMResults removes results whose transcript job or programme no
// longer exists, and then, until nothing is left, the translations of
// summaries that were removed (ref summary:ID). The search entries of the
// removed results go too. It runs from the always-on search index worker and
// right after a transcript is deleted, so derived text never outlives its
// source, even when no language model is configured any more. (The
// station's results go with the station.)
func (s *Server) cleanupLLMResults(ctx context.Context) error {
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM go_llm_results WHERE
		(ref LIKE 'job:%' AND NOT EXISTS (SELECT 1 FROM go_transcript_jobs j WHERE 'job:'||j.id=go_llm_results.ref)) OR
		(ref LIKE 'programme:%' AND NOT EXISTS (SELECT 1 FROM go_epg_programmes p WHERE 'programme:'||p.id=go_llm_results.ref))`); err != nil {
		return err
	}
	for i := 0; i < 16; i++ {
		result, err := s.DB.ExecContext(ctx, `DELETE FROM go_llm_results WHERE ref LIKE 'summary:%'
			AND NOT EXISTS (SELECT 1 FROM go_llm_results r WHERE 'summary:'||r.id=go_llm_results.ref)`)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			break
		}
	}
	if err := pruneLLMParts(ctx, s.DB, s.clock()); err != nil {
		return err
	}
	return pruneLLMSearchDocs(ctx, s.DB)
}

// autoLookback is how many finished days are considered for automatic
// summaries.
const autoLookback = 3

// planLLM queues, for each opted-in station, the summaries of finished
// days whose transcripts are complete and the translations of finished
// transcripts. A range that already has a result, or whose automatic job
// failed, is not queued again.
func (s *Server) planLLM(ctx context.Context) error {
	cfg := s.llmConfig()
	if len(cfg.Providers) == 0 {
		return nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT station_id FROM go_llm_auto WHERE summarize_day=1 OR translate_to<>''`)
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
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := s.clock()
	for _, station := range stations {
		rule, err := loadLLMAutoRule(ctx, s.DB, station)
		if err != nil {
			return err
		}
		if rule.SummarizeDay {
			lang := summaryLanguage(ctx, s.DB, station, s.Language)
			today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
			for i := 1; i <= autoLookback; i++ {
				day := today.AddDate(0, 0, -i)
				if err := s.planAuto(ctx, station, "summary", "day:"+strconv.FormatInt(station, 10)+":"+day.Format("2006-01-02"), lang, day, day.Add(24*time.Hour)); err != nil {
					return err
				}
			}
		}
		// Transcripts that already have a translation or an automatic job for
		// the language (see planAuto) are left out before the limit, so they
		// never keep newer ones waiting.
		for _, lang := range rule.TranslateTo {
			jobs, err := s.DB.QueryContext(ctx, `SELECT id,start_time,end_time FROM go_transcript_jobs j WHERE station_id=? AND status='completed'
				AND updated_at>=?
				AND NOT EXISTS (SELECT 1 FROM go_llm_results r WHERE r.kind='translation' AND r.ref='job:'||j.id AND r.lang=?)
				AND NOT EXISTS (SELECT 1 FROM go_llm_jobs l WHERE l.kind='translation' AND l.ref='job:'||j.id AND l.lang=?
					AND (l.status IN ('pending','running') OR l.origin='auto'))
				ORDER BY created_at LIMIT 200`, station, now.AddDate(0, 0, -autoLookback).Format(time.RFC3339Nano), lang, lang)
			if err != nil {
				return err
			}
			type job struct{ id, from, to string }
			var list []job
			for jobs.Next() {
				var j job
				if err := jobs.Scan(&j.id, &j.from, &j.to); err != nil {
					jobs.Close()
					return err
				}
				list = append(list, j)
			}
			if err := errors.Join(jobs.Err(), jobs.Close()); err != nil {
				return err
			}
			for _, j := range list {
				from, _ := time.Parse(time.RFC3339Nano, j.from)
				to, _ := time.Parse(time.RFC3339Nano, j.to)
				if err := s.planAuto(ctx, station, "translation", "job:"+j.id, lang, from, to); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// planAuto queues one automatic job unless it exists, a result exists or
// the range's transcripts are not ready.
func (s *Server) planAuto(ctx context.Context, station int64, kind, ref, lang string, start, end time.Time) error {
	if kind == "summary" {
		return s.planDaySummary(ctx, station, ref, lang, start, end)
	}
	var seen int
	if err := s.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM go_llm_results WHERE kind=? AND ref=? AND lang=?)+
		(SELECT count(*) FROM go_llm_jobs WHERE kind=? AND ref=? AND lang=? AND (status IN ('pending','running') OR origin='auto'))`,
		kind, ref, lang, kind, ref, lang).Scan(&seen); err != nil || seen > 0 {
		return err
	}
	return s.queueAuto(ctx, kind, ref, lang)
}

func (s *Server) queueAuto(ctx context.Context, kind, ref, lang string) error {
	_, _, err := queueLLMJob(ctx, s.DB, s.clock(), llmRequest{Kind: kind, Ref: ref, Lang: lang, Origin: "auto"})
	if errors.Is(err, errLLMRequest) || errors.Is(err, errLLMNotReady) {
		return nil
	}
	return err
}

// daySummaryGrace is how long after the end of a day the automatic summary
// waits for the transcription planner to pass the day's end. After it, a
// planner stopped by a recording gap no longer holds the summary back.
const daySummaryGrace = 6 * time.Hour

// planDaySummary queues the automatic summary of a finished day once the
// day's transcripts are complete: none is still queued, at least one line
// exists and, with automatic transcription on, the transcription planner has
// planned past the day's end (or the grace period is over). A summary only
// counts as done when it was made after the day ended and after the day's
// last transcript was finished, so a partial-day summary (made by hand
// during the day, or before late transcripts) is made again.
func (s *Server) planDaySummary(ctx context.Context, station int64, ref, lang string, start, end time.Time) error {
	var waiting, lines, active int
	if err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM go_transcript_jobs WHERE station_id=? AND status IN ('pending','running','interrupted') AND start_time<? AND end_time>?),
		(SELECT count(*) FROM go_transcript_lines l JOIN go_transcript_jobs j ON j.id=l.job_id WHERE j.station_id=? AND l.start_epoch>=? AND l.start_epoch<?),
		(SELECT count(*) FROM go_llm_jobs WHERE kind='summary' AND ref=? AND lang=? AND status IN ('pending','running'))`,
		station, end.Format(time.RFC3339Nano), start.Format(time.RFC3339Nano), station, epochSeconds(start), epochSeconds(end), ref, lang).
		Scan(&waiting, &lines, &active); err != nil || waiting > 0 || lines == 0 || active > 0 {
		return err
	}
	var enabled int
	var plannedUntil string
	err := s.DB.QueryRowContext(ctx, `SELECT enabled,planned_until FROM go_transcribe_auto WHERE station_id=?`, station).Scan(&enabled, &plannedUntil)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if enabled == 1 && s.clock().Before(end.Add(daySummaryGrace)) {
		planned, err := time.Parse(time.RFC3339Nano, plannedUntil)
		if err != nil || planned.Before(end) {
			return nil
		}
	}
	fresh := end
	if err := eachTime(ctx, s.DB, func(t time.Time) bool {
		if t.After(fresh) {
			fresh = t
		}
		return true
	}, `SELECT updated_at FROM go_transcript_jobs WHERE station_id=? AND status='completed' AND start_time<? AND end_time>?`,
		station, end.Format(time.RFC3339Nano), start.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	done := false
	visit := func(t time.Time) bool {
		if t.IsZero() || !t.Before(fresh) {
			done = true
		}
		return !done
	}
	if err := eachTime(ctx, s.DB, visit, `SELECT created_at FROM go_llm_results WHERE kind='summary' AND ref=? AND lang=?`, ref, lang); err != nil || done {
		return err
	}
	// An automatic job made after that point is not repeated, even when it
	// failed (as for every automatic job).
	if err := eachTime(ctx, s.DB, visit, `SELECT created_at FROM go_llm_jobs WHERE kind='summary' AND ref=? AND lang=? AND origin='auto'`, ref, lang); err != nil || done {
		return err
	}
	return s.queueAuto(ctx, "summary", ref, lang)
}

// eachTime calls visit with each RFC 3339 time the query returns (a zero
// time for one that does not parse) until visit returns false.
func eachTime(ctx context.Context, q rowQuerier, visit func(time.Time) bool, query string, args ...any) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return err
		}
		t, _ := time.Parse(time.RFC3339Nano, text)
		if !visit(t.UTC()) {
			return nil
		}
	}
	return rows.Err()
}

// deleteLLMResultsCovering removes the day and programme summaries (and
// answers) of a station whose range overlaps [start, end): they were made
// from a transcript that is being deleted. Their translations go in the next
// cleanupLLMResults. An automatic day summary is made again from the
// remaining transcripts.
func (s *Server) deleteLLMResultsCovering(ctx context.Context, station int64, start, end time.Time) error {
	if !end.After(start) {
		return nil
	}
	refs := []any{}
	first := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	for day := first; day.Before(end) && len(refs) < 400; day = day.AddDate(0, 0, 1) {
		refs = append(refs, "day:"+strconv.FormatInt(station, 10)+":"+day.Format("2006-01-02"))
	}
	if len(refs) > 0 {
		args := append([]any{station}, refs...)
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM go_llm_results WHERE station_id=? AND ref IN (?`+strings.Repeat(",?", len(refs)-1)+`)`, args...); err != nil {
			return err
		}
	}
	_, err := s.DB.ExecContext(ctx, `DELETE FROM go_llm_results WHERE station_id=? AND ref IN (SELECT 'programme:'||p.id FROM go_epg_programmes p
		WHERE p.station_id=? AND p.start_epoch<? AND p.end_epoch>?)`, station, station, epochSeconds(end), epochSeconds(start))
	return err
}
