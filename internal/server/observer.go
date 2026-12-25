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
	"unicode/utf8"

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
	// GlobalUserAgent returns OASA_SCRAPER_USER_AGENT ("" when unset).
	GlobalUserAgent func() string
	// CreateTitleOnlyStation creates a metadata-only station (capture
	// 'metadata') for an observed mount inside tx and returns its ID; nil
	// means "Collect titles only" is unavailable. Main sets it to
	// CreateTitleOnlyStation.
	CreateTitleOnlyStation func(ctx context.Context, tx *sql.Tx, mount observer.StoredMount, name, slug string) (int64, error)
	// StatusTitleMissing is told when a title_source=status station's mount
	// has no title in its status, or its status cannot be read (true, on
	// every such poll), or has a title again (false), so its recorder can
	// fall back to the stream-based path with audio to the null output.
	// Main sets it to the recorder manager's StatusTitleMissing.
	StatusTitleMissing func(stationID int64, missing bool)
	// StatusTitle hands a status title to the station's running recorder;
	// it reports false when the station is not running, in which case the
	// sink stores the title itself. Main sets it to the recorder manager's
	// ObserveStatusTitle.
	StatusTitle func(ctx context.Context, stationID int64, title string, at time.Time) (bool, error)
	busy        atomic.Bool
	sparkMu     sync.Mutex
	sparks      map[int64]sparkEntry
}

func (c *ObserverControl) globalUA() string {
	if c == nil || c.GlobalUserAgent == nil {
		return ""
	}
	return c.GlobalUserAgent()
}

