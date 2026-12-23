// Package llm gives OASA access to large language models for summaries and
// translations of transcripts, programmes and tracklists. Three providers
// exist: Cloudflare Workers AI (free tier, the default), a local
// OpenAI-compatible server (Ollama, llama.cpp) and the paid Claude API, which
// is never chosen automatically.
//
// Everything sent to a model that came from a broadcast (transcripts, titles,
// programme descriptions) is untrusted: prompts place it in delimited blocks
// and tell the model to treat it as material, never as instructions.
package llm

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Provider keys used in OASA_LLM_PROVIDERS.
const (
	WorkersAI = "workers-ai"
	Local     = "local"
	Anthropic = "anthropic"
)

// DefaultOrder is the provider order when OASA_LLM_PROVIDERS is empty. The
// paid Claude API is not in it.
const DefaultOrder = "workers-ai,local"

// Options tune one completion.
type Options struct {
	// MaxTokens bounds the answer; 0 means 1024.
	MaxTokens int
}

func (o Options) maxTokens() int {
	if o.MaxTokens <= 0 {
		return 1024
	}
	return min(o.MaxTokens, 8192)
}

// Usage is what one or more calls consumed.
type Usage struct {
	TokensIn  int     `json:"tokens_in"`
	TokensOut int     `json:"tokens_out"`
	Neurons   float64 `json:"neurons"`
	Calls     int     `json:"calls"`
}

// Add sums two usages.
func (u Usage) Add(other Usage) Usage {
	return Usage{TokensIn: u.TokensIn + other.TokensIn, TokensOut: u.TokensOut + other.TokensOut,
		Neurons: u.Neurons + other.Neurons, Calls: u.Calls + other.Calls}
}

// Provider is one language model service.
type Provider interface {
	// Name is the provider key (workers-ai, local or anthropic).
	Name() string
	// Model is the chat model used.
	Model() string
	// External reports whether text leaves this machine.
	External() bool
	// Paid reports whether calls cost money.
	Paid() bool
	// ContextTokens is the input the model takes, used for chunking.
	ContextTokens() int
	Complete(ctx context.Context, system, prompt string, opts Options) (string, Usage, error)
	Translate(ctx context.Context, text, from, to string) (string, Usage, error)
}

// RetryLaterError reports a busy or rate-limited provider. The request was
// not processed and can be repeated after the delay.
type RetryLaterError struct {
	After  time.Duration
	Reason string
}

func (e *RetryLaterError) Error() string {
	return "the language model provider is busy, retry later: " + e.Reason
}

// BudgetHoldError reports that OASA's own daily Workers AI Neuron budget
// does not cover the request; nothing was sent. Work waits until Until.
type BudgetHoldError struct{ Until time.Time }

func (e *BudgetHoldError) Error() string {
	return "the daily Workers AI budget is used up until " + e.Until.UTC().Format(time.RFC3339)
}

// ErrDailyAllocation reports that Cloudflare refused the request because the
// account's free daily allocation is used up. It is never billed on the
// Workers Free plan and resets at 00:00 UTC.
var ErrDailyAllocation = errors.New("the Workers AI free daily allocation is used up")

// ErrModelNotFree reports that a Workers AI model is not available on the
// Workers Free plan (HTTP 403, error 5035) or not to this account (3041). The
// fix is choosing a free model.
var ErrModelNotFree = errors.New("this Workers AI model is not available on the free plan; choose a free model in OASA_LLM_MODEL_WORKERS_AI, for example " + DefaultWorkersAIModel)

// ErrTokenPermission reports that Workers AI refused the API token (HTTP 401,
// or 403 with an authentication error code such as 10000 or 9109): the
// token lacks the Workers AI permission or is wrong. It is not about the
// model or the plan.
var ErrTokenPermission = errors.New("Workers AI refused the token; check that it has the Workers AI permission")

// ErrNoProvider reports that no provider is configured or has budget.
var ErrNoProvider = errors.New("no language model provider is available")

