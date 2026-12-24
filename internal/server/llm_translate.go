package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// translateCached translates texts. A text already translated for (text,
// target, provider, model) comes from the cache; new translations are cached
// after each batch, so a held or failed job keeps its progress and nothing
// is translated twice.
func (s *Server) translateCached(ctx context.Context, p llm.Provider, texts []string, from, to string) ([]string, llm.Usage, error) {
	out := make([]string, len(texts))
	var total llm.Usage
	if from == to {
		copy(out, texts)
		return out, total, nil
	}
	var missing []int
	for i, text := range texts {
		if strings.TrimSpace(text) == "" {
			continue
		}
		err := s.DB.QueryRowContext(ctx, `SELECT text FROM go_llm_translation_cache WHERE hash=? AND target=? AND provider=? AND model=?`,
			translationHash(from, text), to, p.Name(), p.Model()).Scan(&out[i])
		if errors.Is(err, sql.ErrNoRows) {
			missing = append(missing, i)
			continue
		}
		if err != nil {
			return nil, total, err
		}
	}
	for start := 0; start < len(missing); start += 30 {
		batch := missing[start:min(start+30, len(missing))]
		source := make([]string, len(batch))
		for i, index := range batch {
			source[i] = texts[index]
		}
		translated, usage, err := llm.TranslateMany(ctx, p, source, from, to)
		total = total.Add(usage)
		if err != nil {
			return nil, total, err
		}
		now := s.clock().Format(time.RFC3339Nano)
		for i, index := range batch {
			out[index] = translated[i]
			if _, err := s.DB.ExecContext(ctx, `INSERT INTO go_llm_translation_cache(hash,target,provider,model,text,created_at) VALUES(?,?,?,?,?,?)
				ON CONFLICT DO NOTHING`, translationHash(from, source[i]), to, p.Name(), p.Model(), translated[i], now); err != nil {
				return nil, total, err
			}
		}
	}
	return out, total, nil
}

// translatedSegment is one stored line of a translated transcript.
type translatedSegment struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Text  string `json:"text"`
}

func segmentsJSON(lines []transcribe.TimedLine) (string, error) {
	out := make([]translatedSegment, len(lines))
	for i, line := range lines {
		out[i] = translatedSegment{Start: line.Start.UTC().Format(time.RFC3339Nano), End: line.End.UTC().Format(time.RFC3339Nano), Text: line.Text}
	}
	data, err := json.Marshal(out)
	return string(data), err
}

// parseSegments reads a stored translated transcript.
func parseSegments(text string) ([]transcribe.TimedLine, error) {
	var stored []translatedSegment
	if err := json.Unmarshal([]byte(text), &stored); err != nil {
		return nil, err
	}
	lines := make([]transcribe.TimedLine, 0, len(stored))
	for _, segment := range stored {
		start, err1 := time.Parse(time.RFC3339Nano, segment.Start)
		end, err2 := time.Parse(time.RFC3339Nano, segment.End)
		if err1 != nil || err2 != nil {
			return nil, errors.New("invalid stored segment")
		}
		lines = append(lines, transcribe.TimedLine{Start: start, End: end, Text: segment.Text})
	}
	return lines, nil
}

