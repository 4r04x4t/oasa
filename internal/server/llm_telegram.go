package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// llmHelpLines are the /help lines of the language model commands.
var llmHelpLines = []string{
	"/summary ID [DATE] - machine-generated summary of a day (UTC, default yesterday)",
	"/translate JOB LANG - translate a transcript (e.g. en, hu)",
	"/ask ID DATE QUESTION - answer from that day's transcripts and programmes only",
}

func init() {
	helpLines = append(helpLines, llmHelpLines...)
}

func (h *TelegramCommands) llmAvailable() bool {
	return h.LLM != nil && len(h.LLM.Providers) > 0
}

// llmReply answers /summary, /translate and /ask. Work is queued; a finished
// result is answered right away, and queued work is sent to the chat when
// it is done.
func (h *TelegramCommands) llmReply(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate) (telegram.Reply, error) {
	first, second, question, ok := telegram.ParseLLMArgument(u.Command, u.Argument)
	if !ok {
		return telegram.Reply{Text: i18n.T(h.Language, "Usage: /summary ID [DATE], /translate JOB LANG or /ask ID DATE QUESTION")}, nil
	}
	if !h.llmAvailable() {
		return telegram.Reply{Text: i18n.T(h.Language, "No language model is configured.")}, nil
	}
	now := h.clock()
	switch u.Command {
	case "summary":
		station, _ := strconv.ParseInt(first, 10, 64)
		day := second
		if day == "" {
			day = now.AddDate(0, 0, -1).Format("2006-01-02")
		}
		ref := "day:" + first + ":" + day
		lang := summaryLanguage(ctx, tx, station, h.Language)
		var text string
		err := tx.QueryRowContext(ctx, `SELECT text FROM go_llm_results WHERE kind='summary' AND ref=? AND lang=? ORDER BY created_at DESC,id DESC LIMIT 1`,
			ref, lang).Scan(&text)
		if err == nil {
			heading := i18n.Tf(h.Language, "Summary of %s (UTC), station %s:", day, first)
			return h.longReply(ctx, tx, u, heading, text, fmt.Sprintf("summary-%s-%s.txt", first, day))
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return telegram.Reply{}, err
		}
		return h.queueLLMReply(ctx, tx, u, llmRequest{Kind: "summary", Ref: ref, Lang: lang})
	case "translate":
		if !containsString(h.LLM.Targets, second) {
			return telegram.Reply{Text: i18n.Tf(h.Language, "Choose one of these languages: %s", strings.Join(h.LLM.Targets, ", "))}, nil
		}
		ref := "job:" + first
		var text string
		err := tx.QueryRowContext(ctx, `SELECT text FROM go_llm_results WHERE kind='translation' AND ref=? AND lang=? ORDER BY created_at DESC,id DESC LIMIT 1`,
			ref, second).Scan(&text)
		if err == nil {
			lines, err := parseSegments(text)
			if err != nil {
				return telegram.Reply{}, err
			}
			heading := i18n.Tf(h.Language, "Transcript %s translated to %s (machine translation):", first, second)
			return h.longReply(ctx, tx, u, heading, transcribe.Text(lines), fmt.Sprintf("transcript-%s-%s.txt", first, second))
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return telegram.Reply{}, err
		}
		return h.queueLLMReply(ctx, tx, u, llmRequest{Kind: "translation", Ref: ref, Lang: second})
	case "ask":
		lang := h.Language
		if !llm.ValidLanguage(lang) {
			lang = "en"
		}
		return h.queueLLMReply(ctx, tx, u, llmRequest{Kind: "answer", Ref: "day:" + first + ":" + second, Lang: lang, Question: question})
	}
	return telegram.Reply{Text: i18n.T(h.Language, "This action is not supported.")}, nil
}

func (h *TelegramCommands) queueLLMReply(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate, req llmRequest) (telegram.Reply, error) {
	req.Origin, req.ChatID = "manual", u.ChatID
	id, _, err := queueLLMJob(ctx, tx, h.clock(), req)
	switch {
	case errors.Is(err, errLLMRequest):
		return telegram.Reply{Text: i18n.T(h.Language, "Station, day or transcript not found.")}, nil
	case errors.Is(err, errLLMNotReady):
		return telegram.Reply{Text: i18n.T(h.Language, "The transcript is not finished yet.")}, nil
	case err != nil:
		return telegram.Reply{}, err
	}
	provider := h.LLM.Order
	return telegram.Reply{Text: i18n.Tf(h.Language, "Queued as %s; the result is sent to this chat when it is ready. Providers in order: %s.",
		id, strings.Join(provider, ", "))}, nil
}

// longReply sends a result as text, or when it is too long for one message,
// as its beginning plus a TXT document (under the downloads policy).
func (h *TelegramCommands) longReply(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate, heading, text, fileName string) (telegram.Reply, error) {
	full := heading + "\n" + strings.TrimSpace(text)
	if telegram.Length(full) <= 3900 {
		return telegram.Reply{Text: full}, nil
	}
	parts := splitMessage(full, 3000)
	reply := telegram.Reply{Text: parts[0] + "\n…"}
	if !h.mayDownload(u) {
		reply.Text += "\n" + i18n.T(h.Language, "The full text can be downloaded in the web interface.")
		return reply, nil
	}
	path, sum, err := h.saveTitleLog(titleLogFile{Name: fileName, Content: []byte(text)})
	if err != nil {
		reply.Text += "\n" + i18n.T(h.Language, "The full text can be downloaded in the web interface.")
		return reply, nil
	}
	f := downloadFile{Path: path, Name: fileName, Caption: limitCaption(heading), SHA256: sum, Size: int64(len(text))}
	var state deliveryState
	line, doc, err := h.fileDelivery(ctx, tx, u, f, &state)
	if err != nil {
		return telegram.Reply{}, err
	}
	reply.Text += "\n" + line
	if doc != nil {
		reply.Documents = []telegram.Document{*doc}
	}
	return reply, nil
}
