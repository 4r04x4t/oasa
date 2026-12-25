package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/transcribe"
)

const (
	transcriptChunk    = 10 * time.Minute
	transcriptMaxRange = 4 * time.Hour
	transcriptMaxQueue = 20
)

var transcriptID = regexp.MustCompile(`^tr-[A-Za-z0-9_-]{24}$`)

var errTranscriptRequest = errors.New("invalid transcription request")

type sqlQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// queueTranscript validates a request and stores a pending job. It never
// sends audio anywhere; RunTranscripts does the work in the background.
// engine "auto" picks an engine when the job starts (OASA_TRANSCRIBE_ENGINES).
// A request for a range, engine, model and language that already has a job
// (other than a failed one) returns that job, so nothing is transcribed
// twice.
func queueTranscript(ctx context.Context, db sqlQuerier, engines map[string]transcribe.Engine, stationID int64,
	start, end time.Time, language, engine string, chunk time.Duration) (string, error) {
	if chunk <= 0 {
		chunk = transcriptChunk
	}
	if language == "" {
		language = "auto"
	}
	if stationID <= 0 || !end.After(start) || end.Sub(start) > transcriptMaxRange || !transcribe.ValidLanguage(language) ||
		(engines[engine] == nil && (engine != "auto" || len(engines) == 0)) {
		return "", errTranscriptRequest
	}
	segments, err := archive.Segments(ctx, db, stationID)
	if err != nil {
		return "", err
	}
	if _, err := archive.Resolve(segments, start, end); err != nil {
		return "", fmt.Errorf("%w: %v", errTranscriptRequest, err)
	}
	model := ""
	if e := engines[engine]; e != nil {
		model = engineModel(e)
	}
	var existing string
	err = db.QueryRowContext(ctx, `SELECT id FROM go_transcript_jobs WHERE station_id=? AND start_time=? AND end_time=?
		AND engine=? AND model=? AND language=? AND status!='failed' ORDER BY created_at LIMIT 1`, stationID,
		start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano), engine, model, language).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var queued int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM go_transcript_jobs WHERE status IN ('pending','running') AND origin='manual'`).Scan(&queued); err != nil {
		return "", err
	}
	if queued >= transcriptMaxQueue {
		return "", errors.New("transcription queue is full")
	}
	return insertTranscriptJob(ctx, db, stationID, start, end, language, engine, model, "manual", chunk)
}

// insertTranscriptJob stores a pending job.
func insertTranscriptJob(ctx context.Context, db sqlQuerier, stationID int64, start, end time.Time,
	language, engine, model, origin string, chunk time.Duration) (string, error) {
	random := make([]byte, 18)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	id := "tr-" + base64.RawURLEncoding.EncodeToString(random)
	chunks := int(math.Ceil(float64(end.Sub(start)) / float64(chunk)))
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := db.ExecContext(ctx, `INSERT INTO go_transcript_jobs
		(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,error,created_at,updated_at,origin,model)
		VALUES(?,?,?,?,?,?,'pending',0,?,'',?,?,?,?)`, id, stationID, start.UTC().Format(time.RFC3339Nano),
		end.UTC().Format(time.RFC3339Nano), language, engine, chunks, now, now, origin, model)
	return id, err
}

func (s *Server) engineList() []map[string]any {
	result := make([]map[string]any, 0, len(s.Transcribers))
	for _, name := range []string{"local", "workers-ai", "cloud"} {
		if engine := s.Transcribers[name]; engine != nil {
			result = append(result, map[string]any{"name": name, "external": engine.External(), "paid": name == transcribe.PaidEngine,
				"model": engineModel(engine)})
		}
	}
	return result
}

func (s *Server) createTranscript(w http.ResponseWriter, r *http.Request) {
	var request struct {
		StationID int64  `json:"station_id"`
		StartTime string `json:"start_time"`
		EndTime   string `json:"end_time"`
		Language  string `json:"language"`
		Engine    string `json:"engine"`
	}
	if err := decodeJSON(w, r, &request); err != nil {
		failure(w, http.StatusBadRequest, "Invalid transcript request")
		return
	}
	start, err1 := time.Parse(time.RFC3339Nano, request.StartTime)
	end, err2 := time.Parse(time.RFC3339Nano, request.EndTime)
	if err1 != nil || err2 != nil {
		failure(w, http.StatusBadRequest, "Invalid time range")
		return
	}
	id, err := queueTranscript(r.Context(), s.DB, s.Transcribers, request.StationID, start, end, request.Language, request.Engine, s.transcriptChunk)
	switch {
	case errors.Is(err, errTranscriptRequest):
		failure(w, http.StatusBadRequest, "Invalid request: a gap-free range of at most 4 hours, a configured engine and a language code are required")
	case err != nil && strings.Contains(err.Error(), "queue is full"):
		failure(w, http.StatusServiceUnavailable, "The transcript queue is full")
	case err != nil:
		log.Printf("transcript request: %v", err)
		failure(w, http.StatusInternalServerError, "The transcript cannot be requested")
	default:
		jsonResponse(w, http.StatusAccepted, map[string]string{"id": id, "status": "pending"})
	}
}

type transcriptJob struct {
	ID          string `json:"id"`
	StationID   int64  `json:"station_id"`
	StartTime   string `json:"start_time"`
	EndTime     string `json:"end_time"`
	Language    string `json:"language"`
	Engine      string `json:"engine"`
	Status      string `json:"status"`
	ChunksDone  int    `json:"chunks_done"`
	ChunksTotal int    `json:"chunks_total"`
	Error       string `json:"error"`
	CreatedAt   string `json:"created_at"`
	Origin      string `json:"origin"`
	Model       string `json:"model"`
	HoldUntil   string `json:"hold_until"`
	HoldReason  string `json:"hold_reason"`
}

const transcriptColumns = `id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,error,created_at,
	origin,model,hold_until,hold_reason`

func scanTranscript(row interface{ Scan(...any) error }) (transcriptJob, error) {
	var job transcriptJob
	err := row.Scan(&job.ID, &job.StationID, &job.StartTime, &job.EndTime, &job.Language, &job.Engine, &job.Status,
		&job.ChunksDone, &job.ChunksTotal, &job.Error, &job.CreatedAt, &job.Origin, &job.Model, &job.HoldUntil, &job.HoldReason)
	return job, err
}

func (s *Server) listTranscripts(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT `+transcriptColumns+` FROM go_transcript_jobs ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The transcripts cannot be read")
		return
	}
	defer rows.Close()
	jobs := make([]transcriptJob, 0)
	for rows.Next() {
		job, err := scanTranscript(rows)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The transcripts cannot be read")
			return
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The transcripts cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"engines": s.engineList(), "jobs": jobs, "auto_available": len(s.Transcribers) > 0})
}

func transcriptLines(ctx context.Context, db sqlQuerier, id string, limit int) ([]transcribe.TimedLine, error) {
	rows, err := db.QueryContext(ctx, `SELECT l.start_epoch,l.end_epoch,l.text,COALESCE(c.confidence,0) FROM go_transcript_lines l
		LEFT JOIN go_transcript_line_confidence c ON c.job_id=l.job_id AND c.seq=l.seq WHERE l.job_id=? ORDER BY l.seq LIMIT ?`, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lines []transcribe.TimedLine
	for rows.Next() {
		var start, end, confidence float64
		var text string
		if err := rows.Scan(&start, &end, &text, &confidence); err != nil {
			return nil, err
		}
		lines = append(lines, transcribe.TimedLine{Start: epochTime(start), End: epochTime(end), Text: text, Confidence: confidence})
	}
	return lines, rows.Err()
}

func epochTime(seconds float64) time.Time {
	return time.Unix(0, int64(math.Round(seconds*1e9))).UTC()
}

func epochSeconds(t time.Time) float64 {
	// Unix and Nanosecond instead of UnixNano: UnixNano overflows after the
	// year 2262, which turned open-ended ranges (year 9999) into negative
	// bounds that matched nothing.
	return float64(t.Unix()) + float64(t.Nanosecond())/1e9
}

// transcriptAction serves /api/transcripts/{id}[/download|/resume].
func (s *Server) transcriptAction(w http.ResponseWriter, r *http.Request) {
	id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/transcripts/"), "/")
	if !transcriptID.MatchString(id) {
		failure(w, http.StatusBadRequest, "Invalid transcript ID")
		return
	}
	job, err := scanTranscript(s.DB.QueryRowContext(r.Context(), `SELECT `+transcriptColumns+` FROM go_transcript_jobs WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Transcript not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The transcript cannot be read")
		return
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
		lines, err := transcriptLines(r.Context(), s.DB, id, 20000)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The transcript cannot be read")
			return
		}
		out := make([]map[string]any, 0, len(lines))
		for _, line := range lines {
			item := map[string]any{"start_time": line.Start.Format(time.RFC3339Nano),
				"end_time": line.End.Format(time.RFC3339Nano), "text": line.Text, "confidence": nil}
			if line.Confidence > 0 {
				item["confidence"] = math.Round(line.Confidence*1000) / 1000
			}
			out = append(out, item)
		}
		jsonResponse(w, http.StatusOK, map[string]any{"job": job, "lines": out})
	case action == "download" && r.Method == http.MethodGet:
		if job.Status != "completed" {
			failure(w, http.StatusConflict, "The transcript is not finished yet")
			return
		}
		lines, err := transcriptLines(r.Context(), s.DB, id, 20000)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The transcript cannot be read")
			return
		}
		origin, _ := time.Parse(time.RFC3339Nano, job.StartTime)
		if !writeTranscript(w, id, r.URL.Query().Get("format"), lines, origin) {
			failure(w, http.StatusBadRequest, "Invalid format")
		}
	case action == "resume" && r.Method == http.MethodPost:
		if s.Transcribers[job.Engine] == nil && (job.Engine != "auto" || len(s.Transcribers) == 0) {
			failure(w, http.StatusConflict, "The transcript's engine is not configured")
			return
		}
		result, err := s.DB.ExecContext(r.Context(), `UPDATE go_transcript_jobs SET status='pending',error='',updated_at=?
			WHERE id=? AND status IN ('interrupted','failed')`, time.Now().UTC().Format(time.RFC3339Nano), id)
		if !oneRow(result, err) {
			failure(w, http.StatusConflict, "Only an interrupted or failed transcript can be resumed")
			return
		}
		jsonResponse(w, http.StatusAccepted, map[string]string{"status": "pending"})
	case action == "" && r.Method == http.MethodDelete:
		result, err := s.DB.ExecContext(r.Context(), `DELETE FROM go_transcript_jobs WHERE id=? AND status!='running'`, id)
		if !oneRow(result, err) {
			failure(w, http.StatusConflict, "A running transcript cannot be deleted")
			return
		}
		if err := deleteSearchDocs(r.Context(), s.DB, "transcript", id); err != nil {
			log.Printf("transcript %s: search index: %v", id, err)
		}
		// Summaries and translations made from the transcript go with it.
		if start, err := time.Parse(time.RFC3339Nano, job.StartTime); err == nil {
			if end, err := time.Parse(time.RFC3339Nano, job.EndTime); err == nil {
				if err := s.deleteLLMResultsCovering(r.Context(), job.StationID, start.UTC(), end.UTC()); err != nil {
					log.Printf("transcript %s: language model results: %v", id, err)
				}
			}
		}
		if err := s.cleanupLLMResults(r.Context()); err != nil {
			log.Printf("transcript %s: language model results: %v", id, err)
		}
		jsonResponse(w, http.StatusOK, map[string]string{"status": "deleted"})
	default:
		http.NotFound(w, r)
	}
}

