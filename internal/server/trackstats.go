package server

// track-stats: optional statistics on how often the same track is played
// on a station, computed from the stored metadata changes. Nothing is
// computed unless both OASA_TRACK_STATS and the station's own switch are
// on.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/settings"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/trackstats"
)

const (
	trackStatsOff        = "Track statistics are off for this station"
	invalidTrackStats    = "Invalid statistics settings: the minimum length is 0 to 3600 seconds, and the ignore list has at most 20 valid regular expressions of at most 200 characters each"
	invalidTrackPeriod   = "Invalid period: use 24h, 7d, 30d, all, or from and to as UTC dates or RFC 3339 times, at most about ten years"
	trackStatsSettingKey = "OASA_TRACK_STATS"
	trackStatsBusy       = "The statistics are busy; try again in a moment"
	// trackStatsIgnoreMax is the CHECK on go_station_options.track_stats_ignore.
	trackStatsIgnoreMax = 8192
	// trackPlaysWindow is how far back Telegram /plays looks.
	trackPlaysWindow = 365 * 24 * time.Hour
)

// trackStatsSlots bounds the statistics computed at the same time for the
// web interface and API; more requests wait for a slot.
var trackStatsSlots = make(chan struct{}, 2)

// acquireTrackStats waits for a computation slot, at most until the
// request ends or 30 seconds pass.
func acquireTrackStats(ctx context.Context) (func(), bool) {
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	select {
	case trackStatsSlots <- struct{}{}:
		return func() { <-trackStatsSlots }, true
	case <-ctx.Done():
	case <-timer.C:
	}
	return nil, false
}

// trackStatsNow and trackStatsEnv are the clock and environment of the
// Telegram commands; tests replace them.
var (
	trackStatsNow = time.Now
	trackStatsEnv = os.Getenv
	// trackStatsTelegramBudget bounds the time a Telegram command spends on
	// days missing from the cache, as it runs inside the dispatcher's
	// transaction.
	trackStatsTelegramBudget = 2 * time.Second
)

// trackStatsGlobal reports whether OASA_TRACK_STATS is on (saved value,
// then environment, then the default "false").
func trackStatsGlobal(ctx context.Context, q rowQuerier, env func(string) string) (bool, error) {
	saved, err := storedSettings(ctx, q)
	if err != nil {
		return false, err
	}
	on, err := strconv.ParseBool(settings.Lookup(saved, env)(trackStatsSettingKey))
	return err == nil && on, nil
}

// trackStatsOptions are a station's statistics options, stored in
// go_station_options.
//
// Ignore is the statistics' own ignore list (track_stats_ignore). It is
// deliberately not the title ignore list: OASA_STATIONS resets the title
// options of declared stations at every start, and the station form edits
// that list. TitleIgnore (title_ignore) and Order (title_order) are read
// only here; titles matching TitleIgnore are left out too.
//
// The configuration export and import carry track_stats, track_stats_strip,
// track_stats_min_seconds and track_stats_ignore under station_options
// (title_ignore and title_order belong to the title options in the stations
// array). The day cache is derived data and needs no backup.
type trackStatsOptions struct {
	Enabled         bool     `json:"enabled"`
	StripQualifiers bool     `json:"strip_qualifiers"`
	MinSeconds      int      `json:"min_seconds"`
	Ignore          []string `json:"ignore"`
	TitleIgnore     []string `json:"title_ignore"`
	Order           string   `json:"-"`
}

func defaultTrackStatsOptions() trackStatsOptions {
	return trackStatsOptions{StripQualifiers: true, MinSeconds: int(trackstats.DefaultMinLength / time.Second), Ignore: []string{}, TitleIgnore: []string{}}
}

