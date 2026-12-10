package telegram

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// track-stats commands: /top ID [24h|7d|30d] and /plays ID TEXT. Both are
// read-only and open to every allowed user.

// maxPlaysText bounds the search text of /plays.
const maxPlaysText = 200

// freeTextCommand reports whether a command takes free text that may have
// more words than the usual four fields.
func freeTextCommand(first string, fields int) bool {
	name, _, _ := strings.Cut(strings.TrimPrefix(first, "/"), "@")
	return name == "plays" && fields <= 42
}

// parseTrackStatsCommand returns the argument "ID", "ID PERIOD" or
// "ID TEXT".
func parseTrackStatsCommand(name string, fields []string) (string, string, bool) {
	if len(fields) < 2 {
		return "", "", false
	}
	id, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != fields[1] {
		return "", "", false
	}
	switch name {
	case "top":
		if len(fields) == 2 {
			return name, fields[1], true
		}
		if len(fields) == 3 && (fields[2] == "24h" || fields[2] == "7d" || fields[2] == "30d") {
			return name, fields[1] + " " + fields[2], true
		}
	case "plays":
		text := strings.Join(fields[2:], " ")
		if text != "" && len(text) <= maxPlaysText && utf8.ValidString(text) {
			return name, fields[1] + " " + text, true
		}
	}
	return "", "", false
}