// RunTranscripts processes queued transcripts one chunk at a time. Completed
// chunks are committed with their lines, so an interrupted job resumes after
// the last completed chunk. Jobs for local engines and for the free Workers
// AI tier resume automatically after a restart; jobs for the paid external
// API wait for an administrator, because resuming sends audio to the
// provider again. OASA_TRANSCRIBE_PARALLEL jobs run at once.
func (s *Server) RunTranscripts(ctx context.Context) error {
	if len(s.Transcribers) == 0 {
		return errors.New("no transcription engine is configured")
	}
	if err := s.resetInterruptedTranscripts(ctx); err != nil {
		return err
	}
	// Temporary chunk audio left by a crash; only this worker writes here.
	if err := os.RemoveAll(filepath.Join(s.Exports, ".transcribe")); err != nil {
		return err
	}
	// OASA_TRANSCRIBE_PARALLEL loops claim jobs atomically.
	return s.runQueue(ctx, limits.PoolTranscribe, 2*time.Second, "transcription", s.processTranscript)
}

// resetInterruptedTranscripts handles jobs left running by a crash or kill.
func (s *Server) resetInterruptedTranscripts(ctx context.Context) error {
	return s.execRetry(ctx, `UPDATE go_transcript_jobs SET
		status=CASE WHEN engine IN ('local','workers-ai','auto') THEN 'pending' ELSE 'interrupted' END,
		error=CASE WHEN engine IN ('local','workers-ai','auto') THEN '' ELSE 'The worker restarted; resuming sends the audio to the provider again' END,
		updated_at=? WHERE status='running'`, time.Now().UTC().Format(time.RFC3339Nano))
}

