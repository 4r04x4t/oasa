package internetarchive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// RemoteFile is one file listed in an item's metadata.
type RemoteFile struct {
	Name, MD5 string
	Size      int64
}

// Item is what the Metadata Read API says about an item.
type Item struct {
	Exists bool
	// Pending is set for errcode 101/102: the item is being created or its
	// data nodes are offline; it exists but its files cannot be judged yet.
	Pending  bool
	Metadata Metadata
	Files    []RemoteFile
}

// ErrItemMissing means the item does not exist.
var ErrItemMissing = errors.New("Archive.org item does not exist")

func (c *Client) get(ctx context.Context, endpoint *url.URL, limit int64) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, nil, errors.New("invalid Archive.org request")
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, errors.New("Archive.org request failed")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return resp, nil, errors.New("Archive.org response could not be read")
	}
	return resp, data, nil
}

// ItemMetadata reads an item through the Metadata Read API (with
// extended_err=1). A missing item gives Exists=false and no error.
func (c *Client) ItemMetadata(ctx context.Context, item string) (Item, error) {
	if !ValidIdentifier(item) {
		return Item{}, errors.New("invalid Archive.org item")
	}
	endpoint, err := url.Parse(c.metadataEndpoint + "/" + item + "?extended_err=1")
	if err != nil || !c.trusted(endpoint) {
		return Item{}, errors.New("untrusted Archive.org metadata endpoint")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, data, err := c.get(ctx, endpoint, 10*1024*1024)
	if err != nil {
		return Item{}, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return Item{}, nil
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return Item{}, &RetryError{After: retryAfter(resp.Header, time.Now()), Reason: "rate_limited"}
	default:
		return Item{}, errors.New("Archive.org metadata request was rejected")
	}
	var raw struct {
		Errcode  int                        `json:"errcode"`
		Metadata map[string]json.RawMessage `json:"metadata"`
		Files    []struct {
			Name string `json:"name"`
			MD5  string `json:"md5"`
			Size string `json:"size"`
		} `json:"files"`
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "{}" || trimmed == "[]" {
		return Item{}, nil
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return Item{}, errors.New("invalid Archive.org metadata response")
	}
	switch raw.Errcode {
	case 101, 102:
		return Item{Exists: true, Pending: true}, nil
	case 103, 104:
		return Item{}, nil
	}
	if raw.Metadata == nil && len(raw.Files) == 0 {
		return Item{}, nil
	}
	out := Item{Exists: true}
	text := func(key string) string {
		var value string
		if json.Unmarshal(raw.Metadata[key], &value) != nil {
			return ""
		}
		return value
	}
	out.Metadata.Title, out.Metadata.Description, out.Metadata.Date = text("title"), text("description"), text("date")
	out.Metadata.Subjects = subjects(raw.Metadata["subject"])
	for key := range raw.Metadata {
		if strings.HasPrefix(key, "oasa-") {
			if value := text(key); value != "" {
				if out.Metadata.Extra == nil {
					out.Metadata.Extra = map[string]string{}
				}
				out.Metadata.Extra[key] = value
			}
		}
	}
	for _, f := range raw.Files {
		size, _ := strconv.ParseInt(f.Size, 10, 64)
		out.Files = append(out.Files, RemoteFile{Name: f.Name, MD5: strings.ToLower(f.MD5), Size: size})
	}
	return out, nil
}

// subjects normalises a subject value: a string, a ";"-separated string or
// an array of strings.
func subjects(raw json.RawMessage) []string {
	var list []string
	if json.Unmarshal(raw, &list) != nil {
		var one string
		if json.Unmarshal(raw, &one) != nil || one == "" {
			return nil
		}
		list = strings.Split(one, ";")
	}
	var out []string
	for _, s := range list {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// PatchOp is one JSON-Patch operation of a metadata write.
type PatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// UpdateMetadata writes title, description, date and subjects of an item
// through the Metadata Write API. RFC 6902 "add" replaces an existing
// member, so the write is idempotent.
func (c *Client) UpdateMetadata(ctx context.Context, item string, m Metadata) (string, error) {
	if err := validMetadata(m); err != nil {
		return "", err
	}
	ops := []PatchOp{{Op: "add", Path: "/title", Value: m.Title}, {Op: "add", Path: "/description", Value: m.Description}}
	if m.Date != "" {
		ops = append(ops, PatchOp{Op: "add", Path: "/date", Value: m.Date})
	}
	if len(m.Subjects) > 0 {
		ops = append(ops, PatchOp{Op: "add", Path: "/subject", Value: m.Subjects})
	}
	return c.PatchMetadata(ctx, item, ops)
}

// PatchMetadata sends one JSON-Patch to an item's metadata, at reduced
// priority (X-Accept-Reduced-Priority) rather than being refused. A patch
// that changes nothing counts as success. Errors never include the
// response body or the form.
func (c *Client) PatchMetadata(ctx context.Context, item string, ops []PatchOp) (string, error) {
	if !ValidIdentifier(item) || len(ops) == 0 {
		return "", errors.New("invalid Archive.org metadata update")
	}
	endpoint, err := url.Parse(c.metadataEndpoint + "/" + item)
	if err != nil || !c.trusted(endpoint) {
		return "", errors.New("untrusted Archive.org metadata endpoint")
	}
	patch, err := json.Marshal(ops)
	if err != nil {
		return "", errors.New("invalid Archive.org metadata update")
	}
	form := url.Values{"-target": {"metadata"}, "-patch": {string(patch)}, "access": {c.access}, "secret": {c.secret}}.Encode()
	if len(form) > 64*1024 {
		return "", errors.New("the Archive.org metadata update is too large")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), strings.NewReader(form))
	if err != nil {
		return "", errors.New("invalid Archive.org metadata update")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("X-Accept-Reduced-Priority", "1")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("Archive.org metadata update transport failed")
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	var result struct {
		Success bool        `json:"success"`
		TaskID  json.Number `json:"task_id"`
		Error   string      `json:"error"`
	}
	_ = json.Unmarshal(data, &result)
	message := strings.ToLower(result.Error)
	switch code := resp.StatusCode; {
	case code == http.StatusOK && result.Success:
		return result.TaskID.String(), nil
	case (code == http.StatusOK || code == http.StatusBadRequest) && strings.Contains(message, "no changes"):
		return "", nil
	case code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable:
		after := retryAfter(resp.Header, time.Now())
		if after == 0 {
			after = 60 * time.Second
		}
		return "", &RetryError{After: after, Reason: "rate_limited"}
	case code == http.StatusNotFound || strings.Contains(message, "not found") || strings.Contains(message, "does not exist"):
		return "", ErrItemMissing
	case code == http.StatusUnauthorized:
		return "", fmt.Errorf("%w for this item", ErrAuth)
	case code == http.StatusForbidden:
		// The keys work for other items; this one is refused.
		return "", ErrForbidden
	case code >= 300 && code < 400:
		return "", fmt.Errorf("Archive.org metadata update returned HTTP %d", code)
	case code == http.StatusOK:
		return "", &RejectedError{Status: code}
	case code >= 400 && code < 500:
		return "", &RejectedError{Status: code}
	default:
		return "", fmt.Errorf("Archive.org metadata update returned HTTP %d", code)
	}
}

// CheckLimit asks IA-S3 whether uploads to the item are likely to be
// refused (over_limit). Only over_limit is read; the "detail" object is
// undocumented and may change.
func (c *Client) CheckLimit(ctx context.Context, item string) (bool, error) {
	if !ValidIdentifier(item) {
		return true, errors.New("invalid Archive.org item")
	}
	endpoint, err := url.Parse(c.endpoint + "/?check_limit=1&accesskey=" + url.QueryEscape(c.access) + "&bucket=" + url.QueryEscape(item))
	if err != nil || !c.trusted(endpoint) {
		return true, errors.New("untrusted Archive.org endpoint")
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	resp, data, err := c.get(ctx, endpoint, 64*1024)
	if err != nil {
		return true, err
	}
	var result struct {
		OverLimit *int `json:"over_limit"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(data, &result) != nil || result.OverLimit == nil {
		return true, errors.New("Archive.org check_limit gave no usable answer")
	}
	return *result.OverLimit != 0, nil
}

// SearchHit is an item found by its oasa-source field.
type SearchHit struct {
	Identifier string
	Start, End time.Time
	Coverage   float64
	AudioMD5   string
}

var sourcePattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// SearchSource finds items whose oasa-source equals source (the hex SHA-256
// of a normalised stream URL) through the scrape API, falling back to
// advancedsearch. Whether custom fields are searchable is not verified;
// callers treat an error as "unknown".
func (c *Client) SearchSource(ctx context.Context, source string) ([]SearchHit, error) {
	if !sourcePattern.MatchString(source) {
		return nil, errors.New("invalid source")
	}
	fields := "identifier,oasa-start,oasa-end,oasa-coverage,oasa-audio-md5"
	query := "oasa-source:" + source
	scrape, err := url.Parse(c.searchEndpoint + "?" + url.Values{"fields": {fields}, "q": {query}, "count": {"100"}}.Encode())
	if err == nil && c.trusted(scrape) {
		if hits, err := c.search(ctx, scrape, "items"); err == nil {
			return hits, nil
		}
	}
	values := url.Values{"q": {query}, "rows": {"100"}, "output": {"json"}}
	for _, f := range strings.Split(fields, ",") {
		values.Add("fl[]", f)
	}
	advanced, err := url.Parse(c.advancedEndpoint + "?" + values.Encode())
	if err != nil || !c.trusted(advanced) {
		return nil, errors.New("untrusted Archive.org search endpoint")
	}
	return c.search(ctx, advanced, "response")
}

func (c *Client) search(ctx context.Context, endpoint *url.URL, shape string) ([]SearchHit, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, data, err := c.get(ctx, endpoint, 4*1024*1024)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Archive.org search returned HTTP %d", resp.StatusCode)
	}
	var docs []map[string]any
	if shape == "items" {
		var body struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(data, &body); err != nil || body.Items == nil {
			return nil, errors.New("invalid Archive.org search response")
		}
		docs = body.Items
	} else {
		var body struct {
			Response struct {
				Docs []map[string]any `json:"docs"`
			} `json:"response"`
		}
		if err := json.Unmarshal(data, &body); err != nil || body.Response.Docs == nil {
			return nil, errors.New("invalid Archive.org search response")
		}
		docs = body.Response.Docs
	}
	str := func(v any) string {
		switch t := v.(type) {
		case string:
			return t
		case []any:
			if len(t) > 0 {
				s, _ := t[0].(string)
				return s
			}
		case float64:
			return strconv.FormatFloat(t, 'f', -1, 64)
		}
		return ""
	}
	var hits []SearchHit
	for _, doc := range docs {
		hit := SearchHit{Identifier: str(doc["identifier"]), AudioMD5: strings.ToLower(str(doc["oasa-audio-md5"]))}
		if !ValidIdentifier(hit.Identifier) {
			continue
		}
		hit.Start, _ = time.Parse(time.RFC3339, str(doc["oasa-start"]))
		hit.End, _ = time.Parse(time.RFC3339, str(doc["oasa-end"]))
		hit.Coverage, _ = strconv.ParseFloat(str(doc["oasa-coverage"]), 64)
		hits = append(hits, hit)
	}
	return hits, nil
}
