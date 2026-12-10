package internetarchive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// manageTimeout bounds every management request.
const manageTimeout = 30 * time.Second

// DeleteFile deletes one file of an item through IA-S3 (DELETE with
// x-archive-cascade-delete, so derived files go too). The item page and its
// metadata stay. A missing file counts as deleted; Archive.org processes
// deletions asynchronously, so the caller checks FileListed afterwards.
// It follows trusted 307 redirects (at most 3) and reports 503/429 as
// *RetryError, like Upload.
func (c *Client) DeleteFile(ctx context.Context, item, name string) error {
	if !safeName.MatchString(item) || !safeName.MatchString(name) || name == "." || name == ".." {
		return errors.New("invalid Archive.org item or filename")
	}
	endpoint, err := url.Parse(c.endpoint + "/" + item + "/" + name)
	if err != nil || !c.trusted(endpoint) {
		return errors.New("untrusted Archive.org endpoint")
	}
	ctx, cancel := context.WithTimeout(ctx, manageTimeout)
	defer cancel()
	target := endpoint
	for redirects := 0; ; {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, target.String(), nil)
		if err != nil {
			return errors.New("invalid delete request")
		}
		req.Header.Set("User-Agent", UserAgent)
		req.Header.Set("Authorization", "LOW "+c.access+":"+c.secret)
		req.Header.Set("x-archive-cascade-delete", "1")
		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("Archive.org delete transport failed")
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		switch code := resp.StatusCode; {
		case code == http.StatusOK || code == http.StatusNoContent || code == http.StatusNotFound:
			return nil
		case code == http.StatusTemporaryRedirect:
			next, err := target.Parse(resp.Header.Get("Location"))
			if err != nil || !c.trusted(next) || next.EscapedPath() != endpoint.EscapedPath() || redirects >= 3 {
				return errors.New("untrusted Archive.org delete redirect")
			}
			redirects++
			target = next
		case code == http.StatusServiceUnavailable:
			reason := "unavailable"
			if strings.Contains(strings.ToLower(string(body)), "slow") {
				reason = "slowdown"
			}
			return &RetryError{After: retryAfter(resp.Header, time.Now()), Reason: reason}
		case code == http.StatusTooManyRequests:
			return &RetryError{After: retryAfter(resp.Header, time.Now()), Reason: "rate_limited"}
		case code == http.StatusUnauthorized || code == http.StatusForbidden:
			return authError(code, body)
		case code >= 400 && code < 500:
			return &RejectedError{Status: code}
		default:
			return fmt.Errorf("Archive.org delete returned HTTP %d", code)
		}
	}
}

// FileListed reports whether the item's public metadata still lists the
// file. A missing item lists nothing. An item that is being created or
// whose data nodes are offline gives an error: its listing cannot be
// judged yet.
func (c *Client) FileListed(ctx context.Context, item, name string) (bool, error) {
	if !safeName.MatchString(item) || !safeName.MatchString(name) {
		return false, errors.New("invalid Archive.org item or filename")
	}
	ctx, cancel := context.WithTimeout(ctx, manageTimeout)
	defer cancel()
	remote, err := c.ItemMetadata(ctx, item)
	if err != nil {
		return false, err
	}
	if !remote.Exists {
		return false, nil
	}
	if remote.Pending {
		return false, errors.New("the Archive.org item is not readable yet")
	}
	for _, file := range remote.Files {
		if file.Name == name {
			return true, nil
		}
	}
	return false, nil
}
