package transcribe

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	// WorkersAIModel is the Cloudflare Workers AI speech recognition model.
	WorkersAIModel = "@cf/openai/whisper-large-v3-turbo"
	// WorkersAINeuronsPerMinute is the model's published price, checked on
	// 2026-12-10: 46.63 Neurons per audio minute. The Workers Free plan
	// includes 10,000 Neurons per UTC day.
	WorkersAINeuronsPerMinute = 46.63
	workersAIBaseURL          = "https://api.cloudflare.com/client/v4"
	// workersAIMaxAudio keeps one request well below the API's request
	// size limit after base64 encoding (about 4/3 of the audio size).
	workersAIMaxAudio = 9 << 20
)

// RetryLaterError reports that the provider is busy or rate limited (HTTP
// 429 or a capacity error). The request was not processed, so nothing was
// billed and it can be repeated later.
type RetryLaterError struct {
	After  time.Duration
	Reason string
}

func (e *RetryLaterError) Error() string {
	return "the provider is busy, retry later: " + e.Reason
}

// ErrDailyAllocation reports that the provider refused the request because
// the account's free daily allocation is used up. On the Workers Free plan
// such usage fails and is never billed; it resets at 00:00 UTC.
var ErrDailyAllocation = errors.New("the provider's free daily allocation is used up")

// UnprocessedError reports a request that the provider certainly did not
// process: it refused the token or the model, or no connection was made.
// Nothing was billed. After is how long automatic work leaves the provider
// alone; a refusal goes away only when a person looks at it.
type UnprocessedError struct {
	Message string
	After   time.Duration
}

const (
	unreachableWait = 10 * time.Minute
	refusalWait     = time.Hour
)

func (e *UnprocessedError) Error() string { return e.Message }

// notConnected reports whether a request failed before a connection was made,
// so nothing was sent.
func notConnected(err error) bool {
	var dial *net.OpError
	return errors.As(err, &dial) && dial.Op == "dial"
}

// NeuronsFor is the estimated Workers AI Neuron cost of transcribing audio
// of the given length.
func NeuronsFor(audio time.Duration) float64 {
	if audio <= 0 {
		return 0
	}
	return math.Ceil(audio.Minutes()*WorkersAINeuronsPerMinute*100) / 100
}

var (
	accountPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	tokenPattern   = regexp.MustCompile(`^[A-Za-z0-9_\-]{20,200}$`)
)

// WorkersAI calls Cloudflare Workers AI's Whisper model through the REST
// API. Audio leaves this machine and is sent to Cloudflare; it is used only
// when the administrator configures an account and token.
type WorkersAI struct {
	Account string
	Token   string
	// BaseURL is the API root; tests point it at a fake server.
	BaseURL string
	Client  *http.Client
}

func (WorkersAI) Name() string        { return "workers-ai" }
func (WorkersAI) External() bool      { return true }
func (WorkersAI) AudioFormat() string { return "mp3" }

// ModelName reports the model, so jobs record what produced them.
func (WorkersAI) ModelName() string { return WorkersAIModel }

// NewWorkersAI validates the account ID (32 hexadecimal characters) and the
// API token, and refuses redirects so audio and the token only go to the API.
func NewWorkersAI(account, token string) (*WorkersAI, error) {
	account = strings.ToLower(strings.TrimSpace(account))
	if !accountPattern.MatchString(account) {
		return nil, errors.New("the Workers AI account ID must be 32 hexadecimal characters")
	}
	if !tokenPattern.MatchString(token) {
		return nil, errors.New("invalid Workers AI API token")
	}
	return &WorkersAI{Account: account, Token: token, BaseURL: workersAIBaseURL, Client: &http.Client{
		Timeout: 10 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("Workers AI redirects are not accepted")
		},
	}}, nil
}

