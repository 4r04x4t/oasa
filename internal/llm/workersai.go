package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/aibudget"
)

const (
	// DefaultWorkersAIModel is a chat model available on the Workers Free
	// plan (checked on 2026-12-10).
	DefaultWorkersAIModel = "@cf/google/gemma-4-26b-a4b-it"
	// M2M100Model is Workers AI's dedicated translation model. At 31,050
	// Neurons per million input and output tokens it is not cheaper than
	// the default chat model (9,091 in, 27,273 out), so it is optional
	// (OASA_LLM_TRANSLATE_MODEL_WORKERS_AI).
	M2M100Model      = "@cf/meta/m2m100-1.2b"
	workersAIBaseURL = "https://api.cloudflare.com/client/v4"
)

// NeuronRate is a model's published price in Neurons per million tokens.
type NeuronRate struct{ In, Out float64 }

// NeuronRates are the Workers AI prices from the pricing page, checked on
// 2026-12-10 (page updated 2026-12-09).
var NeuronRates = map[string]NeuronRate{
	"@cf/google/gemma-4-26b-a4b-it":           {In: 9091, Out: 27273},
	"@cf/zai-org/glm-4.7-flash":               {In: 5500, Out: 36400},
	"@cf/meta/llama-3.2-3b-instruct":          {In: 4625, Out: 30475},
	"@cf/meta/llama-3.1-8b-instruct-fp8-fast": {In: 4119, Out: 34868},
	M2M100Model: {In: 31050, Out: 31050},
}

// unknownRate is used for models missing from NeuronRates: higher than any
// listed text model, so the budget errs on the safe side.
var unknownRate = NeuronRate{In: 50000, Out: 100000}

// RateFor returns the Neuron price of a Workers AI model.
func RateFor(model string) (NeuronRate, bool) {
	rate, ok := NeuronRates[model]
	if !ok {
		return unknownRate, false
	}
	return rate, true
}

// Neurons is the cost of the given token counts.
func (r NeuronRate) Neurons(in, out int) float64 {
	return math.Ceil((float64(in)*r.In+float64(out)*r.Out)/1e6*100) / 100
}

var (
	accountPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	tokenPattern   = regexp.MustCompile(`^[A-Za-z0-9_\-]{20,200}$`)
)

// WorkersAIProvider calls Cloudflare Workers AI through the REST API. Text
// is sent to Cloudflare. Every call reserves its estimated Neurons in the
// shared daily budget first.
type WorkersAIProvider struct {
	Account, Token string
	ChatModel      string
	// TranslateModel is a dedicated translation model (m2m100), or "" to
	// translate with the chat model.
	TranslateModel string
	Budget         *aibudget.Budget
	// BaseURL is the API root; tests point it at a fake server.
	BaseURL string
	Client  *http.Client
	// Context is the chat model's input size in tokens; 0 means 32,000.
	Context int
}

// NewWorkersAI validates the settings and refuses redirects, so text and the
// token only go to the API.
func NewWorkersAI(account, token, chatModel, translateModel string, budget *aibudget.Budget) (*WorkersAIProvider, error) {
	account = strings.ToLower(strings.TrimSpace(account))
	if !accountPattern.MatchString(account) {
		return nil, errors.New("the Workers AI account ID must be 32 hexadecimal characters")
	}
	if !tokenPattern.MatchString(token) {
		return nil, errors.New("invalid Workers AI API token")
	}
	if chatModel == "" {
		chatModel = DefaultWorkersAIModel
	}
	if !ValidModel(chatModel) || !strings.HasPrefix(chatModel, "@") || translateModel != "" && (!ValidModel(translateModel) || !strings.HasPrefix(translateModel, "@")) {
		return nil, errors.New("invalid Workers AI model name")
	}
	return &WorkersAIProvider{Account: account, Token: token, ChatModel: chatModel, TranslateModel: translateModel, Budget: budget,
		BaseURL: workersAIBaseURL, Client: &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("Workers AI redirects are not accepted")
		}}}, nil
}

