package server

import (
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/metadata"
)

func (s *Server) stations(w http.ResponseWriter, r *http.Request, user User) {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT s.id,s.name,s.slug,s.stream_url,s.mode,s.transcode_codec,s.bitrate,
		s.segment_minutes,s.auto_start,COALESCE(s.description,''),COALESCE(s.retention_days,30),COALESCE(p.profile,'legacy'),COALESCE(i.error,''),
		src.codec,src.profile,src.bit_rate,src.channels,src.sample_rate,src.decision,src.probed_at,rp.station_id IS NOT NULL,COALESCE(l.parent_id,0),COALESCE(l.label,''),
		COALESCE(o.user_agent,''),COALESCE(o.timezone,''),COALESCE(o.location,''),COALESCE(o.country,''),o.latitude,o.longitude FROM stations s
		LEFT JOIN station_profiles p ON p.station_id=s.id LEFT JOIN go_station_intents i ON i.station_id=s.id
		LEFT JOIN go_station_sources src ON src.station_id=s.id
		LEFT JOIN go_retention_policies rp ON rp.station_id=s.id LEFT JOIN go_station_streams l ON l.station_id=s.id
		LEFT JOIN go_station_options o ON o.station_id=s.id
		ORDER BY s.name,s.id`)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The stations cannot be read")
		return
	}
	defer rows.Close()
	stations := make([]map[string]any, 0)
	for rows.Next() {
		var id, segmentMinutes, autoStart, retentionDays int64
		var name, slug, streamURL, mode, codec, bitrate, description, profile, intentError string
		var sourceCodec, sourceProfile, decision, probedAt sql.NullString
		var sourceRate, sourceChannels, sourceSampleRate sql.NullInt64
		var retentionEnabled bool
		var parentID int64
		var streamLabel, userAgent, zone, place, country string
		var latitude, longitude sql.NullFloat64
		if err := rows.Scan(&id, &name, &slug, &streamURL, &mode, &codec, &bitrate, &segmentMinutes, &autoStart, &description, &retentionDays, &profile, &intentError,
			&sourceCodec, &sourceProfile, &sourceRate, &sourceChannels, &sourceSampleRate, &decision, &probedAt, &retentionEnabled, &parentID, &streamLabel, &userAgent,
			&zone, &place, &country, &latitude, &longitude); err != nil {
			failure(w, http.StatusInternalServerError, "The stations cannot be read")
			return
		}
		state, stateError, recoveryError := "unavailable", "", ""
		metadataState, metadataError := "unavailable", ""
		var currentTrack *metadata.Track
		if s.Recorders != nil {
			state, stateError, recoveryError = s.Recorders.Snapshot(id)
			metadataState, currentTrack, metadataError = s.Recorders.CurrentTrack(id)
		}
		if intentError != "" {
			stateError = intentError
		}
		station := map[string]any{"id": id, "name": name, "slug": slug, "stream_url": streamURL, "mode": mode,
			"transcode_codec": codec, "bitrate": bitrate, "segment_minutes": segmentMinutes, "auto_start": autoStart != 0,
			"description": description, "retention_days": retentionDays, "retention_enabled": retentionEnabled,
			"profile": profile, "is_recording": state == "recording", "recorder_state": state, "recorder_error": stateError, "recovery_error": recoveryError,
			"metadata_state": metadataState, "metadata_error": metadataError, "current_track": currentTrack,
			"source":    sourceSummary(sourceCodec, sourceProfile, sourceRate, sourceChannels, sourceSampleRate, decision, probedAt),
			"parent_id": parentID, "stream_label": streamLabel, "declared": s.DeclaredSlugs[slug],
			"timezone": displayZoneName(zone), "location": locationJSON(place, country, latitude, longitude)}
		// Some providers issue User-Agents that act as access tokens, and
		// only admins can change the value, so only admins see it.
		if user.Role == "admin" {
			station["user_agent"] = userAgent
		}
		stations = append(stations, station)
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The stations cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"stations": stations})
}

func stationID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.URL.Query().Get("station_id"), 10, 64)
	if err != nil || id < 1 {
		return 0, errors.New("invalid station")
	}
	return id, nil
}

func (s *Server) timeline(w http.ResponseWriter, r *http.Request) {
	id, err := stationID(r)
	if err != nil {
		failure(w, http.StatusBadRequest, "Invalid station")
		return
	}
	var name, slug string
	err = s.DB.QueryRowContext(r.Context(), "SELECT name,slug FROM stations WHERE id=?", id).Scan(&name, &slug)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be read")
		return
	}
	zone, _, err := loadStationZone(r.Context(), s.DB, id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be read")
		return
	}
	segments, err := archive.Segments(r.Context(), s.DB, id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The archive index cannot be read")
		return
	}
	finalizedRows, err := s.DB.QueryContext(r.Context(), `SELECT f.segment_id FROM go_finalized_segments f
		JOIN segments s ON s.id=f.segment_id WHERE s.station_id=?`, id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The segment status cannot be read")
		return
	}
	finalized := make(map[int64]bool)
	for finalizedRows.Next() {
		var segmentID int64
		if err := finalizedRows.Scan(&segmentID); err != nil {
			finalizedRows.Close()
			failure(w, http.StatusInternalServerError, "The segment status cannot be read")
			return
		}
		finalized[segmentID] = true
	}
	if err := finalizedRows.Err(); err != nil {
		finalizedRows.Close()
		failure(w, http.StatusInternalServerError, "The segment status cannot be read")
		return
	}
	if err := finalizedRows.Close(); err != nil {
		failure(w, http.StatusInternalServerError, "The segment status cannot be read")
		return
	}
	salvaged, err := s.salvagedSegments(r, id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The segment status cannot be read")
		return
	}
	var dayStart, dayEnd time.Time
	if date := r.URL.Query().Get("date"); date != "" {
		dayStart, err = time.Parse("2006-01-02", date)
		if err != nil {
			failure(w, http.StatusBadRequest, "Invalid date")
			return
		}
		dayEnd = dayStart.Add(24 * time.Hour)
	}
	result := make([]map[string]any, 0, len(segments))
	var earliest, latest any
	var latestTime time.Time
	var duration float64
	for _, segment := range segments {
		if !dayStart.IsZero() && (!segment.End.After(dayStart) || !segment.Start.Before(dayEnd)) {
			continue
		}
		if earliest == nil {
			earliest = segment.Start.UTC().Format(time.RFC3339Nano)
		}
		if latestTime.IsZero() || segment.End.After(latestTime) {
			latestTime = segment.End
			latest = latestTime.UTC().Format(time.RFC3339Nano)
		}
		duration += segment.End.Sub(segment.Start).Seconds()
		result = append(result, map[string]any{"id": segment.ID, "start_time": segment.Start.UTC().Format(time.RFC3339Nano),
			"end_time": segment.End.UTC().Format(time.RFC3339Nano), "duration_sec": segment.End.Sub(segment.Start).Seconds(),
			"publishable": finalized[segment.ID], "salvaged": salvaged[segment.ID]})
	}
	query := `SELECT id,COALESCE(artist,''),COALESCE(title,''),raw_text,timestamp,timestamp_epoch,COALESCE(duration_sec,0)
		FROM metadata_logs WHERE station_id=?`
	args := []any{id}
	if !dayStart.IsZero() {
		query += " AND timestamp_epoch>=? AND timestamp_epoch<?"
		args = append(args, dayStart.Unix(), dayEnd.Unix())
	}
	query += " ORDER BY timestamp_epoch DESC,id DESC LIMIT 1001"
	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	defer rows.Close()
	tracks := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var artist, title, raw, stamp string
		var epoch, trackDuration float64
		if err := rows.Scan(&id, &artist, &title, &raw, &stamp, &epoch, &trackDuration); err != nil {
			failure(w, http.StatusInternalServerError, "The track list cannot be read")
			return
		}
		tracks = append(tracks, map[string]any{"id": id, "artist": artist, "title": title, "raw_text": raw,
			"timestamp": stamp, "timestamp_epoch": epoch, "duration_sec": trackDuration})
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	truncated := len(tracks) > 1000
	if truncated {
		tracks = tracks[:1000]
	}
	for i, j := 0, len(tracks)-1; i < j; i, j = i+1, j-1 {
		tracks[i], tracks[j] = tracks[j], tracks[i]
	}
	jsonResponse(w, http.StatusOK, map[string]any{"station": map[string]any{"id": id, "name": name, "slug": slug, "timezone": zone},
		"segments": result, "tracks": tracks, "tracks_truncated": truncated, "earliest_time": earliest, "latest_time": latest,
		"total_segments": len(result), "total_duration_sec": duration})
}

func (s *Server) resolve(w http.ResponseWriter, r *http.Request) {
	id, err := stationID(r)
	if err != nil {
		failure(w, http.StatusBadRequest, "Invalid station")
		return
	}
	target, err := time.Parse(time.RFC3339Nano, r.URL.Query().Get("target_time"))
	if err != nil {
		failure(w, http.StatusBadRequest, "Invalid time")
		return
	}
	segments, err := archive.Segments(r.Context(), s.DB, id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The archive index cannot be read")
		return
	}
	spans, err := archive.Resolve(segments, target, target.Add(time.Nanosecond))
	if err != nil {
		failure(w, http.StatusNotFound, "No audio at this time")
		return
	}
	segment := spans[0].Segment
	predecessors := make(map[string]time.Time, len(segments))
	for _, candidate := range segments {
		key := candidate.End.UTC().Format(time.RFC3339Nano)
		if previous, ok := predecessors[key]; !ok || candidate.Start.Before(previous) {
			predecessors[key] = candidate.Start
		}
	}
	continuityStart := segment.Start
	for {
		previous, ok := predecessors[continuityStart.UTC().Format(time.RFC3339Nano)]
		if !ok || !previous.Before(continuityStart) {
			break
		}
		continuityStart = previous
	}
	track, trackErr := metadata.AtCovered(r.Context(), s.DB, id, target, continuityStart)
	if trackErr != nil && !errors.Is(trackErr, sql.ErrNoRows) {
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	var currentTrack any
	trackStatus := "unknown"
	if trackErr == nil && track.Raw != "" {
		currentTrack = map[string]string{"raw_text": track.Raw, "artist": track.Artist, "title": track.Title}
		trackStatus = "observed"
	}
	jsonResponse(w, http.StatusOK, map[string]any{"segment_id": segment.ID,
		"start_time": segment.Start.UTC().Format(time.RFC3339Nano), "end_time": segment.End.UTC().Format(time.RFC3339Nano),
		"offset_seconds": spans[0].Offset.Seconds(), "stream_url": "/api/timeshift/segment/" + strconv.FormatInt(segment.ID, 10),
		"track": currentTrack, "track_status": trackStatus})
}

func (s *Server) segment(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimPrefix(r.URL.Path, "/api/timeshift/segment/")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 {
		failure(w, http.StatusBadRequest, "Invalid segment")
		return
	}
	var path string
	err = s.DB.QueryRowContext(r.Context(), "SELECT filepath FROM segments WHERE id=? AND status='completed'", id).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Segment not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The segment cannot be read")
		return
	}
	path, err = archive.SafePath(s.Recordings, path)
	if err != nil {
		failure(w, http.StatusNotFound, "The segment is not available")
		return
	}
	file, err := os.Open(path)
	if err != nil {
		failure(w, http.StatusNotFound, "The segment is not available")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		failure(w, http.StatusNotFound, "The segment is not available")
		return
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		w.Header().Set("Content-Type", "audio/mpeg")
	case ".opus", ".ogg":
		w.Header().Set("Content-Type", "audio/ogg")
	case ".aac":
		w.Header().Set("Content-Type", "audio/aac")
	case ".m4a":
		w.Header().Set("Content-Type", "audio/mp4")
	case ".flac":
		w.Header().Set("Content-Type", "audio/flac")
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

// sourceSummary reports the last probed source format and the encoding the
// recorder chose for it; nil when the station has not been probed yet.
func sourceSummary(codec, profile sql.NullString, rate, channels, sampleRate sql.NullInt64, decision, probedAt sql.NullString) map[string]any {
	if !codec.Valid {
		return nil
	}
	return map[string]any{"codec": codec.String, "profile": profile.String, "bit_rate": rate.Int64, "channels": channels.Int64,
		"sample_rate": sampleRate.Int64, "decision": decision.String, "probed_at": probedAt.String}
}

func (s *Server) salvagedSegments(r *http.Request, stationID int64) (map[int64]bool, error) {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT g.segment_id FROM go_salvaged_segments g
		JOIN segments s ON s.id=g.segment_id WHERE s.station_id=?`, stationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result[id] = true
	}
	return result, rows.Err()
}
