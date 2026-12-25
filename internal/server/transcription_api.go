package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"onlineaudiostreamarchiver/internal/aibudget"
	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// transcriptionAPI serves the transcription-plus endpoints:
//
//	GET  /api/search                    search transcripts, tracks and programmes
//	GET  /api/transcription/status      engines, Workers AI budget and queue
//	GET  /api/transcription/day         a station's transcript of a UTC day
//	GET  /api/transcription/auto        a station's automatic transcription
//	POST /api/transcription/auto        save it (admin)
func (s *Server) transcriptionAPI(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/search" && r.Method == http.MethodGet:
		s.searchAPI(w, r)
	case r.URL.Path == "/api/transcription/status" && r.Method == http.MethodGet:
		s.transcriptionStatus(w, r)
	case r.URL.Path == "/api/transcription/day" && r.Method == http.MethodGet:
		s.dayTranscriptAPI(w, r)
	case r.URL.Path == "/api/transcription/auto" && r.Method == http.MethodGet:
		station, err := strconv.ParseInt(r.URL.Query().Get("station_id"), 10, 64)
		if err != nil || station <= 0 {
			failure(w, http.StatusBadRequest, "Invalid station")
			return
		}
		rule, err := loadAutoRule(r.Context(), s.DB, station, s.clock())
		if err != nil {
			failure(w, http.StatusInternalServerError, "The settings cannot be read")
			return
		}
		jsonResponse(w, http.StatusOK, rule)
	case r.URL.Path == "/api/transcription/auto" && r.Method == http.MethodPost:
		s.saveAutoRule(w, r)
	default:
		http.NotFound(w, r)
	}
}

// NeuronMeter reports today's Workers AI Neuron use against OASA's daily
// budget; ok is false when Workers AI is not configured.
// The data and storage panel (GET /api/usage) and Telegram /usage show it
// too, beside the other caps.
func (s *Server) NeuronMeter(ctx context.Context) (aibudget.Status, bool, error) {
	budget := s.workersBudget()
	if budget == nil {
		return aibudget.Status{}, false, nil
	}
	status, err := budget.Status(ctx)
	return status, err == nil, err
}

// transcribeLanguages are the language codes offered in the transcript forms.
func (s *Server) transcribeLanguages() []string {
	if s.TranscribeLanguages == nil {
		return []string{"hu", "en", "de"}
	}
	return s.TranscribeLanguages
}

func (s *Server) transcriptionStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cfg := s.transcriptionConfig()
	order := make([]string, 0, len(cfg.Order))
	listed := map[string]bool{}
	for _, key := range cfg.Order {
		order = append(order, transcribe.EngineName(key))
		listed[key] = true
	}
	engines := make([]map[string]any, 0, 3)
	for _, key := range []string{"local", "workers-ai", "cloud"} {
		engine := s.Transcribers[key]
		item := map[string]any{"name": key, "setting_name": transcribe.EngineName(key), "configured": engine != nil,
			"listed": listed[key], "paid": key == transcribe.PaidEngine, "external": key != "local",
			"automatic": engine != nil && listed[key] && (key != transcribe.PaidEngine || cfg.PaidAuto)}
		if engine != nil {
			item["model"] = engineModel(engine)
		}
		engines = append(engines, item)
	}
	result := map[string]any{"engines": engines, "order": order, "local_model_present": s.localModelPresent(),
		"speech_min_score": cfg.MinScore, "speech_silence_db": cfg.Speech.SilenceDB, "parallel": s.Limits.Pool(limits.PoolTranscribe).Workers(),
		"languages": s.transcribeLanguages()}
	if status, ok, err := s.NeuronMeter(ctx); err != nil {
		failure(w, http.StatusInternalServerError, "The status cannot be read")
		return
	} else if ok {
		result["workers_ai"] = map[string]any{"budget": status, "neurons_per_minute": transcribe.WorkersAINeuronsPerMinute,
			"minutes_left": float64(int(status.Left/transcribe.WorkersAINeuronsPerMinute*10)) / 10}
	}
	queue := map[string]int{}
	rows, err := s.DB.QueryContext(ctx, `SELECT CASE WHEN status='pending' AND hold_reason<>'' THEN 'held_'||hold_reason ELSE status END,
		count(*) FROM go_transcript_jobs WHERE status IN ('pending','running','interrupted') GROUP BY 1`)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The status cannot be read")
		return
	}
	defer rows.Close()
	for rows.Next() {
		var state string
		var count int
		if err := rows.Scan(&state, &count); err != nil {
			failure(w, http.StatusInternalServerError, "The status cannot be read")
			return
		}
		queue[strings.ToValidUTF8(state, "")] = count
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The status cannot be read")
		return
	}
	result["queue"] = queue
	if backend, err := searchBackend(ctx, s.DB); err == nil {
		result["search_index"] = strings.TrimPrefix(backend, "go_search_")
	}
	jsonResponse(w, http.StatusOK, result)
}
