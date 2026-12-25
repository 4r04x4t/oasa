package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

const telegramProgrammesPerPage = 15

func (h *TelegramCommands) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

// currentProgrammeLine is the /now line of the programme playing now, or "".
func (h *TelegramCommands) currentProgrammeLine(ctx context.Context, tx *sql.Tx, station int64) (string, error) {
	if tx == nil {
		return "", nil
	}
	p, err := programmeAt(ctx, tx, station, h.now())
	if err != nil || p == nil {
		return "", err
	}
	return i18n.Tf(h.Language, "Programme: %s (%s–%s UTC)", p.Title, p.Start.UTC().Format("15:04"), p.End.UTC().Format("15:04")), nil
}

// listProgrammes answers /programmes ID [DATE] [PAGE] with the merged
// programmes of a UTC day, 15 per page.
func (h *TelegramCommands) listProgrammes(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	station, day, page, ok := telegram.ParseProgrammeArgs(argument)
	if !ok {
		return i18n.T(h.Language, "Invalid station ID."), nil
	}
	var name string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM stations WHERE id=?", station).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return i18n.T(h.Language, "Station not found."), nil
	} else if err != nil {
		return "", err
	}
	if day == "" {
		day = h.now().Format("2006-01-02")
	}
	start, err := time.Parse("2006-01-02", day)
	if err != nil {
		return i18n.T(h.Language, "Invalid station ID."), nil
	}
	list, _, err := loadProgrammes(ctx, tx, station, start, start.Add(24*time.Hour), true, epgProgrammeLimit)
	if err != nil {
		return "", err
	}
	segments, err := archive.Segments(ctx, tx, station)
	if err != nil {
		return "", err
	}
	var lines []string
	for i := (page - 1) * telegramProgrammesPerPage; i < len(list) && i < page*telegramProgrammesPerPage; i++ {
		p := list[i]
		recorded, _ := recordedCoverage(segments, p.Start, p.End)
		percent := int(100 * recorded.Seconds() / p.End.Sub(p.Start).Seconds())
		prefix := ""
		if p.Observed {
			prefix = "~"
		}
		lines = append(lines, fmt.Sprintf("%s#%d %s–%s %s (%s)", prefix, p.ID, p.Start.UTC().Format("15:04"), p.End.UTC().Format("15:04"),
			p.Title, i18n.Tf(h.Language, "recorded %d%%", percent)))
	}
	return telegramText(h.Language, i18n.Tf(h.Language, "%s - programmes on %s (UTC, page %d)", name, day, page), lines), nil
}

// queueProgrammeClip answers /programme_clip PROGRAMME_ID: a clip of the
// whole programme, queued in tx.
func (h *TelegramCommands) queueProgrammeClip(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	id, err := strconv.ParseInt(argument, 10, 64)
	if err != nil || id <= 0 || h.Exports == "" {
		return i18n.T(h.Language, "Clip requests are unavailable or the request is invalid."), nil
	}
	clipID, title, _, err := queueProgrammeExport(ctx, tx, h.Exports, id, programmeClipFormat(h.ClipFormat), h.ClipPadding, h.ClipPadding)
	var incomplete *programmeIncomplete
	switch {
	case errors.Is(err, errProgrammeNotFound):
		return i18n.T(h.Language, "Programme not found."), nil
	case errors.Is(err, errProgrammeTooLong):
		return i18n.T(h.Language, "The programme is longer than 12 hours."), nil
	case errors.As(err, &incomplete):
		return i18n.T(h.Language, "The programme is not completely recorded."), nil
	case errors.Is(err, errExportQueueFull):
		return i18n.T(h.Language, "The export queue is full."), nil
	case errors.Is(err, errStorageCap):
		return i18n.T(h.Language, msgStorageCap), nil
	case err != nil:
		return "", err
	}
	return i18n.Tf(h.Language, "The clip of %s has been queued: %s\nStatus: /jobs", title, clipID), nil
}
