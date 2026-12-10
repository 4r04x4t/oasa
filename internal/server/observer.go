package server

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/streamfind"
)

// ObserverControl connects the "Observed servers" API and the bot to the
// observer (icecast-observer).
type ObserverControl struct {
	// Service polls the servers; nil when OASA_OBSERVER is off, in which
	// case servers can still be managed but are not polled.
	Service *observer.Service
	// Getter reads status pages for the stream finder's "Show all mounts on
	// this server"; nil disables it.
	Getter observer.Getter
	// GlobalUserAgent returns OASA_SCRAPER_USER_AGENT.
	// TODO(merge): wire it to the epg feature's global scraper setting.
	GlobalUserAgent func() string
	// CreateTitleOnlyStation creates a metadata-only station (capture
	// 'metadata') for an observed mount inside tx and returns its ID; nil
	// means this build has no metadata-only stations and "Collect titles
	// only" is unavailable.
	// TODO(merge): metadata-dynamics provides capture='metadata'; create the
	// station with it, auto_start on, and the mount's listen URL.
	CreateTitleOnlyStation func(ctx context.Context, tx *sql.Tx, mount observer.StoredMount, name, slug string) (int64, error)
	// StatusTitleMissing is told when a title_source=status station's mount
	// has no title in its status (true) or has one again (false), so its
	// tracker can fall back to the stream-based path with audio to the null
	// output.
	// TODO(merge): metadata-dynamics' metadata-only tracker implements it.
	StatusTitleMissing func(stationID int64, missing bool)
	busy               atomic.Bool
	sparkMu            sync.Mutex
	sparks             map[int64]sparkEntry
}

func (c *ObserverControl) globalUA() string {
	if c == nil || c.GlobalUserAgent == nil {
		return ""
	}
	return c.GlobalUserAgent()
}

// ObserverTitleSink writes the titles of linked stations into the normal
// metadata change store.
type ObserverTitleSink struct {
	DB      *sql.DB
	Control *ObserverControl
	mu      sync.Mutex
	// since is when each station's status titles became continuous; a
	// repeated title within that span is not stored twice.
	since   map[int64]time.Time
	missing map[int64]bool
}

// ObservedTitle stores one title change. TODO(merge): pass the source
// "icecast-status" and use metadata-dynamics' artist/title split and change
// rules once the change store has them.
func (k *ObserverTitleSink) ObservedTitle(ctx context.Context, e observer.TitleEvent) error {
	k.mu.Lock()
	if k.since == nil {
		k.since, k.missing = map[int64]time.Time{}, map[int64]bool{}
	}
	if e.Missing {
		changed := !k.missing[e.StationID]
		k.missing[e.StationID] = true
		delete(k.since, e.StationID)
		k.mu.Unlock()
		if changed && k.Control != nil && k.Control.StatusTitleMissing != nil {
			k.Control.StatusTitleMissing(e.StationID, true)
		}
		return nil
	}
	wasMissing := k.missing[e.StationID]
	delete(k.missing, e.StationID)
	since, ok := k.since[e.StationID]
	if !ok {
		since = e.At
		k.since[e.StationID] = since
	}
	k.mu.Unlock()
	if wasMissing && k.Control != nil && k.Control.StatusTitleMissing != nil {
		k.Control.StatusTitleMissing(e.StationID, false)
	}
	track := metadata.Track{Raw: e.Title, Title: e.Title}
	if artist, title, found := strings.Cut(e.Title, " - "); found && strings.TrimSpace(artist) != "" && strings.TrimSpace(title) != "" {
		track.Artist, track.Title = strings.TrimSpace(artist), strings.TrimSpace(title)
	}
	_, err := metadata.Store(ctx, k.DB, e.StationID, track, e.At, since)
	if err != nil && strings.Contains(err.Error(), "predates") {
		// The stream tracker stored a later title already.
		return nil
	}
	return err
}

func observerFailure(w http.ResponseWriter, err error, fallback string) {
	switch {
	case errors.Is(err, observer.ErrNotFound):
		failure(w, http.StatusNotFound, "Observed server or mount not found")
	case errors.Is(err, observer.ErrDuplicate), errors.Is(err, observer.ErrDeclared):
		failure(w, http.StatusConflict, err.Error())
	case errors.Is(err, observer.ErrInvalidAddress), errors.Is(err, observer.ErrInvalidInterval),
		errors.Is(err, observer.ErrInvalidLabel), errors.Is(err, observer.ErrInvalidUserAgent):
		failure(w, http.StatusBadRequest, err.Error())
	default:
		log.Printf("observer: %v", err)
		failure(w, http.StatusInternalServerError, fallback)
	}
}