func (w *WorkersAIProvider) Name() string   { return WorkersAI }
func (w *WorkersAIProvider) Model() string  { return w.ChatModel }
func (w *WorkersAIProvider) External() bool { return true }
func (w *WorkersAIProvider) Paid() bool     { return false }
func (w *WorkersAIProvider) ContextTokens() int {
	if w.Context > 0 {
		return w.Context
	}
	return 32000
}

// DedicatedTranslation reports whether translations use m2m100, which takes
// one text per call.
func (w *WorkersAIProvider) DedicatedTranslation() bool { return w.TranslateModel != "" }

// Estimate is the Neurons a chat call is booked for before it is sent.
func (w *WorkersAIProvider) Estimate(system, prompt string, opts Options) float64 {
	rate, _ := RateFor(w.ChatModel)
	return rate.Neurons(EstimateTokens(system)+EstimateTokens(prompt)+16, opts.maxTokens())
}

// reserve books n Neurons, or returns a hold until the next reset.
func (w *WorkersAIProvider) reserve(ctx context.Context, n float64) (aibudget.Reservation, error) {
	if w.Budget == nil {
		return aibudget.Reservation{}, nil
	}
	reserved, ok, reset, err := w.Budget.Reserve(ctx, n)
	if err != nil {
		return aibudget.Reservation{}, err
	}
	if !ok {
		return aibudget.Reservation{}, &BudgetHoldError{Until: reset}
	}
	return reserved, nil
}

// settle corrects the reservation after a call: a refused request is
// refunded, a used-up allocation exhausts today's budget.
func (w *WorkersAIProvider) settle(ctx context.Context, reserved aibudget.Reservation, used float64, err error) {
	if w.Budget == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	var busy *RetryLaterError
	switch {
	case err == nil:
		_ = w.Budget.Settle(ctx, reserved, used)
	case errors.Is(err, ErrDailyAllocation):
		_ = w.Budget.Refund(ctx, reserved)
		_ = w.Budget.Exhaust(ctx)
	case errors.As(err, &busy), errors.Is(err, ErrModelNotFree), errors.Is(err, ErrTokenPermission):
		_ = w.Budget.Refund(ctx, reserved)
	}
	// A refused token or model was never processed. Other failures keep
	// the reservation: the request may have been processed and billed
	// against the free allocation.
}

type workersAIEnvelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result json.RawMessage `json:"result"`
}

