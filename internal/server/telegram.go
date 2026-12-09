package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// TelegramCommands only performs reads and durable intent writes inside tx.
type TelegramCommands struct {
	Recorders RecorderManager
	PublicURL string
	Exports   string
	// Transcribers enables /transcribe; the bot only queues local jobs.
	Transcribers map[string]transcribe.Engine
}

func (h *TelegramCommands) Handle(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	switch update.Command {
	case "help":
		return "/help - súgó\n/stations - állomások\n/now ID - aktuális cím\n/history ID [OLDAL] - műsorlista\n/archives ID [OLDAL] - archívum\n/jobs - feladatok\n/clip ID KEZDET VÉG - MP3 részlet (UTC, RFC3339, admin)\n/share FELADAT - 24 órás link (admin)\n/start_recording ID és /stop_recording ID - rögzítés (admin)\n/transcribe ID KEZDET VÉG - helyi átirat, legfeljebb 4 óra (admin)\n/transcript FELADAT - átirat", nil
	case "clip":
		return h.queueClip(ctx, tx, update.Argument)
	case "share":
		return h.shareClip(ctx, tx, update.Argument)
	case "transcribe":
		return h.queueTranscript(ctx, tx, update.Argument)
	case "transcript":
		return h.showTranscript(ctx, tx, update.Argument)
	case "stations":
		rows, err := tx.QueryContext(ctx, "SELECT id,name FROM stations ORDER BY name,id LIMIT 50")
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id int64
			var name string
			if err := rows.Scan(&id, &name); err != nil {
				return "", err
			}
			state := "unavailable"
			if h.Recorders != nil {
				state, _, _ = h.Recorders.Snapshot(id)
			}
			lines = append(lines, fmt.Sprintf("%d: %s (%s)", id, name, state))
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
		return telegramText("Állomások", lines), nil
	case "jobs":
		rows, err := tx.QueryContext(ctx, `SELECT id,status FROM export_jobs ORDER BY created_at DESC LIMIT 10`)
		if err != nil {
			return "", err
		}
		var lines []string
		for rows.Next() {
			var id, status string
			if err := rows.Scan(&id, &status); err != nil {
				rows.Close()
				return "", err
			}
			lines = append(lines, fmt.Sprintf("%s: %s", id, status))
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", err
		}
		if err := rows.Close(); err != nil {
			return "", err
		}
		rows, err = tx.QueryContext(ctx, `SELECT item_id,status FROM (
			SELECT item_id,status,created_at FROM go_archive_jobs UNION ALL
			SELECT item_id,status,created_at FROM go_archive_segment_jobs
			) ORDER BY created_at DESC LIMIT 10`)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		for rows.Next() {
			var item, status string
			if err := rows.Scan(&item, &status); err != nil {
				return "", err
			}
			lines = append(lines, fmt.Sprintf("Archive.org %s: %s", item, status))
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
		return telegramText("Feladatok", lines), nil
	case "now", "history", "archives", "start", "stop":
		id, page, ok := telegram.ParseStationPage(update.Argument)
		if !ok || ((update.Command == "now" || update.Command == "start" || update.Command == "stop") && strings.Contains(update.Argument, ":")) {
			return "Érvénytelen állomásazonosító.", nil
		}
		var name string
		if err := tx.QueryRowContext(ctx, "SELECT name FROM stations WHERE id=?", id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
			return "Az állomás nem található.", nil
		} else if err != nil {
			return "", err
		}
		switch update.Command {
		case "start", "stop":
			if h.Recorders == nil {
				return "A rögzítő nem érhető el.", nil
			}
			if err := recordIntent(ctx, tx, id, update.Command == "start"); err != nil {
				return "", err
			}
			return "A rögzítési kérés tartósan bekerült a sorba.", nil
		case "now":
			if h.Recorders == nil {
				return name + ": az aktuális műsor nem érhető el.", nil
			}
			state, track, _ := h.Recorders.CurrentTrack(id)
			if state != "connected" || track == nil || track.Raw == "" {
				return name + ": az aktuális műsor ismeretlen.", nil
			}
			return telegramText(name, []string{track.Raw}), nil
		case "history":
			rows, err := tx.QueryContext(ctx, `SELECT timestamp,raw_text FROM metadata_logs WHERE station_id=?
				ORDER BY timestamp_epoch DESC,id DESC LIMIT 10 OFFSET ?`, id, (page-1)*10)
			if err != nil {
				return "", err
			}
			defer rows.Close()
			var lines []string
			for rows.Next() {
				var stamp, raw string
				if err := rows.Scan(&stamp, &raw); err != nil {
					return "", err
				}
				lines = append(lines, stamp+" "+raw)
			}
			if err := rows.Err(); err != nil {
				return "", err
			}
			return telegramText(fmt.Sprintf("%s - műsorváltozások (%d. oldal)", name, page), lines), nil
		case "archives":
			rows, err := tx.QueryContext(ctx, `SELECT start_time,end_time FROM segments WHERE station_id=? AND status='completed'
				ORDER BY id DESC LIMIT 10 OFFSET ?`, id, (page-1)*10)
			if err != nil {
				return "", err
			}
			defer rows.Close()
			var lines []string
			for rows.Next() {
				var start, end string
				if err := rows.Scan(&start, &end); err != nil {
					return "", err
				}
				lines = append(lines, start+" – "+end)
			}
			if err := rows.Err(); err != nil {
				return "", err
			}
			if h.PublicURL != "" {
				lines = append(lines, h.PublicURL+"/?station="+strconv.FormatInt(id, 10))
			}
			return telegramText(fmt.Sprintf("%s - archívum (%d. oldal)", name, page), lines), nil
		}
	}
	return "Ez a művelet nem támogatott.", nil
}

func telegramText(heading string, lines []string) string {
	text := strings.ToValidUTF8(heading, "�")
	for _, line := range lines {
		line = strings.ToValidUTF8(line, "�")
		if len(text)+len(line)+1 > 3900 {
			break
		}
		text += "\n" + line
	}
	if len(lines) == 0 {
		text += "\nNincs megjeleníthető adat."
	}
	if len(text) > 4000 {
		text = text[:4000]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return text
}
