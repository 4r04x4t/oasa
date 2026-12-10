package streamfind

import (
	"context"
	"net/http"
	"strings"
)

// HostWaiter delays a request until the host's request rate allows it;
// internal/limits.Hosts implements it and is shared by every fetcher.
type HostWaiter interface {
	Wait(ctx context.Context, host string) error
}

type noHostLimitKey struct{}

// WithoutHostLimit marks requests that read a stream the operator chose to
// follow (for example the HLS playlist and segments read for ID3 titles)
// rather than scraping a web page, so the per-host rate does not apply.
func WithoutHostLimit(ctx context.Context) context.Context {
	return context.WithValue(ctx, noHostLimitKey{}, true)
}

// hostLimited applies the fetcher's per-host rate to every request,
// redirects included.
type hostLimited struct {
	f    *Fetcher
	next http.RoundTripper
}

func (t hostLimited) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.f.Hosts != nil && req.Context().Value(noHostLimitKey{}) == nil {
		if err := t.f.Hosts.Wait(req.Context(), strings.ToLower(req.URL.Hostname())); err != nil {
			if req.Body != nil {
				req.Body.Close()
			}
			return nil, err
		}
	}
	return t.next.RoundTrip(req)
}

// parallel is the number of simultaneous candidate probes.
func (f *Finder) parallel() int {
	if f.Parallel > 0 {
		return f.Parallel
	}
	return parallelProbes
}
