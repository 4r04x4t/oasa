package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/llm"
)

// stoppingLLM is a fake language model whose call stops the worker, as a
// shutdown or a settings restart does in the middle of a job.
type stoppingLLM struct {
	*fakeLLM
	stop func()
}

func (p *stoppingLLM) Complete(ctx context.Context, _, _ string, _ llm.Options) (string, llm.Usage, error) {
	p.stop()
	return "", llm.Usage{}, ctx.Err()
}

// A job cut short because the worker stops goes back to the queue: it is
// not failed, and the chat gets no failure notice.
func TestLLMJobStoppedMidRunGoesBackToQueue(t *testing.T) {
	s, fake, _ := llmServer(t)
	var sent []string
	s.LLM.Notify = func(_ context.Context, _ int64, text string) error {
		sent = append(sent, text)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.LLM.Providers[llm.Local] = &stoppingLLM{fakeLLM: fake, stop: cancel}
	id, _, err := queueLLMJob(ctx, s.DB, s.clock(), llmRequest{Kind: "summary", Ref: "job:" + llmTestJob, Lang: "en", Origin: "manual", ChatID: 42})
	if err != nil {
		t.Fatal(err)
	}
	worked, err := s.processLLM(ctx)
	if !worked || err != nil {
		t.Fatalf("process: %v %v", worked, err)
	}
	var status, message string
	if err := s.DB.QueryRow(`SELECT status,error FROM go_llm_jobs WHERE id=?`, id).Scan(&status, &message); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || message != "" || len(sent) != 0 {
		t.Fatalf("status %q error %q notices %q", status, message, sent)
	}
}

// The Telegram notice of a finished job is sent after the job has given
// back the "llm" pool slot, with a context that a stop can end.
func TestLLMNoticeIsSentAfterThePoolSlotIsFree(t *testing.T) {
	s, _, _ := llmServer(t)
	s.Limits = limits.New(limits.Defaults())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var busy int64 = -1
	cancellable := false
	s.LLM.Notify = func(noticeCtx context.Context, _ int64, _ string) error {
		busy = s.Limits.Pool(limits.PoolLLM).Stats().Busy
		cancellable = noticeCtx.Done() != nil
		cancel()
		return nil
	}
	if _, _, err := queueLLMJob(ctx, s.DB, s.clock(), llmRequest{Kind: "summary", Ref: "job:" + llmTestJob, Lang: "en", Origin: "manual", ChatID: 42}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.RunLLM(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RunLLM did not stop")
	}
	if busy != 0 || !cancellable {
		t.Fatalf("busy slots during the notice: %d, cancellable: %v", busy, cancellable)
	}
}

// A short-text translation takes the "llm" pool slot, so it never runs
// beside a queued job; a stored translation needs no slot.
func TestLLMShortTranslationTakesThePool(t *testing.T) {
	s, fake, _ := llmServer(t)
	s.Limits = limits.New(limits.Defaults())
	old := llmTextWait
	llmTextWait = 50 * time.Millisecond
	defer func() { llmTextWait = old }()
	pool := s.Limits.Pool(limits.PoolLLM)
	release, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	body := `{"text":"Jó reggelt","lang":"en"}`
	if w := call(s, http.MethodPost, "/api/llm/translate", "admin", body); w.Code != http.StatusServiceUnavailable || fake.count() != 0 {
		t.Fatalf("while a job runs: %d %s, calls %d", w.Code, w.Body, fake.count())
	}
	release()
	if w := call(s, http.MethodPost, "/api/llm/translate", "admin", body); w.Code != http.StatusOK || fake.count() != 1 {
		t.Fatalf("free pool: %d %s, calls %d", w.Code, w.Body, fake.count())
	}
	if pool.Stats().Busy != 0 {
		t.Fatalf("slot kept: %+v", pool.Stats())
	}
	release, err = pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if w := call(s, http.MethodPost, "/api/llm/translate", "admin", body); w.Code != http.StatusOK || fake.count() != 1 {
		t.Fatalf("cached while busy: %d %s, calls %d", w.Code, w.Body, fake.count())
	}
}

// Answers to Telegram /ask questions contain the question, so with
// OASA_LLM_USERS=true other signed-in users neither list nor download
// them; admins still do.
func TestLLMAnswersAreAdminOnly(t *testing.T) {
	s, _, _ := llmServer(t)
	s.LLM.Users = true
	job, _, err := queueLLMJob(context.Background(), s.DB, s.clock(), llmRequest{Kind: "answer", Ref: "day:1:2026-01-01", Lang: "en",
		Origin: "manual", Question: "When was the news?", ChatID: 42})
	if err != nil {
		t.Fatal(err)
	}
	runLLMJobs(t, s)
	list := func(user string) []llmResultJSON {
		t.Helper()
		w := call(s, http.MethodGet, "/api/llm/results?station_id=1&date=2026-01-01&kind=answer", user, "")
		var out struct{ Results []llmResultJSON }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: %d %s", user, w.Code, w.Body)
		}
		return out.Results
	}
	if got := list("viewer"); len(got) != 0 {
		t.Fatalf("viewer sees answers: %+v", got)
	}
	answers := list("admin")
	if len(answers) != 1 {
		t.Fatalf("admin answers: %+v", answers)
	}
	download := fmt.Sprintf("/api/llm/results/%d/download?format=txt", answers[0].ID)
	if w := call(s, http.MethodGet, download, "viewer", ""); w.Code != http.StatusNotFound {
		t.Fatalf("viewer download: %d", w.Code)
	}
	if w := call(s, http.MethodGet, download, "admin", ""); w.Code != http.StatusOK {
		t.Fatalf("admin download: %d", w.Code)
	}
	if w := call(s, http.MethodGet, "/api/llm/results?job="+job, "viewer", ""); w.Code != http.StatusNotFound {
		t.Fatalf("viewer job: %d %s", w.Code, w.Body)
	}
	if w := call(s, http.MethodGet, "/api/llm/results?job="+job, "admin", ""); w.Code != http.StatusOK {
		t.Fatalf("admin job: %d", w.Code)
	}
}
