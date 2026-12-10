// Package streamfind looks for audio stream addresses on a radio station's
// web page. It only reads public pages and the first bytes of candidate
// streams; it never records, stores or forwards audio.
package streamfind

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"onlineaudiostreamarchiver/internal/useragent"
)

// userAgent is the default User-Agent of a Fetcher whose UserAgent field is
// empty.
const userAgent = "oasa-stream-finder/1.0"

// ErrBlockedAddress is returned when a request would reach a loopback,
// private, link-local or otherwise non-public address.
var ErrBlockedAddress = errors.New("address is not on the public internet")

// ErrInvalidInput marks a malformed URL or search text.
var ErrInvalidInput = errors.New("invalid input")

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("2001:db8::/32"),
}

func publicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// checkURL accepts only http(s) URLs without credentials or fragments.
func checkURL(raw string) (*url.URL, error) {
	if len(raw) > 2048 {
		return nil, fmt.Errorf("%w: URL is too long", ErrInvalidInput)
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, fmt.Errorf("%w: only http and https URLs without credentials are accepted", ErrInvalidInput)
	}
	u.Fragment = ""
	return u, nil
}

// icyConn rewrites a SHOUTcast v1 "ICY 200 OK" status line to HTTP/1.0 so
// the standard HTTP client can read the response headers.
type icyConn struct {
	net.Conn
	reader  io.Reader
	checked bool
	buf     *bufio.Reader
}

func (c *icyConn) Read(p []byte) (int, error) {
	if !c.checked {
		c.checked = true
		c.buf = bufio.NewReader(c.Conn)
		c.reader = c.buf
		if head, err := c.buf.Peek(4); err == nil && string(head) == "ICY " {
			_, _ = c.buf.Discard(4)
			c.reader = io.MultiReader(strings.NewReader("HTTP/1.0 "), c.buf)
		}
	}
	return c.reader.Read(p)
}

// Fetcher performs bounded HTTP requests that cannot reach private networks
// unless AllowPrivate is set.
type Fetcher struct {
	AllowPrivate bool
	// UserAgent is this fetcher's default User-Agent; "" means
	// oasa-stream-finder/1.0. A request may override it (see get).
	UserAgent string
	// Hosts, when set, delays requests to keep within the per-host rate
	// (OASA_SCRAPE_RATE); see WithoutHostLimit.
	Hosts HostWaiter
	// OnBytes, when set, counts every byte received (usage-caps). It is set
	// before the first request.
	OnBytes func(int64)
	client  *http.Client
}

// NewFetcher returns a fetcher with fixed timeouts and at most five redirects.
// Environment proxies are ignored, so the address check applies to the real
// destination. The check runs on the resolved address of every connection,
// including redirects, so DNS answers pointing inward are refused too.
func NewFetcher(allowPrivate bool) *Fetcher {
	f := &Fetcher{AllowPrivate: allowPrivate}
	dialer := &net.Dialer{Timeout: 8 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		if f.AllowPrivate {
			return nil
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		addr, err := netip.ParseAddr(host)
		if err != nil || !publicAddress(addr) {
			return ErrBlockedAddress
		}
		return nil
	}}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			if f.OnBytes != nil {
				conn = countingConn{Conn: conn, count: f.OnBytes}
			}
			return &icyConn{Conn: conn}, nil
		},
		TLSHandshakeTimeout:    8 * time.Second,
		ResponseHeaderTimeout:  10 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     false,
		MaxIdleConns:           4,
		IdleConnTimeout:        10 * time.Second,
	}
	f.client = &http.Client{Transport: hostLimited{f: f, next: transport}, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if _, err := checkURL(req.URL.String()); err != nil {
			return err
		}
		if guard, ok := req.Context().Value(redirectGuardKey{}).(func(*url.URL) bool); ok && !guard(req.URL) {
			return errDisallowedRedirect
		}
		return nil
	}}
	return f
}

type response struct {
	URL         *url.URL
	Status      int
	ContentType string
	Header      http.Header
	Length      int64
	Body        []byte
	Truncated   bool
}

