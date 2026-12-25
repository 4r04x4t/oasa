package streamfind

import (
	"context"
	"net/http"
	"testing"
)

type panickingTransport struct{}

func (panickingTransport) RoundTrip(*http.Request) (*http.Response, error) { panic("broken answer") }

func TestFinderGoesOnAfterAPanickingProbe(t *testing.T) {
	f := &Finder{Fetcher: NewFetcher(true)}
	f.Fetcher.client = &http.Client{Transport: panickingTransport{}}
	got := f.verifyAll(context.Background(), []found{{URL: "http://example.invalid/one"}, {URL: "http://example.invalid/two"}}, "", "")
	if len(got) != 0 {
		t.Fatalf("candidates from probes that panicked: %v", got)
	}
}
