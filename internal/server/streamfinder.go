package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/streamfind"
	"onlineaudiostreamarchiver/internal/useragent"
)

// findStream scans a station web page or searches the configured
// directories. It is admin-only like every non-GET API call, runs one search
// at a time, and never stores what it finds; the operator copies a result
// into the station form.
func (s *Server) findStream(w http.ResponseWriter, r *http.Request) {
	if s.StreamFinder == nil {
		failure(w, http.StatusServiceUnavailable, "The stream finder is turned off")
		return
	}
	var request struct {
		PageURL   string `json:"page_url"`
		Query     string `json:"query"`
		UserAgent string `json:"user_agent"`
		// Offset checks the next batch of an earlier result's addresses.
		Offset int `json:"offset"`
		// HintURL is the station's web page, used to rank directory hits.
		HintURL string `json:"hint_url"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	request.PageURL, request.Query = strings.TrimSpace(request.PageURL), strings.TrimSpace(request.Query)
	if (request.PageURL == "") == (request.Query == "") {
		failure(w, http.StatusBadRequest, "Enter a web page or a name to search for")
		return
	}
	// The station form's User-Agent is used for the station page and the
	// candidate streams, never for the directory APIs.
	ua, err := useragent.Normalize(request.UserAgent)
	if err != nil {
		failure(w, http.StatusBadRequest, invalidUserAgent)
		return
	}
	if request.Offset < 0 || request.Offset > 5000 || len(request.HintURL) > 2048 {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	opts := streamfind.Options{UserAgent: ua, Offset: request.Offset, Hint: strings.TrimSpace(request.HintURL)}
	// One search runs at a time; a second one waits briefly for its turn
	// instead of failing at once.
	if !s.acquireFinder(r.Context()) {
		w.Header().Set("Retry-After", "10")
		failure(w, http.StatusTooManyRequests, "A search is already running; wait until it finishes")
		return
	}
	defer s.finderBusy.Store(false)
	var result streamfind.Result
	if request.PageURL != "" {
		result, err = s.StreamFinder.FromPage(r.Context(), request.PageURL, opts)
	} else {
		if len(s.StreamFinder.Directories) == 0 {
			jsonResponse(w, http.StatusOK, streamfind.Result{Candidates: []streamfind.Candidate{},
				Links: streamfind.ManualLinks(request.Query), Notes: []string{"Directory search is turned off."}})
			return
		}
		result, err = s.StreamFinder.Search(r.Context(), request.Query, opts)
	}
	if err != nil {
		if errors.Is(err, streamfind.ErrBlockedAddress) {
			failure(w, http.StatusBadRequest, "The address points to a local or private network; it is not read, for security")
			return
		}
		if errors.Is(err, streamfind.ErrInvalidInput) {
			failure(w, http.StatusBadRequest, "Invalid address or search text too short")
			return
		}
		log.Printf("stream finder: %v", err)
		failure(w, http.StatusBadGateway, "The search failed; check the address or try again later")
		return
	}
	jsonResponse(w, http.StatusOK, result)
}

// finderWait is how long a stream finder request waits for a running one.
var finderWait = 30 * time.Second

func (s *Server) acquireFinder(ctx context.Context) bool {
	deadline := time.Now().Add(finderWait)
	for !s.finderBusy.CompareAndSwap(false, true) {
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
	return true
}
