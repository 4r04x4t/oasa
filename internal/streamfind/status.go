package streamfind

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/useragent"
)

// StatusRequest is one conditional read of a public status page of an
// Icecast or SHOUTcast server (icecast-observer).
type StatusRequest struct {
	URL       string
	UserAgent string
	// ETag and LastModified are the validators of the previous response;
	// when the server sends 304 Not Modified, StatusResponse.NotModified is
	// set and Body is empty.
	ETag         string
	LastModified string
	// Limit caps the body; a larger body is an error. 0 means 2 MiB.
	Limit int64
}

// StatusResponse is what a status page returned.
type StatusResponse struct {
	URL          string
	Status       int
	ContentType  string
	Server       string
	ETag         string
	LastModified string
	NotModified  bool
	Body         []byte
}

// ErrNotStatusPage is returned when the address answered with audio instead
// of a status document (SHOUTcast v1 does that for some User-Agents).
var ErrNotStatusPage = errors.New("the address returned audio, not a status page")

// ErrTooLarge is returned when a status page exceeds the size cap.
var ErrTooLarge = errors.New("the status page is too large")

// GetStatus reads a status page with the fetcher's address checks, redirect
// re-checks and timeouts. It sends If-None-Match and If-Modified-Since when
// validators are given, and never reads audio: an audio content type ends
// the request at once.
func (f *Fetcher) GetStatus(ctx context.Context, request StatusRequest) (*StatusResponse, error) {
	u, err := checkURL(request.URL)
	if err != nil {
		return nil, err
	}
	ua := request.UserAgent
	if ua == "" {
		ua = f.UserAgent
	}
	if ua == "" {
		ua = userAgent
	}
	if !useragent.Valid(ua) {
		return nil, fmt.Errorf("%w: invalid User-Agent", ErrInvalidInput)
	}
	limit := request.Limit
	if limit <= 0 {
		limit = 2 << 20
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/json,text/html;q=0.9,*/*;q=0.5")
	if request.ETag != "" && useragent.Valid(request.ETag) {
		req.Header.Set("If-None-Match", request.ETag)
	}
	if request.LastModified != "" && useragent.Valid(request.LastModified) {
		req.Header.Set("If-Modified-Since", request.LastModified)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		if errors.Is(err, ErrBlockedAddress) {
			return nil, ErrBlockedAddress
		}
		return nil, fmt.Errorf("request failed: %w", unwrapURLError(err))
	}
	defer resp.Body.Close()
	out := &StatusResponse{URL: resp.Request.URL.String(), Status: resp.StatusCode,
		ContentType:  strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])),
		Server:       resp.Header.Get("Server"),
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified")}
	if resp.StatusCode == http.StatusNotModified {
		out.NotModified = true
		return out, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return out, fmt.Errorf("HTTP status %d", resp.StatusCode)
	}
	if isAudioType(out.ContentType) || resp.Header.Get("icy-metaint") != "" {
		return out, ErrNotStatusPage
	}
	var body bytes.Buffer
	n, err := io.Copy(&body, io.LimitReader(resp.Body, limit+1))
	if n > limit {
		return out, ErrTooLarge
	}
	if err != nil {
		return out, fmt.Errorf("reading failed: %w", unwrapURLError(err))
	}
	out.Body = body.Bytes()
	return out, nil
}

func isAudioType(contentType string) bool {
	return strings.HasPrefix(contentType, "audio/") || contentType == "application/ogg" || contentType == "video/mp2t"
}

// StreamServerKind names the streaming server software from the response
// headers of a probed stream: "icecast", "shoutcast", or "" when unknown.
// It lets the interface offer the observer's "Show all mounts on this
// server".
func StreamServerKind(header http.Header) string {
	server := strings.ToLower(header.Get("Server"))
	notice := strings.ToLower(header.Get("icy-notice2"))
	switch {
	case strings.Contains(server, "icecast"):
		return "icecast"
	case strings.Contains(server, "shoutcast") || strings.Contains(notice, "shoutcast"):
		return "shoutcast"
	}
	return ""
}