// processTranscript claims the oldest pending job whose hold has ended and
// runs it.
func (s *Server) processTranscript(ctx context.Context) error {
	now := func() string { return s.clock().Format(time.RFC3339Nano) }
	job, err := scanTranscript(s.DB.QueryRowContext(ctx, `UPDATE go_transcript_jobs SET status='running',hold_until='',hold_reason='',
		error='',updated_at=? WHERE id=(SELECT id FROM go_transcript_jobs WHERE status='pending' AND hold_until<=? AND `+stationActive("go_transcript_jobs.station_id")+`
		ORDER BY created_at LIMIT 1) AND status='pending' RETURNING `+transcriptColumns, now(), s.clock().Format(holdLayout)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.Engine == "auto" {
		key, err := s.resolveAutoEngine(ctx, job)
		if err != nil || key == "" {
			return err
		}
		job.Engine = key
	}
	engine := s.Transcribers[job.Engine]
	if engine == nil {
		return s.execFinal(ctx, `UPDATE go_transcript_jobs SET status='failed',error='The engine is not configured',updated_at=?
			WHERE id=?`, now(), job.ID)
	}
	runErr := s.transcribeChunks(ctx, engine, job)
	var hold *holdError
	switch {
	case runErr == nil:
		err = s.execFinal(ctx, `UPDATE go_transcript_jobs SET status='completed',error='',updated_at=? WHERE id=?`, now(), job.ID)
	case errors.As(runErr, &hold):
		err = s.holdTranscript(ctx, job.ID, hold)
	case ctx.Err() != nil:
		// Shutdown: the chunk in progress was not committed.
		status, message := "pending", ""
		if engine.External() && job.Engine != "workers-ai" {
			status, message = "interrupted", "Interrupted by shutdown; resuming sends the audio to the provider again"
		}
		err = s.execFinal(ctx, `UPDATE go_transcript_jobs SET status=?,error=?,updated_at=? WHERE id=?`,
			status, message, now(), job.ID)
	case DatabaseBusy(runErr):
		// A job meets a locked database before a chunk is sent (the writes
		// after it wait), so it goes on later without sending audio twice.
		log.Printf("transcript %s: %v; it is tried again", job.ID, runErr)
		err = s.execFinal(ctx, `UPDATE go_transcript_jobs SET status='pending',error='',updated_at=? WHERE id=?`, now(), job.ID)
	default:
		log.Printf("transcript %s: %v", job.ID, runErr)
		message := runErr.Error()
		if len(message) > 300 {
			message = message[:300]
		}
		err = s.execFinal(ctx, `UPDATE go_transcript_jobs SET status='failed',error=?,updated_at=? WHERE id=?`,
			strings.ToValidUTF8(message, ""), now(), job.ID)
	}
	return err
}

// chunkLength is the length of the parts of a job; the last one can be shorter.
func chunkLength(start, end time.Time, chunks int) time.Duration {
	return time.Duration(math.Ceil(float64(end.Sub(start)) / float64(chunks)))
}

func (s *Server) transcribeChunks(ctx context.Context, engine transcribe.Engine, job transcriptJob) error {
	start, err1 := time.Parse(time.RFC3339Nano, job.StartTime)
	end, err2 := time.Parse(time.RFC3339Nano, job.EndTime)
	if err1 != nil || err2 != nil || !end.After(start) {
		return errors.New("invalid stored transcript range")
	}
	workDir := filepath.Join(s.Exports, ".transcribe")
	if err := os.MkdirAll(workDir, 0700); err != nil {
		return err
	}
	for chunk := job.ChunksDone; chunk < job.ChunksTotal; chunk++ {
		size := chunkLength(start, end, job.ChunksTotal)
		chunkStart := start.Add(time.Duration(chunk) * size)
		chunkEnd := chunkStart.Add(size)
		if chunkEnd.After(end) {
			chunkEnd = end
		}
		if !chunkEnd.After(chunkStart) {
			break
		}
		segments, err := archive.Segments(ctx, s.DB, job.StationID)
		if err != nil {
			return err
		}
		spans, err := archive.Resolve(segments, chunkStart, chunkEnd)
		if err != nil {
			return fmt.Errorf("archive range is no longer complete: %w", err)
		}
		// Workers AI Neurons are booked before the audio is sent.
		reserved, err := s.reserveChunk(ctx, job.Engine, chunkEnd.Sub(chunkStart))
		if err != nil {
			return err
		}
		lines, sent, err := s.transcribeChunk(ctx, engine, workDir, spans, job.Language)
		if err != nil {
			return s.chunkFailure(ctx, job, reserved, sent, err)
		}
		lines = transcribe.Clamp(lines, chunkEnd.Sub(chunkStart))
		if err := s.commitChunk(ctx, job.ID, job.StationID, chunk, chunkStart, lines); err != nil {
			return err
		}
	}
	return nil
}

// transcribeChunk renders the audio of spans and hands it to engine. sent is
// false when it failed before that.
func (s *Server) transcribeChunk(ctx context.Context, engine transcribe.Engine, workDir string, spans []archive.Span,
	language string) (lines []transcribe.Line, sent bool, err error) {
	dir, err := os.MkdirTemp(workDir, "chunk-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(dir)
	audio := filepath.Join(dir, "audio."+engine.AudioFormat())
	release, err := s.materializeSpans(ctx, spans)
	if err != nil {
		return nil, false, err
	}
	_, err = archive.RenderSpeech(ctx, s.Recordings, audio, engine.AudioFormat(), spans, s.FFmpeg)
	release()
	if err != nil {
		return nil, false, err
	}
	lines, err = engine.Transcribe(ctx, audio, language)
	return lines, true, err
}

func (s *Server) commitChunk(ctx context.Context, id string, station int64, chunk int, origin time.Time, lines []transcribe.Line) error {
	tx, err := s.beginFinal(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The update comes first so the transaction takes the write lock before
	// it reads; parallel jobs then wait for each other instead of failing
	// with "database is locked".
	result, err := tx.ExecContext(ctx, `UPDATE go_transcript_jobs SET chunks_done=?,updated_at=? WHERE id=? AND status='running' AND chunks_done=?`,
		chunk+1, time.Now().UTC().Format(time.RFC3339Nano), id, chunk)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("transcript changed while it was processed")
	}
	var next int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),-1)+1 FROM go_transcript_lines WHERE job_id=?`, id).Scan(&next); err != nil {
		return err
	}
	for i, line := range lines {
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_transcript_lines(job_id,seq,start_epoch,end_epoch,text) VALUES(?,?,?,?,?)`,
			id, next+i, epochSeconds(origin.Add(line.Start)), epochSeconds(origin.Add(line.End)), line.Text); err != nil {
			return err
		}
		if line.Confidence > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO go_transcript_line_confidence(job_id,seq,confidence) VALUES(?,?,?)`,
				id, next+i, line.Confidence); err != nil {
				return err
			}
		}
		if err := indexSearchDoc(ctx, tx, "transcript", id, next+i, station, origin.Add(line.Start), origin.Add(line.End), line.Text); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func oneRow(result sql.Result, err error) bool {
	if err != nil {
		return false
	}
	n, err := result.RowsAffected()
	return err == nil && n == 1
}
