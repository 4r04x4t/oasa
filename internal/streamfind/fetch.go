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
	client    *http.Client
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
			return &icyConn{Conn: conn}, nil
		},
		TLSHandshakeTimeout:    8 * time.Second,
		ResponseHeaderTimeout:  10 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     false,
		MaxIdleConns:           4,
		IdleConnTimeout:        10 * time.Second,
	}
	f.client = &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if _, err := checkURL(req.URL.String()); err != nil {
			return err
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

func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Err
	}
	return err
}
