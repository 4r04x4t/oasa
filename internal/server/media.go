package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/metadata"
	"onlineaudiostreamarchiver/internal/recorder"
)

func (s *Server) stations(w http.ResponseWriter, r *http.Request, user User) {
	rules, err := s.dailyRules(r.Context(), s.DB)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The stations cannot be read")
		return
	}
	ruleOf := make(map[int64]dailyRule, len(rules))
	for _, rule := range rules {
		ruleOf[rule.StationID] = rule
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT s.id,s.name,s.slug,s.stream_url,s.mode,s.transcode_codec,s.bitrate,
		s.segment_minutes,s.auto_start,COALESCE(s.description,''),COALESCE(s.retention_days,30),COALESCE(p.profile,'legacy'),COALESCE(i.error,''),
		src.codec,src.profile,src.bit_rate,src.channels,src.sample_rate,src.decision,src.probed_at,rp.station_id IS NOT NULL,COALESCE(l.parent_id,0),COALESCE(l.label,''),
		COALESCE(o.user_agent,''),COALESCE(o.timezone,''),COALESCE(o.location,''),COALESCE(o.country,''),o.latitude,o.longitude,
		COALESCE(o.capture,'audio'),COALESCE(o.metadata_log,'timestamps'),COALESCE(o.title_order,'artist-title'),COALESCE(o.title_ignore,'[]'),
		COALESCE(m.op_id,''),COALESCE(mo.phase,''),COALESCE(o.rate_mode,''),COALESCE(o.channels,''),COALESCE(o.sample_rate,0),COALESCE(o.effort,'') FROM stations s
		LEFT JOIN go_station_maintenance m ON m.station_id=s.id LEFT JOIN go_manage_ops mo ON mo.id=m.op_id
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
		var capture, logFormat, order, ignore string
		var maintenanceOp, maintenancePhase string
		var sound recorder.Sound
		if err := rows.Scan(&id, &name, &slug, &streamURL, &mode, &codec, &bitrate, &segmentMinutes, &autoStart, &description, &retentionDays, &profile, &intentError,
			&sourceCodec, &sourceProfile, &sourceRate, &sourceChannels, &sourceSampleRate, &decision, &probedAt, &retentionEnabled, &parentID, &streamLabel, &userAgent,
			&zone, &place, &country, &latitude, &longitude, &capture, &logFormat, &order, &ignore, &maintenanceOp, &maintenancePhase,
			&sound.RateMode, &sound.Channels, &sound.SampleRate, &sound.Effort); err != nil {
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
		// An unknown title is null in every endpoint.
		if currentTrack != nil && currentTrack.Raw == "" {
			currentTrack = nil
		}
		metadataSource := ""
		if sourcer, ok := s.Recorders.(interface{ MetadataSource(int64) (string, string) }); ok {
			_, metadataSource = sourcer.MetadataSource(id)
		}
		station := map[string]any{"id": id, "name": name, "slug": slug, "stream_url": streamURL, "mode": mode,
			"transcode_codec": codec, "bitrate": bitrate, "segment_minutes": segmentMinutes, "auto_start": autoStart != 0,
			"description": description, "retention_days": retentionDays, "retention_enabled": retentionEnabled,
			"profile": profile, "sound": sound, "is_recording": state == "recording", "recorder_state": state, "recorder_error": stateError, "recovery_error": recoveryError,
			"metadata_state": metadataState, "metadata_error": metadataError, "current_track": currentTrack,
			"source":    sourceSummary(sourceCodec, sourceProfile, sourceRate, sourceChannels, sourceSampleRate, decision, probedAt),
			"parent_id": parentID, "stream_label": streamLabel, "declared": s.DeclaredSlugs[slug],
			"timezone": displayZoneName(zone), "location": locationJSON(place, country, latitude, longitude),
			"capture": capture, "metadata_log": logFormat, "title_order": order, "title_ignore": parseIgnoreList(ignore),
			"is_running": state != "stopped" && state != "failed" && state != "unavailable", "metadata_source": metadataSource,
			"maintenance_op": nil, "uploads": uploadBadge(ruleOf[id])}
		if maintenanceOp != "" {
			station["maintenance_op"] = maintenanceOp
			station["maintenance_phase"] = maintenancePhase
		}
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
	jsonResponse(w, http.StatusOK, map[string]any{"stations": stations,
		"defaults": map[string]int{"segment_minutes": cmp.Or(s.DefaultSegmentMinutes, 30), "retention_days": cmp.Or(s.DefaultRetentionDays, 30)}})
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
	windowStart, windowEnd, windowed, err := timelineWindow(r.URL.Query())
	if err != nil {
		failure(w, http.StatusBadRequest, err.Error())
		return
	}
	var name, slug string
	var segmentMinutes int64
	err = s.DB.QueryRowContext(r.Context(), "SELECT name,slug,COALESCE(segment_minutes,5) FROM stations WHERE id=?", id).Scan(&name, &slug, &segmentMinutes)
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
	var location map[int64][2]string
	if windowed {
		if location, err = s.offloadLocation(r.Context(), id); err != nil {
			failure(w, http.StatusInternalServerError, "The segment status cannot be read")
			return
		}
	}
	remote := 0
	result := make([]map[string]any, 0, len(segments))
	var shown []archive.Segment
	var earliest, latest any
	var latestTime time.Time
	var included []archive.Segment
	for _, segment := range segments {
		if windowed && (!segment.End.After(windowStart) || !segment.Start.Before(windowEnd)) {
			continue
		}
		if earliest == nil {
			earliest = segment.Start.UTC().Format(time.RFC3339Nano)
		}
		if latestTime.IsZero() || segment.End.After(latestTime) {
			latestTime = segment.End
			latest = latestTime.UTC().Format(time.RFC3339Nano)
		}
		included = append(included, segment)
		result = append(result, map[string]any{"id": segment.ID, "start_time": segment.Start.UTC().Format(time.RFC3339Nano),
			"end_time": segment.End.UTC().Format(time.RFC3339Nano), "duration_sec": segment.End.Sub(segment.Start).Seconds(),
			"publishable": finalized[segment.ID], "salvaged": salvaged[segment.ID],
			"format": strings.TrimPrefix(strings.ToLower(filepath.Ext(segment.Path)), "."), "size_bytes": segment.Size,
			"download_url": "/api/timeshift/segment/" + strconv.FormatInt(segment.ID, 10) + "?download=1"})
		if windowed {
			where, ok := location[segment.ID]
			if !ok {
				where = [2]string{"local", ""}
			}
			if where[0] == "remote" {
				remote++
			}
			result[len(result)-1]["stored"], result[len(result)-1]["offload"] = where[0], where[1]
		}
		shown = append(shown, segment)
	}
	query := `SELECT ` + trackColumns + ` FROM metadata_logs WHERE station_id=?`
	args := []any{id}
	if windowed {
		query += " AND timestamp_epoch>=? AND timestamp_epoch<?"
		args = append(args, epochSeconds(windowStart), epochSeconds(windowEnd))
	}
	query += " ORDER BY timestamp_epoch DESC,id DESC LIMIT 1001"
	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	defer rows.Close()
	var trackRows []trackRow
	for rows.Next() {
		row, err := scanTrack(rows)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The track list cannot be read")
			return
		}
		trackRows = append(trackRows, row)
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	if err := rows.Close(); err != nil {
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	truncated := len(trackRows) > 1000
	if truncated {
		trackRows = trackRows[:1000]
	}
	for i, j := 0, len(trackRows)-1; i < j; i, j = i+1, j-1 {
		trackRows[i], trackRows[j] = trackRows[j], trackRows[i]
	}
	if err := fillTrackEnds(r.Context(), s.DB, id, trackRows, s.clock()); err != nil {
		failure(w, http.StatusInternalServerError, "The track list cannot be read")
		return
	}
	tracks := make([]map[string]any, 0, len(trackRows))
	for _, row := range trackRows {
		tracks = append(tracks, row.json())
	}
	if windowed {
		segmentTitles(result, shown, trackRows)
	}
	response := map[string]any{"station": map[string]any{"id": id, "name": name, "slug": slug, "timezone": zone},
		"segments": result, "tracks": tracks, "tracks_truncated": truncated, "earliest_time": earliest, "latest_time": latest,
		"total_segments": len(result), "total_duration_sec": archive.CoveredDuration(included).Seconds()}
	unindexable, err := unindexableSegments(r.Context(), s.DB, id, windowStart, windowEnd, windowed)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The segment status cannot be read")
		return
	}
	response["unindexable"] = unindexable
	if windowed {
		response["remote_segments"] = remote
		if err := s.addTimelineWindow(r.Context(), response, id, segments, salvaged, windowStart, windowEnd,
			time.Duration(segmentMinutes)*time.Minute); err != nil {
			failure(w, http.StatusInternalServerError, "The track list cannot be read")
			return
		}
	}
	jsonResponse(w, http.StatusOK, response)
}

var (
	errTimelineRange    = errors.New("Invalid time range")
	errTimelineTooLong  = errors.New("The time range can be at most 49 hours")
	errTimelineBadDate  = errors.New("Invalid date")
	timelineWindowLimit = 49 * time.Hour
)

// timelineWindow reads the optional window of a timeline request: date
// (a UTC day) or from and to (RFC3339, both together, at most 49 hours so
// 25-hour days fit). ok is false when neither is given.
func timelineWindow(q url.Values) (start, end time.Time, ok bool, err error) {
	date, from, to := q.Get("date"), q.Get("from"), q.Get("to")
	if from != "" || to != "" {
		if date != "" || from == "" || to == "" {
			return time.Time{}, time.Time{}, false, errTimelineRange
		}
		start, err1 := time.Parse(time.RFC3339Nano, from)
		end, err2 := time.Parse(time.RFC3339Nano, to)
		if err1 != nil || err2 != nil || !end.After(start) {
			return time.Time{}, time.Time{}, false, errTimelineRange
		}
		if end.Sub(start) > timelineWindowLimit {
			return time.Time{}, time.Time{}, false, errTimelineTooLong
		}
		return start.UTC(), end.UTC(), true, nil
	}
	if date == "" {
		return time.Time{}, time.Time{}, false, nil
	}
	day, err := time.Parse("2006-01-02", date)
	if err != nil {
		return time.Time{}, time.Time{}, false, errTimelineBadDate
	}
	return day, day.Add(24 * time.Hour), true, nil
}

// addTimelineWindow adds the visual timeline's fields for [start, end):
// recorded bands and gaps with the daily archive's gap rules, the part still
// being recorded, verified metadata coverage and the title playing at start.
func (s *Server) addTimelineWindow(ctx context.Context, response map[string]any, id int64, segments []archive.Segment,
	salvaged map[int64]bool, start, end time.Time, segmentLength time.Duration) error {
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
	bands, gaps := archive.Coverage(segments, salvaged, start, end)
	bandList := make([]map[string]any, 0, len(bands))
	for _, band := range bands {
		kind := "recorded"
		if band.Salvaged {
			kind = "salvaged"
		}
		bandList = append(bandList, map[string]any{"start": stamp(band.Start), "end": stamp(band.End), "kind": kind})
	}
	gapList := make([]map[string]any, 0, len(gaps))
	for _, gap := range gaps {
		gapList = append(gapList, map[string]any{"start": stamp(gap.Start), "end": stamp(gap.End)})
	}
	now := s.clock()
	recording := false
	if s.Recorders != nil {
		state, _, _ := s.Recorders.Snapshot(id)
		recording = state == "recording"
	}
	var pending any
	if recording {
		if segmentLength <= 0 {
			segmentLength = 5 * time.Minute
		}
		// The part after the last indexed band, but at most two segment
		// lengths back, so an earlier outage is not shown as in progress.
		from := start
		if len(bands) > 0 && bands[len(bands)-1].End.After(from) {
			from = bands[len(bands)-1].End
		}
		if recent := now.Add(-2 * segmentLength); recent.After(from) {
			from = recent
		}
		to := end
		if now.Before(to) {
			to = now
		}
		if to.After(from) {
			pending = map[string]any{"start": stamp(from), "end": stamp(to)}
		}
	}
	coverage, coverageTruncated, err := s.timelineCoverage(ctx, id, start, end)
	if err != nil {
		return err
	}
	var trackBefore any
	track, err := metadata.AtCovered(ctx, s.DB, id, start, start.Add(-24*time.Hour))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && track.Raw != "" {
		trackBefore = map[string]string{"raw_text": track.Raw, "artist": track.Artist, "title": track.Title}
	}
	response["window"] = map[string]any{"start": stamp(start), "end": stamp(end)}
	response["bands"] = bandList
	response["gaps"] = gapList
	response["pending"] = pending
	response["recorded_sec"] = archive.RecordedDuration(bands).Seconds()
	response["metadata_coverage"] = coverage
	response["metadata_coverage_truncated"] = coverageTruncated
	response["track_before"] = trackBefore
	response["now"] = stamp(now)
	response["recording"] = recording
	// Programme guide: merged programmes overlapping the window, with how
	// much of each is recorded.
	programmes, programmesTruncated, err := loadProgrammes(ctx, s.DB, id, start, end, true, epgTimelineLimit)
	if err != nil {
		return err
	}
	programmeList := make([]map[string]any, 0, len(programmes))
	for _, p := range programmes {
		programmeList = append(programmeList, programmeJSON(p, segments))
	}
	response["programmes"] = programmeList
	response["programmes_truncated"] = programmesTruncated
	return nil
}

// timelineCoverage lists the intervals in which titles were verifiably
// observed, clipped to [start, end); at most 2000.
func (s *Server) timelineCoverage(ctx context.Context, stationID int64, start, end time.Time) ([]map[string]any, bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT c.start_epoch,c.end_epoch,COALESCE(m.raw_text,'') FROM go_metadata_coverage c
		LEFT JOIN metadata_logs m ON m.id=c.carried_id AND m.no_title=0 AND m.ignored=0
		WHERE c.station_id=? AND c.end_epoch>? AND c.start_epoch<? ORDER BY c.start_epoch,c.id LIMIT 2001`,
		stationID, epochSeconds(start), epochSeconds(end))
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	result := make([]map[string]any, 0)
	truncated := false
	for rows.Next() {
		var from, to float64
		var carried string
		if err := rows.Scan(&from, &to, &carried); err != nil {
			return nil, false, err
		}
		if len(result) == 2000 {
			truncated = true
			break
		}
		a, b := epochTime(from), epochTime(to)
		if a.Before(start) {
			a = start
		}
		if b.After(end) {
			b = end
		}
		if !b.After(a) {
			continue
		}
		span := map[string]any{"start": a.UTC().Format(time.RFC3339Nano), "end": b.UTC().Format(time.RFC3339Nano)}
		if carried != "" && epochTime(from).Equal(a) {
			// A reconnect confirmed this title as still playing.
			span["carried"] = carried
		}
		result = append(result, span)
	}
	return result, truncated, rows.Err()
}

// resolveWindow is how much of the segment index resolve reads at a time.
const resolveWindow = 24 * time.Hour

// continuousSince returns since when the audio was recorded without a gap (by
// the timeline's rules) up to at: a title seen before a gap is not known to be
// the current one after it. It looks no further back than the newest title of
// the connection that covers at; going further would not change what
// metadata.AtCovered returns. segments are those that start in the
// resolveWindow before at.
func (s *Server) continuousSince(ctx context.Context, station int64, segments []archive.Segment, at time.Time) (time.Time, error) {
	var title sql.NullFloat64
	if err := s.DB.QueryRowContext(ctx, `SELECT max(timestamp_epoch) FROM metadata_logs WHERE station_id=? AND timestamp_epoch<=?
		AND timestamp_epoch>=(SELECT start_epoch FROM go_metadata_coverage WHERE station_id=? AND start_epoch<=? ORDER BY start_epoch DESC,id DESC LIMIT 1)`,
		station, epochSeconds(at), station, epochSeconds(at)).Scan(&title); err != nil {
		return at, err
	}
	since := at
	for title.Valid && epochSeconds(since) > title.Float64 {
		if !since.Equal(at) {
			var err error
			if segments, err = archive.SegmentsBetween(ctx, s.DB, station, since.Add(-resolveWindow), since); err != nil {
				return at, err
			}
		}
		start := archive.ContinuousSince(segments, since)
		if !start.Before(since) {
			break
		}
		since = start
	}
	return since, nil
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
	// The page asks this for every second it plays, so only the segments
	// around the target are read; a recorded one is at most an hour long.
	segments, err := archive.SegmentsBetween(r.Context(), s.DB, id, target.Add(-resolveWindow), target.Add(time.Minute))
	if err != nil {
		failure(w, http.StatusInternalServerError, "The archive index cannot be read")
		return
	}
	span, err := archive.At(segments, target)
	if err != nil {
		failure(w, http.StatusNotFound, "No audio at this time")
		return
	}
	segment := span.Segment
	// Between two segments of continuous recording, playback starts with the
	// next one.
	target = segment.Start.Add(span.Offset)
	continuityStart, err := s.continuousSince(r.Context(), id, segments, target)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The archive index cannot be read")
		return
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
	current, err := programmeAt(r.Context(), s.DB, id, target)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The programmes cannot be read")
		return
	}
	var programme any
	if current != nil {
		programme = map[string]any{"id": current.ID, "title": current.Title, "start_time": current.Start.UTC().Format(time.RFC3339Nano),
			"end_time": current.End.UTC().Format(time.RFC3339Nano), "observed": current.Observed}
	}
	jsonResponse(w, http.StatusOK, map[string]any{"segment_id": segment.ID,
		"start_time": segment.Start.UTC().Format(time.RFC3339Nano), "end_time": segment.End.UTC().Format(time.RFC3339Nano),
		"offset_seconds": span.Offset.Seconds(), "stream_url": "/api/timeshift/segment/" + strconv.FormatInt(segment.ID, 10),
		"track": currentTrack, "track_status": trackStatus, "programme": programme})
}

func (s *Server) segment(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimPrefix(r.URL.Path, "/api/timeshift/segment/")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 1 {
		failure(w, http.StatusBadRequest, "Invalid segment")
		return
	}
	var path, slug, startText string
	err = s.DB.QueryRowContext(r.Context(), `SELECT s.filepath,st.slug,s.start_time FROM segments s JOIN stations st ON st.id=s.station_id
		WHERE s.id=? AND s.status='completed'`, id).Scan(&path, &slug, &startText)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Segment not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The segment cannot be read")
		return
	}
	// A segment stored only at the offload destination is downloaded first;
	// the browser is never sent to the bucket.
	release, err := s.materialize(r.Context(), []archive.Segment{{ID: id, Path: path}})
	if err != nil {
		log.Printf("segment %d: %v", id, err)
		failure(w, http.StatusNotFound, "The segment is not available")
		return
	}
	defer release()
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
	ext := strings.ToLower(filepath.Ext(path))
	if contentType, ok := audioContentType(ext); ok {
		w.Header().Set("Content-Type", contentType)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if r.URL.Query().Get("download") == "1" {
		start, _ := time.Parse(time.RFC3339Nano, startText)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment",
			map[string]string{"filename": segmentDownloadName(slug, start, id, ext)}))
	}
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

// audioContentType is the Content-Type of an audio file extension.
func audioContentType(ext string) (string, bool) {
	switch strings.ToLower(ext) {
	case ".mp3":
		return "audio/mpeg", true
	case ".opus", ".ogg":
		return "audio/ogg", true
	case ".aac":
		return "audio/aac", true
	case ".m4a":
		return "audio/mp4", true
	case ".flac":
		return "audio/flac", true
	case ".wav":
		return "audio/wav", true
	}
	return "", false
}

// segmentDownloadName is the file name of a downloaded original segment:
// <slug>_<UTC start>_<id><ext>.
func segmentDownloadName(slug string, start time.Time, id int64, ext string) string {
	clean := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' {
			return r
		}
		return '_'
	}, slug)
	if strings.Trim(clean, "._") == "" {
		clean = "segment"
	}
	stamp := "unknown"
	if !start.IsZero() {
		stamp = start.UTC().Format("20060102T150405Z")
	}
	return clean + "_" + stamp + "_" + strconv.FormatInt(id, 10) + strings.ToLower(ext)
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

// segmentTitles adds to every segment of a window the titles heard in it,
// including changes inside the segment. A title that began before the
// segment is marked continued: it is the same play, not a new one.
func segmentTitles(result []map[string]any, segments []archive.Segment, rows []trackRow) {
	for i, segment := range segments {
		start, end := epochSeconds(segment.Start), epochSeconds(segment.End)
		titles := make([]map[string]any, 0)
		for _, row := range rows {
			if row.NoTitle || row.Raw == "" || row.Ignored || row.Flap || row.Epoch >= end || row.End != 0 && row.End <= start {
				continue
			}
			if row.End == 0 && row.Epoch < start {
				// Open-ended: only the newest title before the segment can
				// still be playing in it.
				newer := false
				for _, other := range rows {
					if other.Epoch > row.Epoch && other.Epoch <= start {
						newer = true
						break
					}
				}
				if newer {
					continue
				}
			}
			item := map[string]any{"raw_text": row.Raw, "start_time": row.Stamp, "continued": row.Epoch < start, "end_time": nil}
			if row.End > row.Epoch {
				item["end_time"] = epochTime(row.End).UTC().Format(time.RFC3339Nano)
			}
			titles = append(titles, item)
			if len(titles) == 50 {
				break
			}
		}
		result[i]["titles"] = titles
	}
}
