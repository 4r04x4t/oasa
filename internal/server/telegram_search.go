package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

// searchReply answers /search TEXT [ID] with the top 10 hits, each with a
// button to open the moment and one to clip it (admins). It only reads, so
// the dispatcher runs it through Prepare, outside its write transaction.
func (h *TelegramCommands) searchReply(ctx context.Context, tx rowQuerier, argument string) (telegram.Reply, error) {
	station, text, ok := telegram.ParseSearchArgument(argument)
	if !ok {
		return telegram.Reply{Text: i18n.T(h.Language, "Usage: /search TEXT [ID]")}, nil
	}
	if station > 0 {
		// "/search hírek 2024": a trailing number that is no station is
		// part of the text.
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM stations WHERE id=?`, station).Scan(&exists); err != nil {
			return telegram.Reply{}, err
		}
		if exists == 0 {
			if joined := text + " " + strconv.FormatInt(station, 10); len(joined) <= 200 {
				text, station = joined, 0
			}
		}
	}
	hits, err := searchIndex(ctx, tx, searchQuery{Text: text, Station: station, Limit: 10})
	if errors.Is(err, errSearchQuery) {
		return telegram.Reply{Text: i18n.T(h.Language, "Usage: /search TEXT [ID]")}, nil
	}
	if err != nil {
		return telegram.Reply{}, err
	}
	if len(hits) == 0 {
		reply := i18n.Tf(h.Language, "No results for “%s”.", text)
		if station > 0 {
			// The last number was read as a station ID.
			reply += "\n" + i18n.Tf(h.Language, "Searched station %d only. To search for a text ending in a number, put it in quotes: /search \"%s %d\"",
				station, text, station)
		}
		return telegram.Reply{Text: reply}, nil
	}
	kinds := map[string]string{"transcript": "speech", "track": "track", "programme": "programme", "llm": "AI summary or translation"}
	var lines []string
	var buttons [][]telegram.InlineButton
	for i, hit := range hits {
		_, loc, err := loadStationZone(ctx, tx, hit.StationID)
		if err != nil {
			return telegram.Reply{}, err
		}
		var snippet strings.Builder
		for _, part := range hit.Parts {
			if part.Match {
				snippet.WriteString("«" + part.Text + "»")
			} else {
				snippet.WriteString(part.Text)
			}
		}
		lines = append(lines, fmt.Sprintf("%d. %s · %s (%d) · %s: %s", i+1, stationStamp(hit.start, loc, true), hit.StationName,
			hit.StationID, i18n.T(h.Language, kinds[hit.Kind]), strings.Join(strings.Fields(snippet.String()), " ")))
		row := []telegram.InlineButton{{Text: i18n.Tf(h.Language, "Open %d", i+1), Data: fmt.Sprintf("splay:%d:%d", hit.StationID, hit.start.Unix())}}
		// A summary hit spans a whole range and has no clip.
		if hit.Clip.StartTime != "" {
			clipFrom, _ := time.Parse(time.RFC3339Nano, hit.Clip.StartTime)
			clipTo, _ := time.Parse(time.RFC3339Nano, hit.Clip.EndTime)
			row = append(row, telegram.InlineButton{Text: i18n.Tf(h.Language, "Clip %d", i+1),
				Data: fmt.Sprintf("sclip:%d:%d:%d", hit.StationID, clipFrom.Unix(), clipTo.Unix()+1)})
		}
		buttons = append(buttons, row)
	}
	lines = append(lines, i18n.T(h.Language, "Clips are made by admins only."))
	return telegram.Reply{Text: telegramText(h.Language, i18n.Tf(h.Language, "Search: %s", text), lines), Buttons: buttons}, nil
}

// searchMoment answers the open button of a search hit: the moment in
// station time and a link that opens the archive there.
func (h *TelegramCommands) searchMoment(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	station, times, ok := telegram.ParseSearchCallback("splay", argument)
	if !ok {
		return i18n.T(h.Language, "Invalid station or time."), nil
	}
	var name string
	if err := tx.QueryRowContext(ctx, `SELECT name FROM stations WHERE id=?`, station).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return i18n.T(h.Language, "Station not found."), nil
	} else if err != nil {
		return "", err
	}
	_, loc, err := loadStationZone(ctx, tx, station)
	if err != nil {
		return "", err
	}
	at := time.Unix(times[0], 0).UTC()
	text := fmt.Sprintf("%s – %s", name, stationStamp(at, loc, true))
	if h.PublicURL == "" {
		return text + "\n" + i18n.T(h.Language, "Open the Archive section of the web interface at this time."), nil
	}
	link := fmt.Sprintf("%s/?station=%d&date=%s&t=%s", h.PublicURL, station, at.Format("2006-01-02"), at.Format(time.RFC3339))
	return text + "\n" + link, nil
}

// searchClip queues an MP3 clip of a search hit with its padding.
func (h *TelegramCommands) searchClip(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	station, times, ok := telegram.ParseSearchCallback("sclip", argument)
	if !ok {
		return i18n.T(h.Language, "Invalid station or time range."), nil
	}
	return h.queueClip(ctx, tx, strconv.FormatInt(station, 10)+" "+time.Unix(times[0], 0).UTC().Format(time.RFC3339)+" "+
		time.Unix(times[1], 0).UTC().Format(time.RFC3339))
}