// CreateTitleOnlyStation creates a metadata-only station (capture
// 'metadata', auto-start on) that reads the mount's listen URL, inside tx,
// and asks for it to start. The caller links it to the mount.
func CreateTitleOnlyStation(ctx context.Context, tx *sql.Tx, mount observer.StoredMount, name, slug string) (int64, error) {
	u, err := url.Parse(mount.ListenURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return 0, errors.New("the mount has no usable listen address")
	}
	now := time.Now().UTC()
	result, err := tx.ExecContext(ctx, `INSERT INTO stations(name,slug,stream_url,description,mode,transcode_codec,bitrate,
		segment_minutes,auto_start,retention_days,is_recording,created_at) VALUES(?,?,?,'','bypass','opus','96k',5,1,30,0,?)`,
		name, slug, mount.ListenURL, now.Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	options := defaultTitleOptions()
	options.Capture = "metadata"
	if err := setTitleOptions(ctx, tx, id, options, now); err != nil {
		return 0, err
	}
	return id, recordIntent(ctx, tx, id, true)
}

// ObserverTitleSink writes the titles of linked stations into the metadata
// change store with the source "icecast-status", applying the station's
// title rules (artist/title order, ignore list, blank and flapping rules).
// A running metadata-only station with title_source=status gets its titles
// through Control.StatusTitle, so they also reach its text log.
type ObserverTitleSink struct {
	DB      *sql.DB
	Control *ObserverControl
	mu      sync.Mutex
	missing map[int64]bool
	// observers apply the change rules for stations not running here; one
	// lives as long as the station's status titles are continuous.
	observers map[int64]*metadata.Observer
}

// ObservedTitle stores one title change.
func (k *ObserverTitleSink) ObservedTitle(ctx context.Context, e observer.TitleEvent) error {
	k.mu.Lock()
	if k.missing == nil {
		k.missing, k.observers = map[int64]bool{}, map[int64]*metadata.Observer{}
	}
	var missingHook func(int64, bool)
	var statusTitle func(context.Context, int64, string, time.Time) (bool, error)
	if k.Control != nil {
		missingHook, statusTitle = k.Control.StatusTitleMissing, k.Control.StatusTitle
	}
	if e.Missing {
		k.missing[e.StationID] = true
		delete(k.observers, e.StationID)
		k.mu.Unlock()
		// Sent on every poll: the recorder ignores repeats, and one started
		// after the first signal needs it again.
		if missingHook != nil {
			missingHook(e.StationID, true)
		}
		return nil
	}
	wasMissing := k.missing[e.StationID]
	delete(k.missing, e.StationID)
	k.mu.Unlock()
	if wasMissing && missingHook != nil {
		missingHook(e.StationID, false)
	}
	if statusTitle != nil {
		handled, err := statusTitle(ctx, e.StationID, e.Title, e.At)
		if handled {
			k.mu.Lock()
			delete(k.observers, e.StationID)
			k.mu.Unlock()
			return err
		}
	}
	k.mu.Lock()
	o := k.observers[e.StationID]
	k.mu.Unlock()
	if o == nil {
		options, err := loadTitleOptions(ctx, k.DB, e.StationID)
		if err != nil {
			return err
		}
		rules := metadata.Rules{Order: options.TitleOrder}
		if rules.Ignore, err = metadata.CompileIgnore(options.TitleIgnore); err != nil {
			rules.Ignore = nil
		}
		o = &metadata.Observer{DB: k.DB, Station: e.StationID, Rules: rules}
		if err := o.Begin(ctx, 0, e.At); err != nil {
			return err
		}
		k.mu.Lock()
		k.observers[e.StationID] = o
		k.mu.Unlock()
	}
	_, _, err := o.Observe(ctx, metadata.Observation{At: e.At, Raw: e.Title, Source: metadata.SourceStatus})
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
		// Read before the links go with the server.
		stopped, err := observer.StatusLinkEvents(r.Context(), s.DB, id, nil, s.clock())
		if err == nil {
			err = observer.DeleteServer(r.Context(), s.DB, id)
		}
		if err != nil {
			observerFailure(w, err, "The server cannot be removed")
			return
		}
		s.statusTitlesStopped(r.Context(), stopped)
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
	if !request.Enabled {
		// Nothing polls a disabled server: its status stations read the stream.
		if stopped, err := observer.StatusLinkEvents(r.Context(), s.DB, id, nil, s.clock()); err != nil {
			log.Printf("observer: server %d status stations: %v", id, err)
		} else {
			s.statusTitlesStopped(r.Context(), stopped)
		}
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
	// A station that took its titles from a mount's status, and no longer
	// does, reads the stream from now on.
	previous, previousMount, err := observer.StationTitleSource(r.Context(), s.DB, request.StationID)
	if err != nil {
		observerFailure(w, err, "The link cannot be saved")
		return
	}
	wasStatus := previous == "status" && (link || previousMount == mountID)
	stopped := []observer.TitleEvent{{StationID: request.StationID, MountID: mountID, TitleSource: "status", Missing: true, At: s.clock()}}
	if !link {
		if err := observer.RemoveLink(r.Context(), s.DB, request.StationID, mountID); err != nil {
			observerFailure(w, err, "The link cannot be removed")
			return
		}
		if wasStatus {
			s.statusTitlesStopped(r.Context(), stopped)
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
	if wasStatus && request.TitleSource != "status" {
		s.statusTitlesStopped(r.Context(), stopped)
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
	if request.Name == "" || utf8.RuneCountInString(request.Name) > 200 || !stationSlug.MatchString(request.Slug) {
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
	// The page derives the identifier from the mount's name and does not show
	// it, and other mounts can have the same one: a taken identifier gets a
	// number. The same mount is not collected twice that way.
	slug, err := freeStationSlug(r.Context(), tx, request.Slug)
	if err == nil && slug != request.Slug {
		var collected bool
		if err = tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM go_observed_links l JOIN go_station_options o ON o.station_id=l.station_id
			WHERE l.mount_id=? AND l.title_source='status' AND o.capture='metadata')`, mountID).Scan(&collected); err == nil && collected {
			failure(w, http.StatusConflict, "A station already collects the titles of this mount")
			return
		}
	}
	var station int64
	if err == nil {
		station, err = s.Observer.CreateTitleOnlyStation(r.Context(), tx, m, request.Name, slug)
	}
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
	jsonResponse(w, http.StatusCreated, map[string]any{"id": station, "slug": slug})
}

// freeStationSlug returns slug, or the first of slug-2, slug-3 and so on that
// no station has.
func freeStationSlug(ctx context.Context, tx *sql.Tx, slug string) (string, error) {
	free := slug
	for n := 2; ; n++ {
		var taken bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stations WHERE slug=?)`, free).Scan(&taken); err != nil || !taken {
			return free, err
		}
		suffix := "-" + strconv.Itoa(n)
		free = slug[:min(len(slug), 101-len(suffix))] + suffix // 101 is the longest stationSlug allows
	}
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

// statusTitlesStopped tells running status-sourced stations that nothing
// polls their mount any more (server disabled or removed, mount unlinked,
// title source switched to the stream): they read the stream instead of
// waiting for status titles that never come.
func (s *Server) statusTitlesStopped(ctx context.Context, events []observer.TitleEvent) {
	if s.Observer == nil {
		return
	}
	for _, e := range events {
		if s.Observer.Service != nil && s.Observer.Service.Sink != nil {
			if err := s.Observer.Service.Sink.ObservedTitle(ctx, e); err != nil {
				log.Printf("observer: station %d: %v", e.StationID, err)
			}
		} else if s.Observer.StatusTitleMissing != nil {
			s.Observer.StatusTitleMissing(e.StationID, true)
		}
	}
}
