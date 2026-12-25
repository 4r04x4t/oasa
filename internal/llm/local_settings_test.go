package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Material and translations are cut to the input size of the local model.
func TestLocalContextDecidesTheSizeOfTheParts(t *testing.T) {
	var calls, longest atomic.Int64
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		longest.Store(max(longest.Load(), r.ContentLength))
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"short"}}]}`))
	}))
	defer web.Close()
	material := Material{Blocks: []Block{{Label: "day", Text: strings.Repeat("spoken words of the day\n", 1500)}}}
	var lines []string
	for i := range 30 {
		lines = append(lines, fmt.Sprintf("%d %s", i, strings.Repeat("x", 150)))
	}
	for _, c := range []struct {
		context, summaries, translations int
		bytes                            int64
	}{{0, 3 + 1, 1 + 30, 20000}, {8000, 3 + 1, 1 + 30, 20000}, {4096, 7 + 1, 2 + 30, 12000}, {100000, 1, 1 + 30, 40000}} {
		p, err := NewLocal(web.URL, "test")
		if err != nil {
			t.Fatal(err)
		}
		p.Context = c.context
		calls.Store(0)
		longest.Store(0)
		if _, _, err := Summarize(context.Background(), p, material, "en"); err != nil {
			t.Fatal(err)
		}
		if got := int(calls.Load()); got != c.summaries || longest.Load() > c.bytes {
			t.Errorf("context %d: %d calls, the longest with %d bytes", c.context, got, longest.Load())
		}
		calls.Store(0)
		if _, _, err := TranslateMany(context.Background(), p, lines, "hu", "en"); err != nil {
			t.Fatal(err)
		}
		if got := int(calls.Load()); got != c.translations {
			t.Errorf("context %d: %d calls for a translation", c.context, got)
		}
	}
}

func TestLocalTimeout(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"late"}}]}`))
	}))
	defer web.Close()
	p, err := NewLocal(web.URL, "test")
	if err != nil {
		t.Fatal(err)
	}
	if text, _, err := p.Complete(context.Background(), "s", "p", Options{}); err != nil || text != "late" {
		t.Fatalf("with the default: %q %v", text, err)
	}
	p.SetTimeout(50 * time.Millisecond)
	var later *RetryLaterError
	if _, _, err := p.Complete(context.Background(), "s", "p", Options{}); !errors.As(err, &later) {
		t.Fatalf("a late answer: %v", err)
	}
	// The connection rule stays.
	p.Endpoint = "http://192.0.2.1/v1/chat/completions"
	if _, _, err := p.Complete(context.Background(), "s", "p", Options{}); err == nil {
		t.Fatal("a public address was called")
	}
}
