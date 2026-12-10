package server

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

// timelineGapLines is the most gaps /timeline lists.
const timelineGapLines = 10

// timelineReport answers /timeline ID[:YYYY-MM-DD]: a text bar of one UTC
// day's recording coverage (one cell per hour), the recorded total and the
// gaps, using the daily archive's gap rules. It only reads.
func (h *TelegramCommands) timelineReport(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	id, dayText, ok := telegram.ParseStationDay(argument)
	if !ok {
		if _, _, hasDay := strings.Cut(argument, ":"); hasDay && validStationIDText(argument) {
			return i18n.T(h.Language, "Invalid date; use YYYY-MM-DD."), nil
		}
		return i18n.T(h.Language, "Invalid station ID."), nil
	}
	now := time.Now().UTC()
	if h.Now != nil {
		now = h.Now().UTC()
	}
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if dayText != "" {
		parsed, err := time.Parse("2006-01-02", dayText)
		if err != nil {
			return i18n.T(h.Language, "Invalid date; use YYYY-MM-DD."), nil
		}
		day = parsed
	}
	dayText = day.Format("2006-01-02")
	var name string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM stations WHERE id=?", id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return i18n.T(h.Language, "Station not found."), nil
	} else if err != nil {
		return "", err
	}
	heading := i18n.Tf(h.Language, "%s - recordings on %s (UTC)", name, dayText)
	var link []string
	if h.PublicURL != "" {
		link = []string{h.PublicURL + "/?station=" + strconv.FormatInt(id, 10) + "&date=" + dayText}
	}
	// Today ends now: later hours are left out and are not gaps.
	end := day.Add(24 * time.Hour)
	if now.Before(end) {
		end = now
	}
	if !end.After(day) {
		return telegramText(h.Language, heading, append([]string{i18n.T(h.Language, "No recordings on this day.")}, link...)), nil
	}
	segments, err := archive.Segments(ctx, tx, id)
	if err != nil {
		return "", err
	}
	salvaged, err := salvagedSegmentsTx(ctx, tx, id)
	if err != nil {
		return "", err
	}
	bands, gaps := archive.Coverage(segments, salvaged, day, end)
	if len(bands) == 0 {
		return telegramText(h.Language, heading, append([]string{i18n.T(h.Language, "No recordings on this day.")}, link...)), nil
	}
	cells := int((end.Sub(day) + time.Hour - 1) / time.Hour)
	fractions := archive.Fractions(bands, day, time.Hour, cells)
	// The current hour of today counts only its elapsed part.
	if elapsed := end.Sub(day.Add(time.Duration(cells-1) * time.Hour)); elapsed < time.Hour {
		fractions[cells-1] = min(1, fractions[cells-1]*float64(time.Hour)/float64(elapsed))
	}
	var lines []string
	for first := 0; first < cells; first += 12 {
		var bar strings.Builder
		bar.WriteString(twoDigits(first) + "-" + twoDigits(first+11) + " ")
		for hour := first; hour < first+12 && hour < cells; hour++ {
			bar.WriteString(coverageCell(fractions[hour]))
		}
		lines = append(lines, bar.String())
	}
	lines = append(lines, i18n.T(h.Language, "█ recorded, ▒ partly, ░ little, · nothing"))
	recorded := archive.RecordedDuration(bands)
	percent := int(recorded * 100 / end.Sub(day))
	lines = append(lines, i18n.Tf(h.Language, "Recorded: %s (%d%%)", h.hoursMinutes(recorded), percent))
	salvagedParts := 0
	for _, band := range bands {
		if band.Salvaged {
			salvagedParts++
		}
	}
	if salvagedParts > 0 {
		lines = append(lines, i18n.Tf(h.Language, "Salvaged parts: %d", salvagedParts))
	}
	if len(gaps) > 0 {
		lines = append(lines, i18n.T(h.Language, "Gaps:"))
		for i, gap := range gaps {
			if i == timelineGapLines {
				lines = append(lines, i18n.Tf(h.Language, "… and %d more", len(gaps)-timelineGapLines))
				break
			}
			lines = append(lines, clockOfDay(gap.Start, day)+" – "+clockOfDay(gap.End, day))
		}
	}
	return telegramText(h.Language, heading, append(lines, link...)), nil
}

// coverageCell is one hour of the /timeline bar.
func coverageCell(fraction float64) string {
	switch {
	case fraction <= 0:
		return "·"
	case fraction < 0.5:
		return "░"
	case fraction < 0.99:
		return "▒"
	}
	return "█"
}

func twoDigits(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// clockOfDay writes t as HH:MM:SS within day, with the day's end as 24:00:00.
func clockOfDay(t, day time.Time) string {
	if !t.Before(day.Add(24 * time.Hour)) {
		return "24:00:00"
	}
	return t.UTC().Format("15:04:05")
}

func (h *TelegramCommands) hoursMinutes(d time.Duration) string {
	minutes := int(d / time.Minute)
	return i18n.Tf(h.Language, "%d h %d min", minutes/60, minutes%60)
}

func salvagedSegmentsTx(ctx context.Context, tx *sql.Tx, stationID int64) (map[int64]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT g.segment_id FROM go_salvaged_segments g
		JOIN segments s ON s.id=g.segment_id WHERE s.station_id=?`, stationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result[id] = true
	}
	return result, rows.Err()
}

// validStationIDText reports whether the part of an "ID[:DAY]" argument
// before the colon is a canonical positive station ID, so a parse failure
// can be blamed on the day instead.
func validStationIDText(argument string) bool {
	idText, _, _ := strings.Cut(argument, ":")
	id, err := strconv.ParseInt(idText, 10, 64)
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == idText
}