func loadTrackStatsOptions(ctx context.Context, q rowQuerier, id int64) (trackStatsOptions, error) {
	options := defaultTrackStatsOptions()
	var enabled, strip int
	var ignore, titleIgnore string
	err := q.QueryRowContext(ctx, `SELECT track_stats,track_stats_strip,track_stats_min_seconds,track_stats_ignore,title_ignore,title_order
		FROM go_station_options WHERE station_id=?`, id).Scan(&enabled, &strip, &options.MinSeconds, &ignore, &titleIgnore, &options.Order)
	if errors.Is(err, sql.ErrNoRows) {
		return options, nil
	}
	if err != nil {
		return options, err
	}
	options.Enabled, options.StripQualifiers = enabled == 1, strip == 1
	if err := json.Unmarshal([]byte(ignore), &options.Ignore); err != nil || options.Ignore == nil {
		options.Ignore = []string{}
	}
	if err := json.Unmarshal([]byte(titleIgnore), &options.TitleIgnore); err != nil || options.TitleIgnore == nil {
		options.TitleIgnore = []string{}
	}
	return options, nil
}

// engineOptions validates and compiles the counting rules.
func (o trackStatsOptions) engineOptions() (trackstats.Options, error) {
	if o.MinSeconds < 0 || o.MinSeconds > int(trackstats.MaxMinLength/time.Second) {
		return trackstats.Options{}, errors.New("invalid minimum length")
	}
	options := trackstats.Options{StripQualifiers: o.StripQualifiers, MinLength: time.Duration(o.MinSeconds) * time.Second, Ignore: o.Ignore,
		TitleIgnore: o.TitleIgnore, Order: o.Order}
	return options, options.Prepare()
}

// encodeIgnore returns the stored form of an ignore list, without HTML
// escaping, and fails when it does not fit the column.
func encodeIgnore(patterns []string) (string, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(patterns); err != nil {
		return "", err
	}
	encoded := strings.TrimSuffix(buffer.String(), "\n")
	if utf8.RuneCountInString(encoded) > trackStatsIgnoreMax {
		return "", trackstats.ErrInvalidIgnore
	}
	return encoded, nil
}

