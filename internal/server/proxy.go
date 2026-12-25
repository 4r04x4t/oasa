package server

import (
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"time"
)

const backendSecretHeader = "X-Oasa-Backend-Secret"

func validBackendSecret(secret string) bool {
	if len(secret) < 32 || len(secret) > 256 {
		return false
	}
	for _, c := range secret {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// NewFrontendProxy forwards browser traffic over TLS to the always-on worker.
// Authentication and persistent state remain on the worker.
// secureOrLocal accepts HTTPS, or plain HTTP to a loopback address, which
// only occurs when frontend and worker share a host or container.
func secureOrLocal(u *url.URL) bool {
	if u.Scheme == "https" {
		return true
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	return u.Scheme == "http" && (host == "localhost" || ip != nil && ip.IsLoopback())
}

func NewFrontendProxy(endpoint, secret string) (*httputil.ReverseProxy, error) {
	target, err := url.Parse(endpoint)
	if !validBackendSecret(secret) || err != nil || !secureOrLocal(target) || target.Hostname() == "" ||
		target.User != nil || target.RawQuery != "" || target.Fragment != "" || (target.Path != "" && target.Path != "/") {
		return nil, errors.New("invalid backend proxy configuration")
	}
	trusted, err := parseTrustedProxies(os.Getenv(trustedProxiesEnv))
	if err != nil {
		return nil, err
	}
	// Some handlers answer only when they are done; the slowest, a programme
	// source test, may fetch for epgXMLTVTimeout.
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2: true, MaxIdleConns: 100, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second,
		ExpectContinueTimeout: time.Second, ResponseHeaderTimeout: epgXMLTVTimeout + 20*time.Second}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(target)
			req.Out.Host = req.In.Host
			req.Out.Header.Set(backendSecretHeader, secret)
			setClientAddress(req.Out, req.In, trusted)
		},
		ModifyResponse: func(resp *http.Response) error {
			if resp.Header.Get("X-Oasa-Backend-Authenticated") != "1" {
				return errors.New("backend did not confirm authentication")
			}
			resp.Header.Del("X-Oasa-Backend-Authenticated")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "backend unavailable", http.StatusBadGateway)
		},
	}
	return proxy, nil
}

// BackendHandler authenticates the frontend with a distinct server-side
// secret; the enclosed handler still enforces user and share authorization.
func BackendHandler(next http.Handler, secret string) (http.Handler, error) {
	if next == nil || !validBackendSecret(secret) {
		return nil, errors.New("invalid backend authentication configuration")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		value := r.Header.Get(backendSecretHeader)
		if subtle.ConstantTimeCompare([]byte(value), []byte(secret)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		r.Header.Del(backendSecretHeader)
		useClientAddress(r)
		w.Header().Set("X-Oasa-Backend-Authenticated", "1")
		next.ServeHTTP(w, r)
	}), nil
}

// ConfirmBackend marks the answers to requests that carry the valid backend
// secret, so that the frontend passes them on. It is for a handler that also
// serves direct requests and authenticates every request itself.
func ConfirmBackend(next http.Handler, secret string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		value := r.Header.Get(backendSecretHeader)
		r.Header.Del(backendSecretHeader)
		if validBackendSecret(secret) && subtle.ConstantTimeCompare([]byte(value), []byte(secret)) == 1 {
			w.Header().Set("X-Oasa-Backend-Authenticated", "1")
		}
		next.ServeHTTP(w, r)
	})
}
