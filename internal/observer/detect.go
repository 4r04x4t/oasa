package observer

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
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

// NormalizeBaseURL turns what an admin entered (the server, a status page or
// a stream address) into the base URL that is observed, and returns the
// kind when the address itself decides it (Centova's rpc.php). /admin/ pages
// and addresses with credentials are refused.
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
	u.RawQuery, u.ForceQuery = "", false
	if !strings.HasSuffix(u.Path, "/") {
		// The last segment is a status page or a mount: keep its directory.
		if i := strings.LastIndex(u.Path, "/"); i >= 0 {
			u.Path = u.Path[:i+1]
		} else {
			u.Path = "/"
		}
	}
	if u.Path == "" {
		u.Path = "/"
	}
	u.RawPath = ""
	return u.String(), "", nil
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

// Result is one read of a server's status.
type Result struct {
	Kind         string
	Mounts       []Mount
	NotModified  bool
	ETag         string
	LastModified string
}

// Fetch reads and parses the status of base. With kind "auto" (or "") it
// tries each known status page in turn and returns the first that parses.
func Fetch(ctx context.Context, getter Getter, base, kind, ua, etag, lastModified string) (Result, error) {
	baseURL, err := url.Parse(base)
	if err != nil {
		return Result{}, ErrInvalidBaseURL
	}
	kinds := []string{kind}
	if kind == "" || kind == KindAuto {
		kinds = Kinds
		etag, lastModified = "", ""
	}
	var firstErr error
	for _, k := range kinds {
		statusURL, err := StatusURL(base, k)
		if err != nil {
			return Result{}, err
		}
		resp, err := getter.GetStatus(ctx, streamfind.StatusRequest{URL: statusURL, UserAgent: ua, ETag: etag, LastModified: lastModified})
		if errors.Is(err, streamfind.ErrBlockedAddress) || errors.Is(err, streamfind.ErrInvalidInput) || ctx.Err() != nil {
			if err == nil {
				err = ctx.Err()
			}
			return Result{}, err
		}
		if err == nil && resp.NotModified {
			return Result{Kind: k, NotModified: true, ETag: etag, LastModified: lastModified}, nil
		}
		if err == nil {
			var mounts []Mount
			mounts, err = Parse(k, baseURL, resp.Body)
			if err == nil {
				return Result{Kind: k, Mounts: mounts, ETag: resp.ETag, LastModified: resp.LastModified}, nil
			}
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if len(kinds) > 1 {
		return Result{}, ErrNoStatusPage
	}
	return Result{}, firstErr
}

// ErrNoStatusPage means no known public status page was found.
var ErrNoStatusPage = errors.New("no public Icecast or SHOUTcast status page was found")