// saveTrackStatsOptions stores validated options; switching a station off
// also drops its cached days.
func saveTrackStatsOptions(ctx context.Context, exec sqlExecer, id int64, o trackStatsOptions, now time.Time) error {
	ignore, err := encodeIgnore(o.Ignore)
	if err != nil {
		return err
	}
	bit := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	if _, err := exec.ExecContext(ctx, `INSERT INTO go_station_options(station_id,track_stats,track_stats_strip,track_stats_min_seconds,track_stats_ignore,updated_at)
		VALUES(?,?,?,?,?,?) ON CONFLICT(station_id) DO UPDATE SET track_stats=excluded.track_stats,track_stats_strip=excluded.track_stats_strip,
		track_stats_min_seconds=excluded.track_stats_min_seconds,track_stats_ignore=excluded.track_stats_ignore,updated_at=excluded.updated_at`,
		id, bit(o.Enabled), bit(o.StripQualifiers), o.MinSeconds, ignore, now.UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if !o.Enabled {
		for _, table := range []string{"go_track_stats_daily", "go_track_stats_days"} {
			if _, err := exec.ExecContext(ctx, "DELETE FROM "+table+" WHERE station_id=?", id); err != nil {
				return err
			}
		}
	}
	return nil
}

// trackStatsQuerier is a database or transaction.
type trackStatsQuerier interface {
	rowQuerier
	sqlExecer
}

// trackStatsEngine returns the station's engine, or ok=false when the
// statistics are off (globally or for the station), in which case nothing
// is computed.
func trackStatsEngine(ctx context.Context, q trackStatsQuerier, id int64, env func(string) string, now time.Time) (*trackstats.Engine, trackStatsOptions, bool, error) {
	global, err := trackStatsGlobal(ctx, q, env)
	if err != nil || !global {
		return nil, trackStatsOptions{}, false, err
	}
	options, err := loadTrackStatsOptions(ctx, q, id)
	if err != nil || !options.Enabled {
		return nil, options, false, err
	}
	compiled, err := options.engineOptions()
	if err != nil {
		return nil, options, false, err
	}
	_, loc, err := loadStationZone(ctx, q, id)
	if err != nil {
		return nil, options, false, err
	}
	return &trackstats.Engine{DB: q, Station: id, Options: compiled, Location: loc, Now: now}, options, true, nil
}

// earliestChange is the time of a station's first stored change.
func earliestChange(ctx context.Context, q rowQuerier, id int64) (time.Time, bool, error) {
	var first sql.NullFloat64
	if err := q.QueryRowContext(ctx, `SELECT min(timestamp_epoch) FROM metadata_logs WHERE station_id=?`, id).Scan(&first); err != nil {
		return time.Time{}, false, err
	}
	return epochTime(first.Float64), first.Valid, nil
}

// trackStatsPeriod reads period=24h|7d|30d|all (default 7d), or from and
// to as UTC dates (to inclusive) or RFC 3339 times.
func trackStatsPeriod(ctx context.Context, q rowQuerier, id int64, values url.Values, now time.Time) (string, time.Time, time.Time, error) {
	parse := func(value string, end bool) (time.Time, error) {
		if day, err := time.Parse("2006-01-02", value); err == nil {
			if end {
				day = day.Add(24 * time.Hour)
			}
			return day, nil
		}
		return time.Parse(time.RFC3339Nano, value)
	}
	if values.Get("from") != "" || values.Get("to") != "" {
		from, err := parse(values.Get("from"), false)
		if err != nil {
			return "", time.Time{}, time.Time{}, err
		}
		to := now
		if values.Get("to") != "" {
			if to, err = parse(values.Get("to"), true); err != nil {
				return "", time.Time{}, time.Time{}, err
			}
		}
		if !to.After(from) {
			return "", time.Time{}, time.Time{}, trackstats.ErrRange
		}
		return "custom", from.UTC(), to.UTC(), nil
	}
	period := values.Get("period")
	if period == "" {
		period = "7d"
	}
	switch period {
	case "24h":
		return period, now.Add(-24 * time.Hour), now, nil
	case "7d":
		return period, now.Add(-7 * 24 * time.Hour), now, nil
	case "30d":
		return period, now.Add(-30 * 24 * time.Hour), now, nil
	case "all":
		first, ok, err := earliestChange(ctx, q, id)
		if err != nil {
			return "", time.Time{}, time.Time{}, err
		}
		if !ok || !now.After(first) {
			first = now.Add(-24 * time.Hour)
		}
		// Whole UTC days, so the first day can come from the cache too, and
		// at most the latest trackstats.MaxDays days.
		from := first.UTC().Truncate(24 * time.Hour)
		if oldest := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -(trackstats.MaxDays - 1)); from.Before(oldest) {
			from = oldest
		}
		return period, from, now, nil
	}
	return "", time.Time{}, time.Time{}, trackstats.ErrRange
}

func trackStamp(seconds float64) string { return epochTime(seconds).Format(time.RFC3339) }

// isTrackStatsPath matches the routes of this feature.
func isTrackStatsPath(path string) bool {
	if path == "/api/track-stats/settings" {
		return true
	}
	rest, ok := strings.CutPrefix(path, "/api/stations/")
	if !ok {
		return false
	}
	_, action, _ := strings.Cut(rest, "/")
	return action == "track-stats" || strings.HasPrefix(action, "track-stats/")
}

