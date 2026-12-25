package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/aibudget"
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// LLMConfig holds the language model providers and settings.
type LLMConfig struct {
	// Providers maps provider keys (workers-ai, local, anthropic) to the
	// configured providers.
	Providers map[string]llm.Provider
	// Order is OASA_LLM_PROVIDERS.
	Order []string
	// Targets are the offered translation languages (OASA_LLM_TARGETS).
	Targets []string
	// Users lets allowed non-admin users request summaries, translations
	// and answers (OASA_LLM_USERS).
	Users bool
	// Budget is the daily Workers AI Neuron budget shared with
	// transcription; nil without Workers AI.
	Budget *aibudget.Budget
	// Notify sends a Telegram message, for work requested in Telegram;
	// nil without the bot.
	Notify func(ctx context.Context, chatID int64, text string) error
}

func (s *Server) llmConfig() *LLMConfig {
	if s.LLM == nil {
		return &LLMConfig{Targets: []string{"en", "hu"}}
	}
	return s.LLM
}

// llmJobID is the ID of a queued language model job.
var llmJobID = regexp.MustCompile(`^llm-[A-Za-z0-9_-]{16}$`)

// llmRef names what a summary or translation is about:
//
//	job:tr-...            a transcript job
//	programme:ID          a programme guide entry
//	day:STATION:YYYY-MM-DD a station's UTC day
//	summary:ID            a stored summary (translations only)
type llmRef struct {
	kind      string
	job       string
	id        int64
	station   int64
	day       string
	refString string
}

func parseLLMRef(ref string) (llmRef, bool) {
	kind, rest, ok := strings.Cut(ref, ":")
	if !ok || len(ref) > 128 {
		return llmRef{}, false
	}
	out := llmRef{kind: kind, refString: ref}
	switch kind {
	case "job":
		out.job = rest
		return out, transcriptID.MatchString(rest)
	case "programme", "summary":
		id, err := strconv.ParseInt(rest, 10, 64)
		out.id = id
		return out, err == nil && id > 0 && strconv.FormatInt(id, 10) == rest
	case "day":
		stationText, day, ok := strings.Cut(rest, ":")
		station, err := strconv.ParseInt(stationText, 10, 64)
		if !ok || err != nil || station <= 0 || strconv.FormatInt(station, 10) != stationText {
			return llmRef{}, false
		}
		if _, err := time.Parse("2006-01-02", day); err != nil {
			return llmRef{}, false
		}
		out.station, out.day = station, day
		return out, true
	}
	return llmRef{}, false
}

// llmScope is the station and UTC time range a reference covers, and for a
// transcript its language.
type llmScope struct {
	station    int64
	start, end time.Time
	language   string
	status     string
}

var errLLMRefMissing = errors.New("not found")

