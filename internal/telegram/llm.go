package telegram

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The language model commands. /ask has free text, so these are parsed
// before the general four-field limit of commands:
//
//	/summary ID [DATE]       argument "ID" or "ID:YYYY-MM-DD"
//	/translate JOB LANG      argument "JOB:LANG"
//	/ask ID DATE QUESTION    argument "ID:YYYY-MM-DD QUESTION"

// llmCommands are admin-only unless OASA_LLM_USERS allows every allowed
// user (Inbox.LLMUsers).
var llmCommands = map[string]bool{"summary": true, "translate": true, "ask": true}

const maxQuestion = 300

var (
	languagePattern = regexp.MustCompile(`^[a-z]{2}$`)
	datePattern     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

func validStation(text string) bool {
	id, err := strconv.ParseInt(text, 10, 64)
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == text
}

func validDate(text string) bool {
	if !datePattern.MatchString(text) {
		return false
	}
	_, err := time.Parse("2006-01-02", text)
	return err == nil
}

func validQuestion(question string) bool {
	if len(strings.TrimSpace(question)) < 3 || len(question) > maxQuestion || !utf8.ValidString(question) {
		return false
	}
	return strings.IndexFunc(question, unicode.IsControl) < 0
}

// parseLLMCommand handles /summary, /translate and /ask; handled is false
// for other commands.
func parseLLMCommand(text, botName string) (name, argument string, ok, handled bool) {
	fields := strings.Fields(text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return "", "", false, false
	}
	command, target, hasTarget := strings.Cut(strings.TrimPrefix(fields[0], "/"), "@")
	if !llmCommands[command] {
		return "", "", false, false
	}
	if hasTarget && (botName == "" || !strings.EqualFold(target, botName)) {
		return "", "", false, true
	}
	args := fields[1:]
	switch command {
	case "summary":
		if len(args) == 1 && validStation(args[0]) {
			return command, args[0], true, true
		}
		if len(args) == 2 && validStation(args[0]) && validDate(args[1]) {
			return command, args[0] + ":" + args[1], true, true
		}
	case "translate":
		if len(args) == 2 && transcriptIDPattern.MatchString(args[0]) && languagePattern.MatchString(args[1]) {
			return command, args[0] + ":" + args[1], true, true
		}
	case "ask":
		if len(args) >= 3 && validStation(args[0]) && validDate(args[1]) {
			question := strings.Join(args[2:], " ")
			if validQuestion(question) {
				return command, args[0] + ":" + args[1] + " " + question, true, true
			}
		}
	}
	return "", "", false, true
}

// ParseLLMArgument splits a stored argument of the language model commands
// into its station or job, date or language, and question.
func ParseLLMArgument(command, argument string) (first, second, question string, ok bool) {
	head, question, _ := strings.Cut(argument, " ")
	first, second, _ = strings.Cut(head, ":")
	switch command {
	case "summary":
		return first, second, "", question == "" && validStation(first) && (second == "" || validDate(second))
	case "translate":
		return first, second, "", question == "" && transcriptIDPattern.MatchString(first) && languagePattern.MatchString(second)
	case "ask":
		return first, second, question, validStation(first) && validDate(second) && validQuestion(question)
	}
	return "", "", "", false
}