// observerAPI serves /api/observer/…: logged-in users read, admins change
// (ServeHTTP already refuses non-GET requests from other users).
func (s *Server) observerAPI(w http.ResponseWriter, r *http.Request, user User) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/observer"), "/"), "/")
	if len(parts) == 1 && parts[0] == "" {
		parts = nil
	}
	id := int64(0)
	if len(parts) >= 2 {
		var err error
		id, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil || id < 1 || strconv.FormatInt(id, 10) != parts[1] {
			failure(w, http.StatusBadRequest, "Invalid ID")
			return
		}
	}
	get := r.Method == http.MethodGet || r.Method == http.MethodHead
	switch {
	case len(parts) == 0 && get:
		s.observerOverview(w, r, user)
	case len(parts) == 1 && parts[0] == "servers" && r.Method == http.MethodPost:
		s.saveObservedServer(w, r, 0)
	case len(parts) == 1 && parts[0] == "discover" && r.Method == http.MethodPost:
		s.discoverMounts(w, r)
	case len(parts) == 2 && parts[0] == "servers" && r.Method == http.MethodPost:
		s.saveObservedServer(w, r, id)
	case len(parts) == 2 && parts[0] == "servers" && r.Method == http.MethodDelete:
		if err := observer.DeleteServer(r.Context(), s.DB, id); err != nil {
			observerFailure(w, err, "The server cannot be removed")
			return
		}
		jsonResponse(w, http.StatusOK, map[string]string{"status": "removed"})
	case len(parts) == 3 && parts[0] == "servers" && parts[2] == "poll" && r.Method == http.MethodPost:
		if _, err := observer.GetServer(r.Context(), s.DB, id); err != nil {
			observerFailure(w, err, "The server cannot be read")
			return
		}
		if s.Observer == nil || s.Observer.Service == nil {
			failure(w, http.StatusServiceUnavailable, "Observing servers is turned off")
			return
		}
		s.Observer.Service.PollNow(id)
		jsonResponse(w, http.StatusAccepted, map[string]string{"status": "accepted"})
	case len(parts) == 3 && parts[0] == "servers" && parts[2] == "mounts" && get:
		s.observedMounts(w, r, id)
	case len(parts) == 2 && parts[0] == "mounts" && get:
		s.observedMount(w, r, id)
	case len(parts) == 3 && parts[0] == "mounts" && parts[2] == "export" && get:
		s.exportObservedMount(w, r, id)
	case len(parts) == 3 && parts[0] == "mounts" && (parts[2] == "link" || parts[2] == "unlink") && r.Method == http.MethodPost:
		s.linkObservedMount(w, r, id, parts[2] == "link")
	case len(parts) == 3 && parts[0] == "mounts" && parts[2] == "collect-titles" && r.Method == http.MethodPost:
		s.collectTitlesOnly(w, r, id)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) observerOverview(w http.ResponseWriter, r *http.Request, user User) {
	servers, err := observer.ListServers(r.Context(), s.DB)
	if err != nil {
		observerFailure(w, err, "The observed servers cannot be read")
		return
	}
	type serverView struct {
		observer.ServerInfo
		NextPoll string `json:"next_poll,omitempty"`
	}
	views := make([]serverView, 0, len(servers))
	for _, server := range servers {
		view := serverView{ServerInfo: server}
		if s.Observer != nil && s.Observer.Service != nil {
			if next := s.Observer.Service.NextPoll(server.ID); !next.IsZero() {
				view.NextPoll = next.UTC().Format(time.RFC3339)
			}
		}
		views = append(views, view)
	}
	jsonResponse(w, http.StatusOK, map[string]any{
		"polling":    s.Observer != nil && s.Observer.Service != nil,
		"can_edit":   user.Role == "admin",
		"title_only": s.Observer != nil && s.Observer.CreateTitleOnlyStation != nil,
		"discover":   s.Observer != nil && s.Observer.Getter != nil,
		"servers":    views,
	})
}