func (s *Server) trackStatsRoute(w http.ResponseWriter, r *http.Request, user User) {
	if r.URL.Path == "/api/track-stats/settings" {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		s.trackStatsSettings(w, r, user)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/stations/"), "/")
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id < 1 || strconv.FormatInt(id, 10) != parts[0] {
		failure(w, http.StatusBadRequest, "Invalid station")
		return
	}
	var name string
	if err := s.DB.QueryRowContext(r.Context(), `SELECT name FROM stations WHERE id=?`, id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	} else if err != nil {
		failure(w, http.StatusInternalServerError, "The statistics cannot be computed")
		return
	}
	action := strings.Join(parts[1:], "/")
	switch {
	case action == "track-stats/settings" && r.Method == http.MethodPost:
		s.saveTrackStatsSettings(w, r, user, id)
	case action == "track-stats" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.trackStatsReport(w, r, id, name)
	case action == "track-stats/plays" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.trackStatsPlays(w, r, id)
	default:
		http.NotFound(w, r)
	}
}

// trackStatsSettings lists the global switch and every station's options;
// the web interface shows the statistics panel from it.
func (s *Server) trackStatsSettings(w http.ResponseWriter, r *http.Request, user User) {
	global, err := trackStatsGlobal(r.Context(), s.DB, s.Settings.env())
	if err != nil {
		failure(w, http.StatusInternalServerError, "The statistics settings cannot be read")
		return
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT s.id,s.name,COALESCE(l.parent_id,0),COALESCE(l.label,''),COALESCE(o.timezone,'') FROM stations s
		LEFT JOIN go_station_streams l ON l.station_id=s.id LEFT JOIN go_station_options o ON o.station_id=s.id ORDER BY s.name,s.id`)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The statistics settings cannot be read")
		return
	}
	type station struct {
		ID       int64  `json:"id"`
		Name     string `json:"name"`
		ParentID int64  `json:"parent_id"`
		Label    string `json:"stream_label"`
		TimeZone string `json:"timezone"`
		trackStatsOptions
	}
	var list []station
	for rows.Next() {
		var item station
		var zone string
		if err := rows.Scan(&item.ID, &item.Name, &item.ParentID, &item.Label, &zone); err != nil {
			rows.Close()
			failure(w, http.StatusInternalServerError, "The statistics settings cannot be read")
			return
		}
		item.TimeZone = displayZoneName(zone)
		list = append(list, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		failure(w, http.StatusInternalServerError, "The statistics settings cannot be read")
		return
	}
	out := make([]station, 0, len(list))
	for _, item := range list {
		if item.trackStatsOptions, err = loadTrackStatsOptions(r.Context(), s.DB, item.ID); err != nil {
			failure(w, http.StatusInternalServerError, "The statistics settings cannot be read")
			return
		}
		if item.Enabled || user.Role == "admin" {
			out = append(out, item)
		}
	}
	jsonResponse(w, http.StatusOK, map[string]any{"global_enabled": global, "can_edit": user.Role == "admin", "stations": out})
}

func (s *Server) saveTrackStatsSettings(w http.ResponseWriter, r *http.Request, user User, id int64) {
	if user.Role != "admin" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	// Fields missing from the request keep their saved (or default) value.
	request, err := loadTrackStatsOptions(r.Context(), s.DB, id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The statistics settings cannot be saved")
		return
	}
	// The title ignore list belongs to the title options and is never
	// saved from here, so this form cannot overwrite the station form's list.
	titleIgnore := request.TitleIgnore
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, invalidTrackStats)
		return
	}
	request.TitleIgnore = titleIgnore
	ignore, err := trackstats.CleanIgnore(request.Ignore)
	if err == nil {
		_, err = encodeIgnore(ignore)
	}
	if err != nil || request.MinSeconds < 0 || request.MinSeconds > int(trackstats.MaxMinLength/time.Second) {
		failure(w, http.StatusBadRequest, invalidTrackStats)
		return
	}
	if ignore == nil {
		ignore = []string{}
	}
	request.Ignore = ignore
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The statistics settings cannot be saved")
		return
	}
	defer tx.Rollback()
	if err := saveTrackStatsOptions(r.Context(), tx, id, request, s.clock()); err != nil || tx.Commit() != nil {
		log.Printf("station %d: track statistics settings not saved: %v", id, err)
		failure(w, http.StatusInternalServerError, "The statistics settings cannot be saved")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"status": "saved", "options": request})
}

type trackStatRow struct {
	trackstats.TrackStat
	FirstPlayed string `json:"first_played"`
	LastPlayed  string `json:"last_played"`
}

func (s *Server) trackStatsReport(w http.ResponseWriter, r *http.Request, id int64, name string) {
	ctx := r.Context()
	now := s.clock()
	engine, options, ok, err := trackStatsEngine(ctx, s.DB, id, s.Settings.env(), now)
	if err != nil {
		log.Printf("station %d: track statistics: %v", id, err)
		failure(w, http.StatusInternalServerError, "The statistics cannot be computed")
		return
	}
	if !ok {
		failure(w, http.StatusConflict, trackStatsOff)
		return
	}
	query := r.URL.Query()
	format := query.Get("format")
	download := format == "csv" || query.Get("download") == "1"
	if format != "" && format != "json" && format != "csv" {
		failure(w, http.StatusBadRequest, "Invalid format")
		return
	}
	limit, maxLimit := 20, 100
	if download {
		limit, maxLimit = 10000, 10000
	}
	if value := query.Get("limit"); value != "" {
		if limit, err = strconv.Atoi(value); err != nil || limit < 1 || limit > maxLimit {
			failure(w, http.StatusBadRequest, "Invalid limit")
			return
		}
	}
	period, from, to, err := trackStatsPeriod(ctx, s.DB, id, query, now)
	if err != nil {
		failure(w, http.StatusBadRequest, invalidTrackPeriod)
		return
	}
	release, ok := acquireTrackStats(ctx)
	if !ok {
		failure(w, http.StatusServiceUnavailable, trackStatsBusy)
		return
	}
	result, err := engine.Compute(ctx, from, to)
	release()
	if errors.Is(err, trackstats.ErrRange) {
		failure(w, http.StatusBadRequest, invalidTrackPeriod)
		return
	}
	if err != nil {
		log.Printf("station %d: track statistics: %v", id, err)
		failure(w, http.StatusInternalServerError, "The statistics cannot be computed")
		return
	}
	tracks := make([]trackStatRow, 0, min(limit, len(result.Tracks)))
	for i, t := range result.Tracks {
		if i == limit {
			break
		}
		tracks = append(tracks, trackStatRow{TrackStat: t, FirstPlayed: trackStamp(t.First), LastPlayed: trackStamp(t.Last)})
	}
	if len(result.Artists) > limit {
		result.Artists = result.Artists[:limit]
	}
	zone, _, _ := loadStationZone(ctx, s.DB, id)
	filename := fmt.Sprintf("track-stats-%d-%s-%s", id, from.Format("20060102"), to.Format("20060102"))
	if format == "csv" {
		var buffer bytes.Buffer
		out := csv.NewWriter(&buffer)
		_ = out.Write([]string{"rank", "artist", "title", "key", "plays", "first_played", "last_played", "average_gap_sec", "minimum_gap_sec"})
		for i, t := range tracks {
			_ = out.Write([]string{strconv.Itoa(i + 1), safeCSV(t.Artist), safeCSV(t.Title), safeCSV(t.Key), strconv.Itoa(t.Plays), t.FirstPlayed, t.LastPlayed,
				strconv.FormatFloat(t.AverageGap, 'f', 0, 64), strconv.FormatFloat(t.MinimumGap, 'f', 0, 64)})
		}
		out.Flush()
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`.csv"`)
		_, _ = w.Write(buffer.Bytes())
		return
	}
	if download {
		w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`.json"`)
	}
	jsonResponse(w, http.StatusOK, map[string]any{
		"station": map[string]any{"id": id, "name": name, "timezone": zone},
		"period":  period, "from": result.From.Format(time.RFC3339), "to": result.To.Format(time.RFC3339),
		"plays": result.Plays, "unique_tracks": result.UniqueTracks, "top10_share": result.Top10Share,
		"tracks": tracks, "artists": result.Artists, "days": result.Days, "hours": result.Hours, "options": options,
	})
}

