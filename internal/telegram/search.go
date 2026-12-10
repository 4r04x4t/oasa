package telegram

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// /search TEXT [ID] has free text, so it is parsed before the general
// four-field limit of commands. Its argument is "ID TEXT", with ID 0 for
// all stations.

const maxSearchText = 200

// parseSearchCommand handles /search; handled is false for other commands.
func parseSearchCommand(text, botName string) (name, argument string, ok, handled bool) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return "", "", false, false
	}
	command, target, hasTarget := strings.Cut(strings.TrimPrefix(fields[0], "/"), "@")
	if command != "search" || !strings.HasPrefix(fields[0], "/") {
		return "", "", false, false
	}
	if hasTarget && (botName == "" || !strings.EqualFold(target, botName)) {
		return "", "", false, true
	}
	words := fields[1:]
	station := int64(0)
	// A quoted text keeps a trailing number: /search "Apollo 11" [ID].
	if quoted, rest, isQuoted := cutQuoted(strings.Join(words, " ")); isQuoted {
		if rest != "" {
			id, err := strconv.ParseInt(rest, 10, 64)
			if err != nil || id <= 0 || strconv.FormatInt(id, 10) != rest {
				return "", "", false, true
			}
			station = id
		}
		query := strings.Join(strings.Fields(quoted), " ")
		if !validSearchText(query) {
			return "", "", false, true
		}
		return "search", strconv.FormatInt(station, 10) + " " + query, true, true
	}
	if len(words) > 1 {
		last := words[len(words)-1]
		if id, err := strconv.ParseInt(last, 10, 64); err == nil && id > 0 && strconv.FormatInt(id, 10) == last {
			station, words = id, words[:len(words)-1]
		}
	}
	query := strings.Join(words, " ")
	if !validSearchText(query) {
		return "", "", false, true
	}
	return "search", strconv.FormatInt(station, 10) + " " + query, true, true
}

func validSearchText(query string) bool {
	if query == "" || len(query) > maxSearchText || !utf8.ValidString(query) {
		return false
	}
	for _, r := range query {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// ParseSearchArgument splits a stored /search argument into the station
// (0 for all) and the text.
func ParseSearchArgument(argument string) (int64, string, bool) {
	idText, query, found := strings.Cut(argument, " ")
	station, err := strconv.ParseInt(idText, 10, 64)
	if !found || err != nil || station < 0 || strconv.FormatInt(station, 10) != idText || !validSearchText(query) {
		return 0, "", false
	}
	return station, query, true
}

// ParseSearchCallback validates the argument of a search result button:
// "ID:UNIX" for splay (open the moment) and "ID:FROM:TO" for sclip (a clip,
// at most 12 hours), times as Unix seconds.
func ParseSearchCallback(command, argument string) (station int64, times []int64, ok bool) {
	parts := strings.Split(argument, ":")
	want := map[string]int{"splay": 2, "sclip": 3}[command]
	if want == 0 || len(parts) != want {
		return 0, nil, false
	}
	for i, part := range parts {
		value, err := strconv.ParseInt(part, 10, 64)
		if err != nil || value <= 0 || strconv.FormatInt(value, 10) != part {
			return 0, nil, false
		}
		if i == 0 {
			station = value
			continue
		}
		times = append(times, value)
	}
	if command == "sclip" && (times[1] <= times[0] || times[1]-times[0] > 12*3600) {
		return 0, nil, false
	}
	return station, times, true
}

// searchQuotes are the opening and closing quotation marks /search accepts.
var searchQuotes = map[rune]rune{'"': '"', '„': '”', '“': '”'}

// cutQuoted splits `"TEXT" REST` into TEXT and the trimmed REST.
func cutQuoted(text string) (quoted, rest string, ok bool) {
	open, size := utf8.DecodeRuneInString(text)
	closing, found := searchQuotes[open]
	if !found {
		return "", "", false
	}
	end := strings.IndexRune(text[size:], closing)
	if end < 0 {
		return "", "", false
	}
	return text[size : size+end], strings.TrimSpace(text[size+end+utf8.RuneLen(closing):]), true
}