func (w WorkersAI) Transcribe(ctx context.Context, audioPath, language string) ([]Line, error) {
	if !ValidLanguage(language) {
		return nil, errors.New("invalid language")
	}
	audio, err := readLimited(audioPath, workersAIMaxAudio)
	if err != nil {
		return nil, fmt.Errorf("audio chunk for Workers AI: %w", err)
	}
	request := map[string]any{"audio": base64.StdEncoding.EncodeToString(audio), "task": "transcribe"}
	if language != "auto" {
		request["language"] = language
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	base := w.BaseURL
	if base == "" {
		base = workersAIBaseURL
	}
	endpoint := strings.TrimRight(base, "/") + "/accounts/" + w.Account + "/ai/run/" + WorkersAIModel
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid Workers AI request")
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
			return nil, ctx.Err()
		}
		if notConnected(err) {
			return nil, &UnprocessedError{Message: "Workers AI cannot be reached; no audio was sent", After: unreachableWait}
		}
		// The error text can contain the URL; never the token, but keep
		// the message generic anyway.
		return nil, errors.New("Workers AI request failed; the audio may have been received")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if err != nil || len(data) > 8<<20 {
		return nil, errors.New("invalid Workers AI response")
	}
	return parseWorkersAI(resp.StatusCode, resp.Header.Get("Retry-After"), data)
}

type workersAIResponse struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result *struct {
		Text     string `json:"text"`
		Segments []struct {
			Start      float64  `json:"start"`
			End        float64  `json:"end"`
			Text       string   `json:"text"`
			AvgLogprob *float64 `json:"avg_logprob"`
		} `json:"segments"`
		TranscriptionInfo struct {
			Duration float64 `json:"duration"`
		} `json:"transcription_info"`
	} `json:"result"`
}

// Workers AI error codes that mean "busy, try again": capacity temporarily
// exceeded and rate limited.
var workersAIBusyCodes = map[int]bool{3040: true, 429: true}

// workersAIAllocationCodes are the "daily free allocation used up" errors: 3036
// is the published code.
var workersAIAllocationCodes = map[int]bool{3036: true, 4006: true}

// workersAIModelCode means that the account may not use the model; it does not
// go away by waiting.
const workersAIModelCode = 3041

func parseWorkersAI(status int, retryAfter string, data []byte) ([]Line, error) {
	var response workersAIResponse
	jsonErr := json.Unmarshal(data, &response)
	for _, e := range response.Errors {
		if workersAIAllocationCodes[e.Code] {
			return nil, ErrDailyAllocation
		}
	}
	busy := status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
	for _, e := range response.Errors {
		busy = busy || workersAIBusyCodes[e.Code]
	}
	if busy {
		after := 10 * time.Minute
		if seconds, err := time.ParseDuration(strings.TrimSpace(retryAfter) + "s"); err == nil && seconds > 0 && seconds <= 6*time.Hour {
			after = seconds
		}
		return nil, &RetryLaterError{After: after, Reason: fmt.Sprintf("HTTP %d", status)}
	}
	if status < 200 || status > 299 {
		code := 0
		if len(response.Errors) > 0 {
			code = response.Errors[0].Code
		}
		if code == workersAIModelCode {
			return nil, &UnprocessedError{Message: "This Workers AI account may not use the speech recognition model", After: refusalWait}
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return nil, &UnprocessedError{Message: fmt.Sprintf("Workers AI refused the token (HTTP %d, code %d); check that it has the Workers AI permission", status, code),
				After: refusalWait}
		}
		return nil, fmt.Errorf("Workers AI rejected the request (HTTP %d, code %d)", status, code)
	}
	if jsonErr != nil || !response.Success || response.Result == nil {
		return nil, errors.New("Workers AI returned an invalid response")
	}
	seconds := func(value float64) (time.Duration, error) {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 24*3600 {
			return 0, errors.New("Workers AI returned invalid timestamps")
		}
		return time.Duration(value * float64(time.Second)), nil
	}
	var lines []Line
	if len(response.Result.Segments) == 0 && strings.TrimSpace(response.Result.Text) != "" {
		end, err := seconds(response.Result.TranscriptionInfo.Duration)
		if err != nil {
			return nil, err
		}
		lines = append(lines, Line{End: end, Text: response.Result.Text})
	}
	for _, segment := range response.Result.Segments {
		start, err1 := seconds(segment.Start)
		end, err2 := seconds(segment.End)
		if err := errors.Join(err1, err2); err != nil {
			return nil, err
		}
		lines = append(lines, Line{Start: start, End: end, Text: segment.Text, Confidence: logprobConfidence(segment.AvgLogprob)})
	}
	return cleanLines(lines, 0)
}
