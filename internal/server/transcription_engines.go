package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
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
	// Parallel is the number of transcription jobs run at once (1 to 8).
	// TODO(merge): threads-and-rate-limits owns OASA_TRANSCRIBE_PARALLEL
	// and its pool; use that pool here once merged.
	Parallel int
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
}

func (e *holdError) Error() string {
	return fmt.Sprintf("on hold until %s (%s)", e.until.UTC().Format(holdLayout), e.reason)
}

func (s *Server) transcriptionConfig() TranscriptionConfig {
	if s.Transcription != nil {
		return *s.Transcription
	}
	order, _ := transcribe.ParseEngineOrder("")
	return TranscriptionConfig{Order: order, Parallel: 1, MinScore: 0.5}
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
// the configured order that is available and has budget. The paid API is
// never chosen unless the administrator listed and enabled it.
func (s *Server) selectEngine(ctx context.Context, chunk time.Duration) transcribe.Selection {
	cfg := s.transcriptionConfig()
	return transcribe.Select(cfg.Order, s.Transcribers, cfg.PaidAuto, func(key string) bool {
		return s.budgetLeft(ctx, key, chunk)
	})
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
	reserved, ok, reset, err := budget.Reserve(ctx, n)
	if err != nil {
		return aibudget.Reservation{}, err
	}
	if !ok {
		return aibudget.Reservation{}, &holdError{until: reset, reason: "daily_budget"}
	}
	return reserved, nil
}

// chunkFailure converts an engine error: a busy provider or a used-up free
// allocation holds the job, and their reservation is returned.
func (s *Server) chunkFailure(ctx context.Context, reserved aibudget.Reservation, err error) error {
	budget := s.workersBudget()
	var busy *transcribe.RetryLaterError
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
	}
	return err
}

// holdTranscript returns a running job to the queue until the hold ends.
func (s *Server) holdTranscript(ctx context.Context, id string, hold *holdError) error {
	message := "Waiting for the daily Workers AI budget (resets at 00:00 UTC)"
	if hold.reason == "rate_limited" {
		message = "The provider is busy; the transcript continues later"
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE go_transcript_jobs SET status='pending',hold_until=?,hold_reason=?,error=?,updated_at=?
		WHERE id=?`, hold.until.UTC().Format(holdLayout), hold.reason, message, s.clock().Format(time.RFC3339Nano), id)
	return err
}

// resolveAutoEngine fixes the engine of an automatic job when it starts. It
// returns the engine key, or "" after holding or failing the job.
func (s *Server) resolveAutoEngine(ctx context.Context, job transcriptJob) (string, error) {
	chunk := s.transcriptChunk
	if chunk <= 0 {
		chunk = transcriptChunk
	}
	selection := s.selectEngine(ctx, chunk)
	now := s.clock()
	switch {
	case selection.Engine != "":
		_, err := s.DB.ExecContext(ctx, `UPDATE go_transcript_jobs SET engine=?,model=?,updated_at=? WHERE id=? AND engine='auto'`,
			selection.Engine, engineModel(s.Transcribers[selection.Engine]), now.Format(time.RFC3339Nano), job.ID)
		return selection.Engine, err
	case selection.WaitBudget:
		return "", s.holdTranscript(ctx, job.ID, &holdError{until: aibudget.NextReset(now), reason: "daily_budget"})
	default:
		_, err := s.DB.ExecContext(ctx, `UPDATE go_transcript_jobs SET status='failed',error='No transcription engine is available',updated_at=?
			WHERE id=?`, now.Format(time.RFC3339Nano), job.ID)
		return "", err
	}
}

// runTranscriptWorkers runs the configured number of transcription loops.
// Each claims one pending job at a time; the claim is a conditional update,
// so two loops never run the same job.
func (s *Server) runTranscriptWorkers(ctx context.Context) {
	workers := min(max(s.transcriptionConfig().Parallel, 1), 8)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				if err := s.processTranscript(ctx); err != nil && ctx.Err() == nil {
					log.Printf("transcription: %v", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	wg.Wait()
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
