package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/epg"
	"onlineaudiostreamarchiver/internal/streamfind"
	"onlineaudiostreamarchiver/internal/useragent"
)

// epgSourceRequest is the body of the source create, update and test calls.
type epgSourceRequest struct {
	StationID      int64           `json:"station_id"`
	Kind           string          `json:"kind"`
	Label          string          `json:"label"`
	URL            string          `json:"url"`
	Config         json.RawMessage `json:"config"`
	Enabled        *bool           `json:"enabled"`
	Priority       int             `json:"priority"`
	RefreshSeconds int             `json:"refresh_seconds"`
	UserAgent      string          `json:"user_agent"`
}

const (
	msgEPGOff              = "The programme guide is turned off"
	msgSourceNotFound      = "Programme source not found"
	msgSourceDeclared      = "This source is declared in OASA_STATIONS"
	msgTooManySources      = "A station has at most 20 programme sources"
	msgBadRefresh          = "The refresh interval must be empty or from 15 minutes to 168 hours"
	msgBadPriority         = "The priority must be from 1 to 1000"
	msgTestBusy            = "A test is already running; wait until it finishes"
	msgNotPublic           = "The address is not on the public internet"
	msgProgrammeNotFound   = "Programme not found"
	msgProgrammeTooLong    = "The programme is longer than 12 hours"
	msgProgrammeIncomplete = "The programme is not completely recorded"
)

// defaultPriority is 50 for observed sources and 100 for announced ones.
func defaultPriority(kind string) int {
	if kind == "stream" || kind == "hls_id3" {
		return 50
	}
	return 100
}

// toSource validates a request into a source. The message is meant for the
// operator.
func (req epgSourceRequest) toSource() (epgSource, string) {
	src := epgSource{StationID: req.StationID, Kind: strings.TrimSpace(req.Kind), URL: strings.TrimSpace(req.URL),
		Priority: req.Priority, RefreshSeconds: req.RefreshSeconds, Enabled: req.Enabled == nil || *req.Enabled}
	if !slices.Contains(epg.Kinds, src.Kind) || !utf8.ValidString(req.Label) || utf8.RuneCountInString(req.Label) > 200 {
		return src, epg.MsgInvalidSource
	}
	src.Label = epg.CleanText(req.Label, 100)
	config, err := epg.ValidateConfig(src.Kind, src.URL, req.Config)
	if err != nil {
		var ce *epg.ConfigError
		if errors.As(err, &ce) {
			return src, ce.Message
		}
		return src, epg.MsgInvalidSource
	}
	src.Config = config
	if src.Priority == 0 {
		src.Priority = defaultPriority(src.Kind)
	}
	if src.Priority < 1 || src.Priority > 1000 {
		return src, msgBadPriority
	}
	if src.RefreshSeconds != 0 && (src.RefreshSeconds < 15*60 || src.RefreshSeconds > 168*3600) {
		return src, msgBadRefresh
	}
	ua, err := useragent.Normalize(req.UserAgent)
	if err != nil {
		return src, invalidUserAgent
	}
	src.UserAgent = ua
	return src, ""
}

func (s *Server) sourceJSON(src epgSource, programmes int) map[string]any {
	effective := s.epgDefaultRefresh()
	if src.RefreshSeconds > 0 {
		effective = time.Duration(src.RefreshSeconds) * time.Second
	}
	config := src.Config
	if !json.Valid(config) {
		config = json.RawMessage("{}")
	}
	return map[string]any{"id": src.ID, "station_id": src.StationID, "station": src.Station, "kind": src.Kind, "label": src.Label,
		"url": src.URL, "config": config, "user_agent": src.UserAgent, "enabled": src.Enabled, "priority": src.Priority,
		"refresh_seconds": src.RefreshSeconds, "effective_refresh_seconds": int(effective.Seconds()), "declared": src.Declared,
		"last_attempt": src.LastAttempt, "last_success": src.LastSuccess, "next_due": src.NextDue, "failures": src.Failures,
		"last_error": src.LastError, "last_count": src.LastCount, "programmes": programmes, "tracker_state": s.trackerState(src)}
}

