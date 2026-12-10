package observer

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"onlineaudiostreamarchiver/internal/streamfind"
	"onlineaudiostreamarchiver/internal/useragent"
)

// DefaultUserAgent is sent when neither the server nor the global scraper
// setting names one.
const DefaultUserAgent = "oasa-observer/1.0"

// ErrInvalidBaseURL is returned for an address that cannot be observed.
var ErrInvalidBaseURL = errors.New("invalid server address")

var centovaUser = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// shoutcastStreamPath is SHOUTcast v2's listen path, /stream/N/.
var shoutcastStreamPath = regexp.MustCompile(`^/stream/[0-9]{1,4}/?$`)

// statusPageNames are the last path segments of the known status pages; an
// address naming one keeps its directory as the base URL.
var statusPageNames = map[string]bool{"status-json.xsl": true, "status.xsl": true, "statistics": true, "7.html": true}

// NormalizeBaseURL turns what an admin entered (the server, a status page or
// a stream address) into the base URL that is observed, and returns the
// kind when the address itself decides it (Centova's rpc.php, and SHOUTcast
// v2's /stats?sid=N). /admin/ pages and addresses with credentials are
// refused.
//
// A status page address keeps its directory (for a server behind a proxy
// path), and so does an address ending in "/". A stream address (a mount
// such as /live/stream.mp3, SHOUTcast's /stream/1/ or /;) is reduced to the
// server's root, where the status pages are.
func NormalizeBaseURL(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) > 2048 {
		return "", "", ErrInvalidBaseURL
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Opaque != "" {
		return "", "", ErrInvalidBaseURL
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment, u.RawFragment = "", ""
	for _, segment := range strings.Split(u.Path, "/") {
		if strings.EqualFold(segment, "admin") || strings.EqualFold(segment, "admin.cgi") {
			return "", "", ErrInvalidBaseURL
		}
	}
	if strings.HasSuffix(strings.ToLower(u.Path), "/rpc.php") {
		q := u.Query()
		user := q.Get("username")
		if q.Get("m") != "streaminfo.get" || !centovaUser.MatchString(user) {
			return "", "", ErrInvalidBaseURL
		}
		u.RawQuery = url.Values{"m": {"streaminfo.get"}, "username": {user}}.Encode()
		u.RawPath = ""
		return u.String(), KindCentova, nil
	}
	if strings.HasSuffix(u.Path, "/stats") {
		// SHOUTcast v2's one-stream page: the SID chosen is kept.
		sid := u.Query().Get("sid")
		if sid == "" {
			sid = "1"
		}
		if n, err := strconv.Atoi(sid); err != nil || n < 1 || n > 9999 || strconv.Itoa(n) != sid {
			return "", "", ErrInvalidBaseURL
		}
		u.RawQuery, u.ForceQuery, u.RawPath = "sid="+sid, false, ""
		return u.String(), KindShoutcast2SID, nil
	}
	u.RawQuery, u.ForceQuery = "", false
	dir, last := "/", ""
	if i := strings.LastIndex(u.Path, "/"); i >= 0 {
		dir, last = u.Path[:i+1], u.Path[i+1:]
	}
	switch {
	case statusPageNames[strings.ToLower(last)]:
		u.Path = dir
	case last == "" && u.Path != "" && !shoutcastStreamPath.MatchString(u.Path):
		// An address ending in "/" is taken as the base itself.
	default:
		u.Path = "/"
	}
	u.RawPath = ""
	return u.String(), "", nil
}

// addressKind is the kind the base URL itself decides, or "".
func addressKind(base string) string {
	_, kind, err := NormalizeBaseURL(base)
	if err != nil {
		return ""
	}
	return kind
}

// StatusURL is the status page address of kind under base.
func StatusURL(base, kind string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", ErrInvalidBaseURL
	}
	if kind == KindCentova {
		return u.String(), nil
	}
	if kind == KindShoutcast2SID && strings.HasSuffix(u.Path, "/stats") {
		sid := u.Query().Get("sid")
		if sid == "" {
			sid = "1"
		}
		u.RawQuery = "sid=" + url.QueryEscape(sid) + "&json=1"
		return u.String(), nil
	}
	u.RawQuery = ""
	path := strings.TrimSuffix(u.Path, "/") + "/"
	switch kind {
	case KindIcecastJSON:
		u.Path = path + "status-json.xsl"
	case KindIcecastHTML:
		u.Path = path + "status.xsl"
	case KindShoutcast2:
		u.Path, u.RawQuery = path+"statistics", "json=1"
	case KindShoutcast2SID:
		u.Path, u.RawQuery = path+"stats", "sid=1&json=1"
	case KindShoutcast1:
		u.Path = path + "7.html"
	default:
		return "", fmt.Errorf("unknown status kind %q", kind)
	}
	return u.String(), nil
}

