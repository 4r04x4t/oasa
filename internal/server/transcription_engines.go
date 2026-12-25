package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"onlineaudiostreamarchiver/internal/aibudget"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// TranscriptionConfig holds the transcription-plus settings: automatic
// engine selection, the Workers AI budget, parallel jobs and the speech
// detection thresholds. A nil config means the defaults.
type TranscriptionConfig struct {
	// Order is the engine selection order (engine map keys) from
	// OASA_TRANSCRIBE_ENGINES.
	Order []string
	// PaidAuto allows the paid OpenAI-compatible API in automatic
	// selection; it must also be listed in Order.
	PaidAuto bool
	// Budget is the daily Workers AI Neuron budget; nil without Workers AI.
	Budget *aibudget.Budget
	// Speech are the speech detection thresholds; MinScore is the score a
	// window needs to be transcribed in speech mode.
	Speech   transcribe.SpeechOptions
	MinScore float64
	// LocalModel is the whisper.cpp model file, shown in the status panel.
	LocalModel string
}

// holdLayout stores hold times with second precision, so they sort as text.
const holdLayout = "2006-01-02T15:04:05Z"

// holdError puts a job back in the queue until a time instead of failing it.
type holdError struct {
	until  time.Time
	reason string
	// message is what the engine reported; only for "unavailable".
	message string
}

func (e *holdError) Error() string {
	return fmt.Sprintf("on hold until %s (%s)", e.until.UTC().Format(holdLayout), e.reason)
}

func (s *Server) transcriptionConfig() TranscriptionConfig {
	if s.Transcription != nil {
		return *s.Transcription
	}
	order, _ := transcribe.ParseEngineOrder("")
	return TranscriptionConfig{Order: order, MinScore: 0.5}
}

// workersBudget is the Workers AI budget, or nil.
func (s *Server) workersBudget() *aibudget.Budget {
	if s.Transcription == nil {
		return nil
	}
	return s.Transcription.Budget
}

// budgetLeft reports whether engine can transcribe audio of the given
// length within today's budget; engines without a budget always can.
func (s *Server) budgetLeft(ctx context.Context, engine string, audio time.Duration) bool {
	budget := s.workersBudget()
	if engine != "workers-ai" || budget == nil {
		return true
	}
	status, err := budget.Status(ctx)
	return err == nil && status.Left >= transcribe.NeuronsFor(audio)
}

// selectEngine chooses the engine of an automatic job: the first engine in
// the configured order that is available, not in paused and has budget. The
// paid API is never chosen unless the administrator listed and enabled it.
func (s *Server) selectEngine(ctx context.Context, chunk time.Duration, paused map[string]*holdError) transcribe.Selection {
	cfg := s.transcriptionConfig()
	return transcribe.Select(cfg.Order, s.Transcribers, cfg.PaidAuto, func(key string) bool {
		return paused[key] == nil && s.budgetLeft(ctx, key, chunk)
	})
}

// pauseEngine keeps automatic jobs away from an engine that refused a request
// or could not be reached, so they do not all run into the same problem.
func (s *Server) pauseEngine(engine string, pause *holdError) {
	s.enginePauseMu.Lock()
	defer s.enginePauseMu.Unlock()
	if s.enginePauses == nil {
		s.enginePauses = map[string]*holdError{}
	}
	s.enginePauses[engine] = pause
}

// pausedEngines returns the engines that are paused now.
func (s *Server) pausedEngines() map[string]*holdError {
	s.enginePauseMu.Lock()
	defer s.enginePauseMu.Unlock()
	paused := map[string]*holdError{}
	for engine, pause := range s.enginePauses {
		if s.clock().Before(pause.until) {
			paused[engine] = pause
		}
	}
	return paused
}

// engineModel is the model an engine reports, or "".
func engineModel(engine transcribe.Engine) string {
	if named, ok := engine.(interface{ ModelName() string }); ok {
		return named.ModelName()
	}
	if local, ok := engine.(*transcribe.WhisperCPP); ok {
		return local.Model
	}
	return ""
}

// reserveChunk books the Neurons of a Workers AI chunk before it is sent.
// It returns the reservation to refund if the provider refuses the request.
func (s *Server) reserveChunk(ctx context.Context, engine string, audio time.Duration) (aibudget.Reservation, error) {
	budget := s.workersBudget()
	if engine != "workers-ai" || budget == nil {
		return aibudget.Reservation{}, nil
	}
	n := transcribe.NeuronsFor(audio)
	var reserved aibudget.Reservation
	var ok bool
	var reset time.Time
	err := whileLocked(ctx, func() (err error) {
		reserved, ok, reset, err = budget.Reserve(ctx, n)
		return err
	})
	if err != nil {
		return aibudget.Reservation{}, err
	}
	if !ok {
		return aibudget.Reservation{}, &holdError{until: reset, reason: "daily_budget"}
	}
	return reserved, nil
}

