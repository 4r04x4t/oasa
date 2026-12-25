// Package internetarchive is the Archive.org client of OASA: IA-S3 uploads
// (PUT) and file deletions (DELETE), the Metadata Read and Write APIs,
// check_limit and the search layer used to avoid duplicates. The server's
// upload worker (Server.RunArchiveUploads) and, for admin-confirmed file
// deletions, the archive management worker (Server.RunManagement) are its
// only callers for network writes; the client itself never sleeps or
// retries a rejected request, it reports typed errors so the queues can back
// off durably.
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

// safeName bounds Archive.org file names: letters, digits, '.', '_' and '-'.
var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)

// identifierPattern is Archive.org's rule for item identifiers: 1 to 100
// characters of lowercase letters, digits, '-', '_' and '.', starting with
// a letter or digit. Archive.org recommends 5 to 80 characters.
var identifierPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

// IdentifierRule is the operator-facing wording of the identifier rule.
const IdentifierRule = "1 to 100 lowercase letters, digits, '-', '_' or '.', starting with a letter or digit; 5 to 80 characters are recommended"

// ValidIdentifier reports whether value is a valid Archive.org item
// identifier (see IdentifierRule).
func ValidIdentifier(value string) bool {
	return identifierPattern.MatchString(value) && value != "." && value != ".."
}

type Metadata struct {
	Title       string
	Description string
	// Date is an optional YYYY-MM-DD publication date of the content.
	Date string
	// Subjects are optional keywords (at most 10).
	Subjects []string
	// Extra are optional further metadata fields such as coverage or
	// station-location (at most 16; lowercase names of letters, digits and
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
	searchEndpoint   string
	advancedEndpoint string
	trusted          func(*url.URL) bool
	// Throttle, when set, wraps each upload body (OASA_UPLOAD_KBPS).
	Throttle func(context.Context, io.Reader) io.Reader
	// Collection is the collection a new item is put in (sent as the
	// first, primary collection); New sets DefaultCollection.
	Collection string
}

// UserAgent is sent on every Archive.org request (archive.org/developers/
// bots.html asks automated clients for a descriptive one). It never contains
// a key.
const UserAgent = "oasa-archiver/1.0 (online audio stream archiver)"

func New(access, secret string) (*Client, error) {
	if access == "" || secret == "" || strings.ContainsAny(access+secret, "\r\n") || strings.Contains(access, ":") {
		return nil, errors.New("Archive.org credentials are not configured or invalid")
	}
	return &Client{
		access: access, secret: secret, endpoint: "https://s3.us.archive.org", metadataEndpoint: "https://archive.org/metadata",
		http:           &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		searchEndpoint: "https://archive.org/services/search/v1/scrape", advancedEndpoint: "https://archive.org/advancedsearch.php",
		trusted:    trustedArchiveURL,
		Collection: DefaultCollection,
	}, nil
}

// DefaultCollection is the community audio collection general uploaders may
// use (archive.org/developers/items.html).
const DefaultCollection = "opensource_audio"

var collectionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{1,99}$`)

// ValidCollection reports whether name can be an Archive.org collection
// identifier.
func ValidCollection(name string) bool { return collectionName.MatchString(name) }

func trustedArchiveURL(u *url.URL) bool {
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "https" && u.User == nil && (u.Port() == "" || u.Port() == "443") &&
		(host == "archive.org" || strings.HasSuffix(host, ".archive.org"))
}

// validMetadata checks item metadata before it is sent anywhere.
func validMetadata(metadata Metadata) error {
	if strings.TrimSpace(metadata.Title) == "" || len(metadata.Title) > 1024 || len(metadata.Description) > 8192 ||
		metadata.Date != "" && !metadataDate.MatchString(metadata.Date) || len(metadata.Subjects) > 10 {
		return errors.New("invalid Archive.org metadata")
	}
	for _, subject := range metadata.Subjects {
		if strings.TrimSpace(subject) == "" || len(subject) > 200 {
			return errors.New("invalid Archive.org metadata")
		}
	}
	if len(metadata.Extra) > 16 {
		return errors.New("invalid Archive.org metadata")
	}
	for name, value := range metadata.Extra {
		if len(name) > 64 || !extraName.MatchString(name) || reservedNames[name] || strings.TrimSpace(value) == "" || len(value) > 1024 {
			return errors.New("invalid Archive.org metadata")
		}
	}
	return nil
}

// UploadOptions are the optional IA-S3 headers of one PUT.
type UploadOptions struct {
	// KeepOldVersion keeps the replaced file in the item history
	// (x-archive-keep-old-version: 1); used for revisions.
	KeepOldVersion bool
	// SkipDerive sends x-archive-queue-derive: 0, so only the last file of
	// an item queues the heavyweight derive task.
	SkipDerive bool
	// SizeHint is the expected total size of the item in bytes, sent on the
	// PUT that creates the item (x-archive-size-hint).
	SizeHint int64
	// NoMeta leaves out the x-archive-meta-* headers: they apply only when
	// the item is made, later changes go through the Metadata Write API.
	NoMeta bool
	// Progress, when set, is called with the bytes of the file sent so far
	// (from 0 again after a redirect).
	Progress func(sent int64)
}

// progressReader reports how much of an upload was read for sending.
type progressReader struct {
	io.Reader
	sent   int64
	report func(int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.Reader.Read(b)
	if n > 0 {
		p.sent += int64(n)
		p.report(p.sent)
	}
	return n, err
}

// RetryError means Archive.org did not accept the request and asks to try
// again later (503 SlowDown, 429). After is the server's Retry-After, or 0
// when it gave none; nothing was stored.
type RetryError struct {
	After  time.Duration
	Reason string
}

func (e *RetryError) Error() string {
	if e.After > 0 {
		return fmt.Sprintf("Archive.org asked to slow down (%s); retry after %s", e.Reason, e.After)
	}
	return fmt.Sprintf("Archive.org asked to slow down (%s)", e.Reason)
}

// RejectedError is a definite refusal (a 4xx other than 401, 403 and 429);
// repeating the request would not help.
type RejectedError struct{ Status int }

func (e *RejectedError) Error() string {
	return fmt.Sprintf("Archive.org rejected the request (HTTP %d)", e.Status)
}

var (
	// ErrSpam is a "503 ... spam" rejection. It is never retried
	// automatically; the operator has to contact info@archive.org.
	ErrSpam = errors.New("Archive.org rejected the upload as spam; it is not retried automatically (contact info@archive.org)")
	// ErrAuth means the keys were refused: 401, or 403 with a key or
	// signature error code.
	ErrAuth = errors.New("Archive.org rejected the keys")
	// ErrForbidden is any other 403: the keys work but may not write to
	// this item, for example because another account owns it. It concerns
	// one item, so it never pauses the queue.
	ErrForbidden = errors.New("Archive.org refused writing to this item")
)

// keyErrorCodes are the IA-S3 error codes of a 403 that mean the keys
// themselves were refused.
var keyErrorCodes = []string{"InvalidAccessKeyId", "SignatureDoesNotMatch", "InvalidSecurity", "AccountProblem", "MissingSecurityHeader"}

// authError classifies a 401 or 403 answer of IA-S3.
func authError(code int, body []byte) error {
	if code == http.StatusUnauthorized {
		return ErrAuth
	}
	for _, name := range keyErrorCodes {
		if strings.Contains(string(body), "<Code>"+name+"</Code>") {
			return ErrAuth
		}
	}
	return ErrForbidden
}

// retryAfter reads a Retry-After header in seconds or as an HTTP date,
// clamped to 6 hours; 0 when it is absent or invalid.
func retryAfter(h http.Header, now time.Time) time.Duration {
	value := strings.TrimSpace(h.Get("Retry-After"))
	if value == "" {
		return 0
	}
	var d time.Duration
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds < 0 {
			return 0
		}
		d = time.Duration(seconds) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		d = at.Sub(now)
	}
	if d < 0 {
		return 0
	}
	if d > 6*time.Hour {
		return 6 * time.Hour
	}
	return d
}

// Upload sends one local finalized file with the default options.
func (c *Client) Upload(ctx context.Context, item, name, path string, metadata Metadata) error {
	return c.UploadWith(ctx, item, name, path, metadata, UploadOptions{})
}

// UploadWith sends one local finalized file once. The caller must enforce
// publishing rights, access controls, pacing and duplicate avoidance. A
// rejected upload is reported as *RetryError, ErrSpam, ErrAuth or
// *RejectedError and is never retried here; x-archive-ignore-preexisting-
// bucket is never sent, because it would replace the item's metadata.
func (c *Client) UploadWith(ctx context.Context, item, name, path string, metadata Metadata, opts UploadOptions) error {
	if !ValidIdentifier(item) || !safeName.MatchString(name) || name == "." || name == ".." {
		return errors.New("invalid Archive.org item or filename")
	}
	if c.Collection != "" && !ValidCollection(c.Collection) {
		return errors.New("invalid Archive.org collection")
	}
	if err := validMetadata(metadata); err != nil {
		return err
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
	for redirects := 0; ; {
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
		if opts.Progress != nil {
			opts.Progress(0)
			body = &progressReader{Reader: body, report: opts.Progress}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), body)
		if err != nil {
			file.Close()
			return errors.New("invalid upload request")
		}
		req.ContentLength = info.Size()
		req.Header.Set("User-Agent", UserAgent)
		req.Header.Set("Authorization", "LOW "+c.access+":"+c.secret)
		req.Header.Set("Expect", "100-continue")
		req.Header.Set("x-archive-auto-make-bucket", "1")
		if opts.KeepOldVersion {
			req.Header.Set("x-archive-keep-old-version", "1")
		}
		if opts.SkipDerive {
			req.Header.Set("x-archive-queue-derive", "0")
		}
		if opts.SizeHint > 0 {
			req.Header.Set("x-archive-size-hint", strconv.FormatInt(opts.SizeHint, 10))
		}
		if !opts.NoMeta {
			req.Header.Set("x-archive-meta-mediatype", "audio")
			if c.Collection != "" {
				req.Header.Set("x-archive-meta01-collection", c.Collection)
			}
			req.Header.Set("x-archive-meta-title", metaValue(metadata.Title))
			req.Header.Set("x-archive-meta-description", metaValue(metadata.Description))
			if metadata.Date != "" {
				req.Header.Set("x-archive-meta-date", metadata.Date)
			}
			for i, subject := range metadata.Subjects {
				req.Header.Set(fmt.Sprintf("x-archive-meta%02d-subject", i+1), metaValue(subject))
			}
			for name, value := range metadata.Extra {
				req.Header.Set("x-archive-meta-"+strings.ReplaceAll(name, "_", "--"), metaValue(value))
			}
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
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if statErr != nil || !os.SameFile(info, after) || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
			return errors.New("upload file changed; remote staging state is uncertain")
		}
		switch code := resp.StatusCode; {
		case code >= 200 && code < 300:
			return nil
		case code == http.StatusTemporaryRedirect:
			next, err := target.Parse(resp.Header.Get("Location"))
			if err != nil || !c.trusted(next) || next.EscapedPath() != endpoint.EscapedPath() || redirects >= 5 {
				return errors.New("untrusted Archive.org upload redirect")
			}
			redirects++
			target = next
		case code == http.StatusServiceUnavailable:
			if strings.Contains(strings.ToLower(string(respBody)), "spam") {
				return ErrSpam
			}
			reason := "unavailable"
			if strings.Contains(string(respBody), "<Code>SlowDown</Code>") || strings.Contains(strings.ToLower(string(respBody)), "slow down") {
				reason = "slowdown"
			}
			return &RetryError{After: retryAfter(resp.Header, time.Now()), Reason: reason}
		case code == http.StatusTooManyRequests:
			return &RetryError{After: retryAfter(resp.Header, time.Now()), Reason: "rate_limited"}
		case code == http.StatusUnauthorized || code == http.StatusForbidden:
			return authError(code, respBody)
		case code >= 400 && code < 500:
			return &RejectedError{Status: code}
		default:
			return fmt.Errorf("Archive.org upload returned HTTP %d", code)
		}
	}
}