// get reads at most limit bytes of the body, stopping after wait once the
// headers have arrived (live streams never end). ua is the User-Agent of this
// request; "" means the fetcher's default.
func (f *Fetcher) get(ctx context.Context, raw, ua string, limit int64, wait time.Duration, accept string) (*response, error) {
	return f.getWithHeader(ctx, raw, ua, limit, wait, accept, nil)
}

// getWithHeader is get with extra request headers, such as Icy-MetaData.
func (f *Fetcher) getWithHeader(ctx context.Context, raw, ua string, limit int64, wait time.Duration, accept string, extra http.Header) (*response, error) {
	u, err := checkURL(raw)
	if err != nil {
		return nil, err
	}
	if ua == "" {
		ua = f.UserAgent
	}
	if ua == "" {
		ua = userAgent
	}
	if !useragent.Valid(ua) {
		return nil, fmt.Errorf("%w: invalid User-Agent", ErrInvalidInput)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", accept)
	for key, values := range extra {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	resp, err := f.client.Do(req)
	if err != nil {
		if errors.Is(err, ErrBlockedAddress) {
			return nil, ErrBlockedAddress
		}
		return nil, fmt.Errorf("request failed: %w", unwrapURLError(err))
	}
	defer resp.Body.Close()
	out := &response{URL: resp.Request.URL, Status: resp.StatusCode, Header: resp.Header, Length: resp.ContentLength,
		ContentType: strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return out, fmt.Errorf("HTTP status %d", resp.StatusCode)
	}
	timer := time.AfterFunc(wait, cancel)
	defer timer.Stop()
	var body bytes.Buffer
	n, readErr := io.Copy(&body, io.LimitReader(resp.Body, limit+1))
	if n > limit {
		out.Truncated = true
		out.Body = body.Bytes()[:limit]
	} else {
		out.Body = body.Bytes()
	}
	// A deadline after some bytes arrived is the normal end of a live read.
	if readErr != nil && body.Len() == 0 {
		return out, fmt.Errorf("no data received: %w", unwrapURLError(readErr))
	}
	if readErr != nil {
		out.Truncated = true
	}
	return out, nil
}

// FetchOptions bound one Fetch or Open request.
type FetchOptions struct {
	// Limit is the largest body accepted (default 4 MiB, at most 128 MiB).
	Limit int64
	// Timeout covers the whole request (default 30 s, at most 180 s).
	Timeout time.Duration
	Accept  string
	// ETag and LastModified make the request conditional; a 304 answer
	// returns a Document with NotModified set.
	ETag, LastModified string
	// RangeEnd > 0 asks for bytes 0..RangeEnd only. A server that ignores
	// Range is read up to RangeEnd+1 bytes and then the connection is
	// closed; this is not an error.
	RangeEnd int64
	// UserAgent overrides the fetcher's User-Agent for this request.
	UserAgent string
}

// Document is a fetched response.
type Document struct {
	URL                       string
	Status                    int
	ContentType, ETag         string
	LastModified              string
	Body                      []byte
	NotModified, PartialRange bool
}

// ErrTooLarge is returned when a body exceeds FetchOptions.Limit.
var ErrTooLarge = errors.New("response is too large")

const (
	defaultFetchLimit   = 4 << 20
	maxFetchLimit       = 128 << 20
	defaultFetchTimeout = 30 * time.Second
	maxFetchTimeout     = 180 * time.Second
)

func (opt FetchOptions) normalize() FetchOptions {
	if opt.Limit <= 0 {
		opt.Limit = defaultFetchLimit
	}
	if opt.Limit > maxFetchLimit {
		opt.Limit = maxFetchLimit
	}
	if opt.Timeout <= 0 {
		opt.Timeout = defaultFetchTimeout
	}
	if opt.Timeout > maxFetchTimeout {
		opt.Timeout = maxFetchTimeout
	}
	if opt.Accept == "" {
		opt.Accept = "*/*"
	}
	return opt
}

// limitReader fails with ErrTooLarge once more than limit bytes are read.
type limitReader struct {
	body   io.ReadCloser
	left   int64
	cancel context.CancelFunc
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.left < 0 {
		return 0, ErrTooLarge
	}
	if int64(len(p)) > l.left+1 {
		p = p[:l.left+1]
	}
	n, err := l.body.Read(p)
	l.left -= int64(n)
	if l.left < 0 {
		return n - int(-l.left), ErrTooLarge
	}
	return n, err
}

func (l *limitReader) Close() error {
	err := l.body.Close()
	l.cancel()
	return err
}

// Open performs a GET request that cannot reach private networks unless
// AllowPrivate is set, and returns the response body as a stream that fails
// with ErrTooLarge past opt.Limit. The caller must close it. A 304 answer
// returns a Document with NotModified set and a nil reader.
func (f *Fetcher) Open(ctx context.Context, raw string, opt FetchOptions) (*Document, io.ReadCloser, error) {
	opt = opt.normalize()
	u, err := checkURL(raw)
	if err != nil {
		return nil, nil, err
	}
	ua := opt.UserAgent
	if ua == "" {
		ua = f.UserAgent
	}
	if ua == "" {
		ua = userAgent
	}
	if !useragent.Valid(ua) {
		return nil, nil, fmt.Errorf("%w: invalid User-Agent", ErrInvalidInput)
	}
	ctx, cancel := context.WithTimeout(ctx, opt.Timeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", opt.Accept)
	if opt.ETag != "" {
		req.Header.Set("If-None-Match", opt.ETag)
	}
	if opt.LastModified != "" {
		req.Header.Set("If-Modified-Since", opt.LastModified)
	}
	if opt.RangeEnd > 0 {
		req.Header.Set("Range", "bytes=0-"+strconv.FormatInt(opt.RangeEnd, 10))
	}
	resp, err := f.client.Do(req)
	if err != nil {
		cancel()
		if errors.Is(err, ErrBlockedAddress) {
			return nil, nil, ErrBlockedAddress
		}
		return nil, nil, fmt.Errorf("request failed: %w", unwrapURLError(err))
	}
	doc := &Document{URL: resp.Request.URL.String(), Status: resp.StatusCode, ETag: resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
		ContentType:  strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))}
	switch {
	case resp.StatusCode == http.StatusNotModified && (opt.ETag != "" || opt.LastModified != ""):
		resp.Body.Close()
		cancel()
		doc.NotModified = true
		return doc, nil, nil
	case resp.StatusCode == http.StatusPartialContent && opt.RangeEnd > 0:
		doc.PartialRange = true
	case resp.StatusCode < 200 || resp.StatusCode > 299 || resp.StatusCode == http.StatusPartialContent:
		resp.Body.Close()
		cancel()
		return doc, nil, fmt.Errorf("HTTP status %d", resp.StatusCode)
	}
	limit := opt.Limit
	if opt.RangeEnd > 0 && opt.RangeEnd+1 < limit {
		limit = opt.RangeEnd + 1
	}
	return doc, &limitReader{body: resp.Body, left: limit, cancel: cancel}, nil
}

// Fetch is Open with the body read into memory. A body larger than
// opt.Limit is refused with ErrTooLarge; a Range request stops at RangeEnd.
func (f *Fetcher) Fetch(ctx context.Context, raw string, opt FetchOptions) (*Document, error) {
	doc, body, err := f.Open(ctx, raw, opt)
	if err != nil || body == nil {
		return doc, err
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if errors.Is(err, ErrTooLarge) && opt.RangeEnd > 0 {
		// The server ignored Range: keep the requested head only.
		err = nil
		if int64(len(data)) > opt.RangeEnd+1 {
			data = data[:opt.RangeEnd+1]
		}
	}
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return doc, ErrTooLarge
		}
		return doc, fmt.Errorf("reading the response failed: %w", unwrapURLError(err))
	}
	doc.Body = data
	return doc, nil
}

func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}

// countingConn reports the bytes read from a connection.
type countingConn struct {
	net.Conn
	count func(int64)
}

func (c countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.count(int64(n))
	}
	return n, err
}