// listEPGSources lists the programme sources; admins only, because source
// addresses may contain provider tokens.
func (s *Server) listEPGSources(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role != "admin" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	where, args := "ORDER BY st.name,s.id", []any{}
	if raw := r.URL.Query().Get("station_id"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			failure(w, http.StatusBadRequest, "Invalid station")
			return
		}
		where, args = "WHERE s.station_id=? "+where, []any{id}
	}
	sources, err := loadEPGSources(r.Context(), s.DB, where, args...)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programme sources cannot be read")
		return
	}
	counts, err := programmeCounts(r.Context(), s.DB)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programme sources cannot be read")
		return
	}
	list := make([]map[string]any, 0, len(sources))
	for _, src := range sources {
		list = append(list, s.sourceJSON(src, counts[src.ID]))
	}
	daysAhead := 0
	if s.EPG != nil {
		daysAhead = s.EPG.DaysAhead
	}
	jsonResponse(w, http.StatusOK, map[string]any{"sources": list, "enabled": s.EPG != nil, "kinds": epg.Kinds,
		"default_refresh_seconds": int(s.epgDefaultRefresh().Seconds()), "days_ahead": daysAhead})
}

func programmeCounts(ctx context.Context, q rowQuerier) (map[int64]int, error) {
	rows, err := q.QueryContext(ctx, `SELECT source_id,count(*) FROM go_epg_programmes WHERE source_id IS NOT NULL GROUP BY source_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[int64]int{}
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		counts[id] = n
	}
	return counts, rows.Err()
}

func (s *Server) createEPGSource(w http.ResponseWriter, r *http.Request) {
	var req epgSourceRequest
	if decodeJSON(w, r, &req) != nil || req.StationID <= 0 {
		failure(w, http.StatusBadRequest, epg.MsgInvalidSource)
		return
	}
	src, message := req.toSource()
	if message != "" {
		failure(w, http.StatusBadRequest, message)
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programme source cannot be saved")
		return
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRowContext(r.Context(), `SELECT (SELECT count(*) FROM go_epg_sources WHERE station_id=?) FROM stations WHERE id=?`,
		src.StationID, src.StationID).Scan(&count); errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	} else if err != nil {
		failure(w, http.StatusInternalServerError, "The programme source cannot be saved")
		return
	}
	if count >= epgMaxSources {
		failure(w, http.StatusConflict, msgTooManySources)
		return
	}
	now := s.clock()
	result, err := tx.ExecContext(r.Context(), `INSERT INTO go_epg_sources(station_id,kind,label,url,config,user_agent,enabled,priority,
		refresh_seconds,declared,next_due,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,0,?,?,?)`,
		src.StationID, src.Kind, src.Label, src.URL, string(src.Config), src.UserAgent, src.Enabled, src.Priority, src.RefreshSeconds,
		epgStamp(now), now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	var id int64
	if err == nil {
		id, err = result.LastInsertId()
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("programme source creation failed: %v", err)
		failure(w, http.StatusInternalServerError, "The programme source cannot be saved")
		return
	}
	jsonResponse(w, http.StatusCreated, map[string]any{"id": id})
}

// epgSourceAction routes /api/epg/sources/{id}[/refresh|/test].
func (s *Server) epgSourceAction(w http.ResponseWriter, r *http.Request, user User) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/epg/sources/")
	idText, action, _ := strings.Cut(rest, "/")
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != idText {
		http.NotFound(w, r)
		return
	}
	switch {
	case r.Method == http.MethodDelete && action == "":
		s.deleteEPGSource(w, r, user, id)
	case r.Method == http.MethodPost && action == "":
		s.updateEPGSource(w, r, id)
	case r.Method == http.MethodPost && action == "refresh":
		s.refreshEPGSource(w, r, id)
	case r.Method == http.MethodPost && action == "test":
		s.testEPGSource(w, r, id)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) loadSource(ctx context.Context, q rowQuerier, id int64) (epgSource, error) {
	sources, err := loadEPGSources(ctx, q, "WHERE s.id=?", id)
	if err != nil {
		return epgSource{}, err
	}
	if len(sources) == 0 {
		return epgSource{}, sql.ErrNoRows
	}
	return sources[0], nil
}

func (s *Server) updateEPGSource(w http.ResponseWriter, r *http.Request, id int64) {
	var req epgSourceRequest
	if decodeJSON(w, r, &req) != nil {
		failure(w, http.StatusBadRequest, epg.MsgInvalidSource)
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programme source cannot be saved")
		return
	}
	defer tx.Rollback()
	existing, err := s.loadSource(r.Context(), tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, msgSourceNotFound)
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programme source cannot be saved")
		return
	}
	if req.StationID != 0 && req.StationID != existing.StationID {
		failure(w, http.StatusBadRequest, epg.MsgInvalidSource)
		return
	}
	req.StationID = existing.StationID
	src, message := req.toSource()
	if message != "" {
		failure(w, http.StatusBadRequest, message)
		return
	}
	changed := src.Kind != existing.Kind || src.URL != existing.URL || string(src.Config) != string(existing.Config) ||
		src.UserAgent != existing.UserAgent
	if existing.Declared && (changed || src.Label != existing.Label || src.RefreshSeconds != existing.RefreshSeconds) {
		failure(w, http.StatusConflict, msgSourceDeclared)
		return
	}
	now := s.clock()
	query := `UPDATE go_epg_sources SET kind=?,label=?,url=?,config=?,user_agent=?,enabled=?,priority=?,refresh_seconds=?,updated_at=?`
	args := []any{src.Kind, src.Label, src.URL, string(src.Config), src.UserAgent, src.Enabled, src.Priority, src.RefreshSeconds,
		now.Format(time.RFC3339Nano)}
	if changed {
		query += `,etag='',last_modified='',content_sha256='',failures=0,next_due=?`
		args = append(args, epgStamp(now))
	}
	if src.Enabled && !existing.Enabled && !changed {
		query += `,next_due=?`
		args = append(args, epgStamp(now))
	}
	_, err = tx.ExecContext(r.Context(), query+` WHERE id=?`, append(args, id)...)
	if err == nil {
		_, err = tx.ExecContext(r.Context(), `UPDATE go_epg_programmes SET source_label=?,priority=? WHERE source_id=?`, src.Label, src.Priority, id)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programme source cannot be saved")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{"status": "saved"})
}

func (s *Server) refreshEPGSource(w http.ResponseWriter, r *http.Request, id int64) {
	result, err := s.DB.ExecContext(r.Context(), `UPDATE go_epg_sources SET next_due=?,failures=0 WHERE id=?`, epgStamp(s.clock()), id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programme source cannot be saved")
		return
	}
	if n, _ := result.RowsAffected(); n == 0 {
		failure(w, http.StatusNotFound, msgSourceNotFound)
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

// testEPGSource fetches and parses a saved source (id > 0) or the source in
// the body without storing anything. One test runs at a time.
func (s *Server) testEPGSource(w http.ResponseWriter, r *http.Request, id int64) {
	var src epgSource
	if id > 0 {
		var err error
		if src, err = s.loadSource(r.Context(), s.DB, id); errors.Is(err, sql.ErrNoRows) {
			failure(w, http.StatusNotFound, msgSourceNotFound)
			return
		} else if err != nil {
			failure(w, http.StatusInternalServerError, "The programme sources cannot be read")
			return
		}
	} else {
		var req epgSourceRequest
		if decodeJSON(w, r, &req) != nil || req.StationID <= 0 {
			failure(w, http.StatusBadRequest, epg.MsgInvalidSource)
			return
		}
		var message string
		if src, message = req.toSource(); message != "" {
			failure(w, http.StatusBadRequest, message)
			return
		}
		var name string
		if err := s.DB.QueryRowContext(r.Context(), `SELECT name FROM stations WHERE id=?`, src.StationID).Scan(&name); err != nil {
			failure(w, http.StatusNotFound, "Station not found")
			return
		}
	}
	if epg.WebKind(src.Kind) && s.EPG == nil {
		failure(w, http.StatusServiceUnavailable, msgEPGOff)
		return
	}
	if !s.epgBusy.CompareAndSwap(false, true) {
		failure(w, http.StatusConflict, msgTestBusy)
		return
	}
	defer s.epgBusy.Store(false)
	var result refreshResult
	var err error
	if epg.WebKind(src.Kind) {
		dir := ""
		if s.EPG != nil {
			dir = s.EPG.FilesDir
		}
		cache := &epgFetchCache{dir: dir, entries: map[string]*epgFetched{}}
		result, err = s.refreshSource(r.Context(), src, cache, true)
		cache.close()
	} else {
		var list []epg.Programme
		var ok bool
		list, _, ok, err = deriveSource(r.Context(), s.DB, src, s.clock())
		if err == nil && !ok {
			result.warnings = append(result.warnings, "no stored titles or tags in the look-back window")
		}
		result.programmes, result.count = list, len(list)
	}
	if err != nil {
		var ce *epg.ConfigError
		switch {
		case errors.Is(err, streamfind.ErrBlockedAddress):
			failure(w, http.StatusBadRequest, msgNotPublic)
		case errors.As(err, &ce):
			failure(w, http.StatusBadRequest, ce.Message)
		default:
			failure(w, http.StatusBadGateway, "The source cannot be read: "+shortEPGError(err))
		}
		return
	}
	preview := make([]map[string]any, 0, 10)
	for i, p := range result.programmes {
		if i == 10 {
			break
		}
		item := programmeJSON(p, nil)
		delete(item, "id")
		delete(item, "recorded_seconds")
		delete(item, "first_audio_time")
		preview = append(preview, item)
	}
	response := map[string]any{"count": result.count, "programmes": preview, "warnings": append([]string{}, result.warnings...)}
	if src.Kind == "xmltv" {
		channels := result.channels
		if channels == nil {
			channels = []epg.Channel{}
		}
		response["channels"] = channels
	}
	jsonResponse(w, http.StatusOK, response)
}

// deleteEPGSource removes a source and its observations. Its programmes
// are kept (without a source) unless delete_programmes is set, which needs
// the current password.
func (s *Server) deleteEPGSource(w http.ResponseWriter, r *http.Request, user User, id int64) {
	var req struct {
		DeleteProgrammes bool   `json:"delete_programmes"`
		CurrentPassword  string `json:"current_password"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64*1024))
	if err != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	if len(strings.TrimSpace(string(body))) > 0 {
		d := json.NewDecoder(strings.NewReader(string(body)))
		d.DisallowUnknownFields()
		if err := d.Decode(&req); err != nil {
			failure(w, http.StatusBadRequest, "Invalid request")
			return
		}
	}
	src, err := s.loadSource(r.Context(), s.DB, id)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, msgSourceNotFound)
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programme source cannot be deleted")
		return
	}
	if src.Declared {
		failure(w, http.StatusConflict, msgSourceDeclared)
		return
	}
	var count int
	if err := s.DB.QueryRowContext(r.Context(), `SELECT count(*) FROM go_epg_programmes WHERE source_id=?`, id).Scan(&count); err != nil {
		failure(w, http.StatusInternalServerError, "The programme source cannot be deleted")
		return
	}
	if req.DeleteProgrammes && count > 0 {
		if err := s.confirmPassword(r.Context(), user, req.CurrentPassword); err != nil {
			confirmFailure(w, err)
			return
		}
	}
	s.epgMu.Lock()
	if run := s.epgTrackers[id]; run != nil {
		run.cancel()
		delete(s.epgTrackers, id)
	}
	s.epgMu.Unlock()
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programme source cannot be deleted")
		return
	}
	defer tx.Rollback()
	deleted := 0
	if req.DeleteProgrammes {
		result, err := tx.ExecContext(r.Context(), `DELETE FROM go_epg_programmes WHERE source_id=?`, id)
		if err == nil {
			var n int64
			n, err = result.RowsAffected()
			deleted = int(n)
		}
		if err != nil {
			failure(w, http.StatusInternalServerError, "The programme source cannot be deleted")
			return
		}
	}
	_, err = tx.ExecContext(r.Context(), `DELETE FROM go_epg_sources WHERE id=?`, id)
	if err == nil {
		kind, actor := actorOf(user)
		err = writeAudit(r.Context(), tx, s.clock(), auditEntry{ActorKind: kind, Actor: actor, Action: "epg.delete_source", ObjectKind: "epg-source",
			ObjectID: strconv.FormatInt(id, 10), Outcome: "completed", Details: map[string]any{"programmes_deleted": deleted, "station_id": src.StationID}})
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programme source cannot be deleted")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"status": "deleted", "programmes_kept": count - deleted, "programmes_deleted": deleted})
}

