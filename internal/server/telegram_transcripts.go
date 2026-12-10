package server

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// queueTranscript queues a local transcript only; external providers are
// never used from the bot.
func (h *TelegramCommands) queueTranscript(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	if h.Transcribers["local"] == nil {
		return i18n.T(h.Language, "Local transcription is not configured."), nil
	}
	fields := strings.Fields(argument)
	if len(fields) != 3 {
		return i18n.T(h.Language, "Usage: /transcribe ID START END"), nil
	}
	id, err := strconv.ParseInt(fields[0], 10, 64)
	start, err1 := time.Parse(time.RFC3339Nano, fields[1])
	end, err2 := time.Parse(time.RFC3339Nano, fields[2])
	if err != nil || err1 != nil || err2 != nil {
		return i18n.T(h.Language, "Invalid station or time."), nil
	}
	job, err := queueTranscript(ctx, tx, h.Transcribers, id, start, end, "auto", "local", 0)
	switch {
	case errors.Is(err, errTranscriptRequest):
		return i18n.T(h.Language, "Invalid request: a gap-free archive range of at most 4 hours is required."), nil
	case err != nil && strings.Contains(err.Error(), "queue is full"):
		return i18n.T(h.Language, "The transcript queue is full."), nil
	case err != nil:
		return "", err
	}
	return i18n.Tf(h.Language, "The transcript has been queued: %[1]s\nCheck: /transcript %[1]s", job), nil
}

func (h *TelegramCommands) showTranscript(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	var status, message string
	var done, total int
	err := tx.QueryRowContext(ctx, `SELECT status,chunks_done,chunks_total,error FROM go_transcript_jobs WHERE id=?`, id).
		Scan(&status, &done, &total, &message)
	if errors.Is(err, sql.ErrNoRows) {
		return i18n.T(h.Language, "Transcript not found."), nil
	}
	if err != nil {
		return "", err
	}
	if status != "completed" {
		text := i18n.Tf(h.Language, "Transcript %s: %s (%d/%d parts)", id, status, done, total)
		if message != "" {
			text += "\n" + i18n.T(h.Language, message)
		}
		return text, nil
	}
	lines, err := transcriptLines(ctx, tx, id, 400)
	if err != nil {
		return "", err
	}
	text := transcribe.Text(lines)
	if text == "" {
		return i18n.T(h.Language, "The transcript is finished but contains no recognized speech."), nil
	}
	const limit = 3500
	if len(text) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "\n… " + i18n.T(h.Language, "The full transcript can be downloaded in the web interface.")
	}
	return text, nil
}