func (s *Server) trackStatsPlays(w http.ResponseWriter, r *http.Request, id int64) {
	ctx := r.Context()
	now := s.clock()
	engine, _, ok, err := trackStatsEngine(ctx, s.DB, id, s.Settings.env(), now)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The statistics cannot be computed")
		return
	}
	if !ok {
		failure(w, http.StatusConflict, trackStatsOff)
		return
	}
	query := r.URL.Query()
	key := query.Get("key")
	limit := 50
	if value := query.Get("limit"); value != "" {
		if limit, err = strconv.Atoi(value); err != nil || limit < 1 || limit > 500 {
			failure(w, http.StatusBadRequest, "Invalid limit")
			return
		}
	}
	if key == "" || len(key) > 2048 || !utf8.ValidString(key) {
		failure(w, http.StatusBadRequest, "Invalid track")
		return
	}
	_, from, to, err := trackStatsPeriod(ctx, s.DB, id, query, now)
	if err != nil {
		failure(w, http.StatusBadRequest, invalidTrackPeriod)
		return
	}
	release, ok := acquireTrackStats(ctx)
	if !ok {
		failure(w, http.StatusServiceUnavailable, trackStatsBusy)
		return
	}
	plays, err := engine.PlaysOf(ctx, from, to, key, limit)
	release()
	if errors.Is(err, trackstats.ErrRange) {
		failure(w, http.StatusBadRequest, invalidTrackPeriod)
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The statistics cannot be computed")
		return
	}
	type play struct {
		Start       string  `json:"start"`
		End         string  `json:"end"`
		StartEpoch  float64 `json:"start_epoch"`
		DurationSec float64 `json:"duration_sec"`
		Raw         string  `json:"raw_text"`
	}
	out := make([]play, 0, len(plays))
	for _, p := range plays {
		out = append(out, play{Start: trackStamp(p.Start), End: trackStamp(p.End), StartEpoch: p.Start, DurationSec: p.End - p.Start, Raw: p.Raw})
	}
	jsonResponse(w, http.StatusOK, map[string]any{"key": key, "plays": out})
}

