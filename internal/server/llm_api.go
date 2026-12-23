package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/llm"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// llmUserRequest reports whether a non-admin may send this request: asking
// for summaries and translations, when OASA_LLM_USERS allows it.
func (s *Server) llmUserRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && (r.URL.Path == "/api/llm/summarize" || r.URL.Path == "/api/llm/translate") && s.llmConfig().Users
}

// llmAPI serves the language model endpoints:
//
//	GET  /api/llm/status               providers, budget and queue
//	GET  /api/llm/results              results of a reference, or a job (?job=)
//	GET  /api/llm/results/ID/download  a result as TXT, MD, SRT or VTT
//	POST /api/llm/summarize            queue a summary
//	POST /api/llm/translate            queue a translation, or translate a short text
//	GET  /api/llm/auto                 a station's automatic summaries and translations
//	POST /api/llm/auto                 save them (admin)
//
// Everything except the automatic settings is for admins, or for every
// signed-in user with OASA_LLM_USERS=true.
func (s *Server) llmAPI(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role != "admin" && !s.llmConfig().Users && r.URL.Path != "/api/llm/status" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	switch {
	case r.URL.Path == "/api/llm/status" && r.Method == http.MethodGet:
		s.llmStatus(w, r)
	case r.URL.Path == "/api/llm/results" && r.Method == http.MethodGet:
		s.llmResults(w, r, user.Role == "admin")
	case strings.HasPrefix(r.URL.Path, "/api/llm/results/") && strings.HasSuffix(r.URL.Path, "/download") && r.Method == http.MethodGet:
		s.llmDownload(w, r, user.Role == "admin")
	case r.URL.Path == "/api/llm/summarize" && r.Method == http.MethodPost:
		s.llmRequestAPI(w, r, "summary")
	case r.URL.Path == "/api/llm/translate" && r.Method == http.MethodPost:
		s.llmRequestAPI(w, r, "translation")
	case r.URL.Path == "/api/llm/auto" && r.Method == http.MethodGet:
		station, err := strconv.ParseInt(r.URL.Query().Get("station_id"), 10, 64)
		if err != nil || station <= 0 {
			failure(w, http.StatusBadRequest, "Invalid station")
			return
		}
		rule, err := loadLLMAutoRule(r.Context(), s.DB, station)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The settings cannot be read")
			return
		}
		jsonResponse(w, http.StatusOK, rule)
	case r.URL.Path == "/api/llm/auto" && r.Method == http.MethodPost:
		if user.Role != "admin" {
			failure(w, http.StatusForbidden, "Administrator rights required")
			return
		}
		s.saveLLMAutoRule(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) llmStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.llmConfig()
	listed := map[string]bool{}
	for _, key := range cfg.Order {
		listed[key] = true
	}
	providers := []map[string]any{}
	for _, key := range []string{llm.WorkersAI, llm.Local, llm.Anthropic} {
		p := cfg.Providers[key]
		item := map[string]any{"name": key, "configured": p != nil, "listed": listed[key], "paid": key == llm.Anthropic,
			"external": key != llm.Local, "automatic": p != nil && listed[key] && key != llm.Anthropic}
		if p != nil {
			item["model"] = p.Model()
			item["usable"] = listed[key]
		}
		providers = append(providers, item)
	}
	result := map[string]any{"providers": providers, "order": cfg.Order, "targets": cfg.Targets, "users": cfg.Users,
		"default_language": summaryLanguage(r.Context(), s.DB, 0, s.Language)}
	if cfg.Budget != nil {
		if status, err := cfg.Budget.Status(r.Context()); err == nil {
			result["workers_ai_budget"] = status
		}
	}
	queue := map[string]int{}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT CASE WHEN status='pending' AND hold_reason<>'' THEN 'held_'||hold_reason ELSE status END,
		count(*) FROM go_llm_jobs WHERE status IN ('pending','running') GROUP BY 1`)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The status cannot be read")
		return
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var count int
		if rows.Scan(&state, &count) == nil {
			queue[state] = count
		}
	}
	result["queue"] = queue
	jsonResponse(w, http.StatusOK, result)
}

// llmResultJSON is a stored result as the API returns it.
type llmResultJSON struct {
	ID            int64               `json:"id"`
	Kind          string              `json:"kind"`
	Ref           string              `json:"ref"`
	StationID     int64               `json:"station_id"`
	Lang          string              `json:"lang"`
	Provider      string              `json:"provider"`
	Model         string              `json:"model"`
	PromptVersion string              `json:"prompt_version"`
	Text          string              `json:"text,omitempty"`
	Segments      []map[string]string `json:"segments,omitempty"`
	TokensIn      int                 `json:"tokens_in"`
	TokensOut     int                 `json:"tokens_out"`
	Neurons       float64             `json:"neurons"`
	External      bool                `json:"external"`
	CreatedAt     string              `json:"created_at"`
}

func scanLLMResult(row interface{ Scan(...any) error }) (llmResultJSON, error) {
	var r llmResultJSON
	err := row.Scan(&r.ID, &r.Kind, &r.Ref, &r.StationID, &r.Lang, &r.Provider, &r.Model, &r.PromptVersion, &r.Text,
		&r.TokensIn, &r.TokensOut, &r.Neurons, &r.CreatedAt)
	r.External = r.Provider != llm.Local
	if err == nil && r.Kind == "translation" && strings.HasPrefix(r.Text, "[") {
		if lines, err := parseSegments(r.Text); err == nil {
			r.Text = ""
			r.Segments = llmSegments(lines)
		}
	}
	return r, err
}

func llmSegments(lines []transcribe.TimedLine) []map[string]string {
	segments := make([]map[string]string, len(lines))
	for i, line := range lines {
		segments[i] = map[string]string{"start": line.Start.UTC().Format(time.RFC3339Nano), "end": line.End.UTC().Format(time.RFC3339Nano), "text": line.Text}
	}
	return segments
}

const llmResultColumns = `id,kind,ref,station_id,lang,provider,model,prompt_version,text,tokens_in,tokens_out,neurons,created_at`

// requestRef builds a reference from the request fields.
func requestRef(ref, job string, programme, station int64, date string) string {
	switch {
	case ref != "":
		return ref
	case job != "":
		return "job:" + job
	case programme > 0:
		return "programme:" + strconv.FormatInt(programme, 10)
	case station > 0 && date != "":
		return "day:" + strconv.FormatInt(station, 10) + ":" + date
	}
	return ""
}

// llmResults lists results and jobs. Answers to Telegram /ask questions
// (kind "answer") hold the asker's question, so only admins see them.
func (s *Server) llmResults(w http.ResponseWriter, r *http.Request, admin bool) {
	ctx := r.Context()
	query := r.URL.Query()
	if id := query.Get("job"); id != "" {
		if !llmJobID.MatchString(id) {
			failure(w, http.StatusBadRequest, "Invalid request")
			return
		}
		var status, message, provider, holdReason, kind, ref, lang string
		var result sql.NullInt64
		err := s.DB.QueryRowContext(ctx, `SELECT status,error,provider,hold_reason,kind,ref,lang,result_id FROM go_llm_jobs WHERE id=?`, id).
			Scan(&status, &message, &provider, &holdReason, &kind, &ref, &lang, &result)
		if errors.Is(err, sql.ErrNoRows) || err == nil && kind == "answer" && !admin {
			failure(w, http.StatusNotFound, "Not found")
			return
		}
		if err != nil {
			failure(w, http.StatusInternalServerError, "The results cannot be read")
			return
		}
		out := map[string]any{"id": id, "status": status, "error": message, "provider": provider, "hold_reason": holdReason,
			"kind": kind, "ref": ref, "lang": lang}
		if result.Valid {
			if res, err := scanLLMResult(s.DB.QueryRowContext(ctx, `SELECT `+llmResultColumns+` FROM go_llm_results WHERE id=?`, result.Int64)); err == nil {
				out["result"] = res
			}
		}
		jsonResponse(w, http.StatusOK, out)
		return
	}
	station, _ := strconv.ParseInt(query.Get("station_id"), 10, 64)
	programme, _ := strconv.ParseInt(query.Get("programme_id"), 10, 64)
	ref := requestRef(query.Get("ref"), query.Get("job_id"), programme, station, query.Get("date"))
	parsed, ok := parseLLMRef(ref)
	if !ok {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	sqlText := `SELECT ` + llmResultColumns + ` FROM go_llm_results WHERE ref=?`
	args := []any{ref}
	if !admin {
		sqlText += ` AND kind<>'answer'`
	}
	if kind := query.Get("kind"); kind != "" {
		sqlText += ` AND kind=?`
		args = append(args, kind)
	}
	if lang := query.Get("lang"); lang != "" {
		sqlText += ` AND lang=?`
		args = append(args, lang)
	}
	rows, err := s.DB.QueryContext(ctx, sqlText+` ORDER BY created_at DESC,id DESC LIMIT 50`, args...)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The results cannot be read")
		return
	}
	defer rows.Close()
	results := []llmResultJSON{}
	for rows.Next() {
		res, err := scanLLMResult(rows)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The results cannot be read")
			return
		}
		results = append(results, res)
	}
	// Without a translation of the whole day, the translations of its
	// transcripts (the automatic ones, for example) are shown together. They
	// have no single id, provider or model.
	if lang := query.Get("lang"); len(results) == 0 && parsed.kind == "day" && query.Get("kind") == "translation" && lang != "" {
		day, _ := time.Parse("2006-01-02", parsed.day) // parseLLMRef checked it
		translations, err := dayTranslations(ctx, s.DB, parsed.station, parsed.day, day, day.AddDate(0, 0, 1))
		if err != nil {
			failure(w, http.StatusInternalServerError, "The results cannot be read")
			return
		}
		if lines := translations[lang]; len(lines) > 0 {
			results = append(results, llmResultJSON{Kind: "translation", Ref: ref, StationID: parsed.station, Lang: lang, Segments: llmSegments(lines)})
		}
	}
	jobs := []map[string]string{}
	jobRows, err := s.DB.QueryContext(ctx, `SELECT id,kind,lang,status,hold_reason,error FROM go_llm_jobs WHERE ref=? AND status IN ('pending','running','failed') AND (? OR kind<>'answer')
		ORDER BY created_at DESC LIMIT 20`, ref, admin)
	if err == nil {
		defer jobRows.Close()
		for jobRows.Next() {
			var id, kind, lang, status, hold, message string
			if jobRows.Scan(&id, &kind, &lang, &status, &hold, &message) == nil {
				jobs = append(jobs, map[string]string{"id": id, "kind": kind, "lang": lang, "status": status, "hold_reason": hold, "error": message})
			}
		}
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ref": ref, "results": results, "jobs": jobs})
}

func (s *Server) llmRequestAPI(w http.ResponseWriter, r *http.Request, kind string) {
	var request struct {
		Ref         string `json:"ref"`
		JobID       string `json:"job_id"`
		ProgrammeID int64  `json:"programme_id"`
		StationID   int64  `json:"station_id"`
		Date        string `json:"date"`
		SummaryID   int64  `json:"summary_id"`
		Lang        string `json:"lang"`
		Text        string `json:"text"`
		From        string `json:"from"`
		Refresh     bool   `json:"refresh"`
	}
	if err := decodeJSON(w, r, &request); err != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	ctx := r.Context()
	cfg := s.llmConfig()
	if len(cfg.Providers) == 0 {
		failure(w, http.StatusServiceUnavailable, "No language model is configured")
		return
	}
	if kind == "translation" && request.Text != "" {
		s.translateTextAPI(w, r, request.Text, request.From, request.Lang)
		return
	}
	ref := requestRef(request.Ref, request.JobID, request.ProgrammeID, request.StationID, request.Date)
	if request.SummaryID > 0 && kind == "translation" {
		ref = "summary:" + strconv.FormatInt(request.SummaryID, 10)
	}
	parsed, ok := parseLLMRef(ref)
	if !ok {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	if request.Lang == "" && kind == "summary" {
		scope, err := resolveLLMRef(ctx, s.DB, parsed)
		if err == nil {
			request.Lang = summaryLanguage(ctx, s.DB, scope.station, s.Language)
		}
	}
	if kind == "translation" && !containsString(cfg.Targets, request.Lang) {
		failure(w, http.StatusBadRequest, "Choose one of the configured target languages")
		return
	}
	resultKind := kind
	if parsed.kind == "summary" {
		resultKind = "summary"
	}
	if !request.Refresh && parsed.kind != "summary" {
		if res, err := scanLLMResult(s.DB.QueryRowContext(ctx, `SELECT `+llmResultColumns+` FROM go_llm_results WHERE kind=? AND ref=? AND lang=?
			ORDER BY created_at DESC,id DESC LIMIT 1`, resultKind, ref, request.Lang)); err == nil {
			current := true
			if kind == "translation" && parsed.kind == "day" {
				if current, err = dayTranslationCurrent(ctx, s.DB, parsed, res); err != nil {
					failure(w, http.StatusInternalServerError, "The results cannot be read")
					return
				}
			}
			if current {
				jsonResponse(w, http.StatusOK, map[string]any{"status": "completed", "result": res})
				return
			}
		}
	}
	id, existing, err := queueLLMJob(ctx, s.DB, s.clock(), llmRequest{Kind: kind, Ref: ref, Lang: request.Lang, Origin: "manual"})
	switch {
	case errors.Is(err, errLLMRequest):
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	case errors.Is(err, errLLMNotReady):
		failure(w, http.StatusConflict, "The transcript is not finished yet")
		return
	case err != nil:
		failure(w, http.StatusInternalServerError, "The request cannot be stored")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]any{"status": "pending", "job": id, "existing": existing})
}

// dayTranslationCurrent reports whether a stored translation of a day still has
// the lines of the day's transcript: a day translated while it was running
// lacks the transcripts that were finished later.
func dayTranslationCurrent(ctx context.Context, q sqlQuerier, ref llmRef, res llmResultJSON) (bool, error) {
	day, err := time.Parse("2006-01-02", ref.day)
	if err != nil {
		return false, err
	}
	lines, err := dayTranscript(ctx, q, ref.station, day, day.AddDate(0, 0, 1))
	if err != nil || len(lines) == 0 {
		return true, err
	}
	return slices.EqualFunc(lines, res.Segments, func(line transcribe.TimedLine, segment map[string]string) bool {
		return line.Start.UTC().Format(time.RFC3339Nano) == segment["start"]
	}), nil
}

// translateTextAPI translates a short text right away (track titles,
// programme descriptions), from the cache when possible.
func (s *Server) translateTextAPI(w http.ResponseWriter, r *http.Request, text, from, to string) {
	if from == "" {
		from = "auto"
	}
	if len(text) > 2000 || strings.TrimSpace(text) == "" || !llm.ValidLanguage(to) || from != "auto" && !llm.ValidLanguage(from) ||
		!containsString(s.llmConfig().Targets, to) {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	provider, err := s.selectLLM(r.Context(), false)
	if err == nil {
		var out []string
		if cached, ok := s.cachedTranslation(r.Context(), provider, text, from, to); ok {
			out = []string{cached}
		} else {
			// A new translation takes the slot of the "llm" pool like a
			// queued job, so the provider never answers two requests at
			// once. A long job holding it makes the request busy.
			wait, cancel := context.WithTimeout(r.Context(), llmTextWait)
			release, acquireErr := s.Limits.Pool(limits.PoolLLM).Acquire(wait)
			cancel()
			if acquireErr != nil {
				failure(w, http.StatusServiceUnavailable, "The provider is busy; try again later")
				return
			}
			out, _, err = s.translateCached(r.Context(), provider, []string{text}, from, to)
			release()
		}
		if err == nil {
			jsonResponse(w, http.StatusOK, map[string]any{"text": out[0], "provider": provider.Name(), "model": provider.Model(),
				"external": provider.External()})
			return
		}
	}
	var hold *llm.BudgetHoldError
	var busy *llm.RetryLaterError
	switch {
	case errors.As(err, &hold), errors.Is(err, llm.ErrDailyAllocation):
		failure(w, http.StatusTooManyRequests, "Waiting for the daily Workers AI budget (resets at 00:00 UTC)")
	case errors.As(err, &busy):
		failure(w, http.StatusServiceUnavailable, "The provider is busy; try again later")
	case errors.Is(err, llm.ErrNoProvider):
		failure(w, http.StatusServiceUnavailable, "No language model is configured")
	case errors.Is(err, llm.ErrModelNotFree):
		failure(w, http.StatusBadGateway, "The Workers AI model is not available on the free plan; choose a free model")
	case errors.Is(err, llm.ErrTokenPermission):
		failure(w, http.StatusBadGateway, "Workers AI refused the token; check that it has the Workers AI permission")
	default:
		failure(w, http.StatusBadGateway, "The translation failed")
	}
}

// llmTextWait is how long a short-text translation waits for the "llm"
// pool before it answers that the provider is busy.
var llmTextWait = 20 * time.Second

// cachedTranslation returns a short text's stored translation by p, if any.
func (s *Server) cachedTranslation(ctx context.Context, p llm.Provider, text, from, to string) (string, bool) {
	if from == to {
		return text, true
	}
	var out string
	err := s.DB.QueryRowContext(ctx, `SELECT text FROM go_llm_translation_cache WHERE hash=? AND target=? AND provider=? AND model=?`,
		translationHash(from, text), to, p.Name(), p.Model()).Scan(&out)
	return out, err == nil
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func (s *Server) saveLLMAutoRule(w http.ResponseWriter, r *http.Request) {
	var request llmAutoRule
	if err := decodeJSON(w, r, &request); err != nil || request.StationID <= 0 {
		failure(w, http.StatusBadRequest, "Invalid automatic summary settings")
		return
	}
	targets, err := llm.ParseLanguages(strings.Join(request.TranslateTo, ","))
	if err != nil || len(targets) > 8 || request.SummaryLanguage != "" && !llm.ValidLanguage(request.SummaryLanguage) {
		failure(w, http.StatusBadRequest, "Invalid automatic summary settings")
		return
	}
	for _, target := range targets {
		if !containsString(s.llmConfig().Targets, target) {
			failure(w, http.StatusBadRequest, "Choose one of the configured target languages")
			return
		}
	}
	result, err := s.DB.ExecContext(r.Context(), `INSERT INTO go_llm_auto(station_id,summarize_day,translate_to,summary_language,in_notes,updated_at)
		SELECT id,?,?,?,?,? FROM stations WHERE id=?
		ON CONFLICT(station_id) DO UPDATE SET summarize_day=excluded.summarize_day,translate_to=excluded.translate_to,
		summary_language=excluded.summary_language,in_notes=excluded.in_notes,updated_at=excluded.updated_at`,
		boolInt(request.SummarizeDay), strings.Join(targets, ","), request.SummaryLanguage, boolInt(request.InNotes),
		s.clock().Format(time.RFC3339Nano), request.StationID)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The settings cannot be saved")
		return
	}
	if n, _ := result.RowsAffected(); n == 0 {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	rule, _ := loadLLMAutoRule(r.Context(), s.DB, request.StationID)
	jsonResponse(w, http.StatusOK, rule)
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

// llmDownload exports a result: summaries and answers as TXT or MD,
// translated transcripts as TXT (with UTC times), SRT or VTT. Subtitle
// times count from the start of the transcript job, or from 00:00 UTC for
// a day.
func (s *Server) llmDownload(w http.ResponseWriter, r *http.Request, admin bool) {
	idText := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/llm/results/"), "/download")
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	res, err := scanLLMResult(s.DB.QueryRowContext(r.Context(), `SELECT `+llmResultColumns+` FROM go_llm_results WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) || err == nil && res.Kind == "answer" && !admin {
		failure(w, http.StatusNotFound, "Not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The results cannot be read")
		return
	}
	format := r.URL.Query().Get("format")
	name := fmt.Sprintf("oasa-%s-%d-%s", res.Kind, res.ID, res.Lang)
	if res.Segments != nil {
		lines := make([]transcribe.TimedLine, len(res.Segments))
		for i, segment := range res.Segments {
			lines[i].Start, _ = time.Parse(time.RFC3339Nano, segment["start"])
			lines[i].End, _ = time.Parse(time.RFC3339Nano, segment["end"])
			lines[i].Text = segment["text"]
		}
		ref, _ := parseLLMRef(res.Ref)
		scope, err := resolveLLMRef(r.Context(), s.DB, ref)
		if err != nil {
			failure(w, http.StatusNotFound, "Not found")
			return
		}
		if format == "md" {
			format = "txt"
		}
		if ref.kind == "day" && (format == "srt" || format == "vtt") {
			if lines, err = s.dayFileLines(r.Context(), scope.station, scope.start, lines); err != nil {
				failure(w, http.StatusInternalServerError, "The results cannot be read")
				return
			}
		}
		if format == "json" || !writeTranscript(w, name, format, lines, scope.start) {
			failure(w, http.StatusBadRequest, "Invalid format")
		}
		return
	}
	var contentType, filename string
	switch format {
	case "txt":
		contentType, filename = "text/plain; charset=utf-8", name+".txt"
	case "md":
		contentType, filename = "text/markdown; charset=utf-8", name+".md"
	default:
		failure(w, http.StatusBadRequest, "Invalid format")
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write([]byte(res.Text))
}