// chunkFailure converts the error of a chunk: a busy provider or a used-up free
// allocation holds the job, and so does a provider that did not process a chunk
// of automatic transcription. The reservation is returned when the provider did
// not process the chunk; after any other failure of a sent chunk it is kept,
// because the audio may have been processed.
func (s *Server) chunkFailure(ctx context.Context, job transcriptJob, reserved aibudget.Reservation, sent bool, err error) error {
	budget := s.workersBudget()
	var busy *transcribe.RetryLaterError
	var unprocessed *transcribe.UnprocessedError
	switch {
	case errors.As(err, &busy):
		if budget != nil {
			_ = budget.Refund(context.WithoutCancel(ctx), reserved)
		}
		return &holdError{until: s.clock().Add(busy.After), reason: "rate_limited"}
	case errors.Is(err, transcribe.ErrDailyAllocation):
		if budget != nil {
			_ = budget.Refund(context.WithoutCancel(ctx), reserved)
			_ = budget.Exhaust(context.WithoutCancel(ctx))
		}
		return &holdError{until: aibudget.NextReset(s.clock()), reason: "daily_budget"}
	case !sent || errors.As(err, &unprocessed):
		if budget != nil {
			_ = budget.Refund(context.WithoutCancel(ctx), reserved)
		}
		if unprocessed != nil && job.Origin == "auto" {
			hold := &holdError{until: s.clock().Add(unprocessed.After), reason: "unavailable", message: unprocessed.Message}
			s.pauseEngine(job.Engine, hold)
			log.Printf("transcript %s: %v; automatic transcripts leave %s out until %s", job.ID, err, job.Engine, hold.until.Format(time.RFC3339))
			return hold
		}
	}
	return err
}

// holdTranscript returns a running job to the queue until the hold ends. A job
// that has no part from an unavailable engine yet chooses its engine again
// instead, because the next one in the order may be free.
func (s *Server) holdTranscript(ctx context.Context, id string, hold *holdError) error {
	message := "Waiting for the daily Workers AI budget (resets at 00:00 UTC)"
	if hold.reason == "rate_limited" {
		message = "The provider is busy; the transcript continues later"
	}
	if hold.reason == "unavailable" {
		message = hold.message
	}
	const again = `?1='unavailable' AND chunks_done=0 AND engine<>'auto'`
	return s.execFinal(ctx, `UPDATE go_transcript_jobs SET status='pending',error=?2,updated_at=?3,
		engine=CASE WHEN `+again+` THEN 'auto' ELSE engine END,model=CASE WHEN `+again+` THEN '' ELSE model END,
		hold_until=CASE WHEN `+again+` THEN hold_until ELSE ?4 END,hold_reason=CASE WHEN `+again+` THEN hold_reason ELSE ?1 END
		WHERE id=?5`, hold.reason, message, s.clock().Format(time.RFC3339Nano), hold.until.UTC().Format(holdLayout), id)
}

// resolveAutoEngine fixes the engine of an automatic job when it starts. It
// returns the engine key, or "" after holding or failing the job.
func (s *Server) resolveAutoEngine(ctx context.Context, job transcriptJob) (string, error) {
	chunk := s.transcriptChunk
	if chunk <= 0 {
		chunk = transcriptChunk
	}
	paused := s.pausedEngines()
	selection := s.selectEngine(ctx, chunk, paused)
	if ctx.Err() != nil {
		// The budget could not be read any more; the next start queues the job
		// again.
		return "", ctx.Err()
	}
	now := s.clock()
	switch {
	case selection.Engine != "":
		err := s.execFinal(ctx, `UPDATE go_transcript_jobs SET engine=?,model=?,updated_at=? WHERE id=? AND engine='auto'`,
			selection.Engine, engineModel(s.Transcribers[selection.Engine]), now.Format(time.RFC3339Nano), job.ID)
		return selection.Engine, err
	case selection.WaitBudget:
		hold := &holdError{until: aibudget.NextReset(now), reason: "daily_budget"}
		for _, pause := range paused {
			if hold.reason == "daily_budget" || pause.until.Before(hold.until) {
				hold = pause
			}
		}
		return "", s.holdTranscript(ctx, job.ID, hold)
	default:
		err := s.execFinal(ctx, `UPDATE go_transcript_jobs SET status='failed',error='No transcription engine is available',updated_at=?
			WHERE id=?`, now.Format(time.RFC3339Nano), job.ID)
		return "", err
	}
}

// localModelPresent reports whether the configured whisper.cpp model file
// exists.
func (s *Server) localModelPresent() bool {
	model := s.transcriptionConfig().LocalModel
	if model == "" {
		return false
	}
	info, err := os.Stat(model)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}
