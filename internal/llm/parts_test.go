package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type mapParts struct {
	mu    sync.Mutex
	parts map[string]string
}

func (m *mapParts) GetPart(_ context.Context, key string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	text, ok := m.parts[key]
	return text, ok
}

func (m *mapParts) PutPart(_ context.Context, key, text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.parts[key] = text
}

// holding answers a number of calls, then reports a used-up budget.
type holding struct {
	*scripted
	left  int
	calls int
}

func (h *holding) Complete(ctx context.Context, system, prompt string, opts Options) (string, Usage, error) {
	if h.left == 0 {
		return "", Usage{}, &BudgetHoldError{Until: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}
	}
	h.left--
	h.calls++
	return h.scripted.Complete(ctx, system, prompt, opts)
}

// A map-reduce summary held partway resumes after the chunks it finished.
func TestSummarizeResumesAfterAHold(t *testing.T) {
	var transcript strings.Builder
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&transcript, "[%02d:%02d:00 UTC] line number %d of the long talk show\n", i/60%24, i%60, i)
	}
	m := Material{Context: "Station: T.", Blocks: []Block{{Label: "transcript", Text: transcript.String()}}}
	answer := func(system, prompt string) string { return "SUMMARY: Part summary.\nPOINTS:\n- a point\nTOPICS: x" }
	reference := &holding{scripted: &scripted{name: WorkersAI, context: 3000, answer: answer}, left: -1}
	if _, _, err := SummarizeResumable(context.Background(), reference, m, "en", nil); err != nil {
		t.Fatal(err)
	}
	if reference.calls < 4 {
		t.Fatalf("not a map-reduce run: %d calls", reference.calls)
	}
	cache := &mapParts{parts: map[string]string{}}
	first := &holding{scripted: &scripted{name: WorkersAI, context: 3000, answer: answer}, left: 2}
	var hold *BudgetHoldError
	if _, _, err := SummarizeResumable(context.Background(), first, m, "en", cache); !errors.As(err, &hold) || len(cache.parts) != 2 {
		t.Fatalf("held run: %v, %d parts kept", err, len(cache.parts))
	}
	again := &holding{scripted: &scripted{name: WorkersAI, context: 3000, answer: answer}, left: -1}
	summary, _, err := SummarizeResumable(context.Background(), again, m, "en", cache)
	if err != nil || summary.Text != "Part summary." || again.calls != reference.calls-2 {
		t.Fatalf("resumed run: %v, %d calls, want %d", err, again.calls, reference.calls-2)
	}
	// Another model does not reuse the parts.
	other := &holding{scripted: &scripted{name: Local, context: 3000, answer: answer}, left: -1}
	if _, _, err := SummarizeResumable(context.Background(), other, m, "en", cache); err != nil || other.calls != reference.calls {
		t.Fatalf("other provider: %v %d", err, other.calls)
	}
}
