// Package transcribe converts archived speech to timed text with a local
// whisper.cpp executable or, only when explicitly configured, an external
// OpenAI-compatible transcription API.
package transcribe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Line is recognised text relative to the start of the transcribed audio.
type Line struct {
	Start, End time.Duration
	Text       string
	// Confidence is the engine's probability estimate from 0 to 1, or 0
	// when the engine reports none.
	Confidence float64
}

// Engine transcribes one audio file. AudioFormat is the format the engine
// expects from archive.RenderSpeech ("wav" or "mp3").
type Engine interface {
	Name() string
	// External reports whether audio leaves this machine.
	External() bool
	AudioFormat() string
	Transcribe(ctx context.Context, audioPath, language string) ([]Line, error)
}

var languagePattern = regexp.MustCompile(`^(auto|[a-z]{2,3})$`)

// ValidLanguage accepts "auto" or an ISO 639 language code.
func ValidLanguage(language string) bool {
	return languagePattern.MatchString(language)
}

const maxLines = 20000
const maxLineBytes = 4096

func cleanLines(lines []Line, limit time.Duration) ([]Line, error) {
	if len(lines) > maxLines {
		return nil, errors.New("transcription returned too many lines")
	}
	result := make([]Line, 0, len(lines))
	for _, line := range lines {
		text := strings.Join(strings.Fields(strings.ToValidUTF8(line.Text, "")), " ")
		if text == "" {
			continue
		}
		if len(text) > maxLineBytes {
			cut := maxLineBytes
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			text = text[:cut]
		}
		if line.Start < 0 || line.End < line.Start {
			return nil, errors.New("transcription returned invalid timestamps")
		}
		// Engines may round past the end of the audio; clamp rather than
		// attribute text to time outside the chunk.
		if limit > 0 {
			line.Start, line.End = min(line.Start, limit), min(line.End, limit)
		}
		confidence := line.Confidence
		if math.IsNaN(confidence) || confidence < 0 || confidence > 1 {
			confidence = 0
		}
		result = append(result, Line{Start: line.Start, End: line.End, Text: text, Confidence: confidence})
	}
	return result, nil
}

// WhisperCPP runs a local whisper.cpp command-line executable (whisper-cli).
// Audio never leaves the machine.
type WhisperCPP struct {
	Binary  string
	Model   string
	Threads int
	Timeout time.Duration
}

func (WhisperCPP) Name() string        { return "local" }
func (WhisperCPP) External() bool      { return false }
func (WhisperCPP) AudioFormat() string { return "wav" }

// NewWhisperCPP validates the executable and model paths.
func NewWhisperCPP(binary, model string, threads int) (*WhisperCPP, error) {
	path, err := exec.LookPath(binary)
	if err != nil {
		return nil, fmt.Errorf("whisper.cpp executable: %w", err)
	}
	info, err := os.Stat(model)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, errors.New("whisper.cpp model must be an existing file")
	}
	if threads < 0 || threads > 256 {
		return nil, errors.New("invalid whisper.cpp thread count")
	}
	return &WhisperCPP{Binary: path, Model: model, Threads: threads}, nil
}