// Prepare answers /top, /plays, /search and /usage before the dispatcher's
// write transaction. They only read, for up to trackStatsTelegramBudget, so
// they hold no lock that would make the recorder's indexing wait, and a
// commit by another writer meanwhile cannot make the reply's write fail.
// For /ia_retry it only does the slow work that must not happen inside that
// transaction.
func (h *TelegramCommands) Prepare(ctx context.Context, db *sql.DB, update telegram.AcceptedUpdate) (telegram.Reply, bool, error) {
	switch update.Command {
	case "top", "plays":
		text, err := h.trackStatsCommand(ctx, db, update.Command, update.Argument)
		return telegram.Reply{Text: text}, err == nil, err
	case "search":
		reply, err := h.searchReply(ctx, db, update.Argument)
		return reply, err == nil, err
	case "ia_retry":
		if h.App != nil && update.Admin {
			// The job itself is changed in the transaction, which refuses what
			// could not be prepared.
			if err := h.App.prepareUploadRetry(ctx, update.Argument); err != nil && ctx.Err() == nil {
				log.Printf("Telegram: preparing the retry of upload %q: %v", update.Argument, err)
			}
		}
	case "usage":
		text, err := h.usageReport(ctx, update.Admin)
		return telegram.Reply{Text: text}, err == nil, err
	}
	return telegram.Reply{}, false, nil
}

