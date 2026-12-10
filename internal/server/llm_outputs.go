package server

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
)

// notesSummary is a day's latest summary for the daily notes, when the
// station opted in (in_notes). Notes uploaded to Archive.org (public)
// contain it only with the same transcript opt-in and rights confirmation
// that allow the transcript.
func (s *Server) notesSummary(ctx context.Context, station int64, day string, upload bool) (string, error) {
	rule, err := loadLLMAutoRule(ctx, s.DB, station)
	if err != nil || !rule.InNotes {
		return "", err
	}
	if upload {
		allowed, err := transcriptUploadAllowed(ctx, s.DB, station)
		if err != nil || !allowed {
			return "", err
		}
	}
	lang := summaryLanguage(ctx, s.DB, station, s.Language)
	var text string
	err = s.DB.QueryRowContext(ctx, `SELECT text FROM go_llm_results WHERE kind='summary' AND ref=?
		ORDER BY lang=? DESC,created_at DESC,id DESC LIMIT 1`, "day:"+strconv.FormatInt(station, 10)+":"+day, lang).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return text, err
}

// summaryNotes is the SUMMARY section of a day's notes; empty without a
// summary, so other notes are unchanged.
func (d dayInfo) summaryNotes() string {
	if strings.TrimSpace(d.summary) == "" {
		return ""
	}
	return "\nSUMMARY (machine-generated from the transcripts, programmes and titles; may contain errors)\n" +
		strings.TrimSpace(d.summary) + "\n"
}

// buildIndexWithSummaries is buildStationIndex with each day's latest
// summary added (indexSummaries).
func (s *Server) buildIndexWithSummaries(ctx context.Context, station int64) (stationIndex, error) {
	idx, err := buildStationIndex(ctx, s.DB, station)
	if err != nil {
		return idx, err
	}
	summaries, err := s.indexSummaries(ctx, station)
	if err != nil || len(summaries) == 0 {
		return idx, err
	}
	for i := range idx.Entries {
		if e := &idx.Entries[i]; e.Type == "day" || e.Type == "titles" {
			e.Summary = summaries[e.Date]
		}
	}
	return idx, nil
}

// indexSummaries are a station's latest day summaries by day for the
// archive index. The index is published, so this follows the rule of
// notes uploaded to Archive.org (notesSummary with upload): only when the
// station puts summaries in its notes, and only with the transcript opt-in
// and the stored rights confirmation.
func (s *Server) indexSummaries(ctx context.Context, station int64) (map[string]string, error) {
	rule, err := loadLLMAutoRule(ctx, s.DB, station)
	if err != nil || !rule.InNotes {
		return nil, err
	}
	if allowed, err := transcriptUploadAllowed(ctx, s.DB, station); err != nil || !allowed {
		return nil, err
	}
	lang := summaryLanguage(ctx, s.DB, station, s.Language)
	prefix := "day:" + strconv.FormatInt(station, 10) + ":"
	rows, err := s.DB.QueryContext(ctx, `SELECT ref,text FROM go_llm_results WHERE kind='summary' AND ref LIKE ? ESCAPE '\'
		ORDER BY ref,lang=? DESC,created_at DESC,id DESC`, prefix+"%", lang)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var ref, text string
		if err := rows.Scan(&ref, &text); err != nil {
			return nil, err
		}
		day := strings.TrimPrefix(ref, prefix)
		if _, seen := out[day]; !seen && len(day) == len(dayLayout) {
			out[day] = strings.TrimSpace(text)
		}
	}
	return out, rows.Err()
}