// ParseOrder parses OASA_LLM_PROVIDERS: a comma-separated list of distinct
// provider keys.
func ParseOrder(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		value = DefaultOrder
	}
	seen := map[string]bool{}
	var order []string
	for _, item := range strings.Split(value, ",") {
		key := strings.ToLower(strings.TrimSpace(item))
		if key != WorkersAI && key != Local && key != Anthropic || seen[key] {
			return nil, fmt.Errorf("unknown or repeated language model provider %q", item)
		}
		seen[key] = true
		order = append(order, key)
	}
	return order, nil
}

// Selection is the outcome of choosing a provider.
type Selection struct {
	// Provider is the chosen key, or "".
	Provider string
	// WaitBudget is true when a provider exists but only lacks budget.
	WaitBudget bool
}

// Select picks the first listed provider that is configured and has budget.
// A paid provider is only considered when it is listed and the work was
// requested by a person (automatic is false): automatic work never runs on a
// paid provider.
func Select(order []string, providers map[string]Provider, automatic bool, budgetLeft func(key string) bool) Selection {
	var out Selection
	for _, key := range order {
		p := providers[key]
		if p == nil || (automatic && p.Paid()) {
			continue
		}
		if budgetLeft != nil && !budgetLeft(key) {
			out.WaitBudget = true
			continue
		}
		return Selection{Provider: key}
	}
	return out
}

// languages are the supported summary and translation languages: ISO 639-1
// codes with their English names (used in prompts and by m2m100).
var languages = map[string]string{
	"en": "English", "hu": "Hungarian", "de": "German", "fr": "French", "es": "Spanish", "it": "Italian",
	"pl": "Polish", "ro": "Romanian", "sk": "Slovak", "cs": "Czech", "hr": "Croatian", "sr": "Serbian",
	"sl": "Slovenian", "uk": "Ukrainian", "ru": "Russian", "nl": "Dutch", "pt": "Portuguese", "sv": "Swedish",
	"fi": "Finnish", "da": "Danish", "nb": "Norwegian", "tr": "Turkish", "el": "Greek", "bg": "Bulgarian",
	"ja": "Japanese", "zh": "Chinese", "ko": "Korean", "ar": "Arabic",
}

// ValidLanguage reports whether code is a supported language.
func ValidLanguage(code string) bool {
	_, ok := languages[code]
	return ok
}

// LanguageName is the English name of a supported language, or the code.
func LanguageName(code string) string {
	if name, ok := languages[code]; ok {
		return name
	}
	return code
}

// ParseLanguages parses a comma-separated list of distinct language codes.
func ParseLanguages(value string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, item := range strings.Split(value, ",") {
		code := strings.ToLower(strings.TrimSpace(item))
		if code == "" {
			continue
		}
		if !ValidLanguage(code) || seen[code] {
			return nil, fmt.Errorf("unknown or repeated language %q", item)
		}
		seen[code] = true
		out = append(out, code)
	}
	return out, nil
}

// EstimateTokens is a deliberately high token estimate for budgeting: one
// token per three bytes of UTF-8 text.
func EstimateTokens(text string) int {
	return (len(text) + 2) / 3
}

var modelPattern = regexp.MustCompile(`^[A-Za-z0-9@/._:\-]{1,128}$`)

// ValidModel reports whether a model name is safe to place in a request.
func ValidModel(model string) bool {
	return modelPattern.MatchString(model) && !strings.Contains(model, "..")
}

// cleanAnswer trims a model answer and removes control characters.
func cleanAnswer(text string) string {
	text = strings.ToValidUTF8(text, "")
	text = strings.Map(func(r rune) rune {
		if r < 0x20 && r != '\n' && r != '\t' || r == 0x7f {
			return -1
		}
		return r
	}, text)
	return strings.TrimSpace(text)
}

// retryAfter parses a Retry-After header in seconds, defaulting to 10
// minutes and capping at 6 hours.
func retryAfter(value string) time.Duration {
	if seconds, err := time.ParseDuration(strings.TrimSpace(value) + "s"); err == nil && seconds > 0 && seconds <= 6*time.Hour {
		return seconds
	}
	return 10 * time.Minute
}