// programmeRange reads date (a UTC day) or from/to (at most 8 days) from a
// programme list request; neither means today (UTC).
func programmeRange(q map[string][]string, now time.Time) (time.Time, time.Time, bool) {
	get := func(key string) string {
		if values := q[key]; len(values) > 0 {
			return values[0]
		}
		return ""
	}
	date, from, to := get("date"), get("from"), get("to")
	switch {
	case from != "" || to != "":
		start, err1 := time.Parse(time.RFC3339Nano, from)
		end, err2 := time.Parse(time.RFC3339Nano, to)
		if date != "" || err1 != nil || err2 != nil || !end.After(start) || end.Sub(start) > 8*24*time.Hour {
			return time.Time{}, time.Time{}, false
		}
		return start.UTC(), end.UTC(), true
	case date != "":
		day, err := time.Parse("2006-01-02", date)
		if err != nil {
			return time.Time{}, time.Time{}, false
		}
		return day, day.Add(24 * time.Hour), true
	}
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	return day, day.Add(24 * time.Hour), true
}

// listProgrammes lists a station's programmes for any logged-in user.
func (s *Server) listProgrammes(w http.ResponseWriter, r *http.Request) {
	station, err := stationID(r)
	if err != nil {
		failure(w, http.StatusBadRequest, "Invalid station")
		return
	}
	start, end, ok := programmeRange(r.URL.Query(), s.clock())
	if !ok {
		failure(w, http.StatusBadRequest, "Invalid time range")
		return
	}
	list, truncated, err := loadProgrammes(r.Context(), s.DB, station, start, end, r.URL.Query().Get("all") != "1", epgProgrammeLimit)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programmes cannot be read")
		return
	}
	segments, err := archive.Segments(r.Context(), s.DB, station)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The archive index cannot be read")
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, p := range list {
		item := programmeJSON(p, segments)
		item["station_id"] = station
		out = append(out, item)
	}
	jsonResponse(w, http.StatusOK, map[string]any{"programmes": out, "truncated": truncated})
}