// resolveLLMRef finds the station and time range of a reference.
func resolveLLMRef(ctx context.Context, q rowQuerier, ref llmRef) (llmScope, error) {
	var scope llmScope
	switch ref.kind {
	case "job":
		var from, to string
		err := q.QueryRowContext(ctx, `SELECT station_id,start_time,end_time,language,status FROM go_transcript_jobs WHERE id=?`, ref.job).
			Scan(&scope.station, &from, &to, &scope.language, &scope.status)
		if errors.Is(err, sql.ErrNoRows) {
			return scope, errLLMRefMissing
		}
		if err != nil {
			return scope, err
		}
		scope.start, _ = time.Parse(time.RFC3339Nano, from)
		scope.end, _ = time.Parse(time.RFC3339Nano, to)
	case "programme":
		var start, end float64
		err := q.QueryRowContext(ctx, `SELECT station_id,start_epoch,end_epoch FROM go_epg_programmes WHERE id=?`, ref.id).Scan(&scope.station, &start, &end)
		if errors.Is(err, sql.ErrNoRows) {
			return scope, errLLMRefMissing
		}
		if err != nil {
			return scope, err
		}
		scope.start, scope.end = epochTime(start), epochTime(end)
	case "day":
		var exists int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM stations WHERE id=?`, ref.station).Scan(&exists); err != nil {
			return scope, err
		}
		if exists == 0 {
			return scope, errLLMRefMissing
		}
		day, _ := time.Parse("2006-01-02", ref.day)
		scope.station, scope.start, scope.end = ref.station, day.UTC(), day.UTC().Add(24*time.Hour)
	case "summary":
		var inner string
		err := q.QueryRowContext(ctx, `SELECT ref FROM go_llm_results WHERE id=? AND kind='summary'`, ref.id).Scan(&inner)
		if errors.Is(err, sql.ErrNoRows) {
			return scope, errLLMRefMissing
		}
		if err != nil {
			return scope, err
		}
		innerRef, ok := parseLLMRef(inner)
		if !ok || innerRef.kind == "summary" {
			return scope, errLLMRefMissing
		}
		return resolveLLMRef(ctx, q, innerRef)
	default:
		return scope, errLLMRefMissing
	}
	return scope, nil
}

// llmRequest is a summary, translation or question to queue.
type llmRequest struct {
	Kind, Ref, Lang, Question, Origin string
	ChatID                            int64
}

// queueLLMJob validates and stores a job. An identical pending or running
// job is reused (existing is true).
func queueLLMJob(ctx context.Context, q sqlQuerier, now time.Time, req llmRequest) (id string, existing bool, err error) {
	ref, ok := parseLLMRef(req.Ref)
	if !ok || !llm.ValidLanguage(req.Lang) || req.Origin != "manual" && req.Origin != "auto" {
		return "", false, errLLMRequest
	}
	switch req.Kind {
	case "summary":
		ok = ref.kind != "summary"
	case "translation":
		ok = true
	case "answer":
		ok = ref.kind == "day" && validQuestion(req.Question)
	default:
		ok = false
	}
	if !ok {
		return "", false, errLLMRequest
	}
	scope, err := resolveLLMRef(ctx, q, ref)
	if errors.Is(err, errLLMRefMissing) {
		return "", false, errLLMRequest
	}
	if err != nil {
		return "", false, err
	}
	if ref.kind == "job" && scope.status != "completed" {
		return "", false, errLLMNotReady
	}
	if req.Kind != "answer" {
		err := q.QueryRowContext(ctx, `SELECT id FROM go_llm_jobs WHERE kind=? AND ref=? AND lang=? AND status IN ('pending','running')`,
			req.Kind, req.Ref, req.Lang).Scan(&id)
		if err == nil {
			if req.ChatID != 0 {
				_, err = q.ExecContext(ctx, `UPDATE go_llm_jobs SET chat_id=? WHERE id=? AND chat_id=0`, req.ChatID, id)
			}
			return id, true, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	random := make([]byte, 12)
	if _, err := rand.Read(random); err != nil {
		return "", false, err
	}
	id = "llm-" + base64.RawURLEncoding.EncodeToString(random)
	stamp := now.UTC().Format(time.RFC3339Nano)
	_, err = q.ExecContext(ctx, `INSERT INTO go_llm_jobs(id,kind,ref,station_id,lang,question,origin,chat_id,status,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,'pending',?,?)`, id, req.Kind, req.Ref, scope.station, req.Lang, req.Question, req.Origin, req.ChatID, stamp, stamp)
	return id, false, err
}

var (
	errLLMRequest  = errors.New("invalid language model request")
	errLLMNotReady = errors.New("the transcript is not finished yet")
)

// validQuestion accepts a question of 3 to 300 characters without control
// characters.
func validQuestion(question string) bool {
	if len(strings.TrimSpace(question)) < 3 || len(question) > 300 || strings.ToValidUTF8(question, "") != question {
		return false
	}
	return !strings.ContainsFunc(question, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// llmJob is a claimed job.
type llmJob struct {
	ID, Kind, Ref, Lang, Question, Origin string
	Station, ChatID                       int64
}

// RunLLM runs queued summaries, translations and answers until ctx ends.
// Each job takes the slot of the "llm" pool (one job at a time), so the
// capacity view shows it as busy and the pending jobs as queued.
func (s *Server) RunLLM(ctx context.Context) error {
	if err := s.execRetry(ctx, `UPDATE go_llm_jobs SET status='pending',updated_at=? WHERE status='running'`,
		s.clock().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	pool := s.Limits.Pool(limits.PoolLLM)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		for {
			release, err := pool.Acquire(ctx)
			if err != nil {
				break
			}
			worked, notice, err := s.processLLMJob(ctx)
			release()
			// The Telegram notice is sent after the slot is free, so the
			// bot's pacer or a retry_after hold never keeps the only
			// language model worker busy, and shutdown can end the wait.
			if notice != nil {
				noticeCtx, cancel := context.WithTimeout(ctx, llmNoticeTimeout)
				notice(noticeCtx)
				cancel()
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("language model job: %v", err)
			}
			if !worked || err != nil || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// llmNoticeTimeout bounds the Telegram notice of one finished job.
const llmNoticeTimeout = 2 * time.Minute

// processLLM runs the oldest due job and sends its Telegram notice; it
// reports whether a job was found.
func (s *Server) processLLM(ctx context.Context) (bool, error) {
	worked, notice, err := s.processLLMJob(ctx)
	if notice != nil {
		notice(ctx)
	}
	return worked, err
}

// processLLMJob runs the oldest due job. It reports whether one was found
// and returns the Telegram notice to send, if any, so that the caller can
// send it after releasing the "llm" pool slot.
func (s *Server) processLLMJob(ctx context.Context) (bool, func(context.Context), error) {
	now := s.clock()
	var job llmJob
	err := s.DB.QueryRowContext(ctx, `SELECT id,kind,ref,lang,question,origin,station_id,chat_id FROM go_llm_jobs
		WHERE status='pending' AND hold_until<=? ORDER BY created_at,id LIMIT 1`, now.Format(holdLayout)).
		Scan(&job.ID, &job.Kind, &job.Ref, &job.Lang, &job.Question, &job.Origin, &job.Station, &job.ChatID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	result, err := s.DB.ExecContext(ctx, `UPDATE go_llm_jobs SET status='running',updated_at=? WHERE id=? AND status='pending'`,
		now.Format(time.RFC3339Nano), job.ID)
	if err != nil {
		return false, nil, err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return true, nil, nil
	}
	resultID, provider, runErr := s.runLLMJob(ctx, job)
	notice, err := s.finishLLMJob(ctx, job, resultID, provider, runErr)
	return true, notice, err
}

// selectLLM chooses the provider of a job.
func (s *Server) selectLLM(ctx context.Context, automatic bool) (llm.Provider, error) {
	return s.selectLLMExcept(ctx, automatic, nil)
}

// selectLLMExcept chooses the provider of a job, leaving out the providers
// in skip (ones that held this run).
func (s *Server) selectLLMExcept(ctx context.Context, automatic bool, skip map[string]bool) (llm.Provider, error) {
	cfg := s.llmConfig()
	selection := llm.Select(cfg.Order, cfg.Providers, automatic, func(key string) bool {
		if skip[key] {
			return false
		}
		if key != llm.WorkersAI || cfg.Budget == nil {
			return true
		}
		status, err := cfg.Budget.Status(ctx)
		// A small call needs some hundred Neurons; below that, wait.
		return err == nil && status.Left >= 100
	})
	if selection.Provider != "" {
		return cfg.Providers[selection.Provider], nil
	}
	if selection.WaitBudget && cfg.Budget != nil {
		return nil, &llm.BudgetHoldError{Until: aibudget.NextReset(s.clock())}
	}
	return nil, llm.ErrNoProvider
}

// llmHeld reports whether a provider held a run (daily budget, used-up free
// allocation or rate limit) rather than failing it.
func llmHeld(err error) bool {
	var hold *llm.BudgetHoldError
	var busy *llm.RetryLaterError
	return errors.As(err, &hold) || errors.As(err, &busy) || errors.Is(err, llm.ErrDailyAllocation)
}

// runLLMJob runs a job on the first available provider. When a provider
// holds the run partway (for example the Workers AI budget runs out in the
// middle of a long summary), the next eligible provider in OASA_LLM_PROVIDERS
// takes over; only when none is left is the job held. Finished map steps
// are kept (see llmPartCache), so a held run resumes where it stopped.
func (s *Server) runLLMJob(ctx context.Context, job llmJob) (int64, string, error) {
	skip := map[string]bool{}
	var held error
	for {
		provider, err := s.selectLLMExcept(ctx, job.Origin == "auto", skip)
		if err != nil {
			if held != nil {
				return 0, "", held
			}
			return 0, "", err
		}
		id, name, err := s.runLLMJobWith(ctx, provider, job)
		if !llmHeld(err) || skip[name] {
			return id, name, err
		}
		if held == nil {
			held = err
		}
		skip[name] = true
	}
}

func (s *Server) runLLMJobWith(ctx context.Context, provider llm.Provider, job llmJob) (int64, string, error) {
	ref, ok := parseLLMRef(job.Ref)
	if !ok {
		return 0, provider.Name(), errLLMRequest
	}
	switch job.Kind {
	case "summary":
		id, err := s.summarize(ctx, provider, ref, job.Lang)
		return id, provider.Name(), err
	case "translation":
		id, err := s.translateRef(ctx, provider, ref, job.Lang)
		return id, provider.Name(), err
	case "answer":
		id, err := s.answer(ctx, provider, ref, job.Lang, job.Question)
		return id, provider.Name(), err
	}
	return 0, provider.Name(), errLLMRequest
}

// errNothingToSummarize means a range has no transcript, programme or
// tracks.
var errNothingToSummarize = errors.New("There is no transcript, programme or track list to work from")

// finishLLMJob records the outcome: done, held until a budget reset or a
// busy provider recovers, back in the queue when the worker was stopped
// (shutdown or a settings restart), or failed. It returns the Telegram
// notice of the outcome, if any, for the caller to send.
func (s *Server) finishLLMJob(ctx context.Context, job llmJob, resultID int64, provider string, runErr error) (func(context.Context), error) {
	// A job cut short by a stopped worker goes back to the queue instead of
	// failing.
	stopped := ctx.Err() != nil
	now := s.clock()
	stamp := now.Format(time.RFC3339Nano)
	var hold *llm.BudgetHoldError
	var busy *llm.RetryLaterError
	switch {
	case runErr == nil:
		if err := s.execFinal(ctx, `UPDATE go_llm_jobs SET status='completed',result_id=?,provider=?,error='',hold_until='',
			hold_reason='',updated_at=? WHERE id=?`, resultID, provider, stamp, job.ID); err != nil {
			return nil, err
		}
		return func(ctx context.Context) { s.notifyLLM(ctx, job, resultID) }, nil
	case errors.As(runErr, &hold), errors.Is(runErr, llm.ErrDailyAllocation):
		until := aibudget.NextReset(now)
		if hold != nil {
			until = hold.Until
		}
		err := s.execFinal(ctx, `UPDATE go_llm_jobs SET status='pending',hold_until=?,hold_reason='daily_budget',
			error='Waiting for the daily Workers AI budget (resets at 00:00 UTC)',updated_at=? WHERE id=?`, until.UTC().Format(holdLayout), stamp, job.ID)
		return nil, err
	case errors.As(runErr, &busy):
		err := s.execFinal(ctx, `UPDATE go_llm_jobs SET status='pending',hold_until=?,hold_reason='rate_limited',
			error='The provider is busy; the work continues later',updated_at=? WHERE id=?`, now.Add(busy.After).UTC().Format(holdLayout), stamp, job.ID)
		return nil, err
	case stopped, DatabaseBusy(runErr):
		// A database that another writer held too long is not the job's fault.
		if !stopped {
			log.Printf("language model job %s: %v; it is tried again", job.ID, runErr)
		}
		err := s.execFinal(ctx, `UPDATE go_llm_jobs SET status='pending',updated_at=? WHERE id=?`, stamp, job.ID)
		return nil, err
	}
	message := runErr.Error()
	if len(message) > 300 {
		message = message[:300]
	}
	if err := s.execFinal(ctx, `UPDATE go_llm_jobs SET status='failed',provider=?,error=?,updated_at=? WHERE id=?`,
		provider, strings.ToValidUTF8(message, ""), stamp, job.ID); err != nil {
		return nil, err
	}
	notify := s.llmConfig().Notify
	if job.ChatID == 0 || notify == nil {
		return nil, nil
	}
	text := i18n.Tf(s.Language, "The language model job failed: %s", s.translateText(message))
	return func(ctx context.Context) { _ = notify(ctx, job.ChatID, text) }, nil
}

// lineText renders transcript lines with their UTC times for a prompt.
func lineText(lines []transcribe.TimedLine) string {
	var b strings.Builder
	for _, line := range lines {
		fmt.Fprintf(&b, "[%s UTC] %s\n", line.Start.UTC().Format("15:04:05"), strings.Join(strings.Fields(line.Text), " "))
	}
	return b.String()
}

func stationName(ctx context.Context, q rowQuerier, station int64) string {
	var name string
	_ = q.QueryRowContext(ctx, `SELECT name FROM stations WHERE id=?`, station).Scan(&name)
	return strings.Join(strings.Fields(name), " ")
}

// llmMaterial collects what a summary or answer is made from.
func (s *Server) llmMaterial(ctx context.Context, ref llmRef) (llm.Material, llmScope, error) {
	scope, err := resolveLLMRef(ctx, s.DB, ref)
	if err != nil {
		return llm.Material{}, scope, err
	}
	var m llm.Material
	name := stationName(ctx, s.DB, scope.station)
	switch ref.kind {
	case "job":
		if scope.status != "completed" {
			return m, scope, errLLMNotReady
		}
		lines, err := transcriptLines(ctx, s.DB, ref.job, maxDayTranscriptLines)
		if err != nil {
			return m, scope, err
		}
		m.Context = fmt.Sprintf("Station: %s. Transcript of %s – %s UTC.", name, scope.start.UTC().Format("2006-01-02 15:04"), scope.end.UTC().Format("15:04"))
		if len(lines) > 0 {
			m.Blocks = append(m.Blocks, llm.Block{Label: "transcript (automatic speech recognition)", Text: lineText(lines)})
		}
	case "programme":
		var title, subtitle, description, category string
		if err := s.DB.QueryRowContext(ctx, `SELECT title,subtitle,description,category FROM go_epg_programmes WHERE id=?`, ref.id).
			Scan(&title, &subtitle, &description, &category); err != nil {
			return m, scope, err
		}
		m.Context = fmt.Sprintf("Station: %s. Programme from %s to %s UTC.", name, scope.start.UTC().Format("2006-01-02 15:04"), scope.end.UTC().Format("15:04"))
		m.Blocks = append(m.Blocks, llm.Block{Label: "programme guide entry",
			Text: strings.TrimSpace(fmt.Sprintf("Title: %s\nSubtitle: %s\nCategory: %s\nDescription: %s", title, subtitle, category, description))})
		lines, err := dayTranscript(ctx, s.DB, scope.station, scope.start, scope.end)
		if err != nil {
			return m, scope, err
		}
		if len(lines) > 0 {
			m.Blocks = append(m.Blocks, llm.Block{Label: "transcript (automatic speech recognition)", Text: lineText(lines)})
		}
	case "day":
		m.Context = fmt.Sprintf("Station: %s. Day: %s (UTC).", name, ref.day)
		programmes, err := s.dayProgrammes(ctx, scope.station, scope.start, scope.end)
		if err != nil {
			return m, scope, err
		}
		if len(programmes) > 0 {
			var b strings.Builder
			for _, p := range programmes {
				fmt.Fprintf(&b, "%s–%s UTC %s\n", p.start.UTC().Format("15:04"), p.end.UTC().Format("15:04"), p.title)
			}
			m.Blocks = append(m.Blocks, llm.Block{Label: "programme list", Text: b.String()})
		}
		if tracks, err := compactTracklist(ctx, s.DB, scope.station, scope.start, scope.end); err != nil {
			return m, scope, err
		} else if tracks != "" {
			m.Blocks = append(m.Blocks, llm.Block{Label: "tracklist summary", Text: tracks})
		}
		lines, err := dayTranscript(ctx, s.DB, scope.station, scope.start, scope.end)
		if err != nil {
			return m, scope, err
		}
		if len(lines) > 0 {
			m.Blocks = append(m.Blocks, llm.Block{Label: "transcript (automatic speech recognition)", Text: lineText(lines)})
		}
	}
	if len(m.Blocks) == 0 {
		return m, scope, errNothingToSummarize
	}
	return m, scope, nil
}

// compactTracklist is a day's track count and its ten most played artists.
func compactTracklist(ctx context.Context, q rowQuerier, station int64, start, end time.Time) (string, error) {
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(NULLIF(trim(artist),''),'(unknown artist)'),count(*) FROM metadata_logs
		WHERE station_id=? AND timestamp_epoch>=? AND timestamp_epoch<? AND ignored=0 AND flap=0
		AND no_title=0 AND trim(COALESCE(raw_text,''))<>'' GROUP BY 1`,
		station, epochSeconds(start), epochSeconds(end))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type artist struct {
		name  string
		count int
	}
	var artists []artist
	total := 0
	for rows.Next() {
		var a artist
		if err := rows.Scan(&a.name, &a.count); err != nil {
			return "", err
		}
		total += a.count
		artists = append(artists, a)
	}
	if err := rows.Err(); err != nil || total == 0 {
		return "", err
	}
	sort.Slice(artists, func(i, j int) bool {
		if artists[i].count != artists[j].count {
			return artists[i].count > artists[j].count
		}
		return artists[i].name < artists[j].name
	})
	var b strings.Builder
	fmt.Fprintf(&b, "Tracks played: %d\nMost played artists:\n", total)
	for i, a := range artists {
		if i == 10 {
			break
		}
		fmt.Fprintf(&b, "- %s (%d)\n", strings.Join(strings.Fields(a.name), " "), a.count)
	}
	return b.String(), nil
}

