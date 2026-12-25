package server

import (
	"database/sql"
	"errors"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/useragent"
)

// An extra stream is recorded as its own station row (own recorder, timeline,
// daily archive and retention) linked to the main station. Starting or
// stopping the main station also starts or stops its streams.

// streamLabel is the form of a label. It is display text, so it may have
// accents and the parentheses of names such as "AAC (HE-AAC) 64k".
var streamLabel = regexp.MustCompile(`^[\pL\pN][\pL\pM\pN ._()+/-]{0,39}$`)

// labelSlug makes the end of a folder name from a label; "" when the label
// has no ASCII letter or digit.
func labelSlug(label string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(label) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func (s *Server) addStream(w http.ResponseWriter, r *http.Request, parent int64) {
	var request struct {
		Label     string `json:"label"`
		StreamURL string `json:"stream_url"`
		Profile   string `json:"profile"`
		// UserAgent omitted copies the main station's value; "" means the
		// defaults.
		UserAgent *string `json:"user_agent,omitempty"`
		// Slug names the stream's recordings folder; "" derives it from
		// the main station's slug and the label.
		Slug string `json:"slug,omitempty"`
		// Mode, TranscodeCodec, Bitrate, SegmentMinutes and Sound are the
		// stream's own recording settings; without mode it copies those of
		// the main station.
		Mode           string          `json:"mode,omitempty"`
		TranscodeCodec string          `json:"transcode_codec,omitempty"`
		Bitrate        string          `json:"bitrate,omitempty"`
		SegmentMinutes int             `json:"segment_minutes,omitempty"`
		Sound          *recorder.Sound `json:"sound,omitempty"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid stream details")
		return
	}
	request.Label = strings.TrimSpace(request.Label)
	if !streamLabel.MatchString(request.Label) {
		failure(w, http.StatusBadRequest, "Invalid stream label: use 1 to 40 letters, digits, spaces or . _ ( ) + / - and start with a letter or digit")
		return
	}
	u, err := url.Parse(request.StreamURL)
	if err != nil || len(request.StreamURL) > 2048 ||
		(u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		failure(w, http.StatusBadRequest, "Invalid stream details")
		return
	}
	request.Slug = strings.TrimSpace(request.Slug)
	if request.Slug != "" && !stationSlug.MatchString(request.Slug) {
		failure(w, http.StatusBadRequest, "Invalid stream folder name")
		return
	}
	if request.Slug == "" && labelSlug(request.Label) == "" {
		failure(w, http.StatusBadRequest, "No folder name can be made from this label; enter one in the folder name field")
		return
	}
	if request.UserAgent != nil {
		ua, err := useragent.Normalize(*request.UserAgent)
		if err != nil {
			failure(w, http.StatusBadRequest, "Invalid stream details")
			return
		}
		request.UserAgent = &ua
	}
	if request.Profile != "" && request.Profile != "legacy" {
		if _, _, err := recorder.Profile(request.Profile).Encoding("mp3"); err != nil {
			failure(w, http.StatusBadRequest, "Invalid profile")
			return
		}
	}
	if request.Mode != "" {
		settings := stationSettings{Mode: request.Mode, TranscodeCodec: request.TranscodeCodec, Bitrate: request.Bitrate}
		settings.fillBypassDefaults()
		request.TranscodeCodec, request.Bitrate = settings.TranscodeCodec, settings.Bitrate
		if request.Mode != "bypass" && request.Mode != "transcode" {
			failure(w, http.StatusBadRequest, "Invalid recording mode: use bypass or transcode")
			return
		}
		if _, _, err := recorder.LegacyEncoding("transcode", request.TranscodeCodec, request.Bitrate, "mp3"); err != nil {
			failure(w, http.StatusBadRequest, "Invalid encoding settings")
			return
		}
	}
	if message := checkSound(request.Sound, request.Mode, request.TranscodeCodec, request.Bitrate); message != "" {
		failure(w, http.StatusBadRequest, message)
		return
	}
	if request.SegmentMinutes < 0 || request.SegmentMinutes > 60 {
		failure(w, http.StatusBadRequest, "Invalid segment length: 1 to 60 minutes")
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The stream cannot be saved")
		return
	}
	defer tx.Rollback()
	var name, slug string
	var linked int
	err = tx.QueryRowContext(r.Context(), `SELECT s.name,s.slug,(SELECT count(*) FROM go_station_streams WHERE station_id=s.id)
		FROM stations s WHERE s.id=?`, parent).Scan(&name, &slug, &linked)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The stream cannot be saved")
		return
	}
	if linked != 0 {
		failure(w, http.StatusBadRequest, "Extra streams can only be added to a main station")
		return
	}
	childName := name + " (" + request.Label + ")"
	if utf8.RuneCountInString(childName) > 200 {
		childName = string([]rune(childName)[:200])
	}
	childSlug := slug + "-" + labelSlug(request.Label)
	if len(childSlug) > 101 {
		childSlug = childSlug[:101]
	}
	if request.Slug != "" {
		childSlug = request.Slug
	}
	result, err := tx.ExecContext(r.Context(), `INSERT INTO stations
		(name,slug,stream_url,description,mode,transcode_codec,bitrate,segment_minutes,auto_start,retention_days,is_recording,created_at)
		SELECT ?,?,?,description,mode,transcode_codec,bitrate,segment_minutes,auto_start,retention_days,0,? FROM stations WHERE id=?`,
		childName, childSlug, request.StreamURL, time.Now().UTC().Format(time.RFC3339Nano), parent)
	if err != nil {
		var sqliteErr sqlite3.Error
		if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
			// Different labels can give the same folder name.
			var same int
			labelErr := tx.QueryRowContext(r.Context(), `SELECT count(*) FROM go_station_streams WHERE parent_id=? AND label=?`, parent, request.Label).Scan(&same)
			switch {
			case request.Slug != "":
				failure(w, http.StatusConflict, "A station or stream with this folder name already exists")
			case labelErr == nil && same == 0:
				failure(w, http.StatusConflict, "The folder name made from this label is already in use; enter another one in the folder name field")
			default:
				failure(w, http.StatusConflict, "A stream with this label already exists")
			}
		} else {
			log.Printf("stream creation failed: %v", err)
			failure(w, http.StatusInternalServerError, "The stream cannot be saved")
		}
		return
	}
	id, err := result.LastInsertId()
	if err == nil {
		_, err = tx.ExecContext(r.Context(), `INSERT INTO go_station_streams(station_id,parent_id,label) VALUES(?,?,?)`, id, parent, request.Label)
	}
	if err == nil && request.Mode != "" {
		_, err = tx.ExecContext(r.Context(), `UPDATE stations SET mode=?,transcode_codec=?,bitrate=? WHERE id=?`,
			request.Mode, request.TranscodeCodec, request.Bitrate, id)
	}
	if err == nil && request.SegmentMinutes > 0 {
		_, err = tx.ExecContext(r.Context(), `UPDATE stations SET segment_minutes=? WHERE id=?`, request.SegmentMinutes, id)
	}
	if err == nil {
		sound := request.Sound
		if sound == nil && request.Mode == "" {
			var inherited recorder.Sound
			inherited, err = loadStationSound(r.Context(), tx, parent)
			sound = &inherited
		}
		if err == nil && sound != nil {
			err = setStationSound(r.Context(), tx, id, *sound, s.clock())
		}
	}
	if err == nil && request.Profile != "" && request.Profile != "legacy" {
		_, err = tx.ExecContext(r.Context(), `INSERT INTO station_profiles(station_id,profile) VALUES(?,?)`, id, request.Profile)
	}
	if err == nil {
		if request.UserAgent == nil {
			err = copyStationUserAgent(r.Context(), tx, id, parent, s.clock())
		} else if *request.UserAgent != "" {
			err = setStationUserAgent(r.Context(), tx, id, *request.UserAgent, s.clock())
		}
	}
	if err == nil {
		// An extra stream is the same station: same time zone and location.
		err = copyStationPlace(r.Context(), tx, id, parent, s.clock())
	}
	if err == nil {
		// A new stream of a station that is recording starts with it.
		_, err = tx.ExecContext(r.Context(), `INSERT INTO go_station_intents(station_id,desired,last_attempt,error)
			SELECT ?,1,0,'' FROM go_station_intents WHERE station_id=? AND desired=1`, id, parent)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("stream creation failed: %v", err)
		failure(w, http.StatusInternalServerError, "The stream cannot be saved")
		return
	}
	jsonResponse(w, http.StatusCreated, map[string]any{"id": id, "slug": childSlug})
}

type usageReporter interface {
	Usage() []recorder.Usage
	RecorderLimits() recorder.Limits
}

// capacity reports what the running recorders use and the configured
// limits.
func (s *Server) capacity(w http.ResponseWriter, r *http.Request) {
	reporter, ok := s.Recorders.(usageReporter)
	if !ok {
		failure(w, http.StatusServiceUnavailable, "The recorder is not available")
		return
	}
	usage := reporter.Usage()
	names := map[int64]string{}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,name FROM stations`)
	if err == nil {
		for rows.Next() {
			var id int64
			var name string
			if rows.Scan(&id, &name) == nil {
				names[id] = name
			}
		}
		rows.Close()
	}
	type recorderRow struct {
		recorder.Usage
		Name string `json:"name"`
	}
	recorders := make([]recorderRow, 0, len(usage))
	var cpu float64
	var input, output int64
	measured := false
	for _, u := range usage {
		recorders = append(recorders, recorderRow{Usage: u, Name: names[u.StationID]})
		if u.CPUPercent >= 0 {
			cpu += u.CPUPercent
			measured = true
		}
		input += u.InputKbps
		output += u.OutputKbps
	}
	cores := recorder.Cores()
	share := -1.0
	if measured || len(usage) == 0 {
		share = cpu / float64(cores)
	}
	snap := s.limitsSnapshot(r.Context())
	jsonResponse(w, http.StatusOK, map[string]any{"cores": cores, "opus_speed": s.OpusSpeed, "pools": snap.Pools,
		"limits": capacityLimits(reporter.RecorderLimits(), snap), "running": len(usage), "cpu_percent_of_all_cores": share,
		"input_kbps": input, "output_kbps": output, "recorders": recorders})
}
