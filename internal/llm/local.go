package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// LocalProvider calls an OpenAI-compatible chat completions server on this
// machine or the private network, such as Ollama or the llama.cpp server.
// Text never leaves the local network: the URL must be loopback or private,
// which is checked again for every connection (the stream finder's SSRF
// rule, inverted).
type LocalProvider struct {
	// Endpoint is the full /v1/chat/completions URL.
	Endpoint  string
	ChatModel string
	Client    *http.Client
	// Context is the model's input size in tokens (OASA_LLM_LOCAL_CONTEXT); 0
	// means 8,000.
	Context int
}

// metadataAddresses are cloud instance metadata services inside private
// ranges; they are never a language model server.
var metadataAddresses = []netip.Addr{netip.MustParseAddr("fd00:ec2::254")}

// privateAddress reports whether an address is loopback or private (RFC
// 1918 or RFC 4193). Link-local addresses (169.254.0.0/16, fe80::/10) are
// refused: they hold the cloud metadata services, the classic SSRF target.
func privateAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, metadata := range metadataAddresses {
		if addr == metadata {
			return false
		}
	}
	return addr.IsValid() && (addr.IsLoopback() || addr.IsPrivate())
}

// localOnlyDialer refuses connections to public addresses.
func localOnlyDialer() *net.Dialer {
	return &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		addr, err := netip.ParseAddr(host)
		if err != nil || !privateAddress(addr) {
			return errors.New("the local language model server must be on a loopback or private address")
		}
		return nil
	}}
}

// NewLocal validates OASA_LLM_LOCAL_URL and OASA_LLM_LOCAL_MODEL. The URL is
// the server root or its /v1 path, e.g. http://127.0.0.1:11434 (Ollama) or
// http://127.0.0.1:8080/v1 (llama.cpp).
func NewLocal(rawURL, model string) (*LocalProvider, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("OASA_LLM_LOCAL_URL must be an http(s) URL without credentials or query")
	}
	host := u.Hostname()
	if addr, err := netip.ParseAddr(host); err == nil {
		if !privateAddress(addr) {
			return nil, errors.New("OASA_LLM_LOCAL_URL must point to a loopback or private address, not a public one")
		}
	} else if strings.Contains(host, ".") && !strings.HasSuffix(host, ".local") && !strings.HasSuffix(host, ".lan") &&
		!strings.HasSuffix(host, ".localhost") {
		// Names are resolved at connection time and must resolve to private
		// addresses; public-looking domain names are refused early.
		return nil, errors.New("OASA_LLM_LOCAL_URL must be localhost, a private IP address or a local host name")
	}
	if !ValidModel(model) {
		return nil, errors.New("OASA_LLM_LOCAL_MODEL must be set to the local model's name")
	}
	path := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(path, "/v1") {
		path += "/v1"
	}
	u.Path = path + "/chat/completions"
	provider := &LocalProvider{Endpoint: u.String(), ChatModel: model,
		Client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirects are not accepted") }}}
	provider.SetTimeout(10 * time.Minute)
	return provider, nil
}

// SetTimeout limits the wait for one answer (OASA_LLM_LOCAL_TIMEOUT). The
// server sends its first bytes when the answer is complete; the whole request
// gets five minutes more.
func (l *LocalProvider) SetTimeout(limit time.Duration) {
	l.Client.Transport = &http.Transport{DialContext: localOnlyDialer().DialContext, Proxy: nil, ResponseHeaderTimeout: limit}
	l.Client.Timeout = limit + 5*time.Minute
}

func (l *LocalProvider) Name() string   { return Local }
func (l *LocalProvider) Model() string  { return l.ChatModel }
func (l *LocalProvider) External() bool { return false }
func (l *LocalProvider) Paid() bool     { return false }
func (l *LocalProvider) ContextTokens() int {
	if l.Context > 0 {
		return l.Context
	}
	return 8000
}

func (l *LocalProvider) Complete(ctx context.Context, system, prompt string, opts Options) (string, Usage, error) {
	body, err := json.Marshal(map[string]any{"model": l.ChatModel, "stream": false, "max_tokens": opts.maxTokens(),
		"messages": []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": prompt}}})
	if err != nil {
		return "", Usage{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.Endpoint, bytes.NewReader(body))
	if err != nil {
		return "", Usage{}, errors.New("invalid local language model request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", Usage{}, ctx.Err()
		}
		return "", Usage{}, &RetryLaterError{After: 10 * time.Minute, Reason: "the local language model server is not reachable"}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20+1))
	if err != nil || len(raw) > 4<<20 {
		return "", Usage{}, errors.New("invalid local language model response")
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
		return "", Usage{}, &RetryLaterError{After: retryAfter(resp.Header.Get("Retry-After")), Reason: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", Usage{}, fmt.Errorf("the local language model server rejected the request (HTTP %d)", resp.StatusCode)
	}
	var result struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &result) != nil || len(result.Choices) == 0 {
		return "", Usage{}, errors.New("invalid local language model response")
	}
	text := result.Choices[0].Message.Content
	return cleanAnswer(text), Usage{Calls: 1, TokensIn: result.Usage.PromptTokens, TokensOut: result.Usage.CompletionTokens}, nil
}

func (l *LocalProvider) Translate(ctx context.Context, text, from, to string) (string, Usage, error) {
	return chatTranslate(ctx, l, text, from, to)
}