// programmeClipTitle is "<title> – YYYY-MM-DD HH:MM UTC", at most 256 bytes.
func programmeClipTitle(title string, start time.Time) string {
	suffix := " – " + start.UTC().Format("2006-01-02 15:04") + " UTC"
	if len(title)+len(suffix) > 256 {
		title = title[:256-len(suffix)]
		for !utf8.ValidString(title) {
			title = title[:len(title)-1]
		}
	}
	return strings.TrimSpace(title) + suffix
}

var (
	errProgrammeNotFound = errors.New(msgProgrammeNotFound)
	errProgrammeTooLong  = errors.New(msgProgrammeTooLong)
)

// programmeIncomplete reports how much of a programme is recorded.
type programmeIncomplete struct {
	recorded   time.Duration
	firstAudio time.Time
	firstEnd   time.Time // where the first part that can be clipped ends
}

func (e *programmeIncomplete) Error() string { return msgProgrammeIncomplete }

// queueProgrammeExport queues a clip of a programme (padded by the given
// seconds) in tx. It returns the clip ID and title; errors are
// errProgrammeNotFound, errProgrammeTooLong, *programmeIncomplete,
// errExportQueueFull or an export option error.
func queueProgrammeExport(ctx context.Context, tx *sql.Tx, exportsDir string, id int64, format string, padBefore, padAfter time.Duration) (string, string, string, error) {
	var station int64
	var title string
	var startEpoch, endEpoch float64
	err := tx.QueryRowContext(ctx, `SELECT station_id,title,start_epoch,end_epoch FROM go_epg_programmes WHERE id=?`, id).
		Scan(&station, &title, &startEpoch, &endEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", errProgrammeNotFound
	}
	if err != nil {
		return "", "", "", err
	}
	opts, err := archive.ExportOptions{Format: format}.Normalize()
	if err != nil {
		return "", "", "", err
	}
	programmeStart, programmeEnd := epochTime(startEpoch), epochTime(endEpoch)
	start, end := programmeStart.Add(-padBefore), programmeEnd.Add(padAfter)
	if end.Sub(start) > 12*time.Hour {
		return "", "", "", errProgrammeTooLong
	}
	segments, err := archive.Segments(ctx, tx, station)
	if err != nil {
		return "", "", "", err
	}
	spans, err := archive.Resolve(segments, start, end)
	if err != nil || len(spans) > 256 {
		// Of the programme itself: recorded padding alone is no part to offer.
		recorded, first := recordedCoverage(segments, programmeStart, programmeEnd)
		incomplete := &programmeIncomplete{recorded: recorded, firstAudio: first}
		if !first.IsZero() {
			incomplete.firstEnd = firstRecordedPart(segments, first, programmeEnd)
		}
		return "", "", "", incomplete
	}
	ext, err := opts.Extension(spans)
	if err != nil {
		return "", "", "", err
	}
	clipTitle := programmeClipTitle(title, programmeStart)
	clipID, err := queueExportJob(ctx, tx, exportsDir, station, start, end, clipTitle, opts, ext)
	return clipID, clipTitle, ext, err
}