// providerSource names a provider and model for notices.
func providerSource(p llm.Provider) string {
	return p.Name() + ", " + p.Model()
}

// storeLLMResult saves a result and indexes it for search.
func (s *Server) storeLLMResult(ctx context.Context, kind, ref string, scope llmScope, lang string, p llm.Provider, promptVersion, text string,
	usage llm.Usage, segments []transcribe.TimedLine) (int64, error) {
	tx, err := s.beginFinal(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO go_llm_results(kind,ref,station_id,lang,provider,model,prompt_version,text,tokens_in,
		tokens_out,neurons,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`, kind, ref, scope.station, lang, p.Name(), p.Model(),
		promptVersion, text, usage.TokensIn, usage.TokensOut, usage.Neurons, s.clock().Format(time.RFC3339Nano)).Scan(&id); err != nil {
		return 0, err
	}
	if kind != "answer" {
		if _, err := searchBackend(ctx, tx); err == nil {
			// Only the newest result of a range and language is searchable,
			// so a redone summary does not show up twice.
			if err := unindexOlderLLMResults(ctx, tx, kind, ref, lang, id); err != nil {
				return 0, err
			}
			docRef := strconv.FormatInt(id, 10)
			if len(segments) > 0 {
				for i, line := range segments {
					if err := indexSearchDoc(ctx, tx, "llm", docRef, i, scope.station, line.Start, line.End, line.Text); err != nil {
						return 0, err
					}
				}
			} else if err := indexSearchDoc(ctx, tx, "llm", docRef, 0, scope.station, scope.start, scope.end, text); err != nil {
				return 0, err
			}
		}
	}
	return id, tx.Commit()
}

func (s *Server) summarize(ctx context.Context, p llm.Provider, ref llmRef, lang string) (int64, error) {
	material, scope, err := s.llmMaterial(ctx, ref)
	if err != nil {
		return 0, err
	}
	parts := s.newPartCache(p.Name(), p.Model())
	summary, usage, err := llm.SummarizeResumable(ctx, p, material, lang, parts)
	if err != nil {
		return 0, err
	}
	defer parts.done(ctx)
	return s.storeLLMResult(ctx, "summary", ref.refString, scope, lang, p, llm.SummaryPrompt, summary.Markdown(lang, providerSource(p)), usage, nil)
}

// translationHash is the cache key of a text in its source language.
func translationHash(from, text string) string {
	sum := sha256.Sum256([]byte(from + "\x00" + text))
	return hex.EncodeToString(sum[:])
}