// translateRef translates a transcript segment by segment (keeping the
// times, so subtitles come out translated), a programme's texts or a
// summary.
func (s *Server) translateRef(ctx context.Context, p llm.Provider, ref llmRef, to string) (int64, error) {
	scope, err := resolveLLMRef(ctx, s.DB, ref)
	if err != nil {
		return 0, err
	}
	switch ref.kind {
	case "job", "day":
		var lines []transcribe.TimedLine
		from := "auto"
		if ref.kind == "job" {
			if scope.status != "completed" {
				return 0, errLLMNotReady
			}
			lines, err = transcriptLines(ctx, s.DB, ref.job, maxDayTranscriptLines)
			if llm.ValidLanguage(scope.language) {
				from = scope.language
			}
		} else {
			lines, err = dayTranscript(ctx, s.DB, scope.station, scope.start, scope.end)
		}
		if err != nil {
			return 0, err
		}
		if len(lines) == 0 {
			return 0, errors.New("There is no transcript to translate")
		}
		texts := make([]string, len(lines))
		for i, line := range lines {
			texts[i] = line.Text
		}
		translated, usage, err := s.translateCached(ctx, p, texts, from, to)
		if err != nil {
			return 0, err
		}
		for i := range lines {
			lines[i].Text, lines[i].Confidence = translated[i], 0
		}
		text, err := segmentsJSON(lines)
		if err != nil {
			return 0, err
		}
		return s.storeLLMResult(ctx, "translation", ref.refString, scope, to, p, llm.TranslatePrompt, text, usage, lines)
	case "programme":
		var title, subtitle, description string
		if err := s.DB.QueryRowContext(ctx, `SELECT title,subtitle,description FROM go_epg_programmes WHERE id=?`, ref.id).
			Scan(&title, &subtitle, &description); err != nil {
			return 0, err
		}
		translated, usage, err := s.translateCached(ctx, p, []string{title, subtitle, description}, "auto", to)
		if err != nil {
			return 0, err
		}
		text := strings.TrimSpace(strings.Join([]string{translated[0], translated[1]}, "\n") + "\n\n" + translated[2])
		return s.storeLLMResult(ctx, "translation", ref.refString, scope, to, p, llm.TranslatePrompt, text, usage, nil)
	case "summary":
		var inner, text, from string
		if err := s.DB.QueryRowContext(ctx, `SELECT ref,text,lang FROM go_llm_results WHERE id=? AND kind='summary'`, ref.id).
			Scan(&inner, &text, &from); err != nil {
			return 0, err
		}
		// The notice is replaced, not translated, so it stays accurate.
		var body []string
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "_") && strings.HasSuffix(line, "_") {
				continue
			}
			body = append(body, line)
		}
		translated, usage, err := s.translateCached(ctx, p, body, from, to)
		if err != nil {
			return 0, err
		}
		result := strings.TrimSpace(strings.Join(translated, "\n")) + "\n\n_" + llm.Disclaimer(to, providerSource(p)) + "_\n"
		return s.storeLLMResult(ctx, "summary", inner, scope, to, p, llm.TranslatePrompt, result, usage, nil)
	}
	return 0, errLLMRequest
}

// answer answers a question from one day's transcripts, programmes and
// tracklist only.
func (s *Server) answer(ctx context.Context, p llm.Provider, ref llmRef, lang, question string) (int64, error) {
	material, scope, err := s.llmMaterial(ctx, ref)
	if errors.Is(err, errNothingToSummarize) {
		return s.storeLLMResult(ctx, "answer", ref.refString, scope, lang, p, llm.AskPrompt,
			question+"\n\n"+i18n.T(lang, "Not in the archive."), llm.Usage{}, nil)
	}
	if err != nil {
		return 0, err
	}
	parts := s.newPartCache(p.Name(), p.Model())
	text, found, usage, err := llm.AskResumable(ctx, p, material, question, lang, parts)
	if err != nil {
		return 0, err
	}
	defer parts.done(ctx)
	if !found {
		text = i18n.T(lang, "Not in the archive.")
	} else {
		text += "\n\n_" + llm.AnswerDisclaimer(lang, providerSource(p)) + "_"
	}
	return s.storeLLMResult(ctx, "answer", ref.refString, scope, lang, p, llm.AskPrompt, question+"\n\n"+text, usage, nil)
}

func (s *Server) translateText(text string) string {
	return i18n.T(s.Language, text)
}

// splitMessage cuts text into Telegram-sized messages at line ends.
func splitMessage(text string, limit int) []string {
	var parts []string
	for telegram.Length(text) > limit {
		part := telegram.Cut(text, limit)
		if cut := strings.LastIndex(part, "\n"); cut > len(part)/2 {
			part = part[:cut]
		}
		parts = append(parts, strings.TrimSpace(part))
		text = text[len(part):]
	}
	if strings.TrimSpace(text) != "" {
		parts = append(parts, strings.TrimSpace(text))
	}
	return parts
}

// notifyLLM tells a Telegram chat that its request is done: summaries and
// answers are sent as text (several messages when long).
func (s *Server) notifyLLM(ctx context.Context, job llmJob, resultID int64) {
	cfg := s.llmConfig()
	if job.ChatID == 0 || cfg.Notify == nil {
		return
	}
	var text string
	if err := s.DB.QueryRowContext(ctx, `SELECT text FROM go_llm_results WHERE id=?`, resultID).Scan(&text); err != nil {
		return
	}
	var message string
	switch job.Kind {
	case "summary", "answer":
		message = text
	default:
		message = i18n.T(s.Language, "The translation is ready in the web interface.")
		if ref, ok := parseLLMRef(job.Ref); ok && ref.kind == "job" {
			message = i18n.Tf(s.Language, "The translation is ready; send /translate %s %s to receive it.", ref.job, job.Lang)
		}
	}
	for i, part := range splitMessage(message, 3900) {
		if i >= 10 {
			break
		}
		if err := cfg.Notify(ctx, job.ChatID, part); err != nil {
			log.Printf("language model job %s: the Telegram notice was not sent", job.ID)
			return
		}
	}
}