// trackStatsCommand answers /top ID [24h|7d|30d] and /plays ID TEXT (in
// the last year).
func (h *TelegramCommands) trackStatsCommand(ctx context.Context, q trackStatsQuerier, command, argument string) (string, error) {
	idText, rest, _ := strings.Cut(argument, " ")
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id < 1 {
		return i18n.T(h.Language, "Invalid station ID."), nil
	}
	var name string
	if err := q.QueryRowContext(ctx, "SELECT name FROM stations WHERE id=?", id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return i18n.T(h.Language, "Station not found."), nil
	} else if err != nil {
		return "", err
	}
	now := trackStatsNow().UTC()
	engine, _, ok, err := trackStatsEngine(ctx, q, id, trackStatsEnv, now)
	if err != nil {
		return "", err
	}
	if !ok {
		return i18n.Tf(h.Language, "%s: track statistics are off.", name), nil
	}
	// The dispatcher prepares the command before its write transaction (see
	// Prepare): write nothing and keep the work short. An error here would
	// leave the update pending and retried, so limits become replies.
	engine.ReadOnly = true
	engine.Deadline = time.Now().Add(trackStatsTelegramBudget)
	limited := func(err error) (string, bool) {
		switch {
		case errors.Is(err, trackstats.ErrTooSlow):
			return i18n.Tf(h.Language, "%s: the statistics take too long to compute here. Open them once in the web interface for the whole period, then try again.", name), true
		case errors.Is(err, trackstats.ErrRange):
			return i18n.T(h.Language, "This action is not supported."), true
		}
		return "", false
	}
	_, loc, err := loadStationZone(ctx, q, id)
	if err != nil {
		return "", err
	}
	if command == "top" {
		period := rest
		if period == "" {
			period = "7d"
		}
		_, from, to, err := trackStatsPeriod(ctx, q, id, url.Values{"period": {period}}, now)
		if err != nil || period == "all" {
			return i18n.T(h.Language, "This action is not supported."), nil
		}
		result, err := engine.Compute(ctx, from, to)
		if reply, ok := limited(err); ok {
			return reply, nil
		}
		if err != nil {
			return "", err
		}
		var lines []string
		for i, t := range result.Tracks {
			if i == 10 {
				break
			}
			lines = append(lines, i18n.Tf(h.Language, "%d. %s – %d plays", i+1, trackLabel(t.Artist, t.Title), t.Plays))
		}
		if result.Plays > 0 {
			lines = append(lines, i18n.Tf(h.Language, "%d plays of %d different tracks.", result.Plays, result.UniqueTracks))
		}
		return telegramText(h.Language, i18n.Tf(h.Language, "%s - top tracks (%s)", name, period), lines), nil
	}
	// The last year, in whole UTC days, so finished days come from the cache.
	from, to := now.Add(-trackPlaysWindow).Truncate(24*time.Hour), now
	if first, ok, err := earliestChange(ctx, q, id); err != nil {
		return "", err
	} else if ok && first.After(from) && first.Before(to) {
		from = first.UTC().Truncate(24 * time.Hour)
	}
	result, err := engine.Compute(ctx, from, to)
	if reply, ok := limited(err); ok {
		return reply, nil
	}
	if err != nil {
		return "", err
	}
	key, found := result.Find(engine.Options, rest)
	if !found {
		return i18n.Tf(h.Language, "%s: no matching track was played.", name), nil
	}
	plays, err := engine.PlaysOf(ctx, from, to, key, 10)
	if reply, ok := limited(err); ok {
		return reply, nil
	}
	if err != nil {
		return "", err
	}
	label := key
	for _, t := range result.Tracks {
		if t.Key == key {
			label = trackLabel(t.Artist, t.Title)
			break
		}
	}
	var lines []string
	for _, p := range plays {
		lines = append(lines, stationStamp(epochTime(p.Start), loc, false))
	}
	return telegramText(h.Language, i18n.Tf(h.Language, "%s - plays of %s (last %d)", name, label, len(plays)), lines), nil
}

func trackLabel(artist, title string) string {
	if artist == "" {
		return title
	}
	return artist + " - " + title
}