// programmeClipFormat is the format of a programme clip whose request names
// none. Programmes are always encoded: MP3 instead of the original.
func programmeClipFormat(format string) string {
	if format == "" || format == "copy" {
		return "mp3"
	}
	return format
}

// clipProgramme queues an export of a programme, titled after it.
func (s *Server) clipProgramme(w http.ResponseWriter, r *http.Request) {
	idText := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/epg/programmes/"), "/clip")
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != idText {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Format    string `json:"format"`
		PadBefore *int   `json:"pad_before"`
		PadAfter  *int   `json:"pad_after"`
	}
	if decodeJSON(w, r, &req) != nil {
		failure(w, http.StatusBadRequest, "Invalid export request")
		return
	}
	// A request that names no padding gets that of the settings.
	padBefore, padAfter := s.ClipPadding, s.ClipPadding
	if req.PadBefore != nil || req.PadAfter != nil {
		var before, after int
		if req.PadBefore != nil {
			before = *req.PadBefore
		}
		if req.PadAfter != nil {
			after = *req.PadAfter
		}
		if before < 0 || before > 600 || after < 0 || after > 600 {
			failure(w, http.StatusBadRequest, "Invalid export request")
			return
		}
		padBefore, padAfter = time.Duration(before)*time.Second, time.Duration(after)*time.Second
	}
	if req.Format == "" {
		req.Format = programmeClipFormat(s.ClipFormat)
	}
	if req.Format != "mp3" && req.Format != "opus" && req.Format != "flac" {
		failure(w, http.StatusBadRequest, "Invalid time range or format")
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The export cannot be saved")
		return
	}
	defer tx.Rollback()
	clipID, title, ext, err := queueProgrammeExport(r.Context(), tx, s.Exports, id, req.Format, padBefore, padAfter)
	var incomplete *programmeIncomplete
	switch {
	case errors.Is(err, errProgrammeNotFound):
		failure(w, http.StatusNotFound, msgProgrammeNotFound)
		return
	case errors.Is(err, errProgrammeTooLong):
		failure(w, http.StatusBadRequest, msgProgrammeTooLong)
		return
	case errors.As(err, &incomplete):
		var first, firstEnd any
		if !incomplete.firstAudio.IsZero() {
			first = incomplete.firstAudio.UTC().Format(time.RFC3339Nano)
			firstEnd = incomplete.firstEnd.UTC().Format(time.RFC3339Nano)
		}
		jsonResponse(w, http.StatusBadRequest, map[string]any{"detail": msgProgrammeIncomplete,
			"first_audio_time": first, "first_part_end": firstEnd, "recorded_seconds": incomplete.recorded.Seconds()})
		return
	case errors.Is(err, errExportQueueFull):
		failure(w, http.StatusServiceUnavailable, "The export queue is full")
		return
	case errors.Is(err, errStorageCap):
		failure(w, http.StatusInsufficientStorage, msgStorageCap)
		return
	case err != nil && (errors.Is(err, archive.ErrMixedFormats) || errors.Is(err, archive.ErrNotCopyable) || errors.Is(err, archive.ErrBitrate)):
		failure(w, http.StatusBadRequest, exportOptionMessage(err))
		return
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("programme clip failed: %v", err)
		failure(w, http.StatusInternalServerError, "The export cannot be saved")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"id": clipID, "status": "pending", "title": title,
		"format": req.Format, "extension": ext})
}
