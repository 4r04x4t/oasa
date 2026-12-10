package telegram

import (
	"strconv"

	"onlineaudiostreamarchiver/internal/i18n"
)

func navigationButtons(lang string, update AcceptedUpdate) [][]InlineButton {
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
	}}
	if update.Command == "history" || update.Command == "archives" {
		var row []InlineButton
		if page > 1 {
			row = append(row, InlineButton{Text: i18n.T(lang, "Previous"), Data: update.Command + ":" + station + ":" + strconv.Itoa(page-1)})
		}
		if page < 1000 {
			row = append(row, InlineButton{Text: i18n.T(lang, "Next"), Data: update.Command + ":" + station + ":" + strconv.Itoa(page+1)})
		}
		if len(row) != 0 {
			buttons = append(buttons, row)
		}
	}
	return buttons
}
