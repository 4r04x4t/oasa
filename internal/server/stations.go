package server

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/useragent"
)

var stationSlug = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,100}$`)

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type stationSettings struct {
	Name           string `json:"name"`
	Slug           string `json:"slug"`
	StreamURL      string `json:"stream_url"`
	Description    string `json:"description"`
	Mode           string `json:"mode"`
	TranscodeCodec string `json:"transcode_codec"`
	Bitrate        string `json:"bitrate"`
	SegmentMinutes int    `json:"segment_minutes"`
	AutoStart      bool   `json:"auto_start"`
	RetentionDays  int    `json:"retention_days"`
	// RetentionEnabled opts the station into retention; omitted keeps the
	// current choice. retention_days alone never deletes anything.
	RetentionEnabled *bool `json:"retention_enabled,omitempty"`
	// UserAgent is the custom User-Agent sent to the stream server. Omitted
	// keeps the current value (none on create); "" returns to the defaults.
	UserAgent *string `json:"user_agent,omitempty"`
	// TimeZone is the IANA zone times are shown in. Omitted keeps the
	// current zone (UTC on create); "" or "UTC" clears it.
	TimeZone *string `json:"timezone,omitempty"`
	// Location is where the station broadcasts from. Omitted keeps the
	// current one; an empty object clears it.
	Location *stationLocation `json:"location,omitempty"`
	// Capture ("audio" or "metadata"), MetadataLog ("timestamps" or
	// "tracklist"), TitleOrder and TitleIgnore are the title options; each
	// omitted keeps the current value (the default on create).
	Capture     *string   `json:"capture,omitempty"`
	MetadataLog *string   `json:"metadata_log,omitempty"`
	TitleOrder  *string   `json:"title_order,omitempty"`
	TitleIgnore *[]string `json:"title_ignore,omitempty"`
	// Sound are the encoder choices of the form's formats, Profile the
	// recording profile ("legacy": the form's format). Omitted keeps the
	// current ones. Like the format, both take effect at the next start.
	Sound   *recorder.Sound `json:"sound,omitempty"`
	Profile *string         `json:"profile,omitempty"`
	// Password is the current password of the user; it is needed only when
	// retention deletion is enabled (OASA_RETENTION_DELETE) and the change
	// turns retention on or shortens the retention period.
	Password string `json:"password,omitempty"`
}

// mergeTitles applies the sent title options to current.
func (request *stationSettings) mergeTitles(current titleOptions) titleOptions {
	if request.Capture != nil {
		current.Capture = *request.Capture
	}
	if request.MetadataLog != nil {
		current.MetadataLog = *request.MetadataLog
	}
	if request.TitleOrder != nil {
		current.TitleOrder = *request.TitleOrder
	}
	if request.TitleIgnore != nil {
		current.TitleIgnore = append([]string{}, (*request.TitleIgnore)...)
	}
	return current
}

// titlesSent reports whether any title option was sent.
func (request *stationSettings) titlesSent() bool {
	return request.Capture != nil || request.MetadataLog != nil || request.TitleOrder != nil || request.TitleIgnore != nil
}

// checkTitles validates the sent title options and returns the API error
// message, or "".
func (request *stationSettings) checkTitles() string {
	merged := request.mergeTitles(defaultTitleOptions())
	if merged.normalize() != nil {
		return invalidTitleOptions
	}
	return ""
}

// saveTitles stores the sent title options merged into the current ones.
func (request *stationSettings) saveTitles(ctx context.Context, tx *sql.Tx, id int64, now time.Time) error {
	if !request.titlesSent() {
		return nil
	}
	current, err := loadTitleOptions(ctx, tx, id)
	if err != nil {
		return err
	}
	return setTitleOptions(ctx, tx, id, request.mergeTitles(current), now)
}

// normalizePlace checks the optional time zone and location in place and
// returns the API error message, or "".
func (request *stationSettings) normalizePlace() string {
	if request.TimeZone != nil {
		name, _, err := parseTimeZone(*request.TimeZone)
		if err != nil {
			return invalidTimeZone
		}
		request.TimeZone = &name
	}
	if request.Location != nil {
		location, err := request.Location.normalize()
		if err != nil {
			return invalidLocation
		}
		request.Location = &location
	}
	return ""
}

// savePlace stores the time zone and location fields that were sent.
func (request *stationSettings) savePlace(ctx context.Context, exec sqlExecer, id int64, now time.Time) error {
	if request.TimeZone != nil {
		if err := setStationTimeZone(ctx, exec, id, *request.TimeZone, now); err != nil {
			return err
		}
	}
	if request.Location != nil {
		return setStationLocation(ctx, exec, id, *request.Location, now)
	}
	return nil
}

// normalizeUserAgent trims and checks the optional User-Agent in place.
func (request *stationSettings) normalizeUserAgent() bool {
	if request.UserAgent == nil {
		return true
	}
	ua, err := useragent.Normalize(*request.UserAgent)
	if err != nil {
		return false
	}
	request.UserAgent = &ua
	return true
}

// fillBypassDefaults populates legacy transcode columns when recording in
// bypass mode so an omitted codec or bitrate passes validation.
func (request *stationSettings) fillBypassDefaults() {
	if request.Mode == "bypass" {
		if request.TranscodeCodec == "" {
			request.TranscodeCodec = "mp3"
		}
		if request.Bitrate == "" {
			request.Bitrate = "192k"
		}
	}
}

func (request *stationSettings) valid() string {
	if !request.normalizeUserAgent() {
		return invalidUserAgent
	}
	request.Name = strings.TrimSpace(request.Name)
	if request.Name == "" || !utf8.ValidString(request.Name) || utf8.RuneCountInString(request.Name) > 200 {
		return "Invalid station name"
	}
	if !stationSlug.MatchString(request.Slug) {
		return "Invalid station identifier: use letters, digits, hyphens and underscores"
	}
	if len(request.Description) > 2000 {
		return "Invalid station details"
	}
	u, err := url.Parse(request.StreamURL)
	if len(request.StreamURL) > 2048 || err != nil || u.Hostname() == "" ||
		(u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return "Invalid stream address: use an http or https address"
	}
	if request.Mode != "bypass" && request.Mode != "transcode" {
		return "Invalid recording mode: use bypass or transcode"
	}
	if request.SegmentMinutes < 1 || request.SegmentMinutes > 60 {
		return "Invalid segment length: 1 to 60 minutes"
	}
	if request.RetentionDays < 1 || request.RetentionDays > 3650 {
		return "Invalid retention period: 1 to 3650 days"
	}
	if _, _, encodingErr := recorder.LegacyEncoding("transcode", request.TranscodeCodec, request.Bitrate, "mp3"); encodingErr != nil {
		return "Invalid encoding settings"
	}
	if request.Profile != nil && !validProfile(*request.Profile) {
		return "Invalid profile"
	}
	return checkSound(request.Sound, request.Mode, request.TranscodeCodec, request.Bitrate)
}

// saveSound stores the sent encoder choices and profile.
func (request *stationSettings) saveSound(ctx context.Context, exec sqlExecer, id int64, now time.Time) error {
	if request.Sound != nil {
		if err := setStationSound(ctx, exec, id, *request.Sound, now); err != nil {
			return err
		}
	}
	if request.Profile != nil {
		return setStationProfile(ctx, exec, id, *request.Profile)
	}
	return nil
}

func recordIntent(ctx context.Context, exec sqlExecer, id int64, desired bool) error {
	result, err := exec.ExecContext(ctx, `INSERT INTO go_station_intents(station_id,desired,last_attempt,error)
		SELECT id,?,0,'' FROM stations WHERE id=?
		ON CONFLICT(station_id) DO UPDATE SET desired=excluded.desired,last_attempt=0,error=''`, desired, id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// KeepRecordingIntent saves a start request for a station that records, or
// should, without one ("Start when the server starts"), so it is started
// again after a cap or limit stopped or refused it. A saved start or stop
// request stays as it is.
func KeepRecordingIntent(ctx context.Context, exec sqlExecer, id int64) error {
	_, err := exec.ExecContext(ctx, `INSERT INTO go_station_intents(station_id,desired,last_attempt,error)
		SELECT id,1,0,'' FROM stations WHERE id=? ON CONFLICT(station_id) DO NOTHING`, id)
	return err
}

// setRecordingIntent starts or stops a station together with its extra
// streams, in one transaction.
func (s *Server) setRecordingIntent(ctx context.Context, id int64, desired bool) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := recordIntents(ctx, tx, id, desired); err != nil {
		return err
	}
	return tx.Commit()
}

// recordIntents records the wish to start or stop a station and its extra
// streams.
func recordIntents(ctx context.Context, tx *sql.Tx, id int64, desired bool) error {
	if err := recordIntent(ctx, tx, id, desired); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT station_id FROM go_station_streams WHERE parent_id=?`, id)
	if err != nil {
		return err
	}
	var streams []int64
	for rows.Next() {
		var stream int64
		if err := rows.Scan(&stream); err != nil {
			rows.Close()
			return err
		}
		streams = append(streams, stream)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, stream := range streams {
		if err := recordIntent(ctx, tx, stream, desired); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) createStation(w http.ResponseWriter, r *http.Request, user User) {
	var request stationSettings
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid station details")
		return
	}
	if !request.normalizeUserAgent() {
		failure(w, http.StatusBadRequest, invalidUserAgent)
		return
	}
	if message := request.normalizePlace(); message != "" {
		failure(w, http.StatusBadRequest, message)
		return
	}
	if message := request.checkTitles(); message != "" {
		failure(w, http.StatusBadRequest, message)
		return
	}
	request.fillBypassDefaults()
	if request.RetentionDays == 0 {
		request.RetentionDays = 30
	}
	if message := request.valid(); message != "" {
		failure(w, http.StatusBadRequest, message)
		return
	}
	if s.RetentionDelete && request.RetentionEnabled != nil && *request.RetentionEnabled &&
		!s.requireConfirmation(w, r, user, request.Password, "Enter your current password to turn on deletion") {
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be saved")
		return
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(r.Context(), `INSERT INTO stations
		(name,slug,stream_url,description,mode,transcode_codec,bitrate,segment_minutes,auto_start,retention_days,is_recording,created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,0,?)`, request.Name, request.Slug, request.StreamURL, request.Description,
		request.Mode, request.TranscodeCodec, request.Bitrate, request.SegmentMinutes, request.AutoStart, request.RetentionDays,
		time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		log.Printf("station creation failed: %v", err)
		var sqliteErr sqlite3.Error
		if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
			failure(w, http.StatusConflict, "The station identifier is already in use")
		} else {
			failure(w, http.StatusInternalServerError, "The station cannot be saved")
		}
		return
	}
	id, err := result.LastInsertId()
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station ID cannot be read")
		return
	}
	if request.RetentionEnabled != nil && *request.RetentionEnabled {
		if err := setRetentionPolicy(r.Context(), tx, id, true, s.clock()); err != nil {
			failure(w, http.StatusInternalServerError, "The station cannot be saved")
			return
		}
	}
	if request.UserAgent != nil && *request.UserAgent != "" {
		if err := setStationUserAgent(r.Context(), tx, id, *request.UserAgent, s.clock()); err != nil {
			failure(w, http.StatusInternalServerError, "The station cannot be saved")
			return
		}
	}
	if err := request.savePlace(r.Context(), tx, id, s.clock()); err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be saved")
		return
	}
	if err := request.saveTitles(r.Context(), tx, id, s.clock()); err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be saved")
		return
	}
	if err := request.saveSound(r.Context(), tx, id, s.clock()); err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be saved")
		return
	}
	if err := tx.Commit(); err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be saved")
		return
	}
	jsonResponse(w, http.StatusCreated, map[string]int64{"id": id})
}

