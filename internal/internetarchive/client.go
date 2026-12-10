// Package internetarchive implements the transport for explicit public uploads.
// It is not connected to the application or a persistent job queue yet.
package internetarchive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)

func ValidIdentifier(value string) bool {
	return safeName.MatchString(value) && value != "." && value != ".."
}

type Metadata struct {
	Title       string
	Description string
	// Date is an optional YYYY-MM-DD publication date of the content.
	Date string
	// Subjects are optional keywords (at most 10).
	Subjects []string
	// Extra are optional further metadata fields such as coverage or
	// station-location (at most 10; lowercase names of letters, digits and
	// single hyphens; values of 1 to 1024 bytes).
	Extra map[string]string
}

var metadataDate = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

var extraName = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// reservedNames are set by Upload itself and cannot be overridden.
var reservedNames = map[string]bool{"title": true, "description": true, "date": true, "subject": true, "mediatype": true, "collection": true}

func metaValue(value string) string {
	return "uri(" + strings.ReplaceAll(url.QueryEscape(value), "+", "%20") + ")"
}

// Client requires server-side credentials. A successful upload is only staged;
// it is not proof that the item has been ingested or is publicly available.
type Client struct {
	access, secret   string
	http             *http.Client
	endpoint         string
	metadataEndpoint string
	trusted          func(*url.URL) bool
	delay            time.Duration
	// Throttle, when set, wraps each upload body (OASA_UPLOAD_KBPS).
	Throttle func(context.Context, io.Reader) io.Reader
}

func New(access, secret string) (*Client, error) {
	if access == "" || secret == "" || strings.ContainsAny(access+secret, "\r\n") || strings.Contains(access, ":") {
		return nil, errors.New("Archive.org credentials are not configured or invalid")
	}
	return &Client{
		access: access, secret: secret, endpoint: "https://s3.us.archive.org", metadataEndpoint: "https://archive.org/metadata",
		http:    &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		trusted: trustedArchiveURL,
		delay:   time.Second,
	}, nil
}

func trustedArchiveURL(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && u.User == nil && (u.Port() == "" || u.Port() == "443") &&
		(host == "archive.org" || strings.HasSuffix(host, ".archive.org"))
}

// Upload sends one local finalized file. The caller must enforce publishing
// rights, access controls and duplicate avoidance before calling it.
func (c *Client) Upload(ctx context.Context, item, name, path string, metadata Metadata) error {
	if !safeName.MatchString(item) || !safeName.MatchString(name) || name == "." || name == ".." {
		return errors.New("invalid Archive.org item or filename")
	}
	if strings.TrimSpace(metadata.Title) == "" || len(metadata.Title) > 1024 || len(metadata.Description) > 8192 ||
		metadata.Date != "" && !metadataDate.MatchString(metadata.Date) || len(metadata.Subjects) > 10 {
		return errors.New("invalid Archive.org metadata")
	}
	for _, subject := range metadata.Subjects {
		if strings.TrimSpace(subject) == "" || len(subject) > 200 {
			return errors.New("invalid Archive.org metadata")
		}
	}
	if len(metadata.Extra) > 10 {
		return errors.New("invalid Archive.org metadata")
	}
	for name, value := range metadata.Extra {
		if len(name) > 64 || !extraName.MatchString(name) || reservedNames[name] || strings.TrimSpace(value) == "" || len(value) > 1024 {
			return errors.New("invalid Archive.org metadata")
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("upload file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("upload requires a nonempty regular file")
	}
	endpoint, err := url.Parse(c.endpoint + "/" + item + "/" + name)
	if err != nil || !c.trusted(endpoint) {
		return errors.New("untrusted Archive.org endpoint")
	}
	target := endpoint
	redirects := 0
	for attempt := 0; attempt < 3; {
		current, err := os.Stat(path)
		if err != nil || !os.SameFile(info, current) || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
			return errors.New("upload file changed during upload")
		}
		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open upload file: %w", err)
		}
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) || opened.Size() != info.Size() || !opened.ModTime().Equal(info.ModTime()) {
			file.Close()
			return errors.New("upload file changed before opening")
		}
		var body io.Reader = file
		if c.Throttle != nil {
			body = c.Throttle(ctx, file)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), body)
		if err != nil {
			file.Close()
			return errors.New("invalid upload request")
		}
		req.ContentLength = info.Size()
		req.Header.Set("Authorization", "LOW "+c.access+":"+c.secret)
		req.Header.Set("Expect", "100-continue")
		req.Header.Set("x-archive-auto-make-bucket", "1")
		req.Header.Set("x-archive-meta-mediatype", "audio")
		req.Header.Set("x-archive-meta-title", "uri("+strings.ReplaceAll(url.QueryEscape(metadata.Title), "+", "%20")+")")
		req.Header.Set("x-archive-meta-description", metaValue(metadata.Description))
		if metadata.Date != "" {
			req.Header.Set("x-archive-meta-date", metadata.Date)
		}
		for i, subject := range metadata.Subjects {
			req.Header.Set(fmt.Sprintf("x-archive-meta%02d-subject", i+1), metaValue(subject))
		}
		for name, value := range metadata.Extra {
			req.Header.Set("x-archive-meta-"+name, metaValue(value))
		}
		resp, err := c.http.Do(req)
		after, statErr := os.Stat(path)
		file.Close()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("Archive.org upload transport failed")
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if statErr != nil || !os.SameFile(info, after) || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
			return errors.New("upload file changed; remote staging state is uncertain")
		}
		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return nil
		case resp.StatusCode == http.StatusTemporaryRedirect:
			next, err := target.Parse(resp.Header.Get("Location"))
			if err != nil || !c.trusted(next) || next.EscapedPath() != endpoint.EscapedPath() || redirects >= 5 {
				return errors.New("untrusted Archive.org upload redirect")
			}
			redirects++
			target = next
		case resp.StatusCode == http.StatusServiceUnavailable:
			attempt++
			if attempt == 3 {
				return errors.New("Archive.org remained unavailable after retries")
			}
			delay := c.delay * time.Duration(1<<(attempt-1))
			if value := resp.Header.Get("Retry-After"); value != "" {
				seconds, err := strconv.Atoi(value)
				if err != nil || seconds < 0 || seconds > 30 {
					return errors.New("Archive.org retry delay is unsupported or exceeds 30 seconds")
				}
				if d := time.Duration(seconds) * time.Second; d > delay {
					delay = d
				}
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		default:
			return fmt.Errorf("Archive.org upload returned HTTP %d", resp.StatusCode)
		}
	}
	return errors.New("Archive.org upload failed")
}