func (s *Server) saveObservedServer(w http.ResponseWriter, r *http.Request, id int64) {
	var request observer.ServerSettings
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid server details")
		return
	}
	if err := request.Normalize(); err != nil {
		observerFailure(w, err, "The server cannot be saved")
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The server cannot be saved")
		return
	}
	defer tx.Rollback()
	status := http.StatusOK
	if id == 0 {
		id, err = observer.CreateServer(r.Context(), tx, request, s.clock())
		status = http.StatusCreated
	} else {
		err = observer.UpdateServer(r.Context(), tx, id, request)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		observerFailure(w, err, "The server cannot be saved")
		return
	}
	if s.Observer != nil && s.Observer.Service != nil && request.Enabled {
		s.Observer.Service.PollNow(id)
	}
	jsonResponse(w, status, map[string]any{"id": id, "base_url": request.BaseURL})
}

// sparkBuckets is how many points a listeners sparkline has.
const sparkBuckets = 96

// sparkCacheAge is how long a server's sparklines are reused: the mount
// table is refreshed every 30 seconds, but one sparkline point spans 30
// minutes, so the open tabs need not each aggregate 48 hours of samples.
const sparkCacheAge = time.Minute

type sparkEntry struct {
	at     time.Time
	sparks map[int64][][2]int64
}

type mountView struct {
	observer.StoredMount
	Spark [][2]int64 `json:"spark"`
}

// mountViews adds the 48-hour listeners sparkline to each mount. With
// serverID set the sparklines of all its mounts are aggregated in one query
// and cached briefly; otherwise each mount is aggregated on its own.
func (s *Server) mountViews(ctx context.Context, serverID int64, mounts []observer.StoredMount) ([]mountView, error) {
	now := s.clock()
	from := now.Add(-observer.RawSampleAge)
	span := (now.Unix() - from.Unix() + sparkBuckets - 1) / sparkBuckets
	var sparks map[int64][][2]int64
	if serverID != 0 && s.Observer != nil {
		s.Observer.sparkMu.Lock()
		defer s.Observer.sparkMu.Unlock()
		if entry, ok := s.Observer.sparks[serverID]; ok && now.Sub(entry.at) >= 0 && now.Sub(entry.at) < sparkCacheAge {
			sparks = entry.sparks
		}
	}
	if sparks == nil && serverID != 0 {
		var err error
		if sparks, err = observer.ListenerSparks(ctx, s.DB, serverID, 0, from, span); err != nil {
			return nil, err
		}
		if s.Observer != nil {
			if s.Observer.sparks == nil {
				s.Observer.sparks = map[int64]sparkEntry{}
			}
			for id, entry := range s.Observer.sparks {
				if now.Sub(entry.at) >= sparkCacheAge {
					delete(s.Observer.sparks, id)
				}
			}
			s.Observer.sparks[serverID] = sparkEntry{at: now, sparks: sparks}
		}
	}
	views := make([]mountView, 0, len(mounts))
	for _, m := range mounts {
		spark := sparks[m.ID]
		if serverID == 0 {
			one, err := observer.ListenerSparks(ctx, s.DB, m.ServerID, m.ID, from, span)
			if err != nil {
				return nil, err
			}
			spark = one[m.ID]
		}
		if spark == nil {
			spark = [][2]int64{}
		}
		views = append(views, mountView{StoredMount: m, Spark: spark})
	}
	return views, nil
}

// maxListedMounts bounds the mount table; offline mounts are listed last.
const maxListedMounts = 1000

func (s *Server) observedMounts(w http.ResponseWriter, r *http.Request, id int64) {
	server, err := observer.GetServer(r.Context(), s.DB, id)
	if err != nil {
		observerFailure(w, err, "The mounts cannot be read")
		return
	}
	mounts, err := observer.ListMounts(r.Context(), s.DB, id, maxListedMounts, 0)
	if err != nil {
		observerFailure(w, err, "The mounts cannot be read")
		return
	}
	views, err := s.mountViews(r.Context(), id, mounts)
	if err != nil {
		observerFailure(w, err, "The mounts cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"server": server, "mounts": views,
		"groups": groupViews(views), "spark_hours": int(observer.RawSampleAge.Hours())})
}

