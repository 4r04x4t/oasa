package telegram

import (
	"strconv"

	"onlineaudiostreamarchiver/internal/i18n"
)

func navigationButtons(lang string, update AcceptedUpdate) [][]InlineButton {
	if update.Command == "days" {
		id, page, ok := ParseStationPage(update.Argument)
		if !ok {
			return nil
		}
		return pageRow(lang, "days:"+strconv.FormatInt(id, 10), page)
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
