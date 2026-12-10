package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/transcribe"
)

// queueTranscript queues a local transcript only; external providers are
// never used from the bot.
func (h *TelegramCommands) queueTranscript(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	if h.Transcribers["local"] == nil {
		return "A helyi átírás nincs beállítva.", nil
	}
	fields := strings.Fields(argument)
	if len(fields) != 3 {
		return "Használat: /transcribe ID KEZDET VÉG", nil
	}
	id, err := strconv.ParseInt(fields[0], 10, 64)
	start, err1 := time.Parse(time.RFC3339Nano, fields[1])
	end, err2 := time.Parse(time.RFC3339Nano, fields[2])
	if err != nil || err1 != nil || err2 != nil {
		return "Érvénytelen állomás vagy időpont.", nil
	}
	job, err := queueTranscript(ctx, tx, h.Transcribers, id, start, end, "auto", "local", 0)
	switch {
	case errors.Is(err, errTranscriptRequest):
		return "Érvénytelen kérés: legfeljebb 4 órás, hézagmentes archív tartomány szükséges.", nil
	case err != nil && strings.Contains(err.Error(), "queue is full"):
		return "Az átirati sor megtelt.", nil
	case err != nil:
		return "", err
	}
	return "Az átirat sorba került: " + job + "\nLekérdezés: /transcript " + job, nil
}

func (h *TelegramCommands) showTranscript(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	var status, message string
	var done, total int
	err := tx.QueryRowContext(ctx, `SELECT status,chunks_done,chunks_total,error FROM go_transcript_jobs WHERE id=?`, id).
		Scan(&status, &done, &total, &message)
	if errors.Is(err, sql.ErrNoRows) {
		return "Az átirat nem található.", nil
	}
	if err != nil {
		return "", err
	}
	if status != "completed" {
		text := fmt.Sprintf("Átirat %s: %s (%d/%d rész)", id, status, done, total)
		if message != "" {
			text += "\n" + message
		}
		return text, nil
	}
	lines, err := transcriptLines(ctx, tx, id, 400)
	if err != nil {
		return "", err
	}
	text := transcribe.Text(lines)
	if text == "" {
		return "Az átirat elkészült, de nem tartalmaz felismert beszédet.", nil
	}
	const limit = 3500
	if len(text) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "\n… A teljes átirat a webes felületen tölthető le."
	}
	return text, nil
}