type workersAIChatResult struct {
	Response *string `json:"response"`
	Choices  []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Text string `json:"text"`
	} `json:"choices"`
	TranslatedText *string `json:"translated_text"`
	Usage          struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func (w *WorkersAIProvider) run(ctx context.Context, model string, body any) (workersAIChatResult, error) {
	var result workersAIChatResult
	data, err := json.Marshal(body)
	if err != nil {
		return result, err
	}
	base := w.BaseURL
	if base == "" {
		base = workersAIBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/accounts/"+w.Account+"/ai/run/"+model, bytes.NewReader(data))
	if err != nil {
		return result, errors.New("invalid Workers AI request")
	}
	req.Header.Set("Authorization", "Bearer "+w.Token)
	req.Header.Set("Content-Type", "application/json")
	client := w.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errors.New("the Workers AI request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20+1))
	if err != nil || len(raw) > 4<<20 {
		return result, errors.New("invalid Workers AI response")
	}
	var envelope workersAIEnvelope
	jsonErr := json.Unmarshal(raw, &envelope)
	for _, e := range envelope.Errors {
		// 3036 is the published code of a used-up free allocation.
		if e.Code == 4006 || e.Code == 3036 {
			return result, ErrDailyAllocation
		}
		if e.Code == 5035 || e.Code == 3041 {
			return result, ErrModelNotFree
		}
	}
	busy := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable
	for _, e := range envelope.Errors {
		busy = busy || e.Code == 3040 || e.Code == 429
	}
	if busy {
		return result, &RetryLaterError{After: retryAfter(resp.Header.Get("Retry-After")), Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden && workersAIAuthError(envelope) {
		return result, ErrTokenPermission
	}
	if resp.StatusCode == http.StatusForbidden {
		// Larger models refuse free accounts with 403; never suggest a
		// paid plan, suggest a free model.
		return result, ErrModelNotFree
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return result, fmt.Errorf("Workers AI rejected the request (HTTP %d)", resp.StatusCode)
	}
	if jsonErr != nil || !envelope.Success || json.Unmarshal(envelope.Result, &result) != nil {
		return result, errors.New("Workers AI returned an invalid response")
	}
	return result, nil
}

func (w *WorkersAIProvider) Complete(ctx context.Context, system, prompt string, opts Options) (string, Usage, error) {
	estimate := w.Estimate(system, prompt, opts)
	reserved, err := w.reserve(ctx, estimate)
	if err != nil {
		return "", Usage{}, err
	}
	result, err := w.run(ctx, w.ChatModel, map[string]any{"messages": []map[string]string{
		{"role": "system", "content": system}, {"role": "user", "content": prompt}}, "max_tokens": opts.maxTokens()})
	text := ""
	if err == nil {
		switch {
		case result.Response != nil:
			text = *result.Response
		case len(result.Choices) > 0:
			text = result.Choices[0].Message.Content
			if text == "" {
				text = result.Choices[0].Text
			}
		default:
			err = errors.New("Workers AI returned an invalid response")
		}
	}
	usage := Usage{Calls: 1, TokensIn: result.Usage.PromptTokens, TokensOut: result.Usage.CompletionTokens}
	if usage.TokensIn == 0 && usage.TokensOut == 0 {
		usage.TokensIn, usage.TokensOut = EstimateTokens(system)+EstimateTokens(prompt), EstimateTokens(text)
	}
	rate, _ := RateFor(w.ChatModel)
	usage.Neurons = rate.Neurons(usage.TokensIn, usage.TokensOut)
	w.settle(ctx, reserved, usage.Neurons, err)
	if err != nil {
		return "", Usage{}, err
	}
	return cleanAnswer(text), usage, nil
}

func (w *WorkersAIProvider) Translate(ctx context.Context, text, from, to string) (string, Usage, error) {
	if !ValidLanguage(to) || from != "auto" && !ValidLanguage(from) {
		return "", Usage{}, errors.New("unsupported language")
	}
	if w.TranslateModel == "" || from == "auto" {
		return chatTranslate(ctx, w, text, from, to)
	}
	rate, _ := RateFor(w.TranslateModel)
	estimate := rate.Neurons(EstimateTokens(text)+8, 2*EstimateTokens(text)+16)
	reserved, err := w.reserve(ctx, estimate)
	if err != nil {
		return "", Usage{}, err
	}
	result, err := w.run(ctx, w.TranslateModel, map[string]string{"text": text, "source_lang": from, "target_lang": to})
	if err == nil && result.TranslatedText == nil {
		err = errors.New("Workers AI returned an invalid response")
	}
	usage := Usage{Calls: 1}
	if err == nil {
		usage.TokensIn, usage.TokensOut = EstimateTokens(text), EstimateTokens(*result.TranslatedText)
		usage.Neurons = rate.Neurons(usage.TokensIn, usage.TokensOut)
	}
	w.settle(ctx, reserved, usage.Neurons, err)
	if err != nil {
		return "", Usage{}, err
	}
	return cleanAnswer(*result.TranslatedText), usage, nil
}

// workersAIAuthCodes are Cloudflare's API error codes for a refused token:
// 10000 authentication error, 10001 unable to authenticate, 9109
// unauthorized to access the resource, 6003 and 6111 an invalid
// Authorization header. A 403 with one of them is about the token, not
// about the model being paid.
var workersAIAuthCodes = map[int]bool{10000: true, 10001: true, 9109: true, 6003: true, 6111: true}

// workersAIAuthError reports whether the error envelope describes a token
// or permission problem rather than a paid model (code 5035).
func workersAIAuthError(envelope workersAIEnvelope) bool {
	for _, e := range envelope.Errors {
		if e.Code == 5035 {
			return false
		}
	}
	for _, e := range envelope.Errors {
		message := strings.ToLower(e.Message)
		if workersAIAuthCodes[e.Code] || strings.Contains(message, "authentication") || strings.Contains(message, "unauthorized") ||
			strings.Contains(message, "permission") || strings.Contains(message, "token") {
			return true
		}
	}
	return false
}
