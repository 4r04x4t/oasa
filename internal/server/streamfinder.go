package server

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"onlineaudiostreamarchiver/internal/streamfind"
)

// findStream scans a station web page or searches the configured
// directories. It is admin-only like every non-GET API call, runs one search
// at a time, and never stores what it finds; the operator copies a result
// into the station form.
func (s *Server) findStream(w http.ResponseWriter, r *http.Request) {
	if s.StreamFinder == nil {
		failure(w, http.StatusServiceUnavailable, "A stream-kereső ki van kapcsolva")
		return
	}
	var request struct {
		PageURL string `json:"page_url"`
		Query   string `json:"query"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Érvénytelen kérés")
		return
	}
	request.PageURL, request.Query = strings.TrimSpace(request.PageURL), strings.TrimSpace(request.Query)
	if (request.PageURL == "") == (request.Query == "") {
		failure(w, http.StatusBadRequest, "Adjon meg egy weboldalt vagy egy keresett nevet")
		return
	}
	if !s.finderBusy.CompareAndSwap(false, true) {
		failure(w, http.StatusTooManyRequests, "Már fut egy keresés; várjon, amíg befejeződik")
		return
	}
	defer s.finderBusy.Store(false)
	var (
		result streamfind.Result
		err    error
	)
	if request.PageURL != "" {
		result, err = s.StreamFinder.FromPage(r.Context(), request.PageURL)
	} else {
		if len(s.StreamFinder.Directories) == 0 {
			jsonResponse(w, http.StatusOK, streamfind.Result{Candidates: []streamfind.Candidate{},
				Links: streamfind.ManualLinks(request.Query), Notes: []string{"A címtárkeresés ki van kapcsolva."}})
			return
		}
		result, err = s.StreamFinder.Search(r.Context(), request.Query)
	}
	if err != nil {
		if errors.Is(err, streamfind.ErrBlockedAddress) {
			failure(w, http.StatusBadRequest, "A cím helyi vagy privát hálózatra mutat; biztonsági okból nem olvassuk be")
			return
		}
		if errors.Is(err, streamfind.ErrInvalidInput) {
			failure(w, http.StatusBadRequest, "Érvénytelen cím vagy túl rövid keresés")
			return
		}
		log.Printf("stream finder: %v", err)
		failure(w, http.StatusBadGateway, "A keresés nem sikerült; ellenőrizze a címet vagy próbálja később")
		return
	}
	jsonResponse(w, http.StatusOK, result)
}
