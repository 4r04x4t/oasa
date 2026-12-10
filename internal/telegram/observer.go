package telegram

import (
	"strconv"
	"strings"

	"onlineaudiostreamarchiver/internal/i18n"
)

// Observed Icecast/SHOUTcast servers (icecast-observer): /servers,
// /server ID [PAGE], /mount ID, and for admins /observe URL and
// /unobserve ID.

func validID(value string) bool {
	id, err := strconv.ParseInt(value, 10, 64)
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == value
}

// parseObserverCommand checks the syntax of an observer command; fields are
// the message words, fields[0] being the command.
func parseObserverCommand(name string, fields []string) (string, string, bool) {
	switch name {
	case "servers":
		return name, "", len(fields) == 1
	case "server":
		if len(fields) != 2 && len(fields) != 3 {
			return "", "", false
		}
		argument := fields[1]
		if len(fields) == 3 {
			argument += ":" + fields[2]
		}
		_, _, ok := ParseStationPage(argument)
		return name, argument, ok
	case "mount", "unobserve":
		return name, strings.Join(fields[1:], " "), len(fields) == 2 && validID(fields[1])
	case "observe":
		if len(fields) != 2 || len(fields[1]) > 2048 {
			return "", "", false
		}
		lower := strings.ToLower(fields[1])
		return name, fields[1], strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
	}
	return "", "", false
}

func observerAdminCommand(command string) bool {
	return command == "observe" || command == "unobserve"
}

func parseObserverCallback(name, argument string) (string, string, bool) {
	switch name {
	case "server":
		_, _, ok := ParseStationPage(argument)
		return name, argument, ok
	case "mount":
		return name, argument, validID(argument)
	}
	return "", "", false
}

// observerButtons pages through a server's mounts.
func observerButtons(lang string, update AcceptedUpdate) [][]InlineButton {
	if update.Command != "server" {
		return nil
	}
	id, page, ok := ParseStationPage(update.Argument)
	if !ok {
		return nil
	}
	server := strconv.FormatInt(id, 10)
	var row []InlineButton
	if page > 1 {
		row = append(row, InlineButton{Text: i18n.T(lang, "Previous"), Data: "server:" + server + ":" + strconv.Itoa(page-1)})
	}
	if page < 1000 {
		row = append(row, InlineButton{Text: i18n.T(lang, "Next"), Data: "server:" + server + ":" + strconv.Itoa(page+1)})
	}
	return [][]InlineButton{row}
}
