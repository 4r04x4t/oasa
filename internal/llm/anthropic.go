package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
)

const (
	// DefaultAnthropicModel is the cheapest current Claude model.
	DefaultAnthropicModel = "claude-haiku-5-5"
	anthropicBaseURL      = "https://api.anthropic.com"
	anthropicVersion      = "2023-06-01"
)

// AnthropicModels are the models offered in the settings.
var AnthropicModels = []string{"claude-haiku-5-5", "claude-sonnet-5-5"}

// AnthropicProvider calls the Claude Messages API over HTTPS. It costs money:
// it is used only when the administrator lists it in OASA_LLM_PROVIDERS, and
// never for automatic work.
type AnthropicProvider struct {
	Key       string
	ChatModel string
	// BaseURL is the API root; tests point it at a fake server.
	BaseURL string
	Client  *http.Client
}

// NewAnthropic validates the key and model.
func NewAnthropic(key, model string) (*AnthropicProvider, error) {
	if len(key) < 20 || len(key) > 300 || strings.IndexFunc(key, func(r rune) bool { return r > unicode.MaxASCII || !unicode.IsPrint(r) || r == ' ' }) >= 0 {
		return nil, errors.New("invalid Anthropic API key")
	}
	if model == "" {
		model = DefaultAnthropicModel
	}
	known := false
	for _, m := range AnthropicModels {
		known = known || m == model
	}
	if !known {
		return nil, fmt.Errorf("OASA_LLM_MODEL_ANTHROPIC must be one of %s", strings.Join(AnthropicModels, ", "))
	}
	return &AnthropicProvider{Key: key, ChatModel: model, BaseURL: anthropicBaseURL, Client: &http.Client{Timeout: 10 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirects are not accepted") }}}, nil
}

func (a *AnthropicProvider) Name() string       { return Anthropic }
func (a *AnthropicProvider) Model() string      { return a.ChatModel }
func (a *AnthropicProvider) External() bool     { return true }
func (a *AnthropicProvider) Paid() bool         { return true }
func (a *AnthropicProvider) ContextTokens() int { return 100000 }

func (a *AnthropicProvider) Complete(ctx context.Context, system, prompt string, opts Options) (string, Usage, error) {
	// Thinking is on by default on current models and counts against
	// max_tokens, so leave room for it; low effort keeps the cost down.
	body, err := json.Marshal(map[string]any{"model": a.ChatModel, "max_tokens": max(2*opts.maxTokens(), 4096), "system": system,
		"messages": []map[string]string{{"role": "user", "content": prompt}}, "output_config": map[string]string{"effort": "low"}})
	if err != nil {
		return "", Usage{}, err
	}
	base := a.BaseURL
	if base == "" {
		base = anthropicBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return "", Usage{}, errors.New("invalid Claude API request")
	}
	req.Header.Set("x-api-key", a.Key)
	req.Header.Set("anthropic-version", anthropicVersion)
	req.Header.Set("content-type", "application/json")
	client := a.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", Usage{}, ctx.Err()
		}
		return "", Usage{}, errors.New("the Claude API request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20+1))
	if err != nil || len(raw) > 4<<20 {
		return "", Usage{}, errors.New("invalid Claude API response")
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == 529 || resp.StatusCode >= 500:
		return "", Usage{}, &RetryLaterError{After: retryAfter(resp.Header.Get("retry-after")), Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "", Usage{}, errors.New("the Claude API refused the key")
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return "", Usage{}, fmt.Errorf("the Claude API rejected the request (HTTP %d)", resp.StatusCode)
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return "", Usage{}, errors.New("invalid Claude API response")
	}
	usage := Usage{Calls: 1, TokensIn: result.Usage.InputTokens, TokensOut: result.Usage.OutputTokens}
	if result.StopReason == "refusal" {
		return "", usage, errors.New("the model declined to process this material")
	}
	var text strings.Builder
	for _, block := range result.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	return cleanAnswer(text.String()), usage, nil
}

func (a *AnthropicProvider) Translate(ctx context.Context, text, from, to string) (string, Usage, error) {
	return chatTranslate(ctx, a, text, from, to)
}

// ValidAnthropicModel reports whether model is offered ("" means the
// default).
func ValidAnthropicModel(model string) bool {
	if model == "" {
		return true
	}
	for _, m := range AnthropicModels {
		if m == model {
			return true
		}
	}
	return false
}
