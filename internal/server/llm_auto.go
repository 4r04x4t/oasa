package server

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strconv"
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
// longer exists (the station's results go with the station).
func (s *Server) cleanupLLMResults(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM go_llm_results WHERE
		(ref LIKE 'job:%' AND NOT EXISTS (SELECT 1 FROM go_transcript_jobs j WHERE 'job:'||j.id=go_llm_results.ref)) OR
		(ref LIKE 'programme:%' AND NOT EXISTS (SELECT 1 FROM go_epg_programmes p WHERE 'programme:'||p.id=go_llm_results.ref))`)
	return err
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
		if len(rule.TranslateTo) > 0 {
			jobs, err := s.DB.QueryContext(ctx, `SELECT id,start_time,end_time FROM go_transcript_jobs WHERE station_id=? AND status='completed'
				AND updated_at>=? ORDER BY created_at LIMIT 200`, station, now.AddDate(0, 0, -autoLookback).Format(time.RFC3339Nano))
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
			jobs.Close()
			for _, j := range list {
				from, _ := time.Parse(time.RFC3339Nano, j.from)
				to, _ := time.Parse(time.RFC3339Nano, j.to)
				for _, lang := range rule.TranslateTo {
					if err := s.planAuto(ctx, station, "translation", "job:"+j.id, lang, from, to); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// planAuto queues one automatic job unless it exists, a result exists or
// the range's transcripts are not ready.
func (s *Server) planAuto(ctx context.Context, station int64, kind, ref, lang string, start, end time.Time) error {
	var seen int
	if err := s.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM go_llm_results WHERE kind=? AND ref=? AND lang=?)+
		(SELECT count(*) FROM go_llm_jobs WHERE kind=? AND ref=? AND lang=? AND (status IN ('pending','running') OR origin='auto'))`,
		kind, ref, lang, kind, ref, lang).Scan(&seen); err != nil || seen > 0 {
		return err
	}
	if kind == "summary" {
		// Wait for the day's transcripts: none may still be queued, and at
		// least one line must exist.
		var waiting, lines int
		if err := s.DB.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM go_transcript_jobs WHERE station_id=? AND status IN ('pending','running','interrupted') AND start_time<? AND end_time>?),
			(SELECT count(*) FROM go_transcript_lines l JOIN go_transcript_jobs j ON j.id=l.job_id WHERE j.station_id=? AND l.start_epoch>=? AND l.start_epoch<?)`,
			station, end.Format(time.RFC3339Nano), start.Format(time.RFC3339Nano), station, epochSeconds(start), epochSeconds(end)).
			Scan(&waiting, &lines); err != nil || waiting > 0 || lines == 0 {
			return err
		}
	}
	_, _, err := queueLLMJob(ctx, s.DB, s.clock(), llmRequest{Kind: kind, Ref: ref, Lang: lang, Origin: "auto"})
	if errors.Is(err, errLLMRequest) || errors.Is(err, errLLMNotReady) {
		return nil
	}
	return err
}