// groupViews groups the mount IDs by channel name, bitrate variants side by
// side.
func groupViews(views []mountView) []map[string]any {
	plain := make([]observer.Mount, len(views))
	byKey := map[string]int64{}
	for i, v := range views {
		plain[i] = v.Mount
		byKey[v.Mount.Mount] = v.ID
	}
	var out []map[string]any
	for _, g := range observer.GroupMounts(plain) {
		ids := make([]int64, 0, len(g.Variants))
		for _, m := range g.Variants {
			ids = append(ids, byKey[m.Mount])
		}
		out = append(out, map[string]any{"channel": g.Channel, "mount_ids": ids})
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out
}

func (s *Server) observedMount(w http.ResponseWriter, r *http.Request, id int64) {
	m, err := observer.GetMount(r.Context(), s.DB, id)
	if err != nil {
		observerFailure(w, err, "The mount cannot be read")
		return
	}
	views, err := s.mountViews(r.Context(), 0, []observer.StoredMount{m})
	if err != nil {
		observerFailure(w, err, "The mount cannot be read")
		return
	}
	titles, err := observer.Titles(r.Context(), s.DB, id, time.Unix(0, 0), 50, 0)
	if err != nil {
		observerFailure(w, err, "The mount cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"mount": views[0], "titles": titles})
}

func (s *Server) exportObservedMount(w http.ResponseWriter, r *http.Request, id int64) {
	m, err := observer.GetMount(r.Context(), s.DB, id)
	if err != nil {
		observerFailure(w, err, "The mount cannot be read")
		return
	}
	what, format := r.URL.Query().Get("what"), r.URL.Query().Get("format")
	if (what != "samples" && what != "titles") || (format != "csv" && format != "json") {
		failure(w, http.StatusBadRequest, "Choose samples or titles, as CSV or JSON")
		return
	}
	const limit = 500000
	var header []string
	var records [][]string
	var value any
	if what == "samples" {
		samples, err := observer.Samples(r.Context(), s.DB, id, time.Unix(0, 0), limit)
		if err != nil {
			observerFailure(w, err, "The export cannot be made")
			return
		}
		value = samples
		header = []string{"time_utc", "listeners", "average", "resolution"}
		for _, sample := range samples {
			resolution := "poll"
			if sample.Hourly {
				resolution = "hour"
			}
			records = append(records, []string{time.Unix(sample.At, 0).UTC().Format(time.RFC3339), strconv.Itoa(sample.Listeners),
				strconv.FormatFloat(sample.Average, 'f', 2, 64), resolution})
		}
	} else {
		titles, err := observer.Titles(r.Context(), s.DB, id, time.Unix(0, 0), limit, 0)
		if err != nil {
			observerFailure(w, err, "The export cannot be made")
			return
		}
		value = titles
		header = []string{"time_utc", "title"}
		for i := len(titles) - 1; i >= 0; i-- {
			records = append(records, []string{time.Unix(titles[i].At, 0).UTC().Format(time.RFC3339), csvSafe(titles[i].Title)})
		}
	}
	name := fmt.Sprintf("observed-%d-%s.%s", id, what, format)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	if format == "json" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{"mount": m.Mount.Mount, "listen_url": m.ListenURL, "name": m.Name, what: value})
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	out := csv.NewWriter(w)
	_ = out.Write(header)
	_ = out.WriteAll(records)
}

// csvSafe keeps spreadsheet programs from running a title as a formula.
func csvSafe(value string) string {
	if value != "" && strings.ContainsRune("=+-@\t\r", rune(value[0])) {
		return "'" + value
	}
	return value
}

func (s *Server) linkObservedMount(w http.ResponseWriter, r *http.Request, mountID int64, link bool) {
	var request struct {
		StationID   int64  `json:"station_id"`
		TitleSource string `json:"title_source"`
	}
	if decodeJSON(w, r, &request) != nil || request.StationID < 1 {
		failure(w, http.StatusBadRequest, "Invalid station")
		return
	}
	if !link {
		if err := observer.RemoveLink(r.Context(), s.DB, request.StationID, mountID); err != nil {
			observerFailure(w, err, "The link cannot be removed")
			return
		}
		jsonResponse(w, http.StatusOK, map[string]string{"status": "unlinked"})
		return
	}
	if request.TitleSource == "" {
		request.TitleSource = "stream"
	}
	if request.TitleSource != "stream" && request.TitleSource != "status" {
		failure(w, http.StatusBadRequest, "Invalid title source")
		return
	}
	if err := observer.SetLink(r.Context(), s.DB, request.StationID, mountID, request.TitleSource, s.clock()); err != nil {
		observerFailure(w, err, "The link cannot be saved")
		return
	}
	// The current title starts the station's status titles at once instead
	// of at the next change.
	if s.Observer != nil && s.Observer.Service != nil && s.Observer.Service.Sink != nil {
		if m, err := observer.GetMount(r.Context(), s.DB, mountID); err == nil && m.Online {
			event := observer.TitleEvent{StationID: request.StationID, MountID: mountID, TitleSource: request.TitleSource,
				Title: m.Title, Missing: m.Title == "", At: s.clock()}
			if event.Missing && request.TitleSource != "status" {
				event = observer.TitleEvent{}
			}
			if event.StationID != 0 {
				if err := s.Observer.Service.Sink.ObservedTitle(r.Context(), event); err != nil {
					log.Printf("observer: station %d title: %v", request.StationID, err)
				}
			}
		}
	}
	jsonResponse(w, http.StatusOK, map[string]string{"status": "linked"})
}

func (s *Server) collectTitlesOnly(w http.ResponseWriter, r *http.Request, mountID int64) {
	var request struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid station details")
		return
	}
	if s.Observer == nil || s.Observer.CreateTitleOnlyStation == nil {
		failure(w, http.StatusNotImplemented, "Collecting titles only needs metadata-only stations, which this build does not have")
		return
	}
	request.Name = strings.TrimSpace(request.Name)
	if request.Name == "" || len(request.Name) > 200 || !stationSlug.MatchString(request.Slug) {
		failure(w, http.StatusBadRequest, "Invalid station details")
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be saved")
		return
	}
	defer tx.Rollback()
	m, err := observer.GetMount(r.Context(), tx, mountID)
	if err != nil {
		observerFailure(w, err, "The station cannot be saved")
		return
	}
	station, err := s.Observer.CreateTitleOnlyStation(r.Context(), tx, m, request.Name, request.Slug)
	if err == nil {
		err = observer.SetLink(r.Context(), tx, station, mountID, "status", s.clock())
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("observer: title-only station: %v", err)
		failure(w, http.StatusConflict, "The station cannot be saved")
		return
	}
	jsonResponse(w, http.StatusCreated, map[string]any{"id": station})
}

// discoverMounts reads the status page of the server behind a stream
// address once, without storing anything, for the stream finder's "Show
// all mounts on this server". Station User-Agents are not sent; the global
// scraper User-Agent or oasa-observer/1.0 is.
func (s *Server) discoverMounts(w http.ResponseWriter, r *http.Request) {
	if s.Observer == nil || s.Observer.Getter == nil {
		failure(w, http.StatusServiceUnavailable, "The stream finder is turned off")
		return
	}
	var request struct {
		URL string `json:"url"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	base, kind, err := observer.NormalizeBaseURL(request.URL)
	if err != nil {
		failure(w, http.StatusBadRequest, observer.ErrInvalidAddress.Error())
		return
	}
	if kind == "" {
		// Status pages live at the server's root.
		if u, err := url.Parse(base); err == nil {
			u.Path = "/"
			base = u.String()
		}
	}
	if !s.Observer.busy.CompareAndSwap(false, true) {
		failure(w, http.StatusTooManyRequests, "A search is already running; wait until it finishes")
		return
	}
	defer s.Observer.busy.Store(false)
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	result, err := observer.Fetch(ctx, s.Observer.Getter, base, kind, observer.EffectiveUserAgent("", s.Observer.globalUA()), "", "")
	if err != nil {
		switch {
		case errors.Is(err, streamfind.ErrBlockedAddress):
			failure(w, http.StatusBadRequest, "The address points to a local or private network; it is not read, for security")
		case errors.Is(err, observer.ErrNoStatusPage):
			failure(w, http.StatusNotFound, "No public Icecast or SHOUTcast status page was found")
		default:
			log.Printf("observer discovery: %v", err)
			failure(w, http.StatusBadGateway, "The status page could not be read")
		}
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"base_url": base, "kind": result.Kind, "groups": observer.GroupMounts(result.Mounts)})
}