// Getter reads status pages; *streamfind.Fetcher implements it with the
// stream finder's address checks and timeouts.
type Getter interface {
	GetStatus(context.Context, streamfind.StatusRequest) (*streamfind.StatusResponse, error)
}

// EffectiveUserAgent applies the precedence: the server's own User-Agent,
// then the global scraper User-Agent (OASA_SCRAPER_USER_AGENT), then
// oasa-observer/1.0. Invalid values are skipped.
func EffectiveUserAgent(server, global string) string {
	for _, ua := range []string{server, global} {
		if ua = strings.TrimSpace(ua); ua != "" && useragent.Valid(ua) {
			return ua
		}
	}
	return DefaultUserAgent
}

// Result is one read of a server's status. BaseURL is the address that was
// read; RecordResult stores nothing when the server's address has changed
// since.
type Result struct {
	Kind         string
	BaseURL      string
	Mounts       []Mount
	NotModified  bool
	ETag         string
	LastModified string
}

// ShoutcastV1UserAgent is sent for SHOUTcast v1's /7.html instead of the
// default User-Agent: that server sends its HTML pages only to clients whose
// User-Agent contains "Mozilla", and audio to all others. It still names
// OASA. A User-Agent set by the admin is sent unchanged.
const ShoutcastV1UserAgent = "Mozilla/5.0 (compatible; oasa-observer/1.0)"

// Fetch reads and parses the status of base. With kind "auto" (or "") it
// tries each known status page in turn and returns the first that lists
// mounts, or else the first that parses with none. A base URL that decides
// its kind itself (Centova, SHOUTcast v2 /stats?sid=N) is always read as
// that kind.
func Fetch(ctx context.Context, getter Getter, base, kind, ua, etag, lastModified string) (Result, error) {
	baseURL, err := url.Parse(base)
	if err != nil {
		return Result{}, ErrInvalidBaseURL
	}
	if fixed := addressKind(base); fixed != "" && fixed != kind {
		kind, etag, lastModified = fixed, "", ""
	}
	kinds := []string{kind}
	if kind == "" || kind == KindAuto {
		kinds = Kinds
		etag, lastModified = "", ""
	}
	var firstErr error
	var empty *Result
	audio := 0
	for _, k := range kinds {
		statusURL, err := StatusURL(base, k)
		if err != nil {
			return Result{}, err
		}
		agent := ua
		if k == KindShoutcast1 && agent == DefaultUserAgent {
			agent = ShoutcastV1UserAgent
		}
		resp, err := getter.GetStatus(ctx, streamfind.StatusRequest{URL: statusURL, UserAgent: agent, ETag: etag, LastModified: lastModified})
		if errors.Is(err, streamfind.ErrBlockedAddress) || errors.Is(err, streamfind.ErrInvalidInput) || ctx.Err() != nil {
			if err == nil {
				err = ctx.Err()
			}
			return Result{}, err
		}
		if err == nil && resp.NotModified {
			return Result{Kind: k, BaseURL: base, NotModified: true, ETag: etag, LastModified: lastModified}, nil
		}
		if err == nil {
			var mounts []Mount
			mounts, err = Parse(k, baseURL, resp.Body)
			if err == nil {
				result := Result{Kind: k, BaseURL: base, Mounts: mounts, ETag: resp.ETag, LastModified: resp.LastModified}
				if len(mounts) > 0 || len(kinds) == 1 {
					return result, nil
				}
				// An empty page may be the wrong kind (a web site that
				// mentions Icecast); a later kind that lists mounts wins.
				if empty == nil {
					empty = &result
				}
				continue
			}
		}
		if errors.Is(err, streamfind.ErrNotStatusPage) {
			audio++
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if empty != nil {
		return *empty, nil
	}
	if len(kinds) > 1 {
		if audio == len(kinds) {
			// Every address answered with audio: say so, it may be helped
			// by a browser-like User-Agent.
			return Result{}, firstErr
		}
		return Result{}, ErrNoStatusPage
	}
	return Result{}, firstErr
}

// ErrNoStatusPage means no known public status page was found.
var ErrNoStatusPage = errors.New("no public Icecast or SHOUTcast status page was found")
