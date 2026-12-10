package telegram

import (
	"strconv"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
)

func navigationButtons(lang string, update AcceptedUpdate) [][]InlineButton {
	switch update.Command {
	case "delete_clip", "delete_day", "delete_range":
		// The job id is deterministic, so the buttons need no lookup.
		op := "op-tg" + strconv.FormatInt(update.ID, 10)
		return [][]InlineButton{{
			{Text: i18n.T(lang, "Confirm"), Data: "confirm:" + op},
			{Text: i18n.T(lang, "Cancel"), Data: "cancel_op:" + op},
		}}
	}
	if update.Command == "programmes" {
		return programmeButtons(lang, update.Argument, time.Now().UTC())
	}
	if update.Command == "days" {
		id, page, ok := ParseStationPage(update.Argument)
		if !ok {
			return nil
		}
		return pageRow(lang, "days:"+strconv.FormatInt(id, 10), page)
	}
	if buttons := observerButtons(lang, update); buttons != nil {
		return buttons
	}
	if update.Command != "now" && update.Command != "history" && update.Command != "archives" {
		return nil
	}
	id, page, ok := ParseStationPage(update.Argument)
	if !ok {
		return nil
	}
	station := strconv.FormatInt(id, 10)
	buttons := [][]InlineButton{{
		{Text: i18n.T(lang, "Now playing"), Data: "now:" + station},
		{Text: i18n.T(lang, "Track history"), Data: "history:" + station},
		{Text: i18n.T(lang, "Archive"), Data: "archives:" + station},
	}, {
		// The first row keeps its three buttons; other views of the
		// station go on the second row.
		{Text: i18n.T(lang, "Daily archive"), Data: "days:" + station},
		{Text: i18n.T(lang, "Programmes"), Data: "programmes:" + station},
	}}
	if update.Command == "history" || update.Command == "archives" {
		buttons = append(buttons, pageRow(lang, update.Command+":"+station, page)...)
	}
	return buttons
}

// pageRow is a Previous/Next row for prefix:PAGE callbacks, or nothing.
func pageRow(lang, prefix string, page int) [][]InlineButton {
	var row []InlineButton
	if page > 1 {
		row = append(row, InlineButton{Text: i18n.T(lang, "Previous"), Data: prefix + ":" + strconv.Itoa(page-1)})
	}
	if page < 1000 {
		row = append(row, InlineButton{Text: i18n.T(lang, "Next"), Data: prefix + ":" + strconv.Itoa(page+1)})
	}
	if len(row) == 0 {
		return nil
	}
	return [][]InlineButton{row}
}

// programmeButtons are the day and page rows of /programmes; today is used
// when no day was given.
func programmeButtons(lang, argument string, now time.Time) [][]InlineButton {
	id, day, page, ok := ParseProgrammeArgs(argument)
	if !ok {
		return nil
	}
	if day == "" {
		day = now.Format("2006-01-02")
	}
	date, err := time.Parse("2006-01-02", day)
	if err != nil {
		return nil
	}
	station := "programmes:" + strconv.FormatInt(id, 10) + ":"
	buttons := [][]InlineButton{{
		{Text: i18n.T(lang, "Previous day"), Data: station + date.AddDate(0, 0, -1).Format("2006-01-02")},
		{Text: i18n.T(lang, "Next day"), Data: station + date.AddDate(0, 0, 1).Format("2006-01-02")},
	}}
	var row []InlineButton
	if page > 1 {
		row = append(row, InlineButton{Text: i18n.T(lang, "Previous"), Data: station + day + ":" + strconv.Itoa(page-1)})
	}
	if page < 100 {
		row = append(row, InlineButton{Text: i18n.T(lang, "Next"), Data: station + day + ":" + strconv.Itoa(page+1)})
	}
	return append(buttons, row)
}