func (w WhisperCPP) Transcribe(ctx context.Context, audioPath, language string) ([]Line, error) {
	if !ValidLanguage(language) {
		return nil, errors.New("invalid language")
	}
	timeout := w.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Hour
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir, err := os.MkdirTemp(filepath.Dir(audioPath), ".whisper-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	prefix := filepath.Join(dir, "result")
	args := []string{"-m", w.Model, "-f", audioPath, "-l", language, "-oj", "-of", prefix, "-np"}
	if w.Threads > 0 {
		args = append(args, "-t", strconv.Itoa(w.Threads))
	}
	cmd := exec.CommandContext(runCtx, w.Binary, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{buffer: &stderr, limit: 4096}
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil && ctx.Err() == nil {
			return nil, errors.New("whisper.cpp timed out")
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("whisper.cpp failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	data, err := readLimited(prefix+".json", 64<<20)
	if err != nil {
		return nil, fmt.Errorf("whisper.cpp output: %w", err)
	}
	return parseWhisperJSON(data)
}

func parseWhisperJSON(data []byte) ([]Line, error) {
	var result struct {
		Transcription []struct {
			Offsets struct {
				From int64 `json:"from"`
				To   int64 `json:"to"`
			} `json:"offsets"`
			Text string `json:"text"`
		} `json:"transcription"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, errors.New("whisper.cpp returned invalid JSON")
	}
	lines := make([]Line, 0, len(result.Transcription))
	for _, item := range result.Transcription {
		lines = append(lines, Line{Start: time.Duration(item.Offsets.From) * time.Millisecond,
			End: time.Duration(item.Offsets.To) * time.Millisecond, Text: item.Text})
	}
	return cleanLines(lines, 0)
}

// OpenAICompatible posts audio to an OpenAI-compatible
// /v1/audio/transcriptions endpoint. Audio leaves this machine; use it only
// with explicit authorization for the provider.
type OpenAICompatible struct {
	Endpoint string
	Key      string
	Model    string
	Client   *http.Client
}

func (OpenAICompatible) Name() string        { return "cloud" }
func (OpenAICompatible) External() bool      { return true }
func (OpenAICompatible) AudioFormat() string { return "mp3" }

// NewOpenAICompatible requires an HTTPS endpoint without credentials in the
// URL, and refuses redirects so audio and the key are only sent there.
func NewOpenAICompatible(endpoint, key, model string) (*OpenAICompatible, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return nil, errors.New("transcription API endpoint must be an HTTPS URL without credentials or query")
	}
	if len(key) < 8 || len(key) > 512 || strings.ContainsAny(key, " \r\n\t") {
		return nil, errors.New("invalid transcription API key")
	}
	if model == "" || len(model) > 128 || strings.ContainsAny(model, "\r\n") {
		return nil, errors.New("invalid transcription API model")
	}
	return &OpenAICompatible{Endpoint: u.String(), Key: key, Model: model, Client: &http.Client{
		Timeout: 30 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("transcription API redirects are not accepted")
		},
	}}, nil
}

func (o OpenAICompatible) Transcribe(ctx context.Context, audioPath, language string) ([]Line, error) {
	if !ValidLanguage(language) {
		return nil, errors.New("invalid language")
	}
	file, err := os.Open(audioPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > 24<<20 {
		return nil, errors.New("audio chunk exceeds the 24 MiB upload limit")
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	fields := [][2]string{{"model", o.Model}, {"response_format", "verbose_json"}, {"timestamp_granularities[]", "segment"}}
	if language != "auto" {
		fields = append(fields, [2]string{"language", language})
	}
	for _, field := range fields {
		if err := form.WriteField(field[0], field[1]); err != nil {
			return nil, err
		}
	}
	part, err := form.CreateFormFile("file", "audio.mp3")
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(part, file); err != nil {
		return nil, err
	}
	if err := form.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.Endpoint, &body)
	if err != nil {
		return nil, errors.New("invalid transcription API request")
	}
	req.Header.Set("Authorization", "Bearer "+o.Key)
	req.Header.Set("Content-Type", form.FormDataContentType())
	client := o.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == nil && notConnected(err) {
			return nil, &UnprocessedError{Message: "The transcription API cannot be reached; no audio was sent", After: unreachableWait}
		}
		// Do not include the error text: it can contain the endpoint URL.
		return nil, errors.New("transcription API request failed; the audio may have been received")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if err != nil || len(data) > 8<<20 {
		return nil, errors.New("invalid transcription API response")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("transcription API rejected the request (HTTP %d)", resp.StatusCode)
	}
	return parseOpenAIJSON(data)
}

func parseOpenAIJSON(data []byte) ([]Line, error) {
	var result struct {
		Text     string  `json:"text"`
		Duration float64 `json:"duration"`
		Segments []struct {
			Start      float64  `json:"start"`
			End        float64  `json:"end"`
			Text       string   `json:"text"`
			AvgLogprob *float64 `json:"avg_logprob"`
		} `json:"segments"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, errors.New("transcription API returned invalid JSON")
	}
	seconds := func(value float64) (time.Duration, error) {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 24*3600 {
			return 0, errors.New("transcription API returned invalid timestamps")
		}
		return time.Duration(value * float64(time.Second)), nil
	}
	var lines []Line
	if len(result.Segments) == 0 {
		// Without segment timestamps the text covers the whole chunk.
		end, err := seconds(result.Duration)
		if err != nil {
			return nil, err
		}
		lines = append(lines, Line{End: end, Text: result.Text})
	}
	for _, segment := range result.Segments {
		start, err1 := seconds(segment.Start)
		end, err2 := seconds(segment.End)
		if err := errors.Join(err1, err2); err != nil {
			return nil, err
		}
		lines = append(lines, Line{Start: start, End: end, Text: segment.Text, Confidence: logprobConfidence(segment.AvgLogprob)})
	}
	return cleanLines(lines, 0)
}

// Clamp limits line timestamps to the duration of the transcribed audio.
func Clamp(lines []Line, limit time.Duration) []Line {
	clamped, err := cleanLines(lines, limit)
	if err != nil {
		return nil
	}
	return clamped
}

func readLimited(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("output too large")
	}
	return data, nil
}

type limitedWriter struct {
	buffer *bytes.Buffer
	limit  int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if remaining := w.limit - w.buffer.Len(); remaining > 0 {
		w.buffer.Write(p[:min(len(p), remaining)])
	}
	return len(p), nil
}

// logprobConfidence turns a Whisper segment's average token log probability
// into a 0–1 confidence; nil (not reported) is 0, meaning unknown.
func logprobConfidence(avg *float64) float64 {
	if avg == nil || math.IsNaN(*avg) || *avg > 0 || *avg < -50 {
		return 0
	}
	return math.Exp(*avg)
}
