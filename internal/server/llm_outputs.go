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
