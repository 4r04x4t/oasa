package telegram

import "strconv"

func navigationButtons(update AcceptedUpdate) [][]InlineButton {
	if update.Command != "now" && update.Command != "history" && update.Command != "archives" {
		return nil
	}
	id, page, ok := ParseStationPage(update.Argument)
	if !ok {
		return nil
	}
	station := strconv.FormatInt(id, 10)
	buttons := [][]InlineButton{{
		{Text: "Most szól", Data: "now:" + station},
		{Text: "Műsorlista", Data: "history:" + station},
		{Text: "Archívum", Data: "archives:" + station},
	}}
	if update.Command == "history" || update.Command == "archives" {
		var row []InlineButton
		if page > 1 {
			row = append(row, InlineButton{Text: "Előző", Data: update.Command + ":" + station + ":" + strconv.Itoa(page-1)})
		}
		if page < 1000 {
			row = append(row, InlineButton{Text: "Következő", Data: update.Command + ":" + station + ":" + strconv.Itoa(page+1)})
		}
		if len(row) != 0 {
			buttons = append(buttons, row)
		}
	}
	return buttons
}
