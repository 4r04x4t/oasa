package telegram

import (
	"bytes"
	"crypto/subtle"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Proxy is a stateless HTTPS webhook frontend. The worker must commit its
// inbox entry before responding; the frontend never launches background work.
type Proxy struct {
	webhookSecret string
	workerSecret  string
	workerURL     string
	http          *http.Client
}

// secureOrLocal accepts HTTPS, or plain HTTP to a loopback address (a
// worker in the same host or container).
func secureOrLocal(u *url.URL) bool {
	if u.Scheme == "https" {
		return true
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	return u.Scheme == "http" && (host == "localhost" || ip != nil && ip.IsLoopback())
}

func NewProxy(webhookSecret, workerSecret, endpoint string) (*Proxy, error) {
	u, err := url.Parse(endpoint)
	if !webhookSecretPattern.MatchString(webhookSecret) || webhookSecret == workerSecret ||
		len(workerSecret) < 32 || len(workerSecret) > 256 ||
		strings.ContainsAny(workerSecret, " \t\r\n") || err != nil || !secureOrLocal(u) || u.Hostname() == "" ||
		u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return nil, errors.New("invalid Telegram proxy configuration")
	}
	return &Proxy{webhookSecret: webhookSecret, workerSecret: workerSecret, workerURL: u.String(),
		http: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("worker redirects are not accepted")
		}}}, nil
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	secret := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
	if subtle.ConstantTimeCompare([]byte(secret), []byte(p.webhookSecret)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64*1024))
	if tooLarge(err) {
		acknowledge(w)
		return
	}
	if err != nil {
		http.Error(w, "invalid update", http.StatusBadRequest)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, p.workerURL, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "worker unavailable", http.StatusServiceUnavailable)
		return
	}
	req.Header.Set("Authorization", "Bearer "+p.workerSecret)
	req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.http.Do(req)
	if err != nil {
		http.Error(w, "worker unavailable", http.StatusServiceUnavailable)
		return
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		if resp.Header.Get("X-Oasa-Telegram-Accepted") == "1" {
			w.WriteHeader(http.StatusOK)
		} else {
			http.Error(w, "worker unavailable", http.StatusServiceUnavailable)
		}
	case http.StatusBadRequest, http.StatusForbidden:
		// The request itself was refused, for example for a wrong secret; the
		// worker acknowledges an update that it refuses for good.
		http.Error(w, "update rejected", resp.StatusCode)
	default:
		http.Error(w, "worker unavailable", http.StatusServiceUnavailable)
	}
}

// WorkerHandler checks a separate server-side credential before invoking the
// durable inbox. Terminate TLS in a trusted proxy if r.TLS is unavailable.
func WorkerHandler(inbox *Inbox, workerSecret string) (http.Handler, error) {
	if inbox == nil || len(workerSecret) < 32 || len(workerSecret) > 256 || strings.ContainsAny(workerSecret, " \t\r\n") {
		return nil, errors.New("invalid Telegram worker configuration")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if subtle.ConstantTimeCompare([]byte(auth), []byte("Bearer "+workerSecret)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		inbox.ServeHTTP(w, r)
	}), nil
}