func (s *Server) stationAction(w http.ResponseWriter, r *http.Request, user User) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/stations/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id < 1 {
		failure(w, http.StatusBadRequest, "Invalid station")
		return
	}
	switch parts[1] {
	case "rename":
		s.renameStation(w, r, id, user)
		return
	case "delete":
		s.deleteStation(w, r, id, user)
		return
	case "streams":
		s.addStream(w, r, id)
		return
	case "restart":
		s.restartStation(w, r, id)
		return
	case "settings":
		var request stationSettings
		if decodeJSON(w, r, &request) != nil {
			failure(w, http.StatusBadRequest, "Invalid station details")
			return
		}
		if !request.normalizeUserAgent() {
			failure(w, http.StatusBadRequest, invalidUserAgent)
			return
		}
		if message := request.normalizePlace(); message != "" {
			failure(w, http.StatusBadRequest, message)
			return
		}
		if message := request.checkTitles(); message != "" {
			failure(w, http.StatusBadRequest, message)
			return
		}
		request.fillBypassDefaults()
		if message := request.valid(); message != "" {
			failure(w, http.StatusBadRequest, message)
			return
		}
		if !s.confirmRetentionChange(w, r, id, user, request) {
			return
		}
		tx, updateErr := s.DB.BeginTx(r.Context(), nil)
		if updateErr != nil {
			failure(w, http.StatusInternalServerError, "The station cannot be changed")
			return
		}
		defer tx.Rollback()
		result, updateErr := tx.ExecContext(r.Context(), `UPDATE stations SET name=?,stream_url=?,description=?,mode=?,
			transcode_codec=?,bitrate=?,segment_minutes=?,auto_start=?,retention_days=? WHERE id=? AND slug=?`,
			request.Name, request.StreamURL, request.Description, request.Mode, request.TranscodeCodec,
			request.Bitrate, request.SegmentMinutes, request.AutoStart, request.RetentionDays, id, request.Slug)
		if updateErr != nil {
			log.Printf("station settings update failed: %v", updateErr)
			failure(w, http.StatusInternalServerError, "The station cannot be changed")
			return
		}
		n, updateErr := result.RowsAffected()
		if updateErr != nil {
			failure(w, http.StatusInternalServerError, "The station cannot be changed")
			return
		}
		if n != 1 {
			failure(w, http.StatusNotFound, "The station, or its unchanged identifier, was not found")
			return
		}
		if request.RetentionEnabled != nil {
			updateErr = setRetentionPolicy(r.Context(), tx, id, *request.RetentionEnabled, s.clock())
		}
		if updateErr == nil && request.UserAgent != nil {
			updateErr = setStationUserAgent(r.Context(), tx, id, *request.UserAgent, s.clock())
		}
		if updateErr == nil {
			updateErr = request.savePlace(r.Context(), tx, id, s.clock())
		}
		if updateErr == nil {
			updateErr = request.saveTitles(r.Context(), tx, id, s.clock())
		}
		if updateErr == nil {
			updateErr = request.saveSound(r.Context(), tx, id, s.clock())
		}
		if updateErr != nil || tx.Commit() != nil {
			failure(w, http.StatusInternalServerError, "The station cannot be changed")
			return
		}
		jsonResponse(w, http.StatusOK, map[string]string{"status": "saved"})
		return
	case "start":
		if s.Recorders == nil {
			failure(w, http.StatusServiceUnavailable, "The recorder is not available")
			return
		}
		err = s.setRecordingIntent(r.Context(), id, true)
	case "stop":
		if s.Recorders == nil {
			failure(w, http.StatusServiceUnavailable, "The recorder is not available")
			return
		}
		err = s.setRecordingIntent(r.Context(), id, false)
	case "profile":
		if s.Recorders == nil {
			failure(w, http.StatusServiceUnavailable, "The recorder is not available")
			return
		}
		var payload struct {
			Profile string `json:"profile"`
		}
		if decodeJSON(w, r, &payload) != nil {
			failure(w, http.StatusBadRequest, "Invalid profile")
			return
		}
		err = s.Recorders.SetProfile(r.Context(), id, payload.Profile)
	default:
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	if err != nil {
		log.Printf("station %d %s: %v", id, parts[1], err)
		failure(w, http.StatusConflict, "The action cannot be performed; details are in the server log")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

// confirmRetentionChange asks for the current password when a station
// settings change widens automatic deletion: retention turned on, or the
// retention period shortened while retention is on. It matters only with
// OASA_RETENTION_DELETE, since without it retention only previews. It
// answers the request and reports false when the change may not go on.
func (s *Server) confirmRetentionChange(w http.ResponseWriter, r *http.Request, id int64, user User, request stationSettings) bool {
	if !s.RetentionDelete {
		return true
	}
	var wasDays sql.NullInt64
	var wasEnabled bool
	err := s.DB.QueryRowContext(r.Context(), `SELECT s.retention_days,p.station_id IS NOT NULL FROM stations s
		LEFT JOIN go_retention_policies p ON p.station_id=s.id WHERE s.id=?`, id).Scan(&wasDays, &wasEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return true // the UPDATE answers 404
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be changed")
		return false
	}
	enabled := wasEnabled
	if request.RetentionEnabled != nil {
		enabled = *request.RetentionEnabled
	}
	switch {
	case !enabled:
		return true
	case !wasEnabled:
		return s.requireConfirmation(w, r, user, request.Password, "Enter your current password to turn on deletion")
	case wasDays.Valid && int64(request.RetentionDays) < wasDays.Int64:
		return s.requireConfirmation(w, r, user, request.Password, "Enter your current password to shorten the retention period")
	}
	return true
}
