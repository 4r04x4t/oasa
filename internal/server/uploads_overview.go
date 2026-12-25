package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/internetarchive"
)

// The uploads overview (GET /api/uploads/overview, the "Uploads and
// Archive.org" section and the Telegram /uploads and /ia commands) shows
// where and how often each station uploads, the Archive.org account and
// queue, and the failures with Retry and Skip. Account details (whether keys
// are set, the last check_limit result, destination labels) are for admins
// only. Skipping never deletes local data.

// queryExecer is a database or a transaction.
type queryExecer interface {
	rowQuerier
	sqlExecer
}

// stationUploads is where and how often one station uploads.
type stationUploads struct {
	StationID int64  `json:"station_id"`
	Name      string `json:"name"`
	ParentID  int64  `json:"parent_id"`
	// Destinations are "archiveorg", "s3" and "ftp"; empty means the
	// station's recordings stay local only.
	Destinations []string `json:"destinations"`
	LocalOnly    bool     `json:"local_only"`
	// Frequency is "day" (after the grace delay), "hour" or "" (nothing
	// is uploaded); Clips is true when finished clips are uploaded too.
	Frequency     string `json:"frequency"`
	Clips         bool   `json:"clips"`
	Enabled       bool   `json:"enabled"`
	HasRule       bool   `json:"has_rule"`
	Format        string `json:"format"`
	ItemPrefix    string `json:"item_prefix"`
	Metadata      bool   `json:"update_metadata"`
	Indexes       bool   `json:"upload_indexes"`
	DeleteFiles   bool   `json:"delete_day_files"`
	DeleteRecords bool   `json:"delete_recordings"`
	Rights        bool   `json:"rights_confirmed"`
	LastUpload    string `json:"last_upload"`
	NextUpload    string `json:"next_upload"`
	NextReason    string `json:"next_reason,omitempty"`
	Failures      int    `json:"failures"`
	// LateTranscripts is true when the day's transcript, subtitles,
	// summary and translations are added beside the day file.
	LateTranscripts bool `json:"late_transcripts"`
	// HourDelay is how many minutes after its end an hour is uploaded.
	HourDelay float64 `json:"hour_delay_minutes,omitempty"`
	// Files counts the station's uploaded and waiting files by kind
	// (stationFileCounts).
	Files []uploadKindCount `json:"files"`
}

// uploadSummary is the short badge text of a station's uploads, e.g.
// "Archive.org · daily" or "S3 + Archive.org · hourly"; "" when the
// station's recordings stay local.
func (u stationUploads) summary() (string, string) {
	if u.LocalOnly {
		return "", ""
	}
	names := make([]string, 0, len(u.Destinations))
	// Private copies first, then Archive.org, as in "S3 + Archive.org".
	for _, name := range []string{"s3", "ftp", "archiveorg"} {
		for _, d := range u.Destinations {
			if d == name {
				names = append(names, uploadDestinationLabel(name))
			}
		}
	}
	frequency := map[string]string{"day": "daily", "hour": "hourly"}[u.Frequency]
	return strings.Join(names, " + "), frequency
}

func uploadDestinationLabel(name string) string {
	switch name {
	case "archiveorg":
		return "Archive.org"
	case "ftp":
		return "FTP"
	}
	return "S3"
}

// uploadBadge is the station list's short form of a rule: where
// ("S3 + Archive.org", "" for local only), how often ("daily", "hourly")
// and whether clips are uploaded.
func uploadBadge(rule dailyRule) map[string]any {
	u := stationUploads{Destinations: []string{}}
	if rule.Enabled {
		if rule.Upload {
			u.Destinations = append(u.Destinations, "archiveorg")
			u.Clips = rule.UploadClips
		}
		u.Destinations = append(u.Destinations, rule.Destinations...)
	}
	u.LocalOnly = len(u.Destinations) == 0
	if !u.LocalOnly {
		u.Frequency = "day"
		if rule.Upload && rule.Period == "hour" {
			u.Frequency = "hour"
		}
	}
	where, frequency := u.summary()
	return map[string]any{"where": where, "frequency": frequency, "clips": u.Clips}
}

// nextScheduledUpload is when the station's next period is due: the end
// of the current UTC day plus the grace delay, or the end of the current
// hour plus the station's hourly delay; never before the first day and never
// before the queue's next allowed upload.
func (s *Server) nextScheduledUpload(rule dailyRule, now time.Time, queueNext time.Time) time.Time {
	if !rule.Enabled || !rule.Upload && len(rule.Destinations) == 0 {
		return time.Time{}
	}
	var next time.Time
	if rule.Upload && rule.Period == "hour" {
		next = now.Truncate(time.Hour).Add(s.hourDelay(rule.SegmentMinutes))
		for next.After(now.Add(time.Hour)) {
			next = next.Add(-time.Hour)
		}
		for !next.After(now) {
			next = next.Add(time.Hour)
		}
	} else {
		next = utcMidnight(now).Add(s.dailyGrace())
		for next.After(now.Add(24 * time.Hour)) {
			next = next.Add(-24 * time.Hour)
		}
		for !next.After(now) {
			next = next.Add(24 * time.Hour)
		}
	}
	if first, err := time.Parse(dayLayout, rule.FirstDay); err == nil {
		grace := s.dailyGrace()
		if rule.Upload && rule.Period == "hour" {
			grace = time.Hour + s.hourDelay(rule.SegmentMinutes) - 24*time.Hour
		}
		if earliest := first.Add(24 * time.Hour).Add(grace); next.Before(earliest) {
			next = earliest
		}
	}
	if rule.Upload && queueNext.After(next) {
		next = queueNext
	}
	return next
}

// latestStamp parses stored timestamps of different layouts and returns
// the latest, as RFC 3339, or "".
func latestStamp(values ...string) string {
	var latest time.Time
	for _, value := range values {
		if at, ok := parseStoredTime(value); ok && at.After(latest) {
			latest = at
		}
	}
	if latest.IsZero() {
		return ""
	}
	return latest.UTC().Format(time.RFC3339)
}

// stationUploadList is every station's upload rule and state.
func (s *Server) stationUploadList(ctx context.Context, q rowQuerier, queueNext time.Time, paused bool) ([]stationUploads, error) {
	rules, err := s.dailyRules(ctx, q)
	if err != nil {
		return nil, err
	}
	byStation := make(map[int64]dailyRule, len(rules))
	for _, r := range rules {
		byStation[r.StationID] = r
	}
	rows, err := q.QueryContext(ctx, `SELECT s.id,s.name,COALESCE(l.parent_id,0) FROM stations s
		LEFT JOIN go_station_streams l ON l.station_id=s.id ORDER BY s.name,s.id LIMIT 500`)
	if err != nil {
		return nil, err
	}
	var list []stationUploads
	for rows.Next() {
		var u stationUploads
		if err := rows.Scan(&u.StationID, &u.Name, &u.ParentID); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, u)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	now := s.clock()
	for i := range list {
		u := &list[i]
		u.Destinations = []string{}
		rule, ok := byStation[u.StationID]
		u.HasRule = ok
		if ok {
			u.Enabled, u.Format, u.ItemPrefix = rule.Enabled, rule.Format, rule.ItemPrefix
			u.Metadata, u.Indexes = rule.UpdateMetadata, rule.UploadIndexes
			u.LateTranscripts = rule.Enabled && rule.LateTranscripts && (len(rule.Destinations) > 0 || rule.Upload && rule.RightsConfirmedAt != "")
			u.DeleteFiles, u.DeleteRecords = rule.DeleteAfterVerify, rule.DeleteRecordings
			u.Rights = rule.RightsConfirmedAt != ""
			if rule.Enabled {
				if rule.Upload {
					u.Destinations = append(u.Destinations, "archiveorg")
					u.Clips = rule.UploadClips
				}
				u.Destinations = append(u.Destinations, rule.Destinations...)
			}
		}
		u.LocalOnly = len(u.Destinations) == 0
		if !u.LocalOnly {
			u.Frequency = "day"
			if rule.Upload && rule.Period == "hour" {
				u.Frequency = "hour"
				u.HourDelay = s.hourDelay(rule.SegmentMinutes).Minutes()
			}
			if next := s.nextScheduledUpload(rule, now, queueNext); !next.IsZero() {
				u.NextUpload = next.UTC().Format(time.RFC3339)
				if rule.Upload && paused {
					u.NextReason = "paused"
				} else if rule.Upload && next.Equal(queueNext) {
					u.NextReason = "pacing"
				}
				// usage-caps: a destination at its cap holds the uploads.
				if rule.Upload && s.Usage.OutboundBlocked(0) {
					u.NextReason = "cap_reached"
				}
				for _, dest := range rule.Destinations {
					if s.Usage.DestinationBlocked(dest) {
						u.NextReason = "cap_reached"
					}
				}
			}
		}
		var daily, clips, segments, copies sql.NullString
		if err := q.QueryRowContext(ctx, `SELECT
			(SELECT max(updated_at) FROM go_daily_archive_files WHERE station_id=? AND item_id!='' AND status IN ('verified','removed')),
			(SELECT max(j.updated_at) FROM go_archive_jobs j JOIN export_jobs e ON e.id=j.export_id WHERE e.station_id=? AND j.status='verified'),
			(SELECT max(j.updated_at) FROM go_archive_segment_jobs j JOIN segments g ON g.id=j.segment_id WHERE g.station_id=? AND j.status='verified'),
			(SELECT max(verified_at) FROM go_destination_uploads WHERE station_id=? AND status='verified' AND verified_at!='')`,
			u.StationID, u.StationID, u.StationID, u.StationID).Scan(&daily, &clips, &segments, &copies); err != nil {
			return nil, err
		}
		u.LastUpload = latestStamp(daily.String, clips.String, segments.String, copies.String)
		if u.Files, err = stationFileCounts(ctx, q, u.StationID); err != nil {
			return nil, err
		}
		if err := q.QueryRowContext(ctx, `SELECT
			(SELECT count(*) FROM go_daily_archive_files f WHERE station_id=? AND status='failed' AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n
				WHERE n.station_id=f.station_id AND n.day=f.day AND n.filename=f.filename AND n.revision>f.revision)) +
			(SELECT count(*) FROM go_archive_jobs j JOIN export_jobs e ON e.id=j.export_id WHERE e.station_id=? AND j.status IN ('failed','conflict')) +
			(SELECT count(*) FROM go_archive_segment_jobs j JOIN segments g ON g.id=j.segment_id WHERE g.station_id=? AND j.status IN ('failed','conflict')) +
			(SELECT count(*) FROM go_archive_index_files WHERE station_id=? AND status='failed') +
			(SELECT count(*) FROM go_destination_uploads WHERE station_id=? AND status='failed' AND error NOT IN ('Cancelled','Skipped by an administrator'))`,
			u.StationID, u.StationID, u.StationID, u.StationID, u.StationID).Scan(&u.Failures); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// uploadFailure is one failed upload or copy, with the actions it allows.
type uploadFailure struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	StationID int64  `json:"station_id"`
	Target    string `json:"target"`
	Status    string `json:"status"`
	Error     string `json:"error"`
	UpdatedAt string `json:"updated_at"`
	Retry     bool   `json:"retry"`
	Skip      bool   `json:"skip"`
}

// uploadFailuresQuery reads the failures, and with ?1 also the Archive.org
// uploads that wait for a worker (after the failures).
const uploadFailuresQuery = `SELECT kind,id,station_id,target,status,error,updated_at FROM (
	SELECT 'clip' AS kind,j.id,COALESCE(e.station_id,0) AS station_id,j.item_id||'/'||j.filename AS target,j.status,j.error,j.updated_at
		FROM go_archive_jobs j LEFT JOIN export_jobs e ON e.id=j.export_id
		WHERE j.status IN ('failed','conflict') OR ?1 AND j.status IN (` + waitingUploadStates + `)
	UNION ALL SELECT 'segment',j.id,COALESCE(g.station_id,0),j.item_id||'/'||j.filename,j.status,j.error,j.updated_at
		FROM go_archive_segment_jobs j LEFT JOIN segments g ON g.id=j.segment_id
		WHERE j.status IN ('failed','conflict') OR ?1 AND j.status IN (` + waitingUploadStates + `)
	UNION ALL SELECT 'daily',f.id,f.station_id,f.item_id||'/'||f.filename,f.status,f.error,f.updated_at FROM go_daily_archive_files f
		WHERE f.status='failed' AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n WHERE n.station_id=f.station_id AND n.day=f.day
		AND n.filename=f.filename AND n.revision>f.revision) OR ?1 AND f.status IN (` + waitingUploadStates + `)
	UNION ALL SELECT 'index',id,station_id,item_id||'/'||filename,status,error,updated_at FROM go_archive_index_files WHERE status='failed'
	UNION ALL SELECT 'copy',id,station_id,destination||':'||remote_key,status,error,updated_at FROM go_destination_uploads
		WHERE status='failed' AND error NOT IN ('Cancelled','Skipped by an administrator')
	) ORDER BY status NOT IN ('failed','conflict'),updated_at DESC LIMIT ?2`

// waitingUploadStates are the states of an Archive.org upload that only the
// upload worker changes.
const waitingUploadStates = `'pending','uploading','staged','uncertain'`

// uploadFailures lists the failed uploads and copies. Without Archive.org keys
// no worker settles the waiting uploads; they are listed too, to be skipped.
func (s *Server) uploadFailures(ctx context.Context, q rowQuerier, limit int) ([]uploadFailure, error) {
	rows, err := q.QueryContext(ctx, uploadFailuresQuery, s.Archive == nil, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []uploadFailure{}
	for rows.Next() {
		var f uploadFailure
		if err := rows.Scan(&f.Kind, &f.ID, &f.StationID, &f.Target, &f.Status, &f.Error, &f.UpdatedAt); err != nil {
			return nil, err
		}
		f.Retry, f.Skip = f.Status == "failed" || f.Status == "conflict", true
		if !f.Retry {
			f.Error = "Waits for Archive.org, which is not configured; skip it if it is not to be uploaded any more"
		}
		list = append(list, f)
	}
	return list, rows.Err()
}

// skippableStates adds the waiting states to the states in which an
// administrator can skip an Archive.org upload when no keys are set. With
// keys the queue settles a waiting upload itself, a sent one within
// ArchiveVerifyDeadline.
func (s *Server) skippableStates(states string) string {
	if s.Archive == nil {
		return states + "," + waitingUploadStates
	}
	return states
}

// recentItem is an Archive.org item that got a verified upload.
type recentItem struct {
	ItemID    string `json:"item_id"`
	StationID int64  `json:"station_id"`
	Kind      string `json:"kind"`
	At        string `json:"at"`
	URL       string `json:"url"`
}

func recentArchiveItems(ctx context.Context, q rowQuerier, limit int) ([]recentItem, error) {
	rows, err := q.QueryContext(ctx, `SELECT item_id,station_id,kind,max(at) AS last FROM (
		SELECT item_id,station_id,'day' AS kind,updated_at AS at FROM go_daily_archive_files WHERE item_id!='' AND status IN ('verified','removed')
		UNION ALL SELECT j.item_id,COALESCE(e.station_id,0),'clip',j.updated_at FROM go_archive_jobs j LEFT JOIN export_jobs e ON e.id=j.export_id
			WHERE j.status='verified'
		UNION ALL SELECT j.item_id,COALESCE(g.station_id,0),'segment',j.updated_at FROM go_archive_segment_jobs j LEFT JOIN segments g ON g.id=j.segment_id
			WHERE j.status='verified'
		UNION ALL SELECT item_id,station_id,'index',updated_at FROM go_archive_index_files WHERE item_id!='' AND status='verified'
		) GROUP BY item_id ORDER BY last DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []recentItem{}
	for rows.Next() {
		var item recentItem
		var at string
		if err := rows.Scan(&item.ItemID, &item.StationID, &item.Kind, &at); err != nil {
			return nil, err
		}
		if !internetarchive.ValidIdentifier(item.ItemID) {
			continue
		}
		item.At = latestStamp(at)
		item.URL = "https://archive.org/details/" + item.ItemID
		list = append(list, item)
	}
	return list, rows.Err()
}

// archiveQueueCounts counts the Archive.org jobs by state.
func archiveQueueCounts(ctx context.Context, q rowQuerier) (map[string]int, error) {
	counts := map[string]int{"pending": 0, "uploading": 0, "verifying": 0, "failed": 0, "unverified": 0, "conflict": 0}
	rows, err := q.QueryContext(ctx, `SELECT status,count(*) FROM (
		SELECT status FROM go_archive_jobs UNION ALL SELECT status FROM go_archive_segment_jobs
		UNION ALL SELECT status FROM go_daily_archive_files WHERE item_id!=''
		UNION ALL SELECT status FROM go_archive_index_files WHERE item_id!='')
		WHERE status IN ('pending','uploading','staged','failed','uncertain','conflict') GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string]string{"staged": "verifying", "uncertain": "unverified"}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		if name, ok := names[status]; ok {
			status = name
		}
		counts[status] += n
	}
	return counts, rows.Err()
}

// uploadedBytes is the bytes sent to each destination since a time:
// Archive.org PUTs, and verified S3 and FTP copies.
func uploadedBytes(ctx context.Context, q rowQuerier, since time.Time) (map[string]int64, error) {
	result := map[string]int64{"archiveorg": 0, "s3": 0, "ftp": 0}
	var archived int64
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(sum(size_bytes),0) FROM go_archive_puts WHERE sent_at>=?`, copyStamp(since)).Scan(&archived); err != nil {
		return nil, err
	}
	result["archiveorg"] = archived
	rows, err := q.QueryContext(ctx, `SELECT destination,COALESCE(sum(size_bytes),0) FROM go_destination_uploads
		WHERE status='verified' AND verified_at>=? GROUP BY destination`, copyStamp(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var n int64
		if err := rows.Scan(&name, &n); err != nil {
			return nil, err
		}
		if validDestinationName(name) {
			result[name] = n
		}
	}
	return result, rows.Err()
}

// uploadsOverview builds the overview; account details only for admins.
func (s *Server) uploadsOverview(ctx context.Context, q rowQuerier, admin bool) (map[string]any, error) {
	now := s.clock()
	queue := s.archiveQueueStateWith(ctx, q)
	counts, err := archiveQueueCounts(ctx, q)
	if err != nil {
		return nil, err
	}
	for key, value := range counts {
		queue[key] = value
	}
	var queueNext time.Time
	if text, _ := queue["next_allowed_at"].(string); text != "" {
		queueNext, _ = time.Parse(time.RFC3339, text)
	}
	paused, pausedReason := s.archivePausedWith(ctx, q)
	stations, err := s.stationUploadList(ctx, q, queueNext, paused)
	if err != nil {
		return nil, err
	}
	if stations == nil {
		stations = []stationUploads{}
	}
	today, err := uploadedBytes(ctx, q, utcMidnight(now))
	if err != nil {
		return nil, err
	}
	month, err := uploadedBytes(ctx, q, now.Add(-30*24*time.Hour))
	if err != nil {
		return nil, err
	}
	bytes := []map[string]any{}
	for _, name := range []string{"archiveorg", "s3", "ftp"} {
		configured := s.Archive != nil
		if name != "archiveorg" {
			configured = s.Destinations[name] != nil
		}
		if configured || month[name] > 0 {
			bytes = append(bytes, map[string]any{"destination": name, "today": today[name], "last_30_days": month[name]})
		}
	}
	failures, err := s.uploadFailures(ctx, q, 50)
	if err != nil {
		return nil, err
	}
	if !admin {
		// An error message can name hosts and paths, and the target of a private
		// copy is its remote key.
		for i := range failures {
			f := &failures[i]
			if f.Retry {
				f.Error = ""
			}
			if f.Kind == "copy" {
				f.Target, _, _ = strings.Cut(f.Target, ":")
			}
		}
	}
	recent, err := recentArchiveItems(ctx, q, 10)
	if err != nil {
		return nil, err
	}
	destinations := make([]map[string]any, 0, len(destinationNames))
	for _, name := range destinationNames {
		state := s.destinationState(name)
		entry := map[string]any{"name": name, "configured": state["configured"]}
		if admin {
			entry["label"] = state["label"]
		}
		destinations = append(destinations, entry)
	}
	queue["current"] = s.currentArchiveUpload()
	requested, err := requestedPublications(ctx, q)
	if err != nil {
		return nil, err
	}
	overview := map[string]any{"requested": requested, "archive_configured": s.Archive != nil, "paused": paused, "queue": queue,
		"stations": stations, "bytes": bytes, "failures": failures, "recent": recent, "destinations": destinations,
		"grace_hours": s.dailyGrace().Hours(), "hour_grace_minutes": s.hourGrace().Minutes(), "account": nil}
	if admin {
		pending, err := s.settingsPending(ctx, q)
		if err != nil {
			return nil, err
		}
		account := map[string]any{"keys_set": s.Archive != nil, "paused_reason": pausedReason,
			"restart_pending": pending, "last_check": nil}
		s.archiveState.mu.Lock()
		if !s.archiveState.lastLimitAt.IsZero() {
			account["last_check"] = map[string]any{"at": s.archiveState.lastLimitAt.UTC().Format(time.RFC3339),
				"over_limit": s.archiveState.lastLimitOver, "failed": s.archiveState.lastLimitFailed}
		}
		s.archiveState.mu.Unlock()
		overview["account"] = account
	}
	return overview, nil
}

// archiveQueueStateWith is archiveQueueState read through q, so a
// Telegram transaction can use it.
func (s *Server) archiveQueueStateWith(ctx context.Context, q rowQuerier) map[string]any {
	s.archiveState.mu.Lock()
	next, reason := s.archiveState.nextAllowed, s.archiveState.reason
	s.archiveState.mu.Unlock()
	if paused, why := s.archivePausedWith(ctx, q); paused {
		reason = "paused_auth"
		if why == manualPause {
			reason = "paused_manual"
		}
	}
	if reason == "" {
		reason = "idle"
	}
	state := map[string]any{"reason": reason, "next_allowed_at": ""}
	if !next.IsZero() && reason != "idle" && reason != "paused_auth" && reason != "paused_manual" {
		state["next_allowed_at"] = next.UTC().Format(time.RFC3339)
	}
	var today int
	_ = q.QueryRowContext(ctx, `SELECT count(*) FROM go_archive_puts WHERE sent_at>=?`, copyStamp(utcMidnight(s.clock()))).Scan(&today)
	state["files_today"], state["daily_file_cap"] = today, s.ArchivePacing.DailyFileCap
	return state
}

// archivePausedWith reports a pause without changing anything: a pause
// after rejected keys counts as ended when the keys changed.
func (s *Server) archivePausedWith(ctx context.Context, q rowQuerier) (bool, string) {
	var reason, fingerprint string
	if err := q.QueryRowContext(ctx, `SELECT paused_reason,key_fingerprint FROM go_archive_queue_state WHERE id=1`).Scan(&reason, &fingerprint); err != nil ||
		reason == "" {
		return false, ""
	}
	if fingerprint != s.ArchiveKeyFingerprint && reason != manualPause {
		return false, ""
	}
	return true, reason
}

// uploadsOverviewRequest is GET /api/uploads/overview.
func (s *Server) uploadsOverviewRequest(w http.ResponseWriter, r *http.Request, user User) {
	overview, err := s.uploadsOverview(r.Context(), s.DB, user.Role == "admin")
	if err != nil {
		log.Printf("uploads overview: %v", err)
		failure(w, http.StatusInternalServerError, "The upload overview cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, overview)
}

var (
	errUploadNotFound = errors.New("upload not found")
	errUploadState    = errors.New("the upload cannot be changed in its current state")
)

// findUploadJob finds which queue holds id: clip, segment, daily, index
// or copy.
func findUploadJob(ctx context.Context, q rowQuerier, id string) (string, error) {
	for _, c := range []struct{ kind, table string }{{"clip", "go_archive_jobs"}, {"segment", "go_archive_segment_jobs"},
		{"daily", "go_daily_archive_files"}, {"index", "go_archive_index_files"}, {"copy", "go_destination_uploads"}} {
		var found int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM `+c.table+` WHERE id=?`, id).Scan(&found); err != nil {
			return "", err
		}
		if found > 0 {
			return c.kind, nil
		}
	}
	return "", errUploadNotFound
}

// uploadJobAction retries or skips one failed upload or copy. Retry never
// re-uploads what is verified; skip marks the job skipped and never deletes
// local data. It returns the new status. When db is a transaction,
// prepareUploadRetry runs before it begins.
func (s *Server) uploadJobAction(ctx context.Context, db queryExecer, id, action string) (string, error) {
	if !safeJobID.MatchString(id) || action != "retry" && action != "skip" {
		return "", errUploadNotFound
	}
	kind, err := findUploadJob(ctx, db, id)
	if err != nil {
		return "", err
	}
	now := s.clock()
	stamp := now.Format(time.RFC3339Nano)
	// changed runs one update and returns status when it changed a row.
	changed := func(status, query string, args ...any) (string, error) {
		result, err := db.ExecContext(ctx, query, args...)
		if err != nil {
			return "", err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return "", errUploadState
		}
		return status, nil
	}
	switch kind {
	case "clip", "segment":
		table := map[string]string{"clip": "go_archive_jobs", "segment": "go_archive_segment_jobs"}[kind]
		if action == "retry" {
			return changed("pending", `UPDATE `+table+` SET status='pending',attempts=0,next_attempt_at='',next_check_at='',staged_at='',
				error='',updated_at=? WHERE id=? AND status IN ('failed','conflict')`, stamp, id)
		}
		return changed("skipped", `UPDATE `+table+` SET status='skipped',error='Skipped by an administrator',updated_at=?
			WHERE id=? AND status IN (`+s.skippableStates(`'failed','conflict','pending'`)+`)`, stamp, id)
	case "daily":
		var station int64
		var day, status string
		if err := db.QueryRowContext(ctx, `SELECT station_id,day,status FROM go_daily_archive_files WHERE id=?`, id).Scan(&station, &day, &status); err != nil {
			return "", err
		}
		if action == "retry" {
			if status != "failed" {
				return "", errUploadState
			}
			var busy int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM go_destination_uploads WHERE source_kind='daily'
				AND station_id=? AND day=? AND status IN ('uploading','deleting')`, station, day).Scan(&busy); err != nil {
				return "", err
			}
			if busy > 0 {
				return "", errUploadState
			}
			next, err := s.retryDayWith(ctx, db, station, day, now)
			if err != nil {
				return "", err
			}
			if next == "" {
				return "", errUploadState
			}
			return "pending", nil
		}
		if _, err := changed("skipped", `UPDATE go_daily_archive_files SET status='skipped',error='Skipped by an administrator',updated_at=?
			WHERE id=? AND status IN (`+s.skippableStates(`'failed'`)+`)`, stamp, id); err != nil {
			return "", err
		}
		// The day is checked again; a skipped file means its recordings are
		// never deleted automatically.
		return "skipped", reopenDay(ctx, db, id, now)
	case "index":
		if action == "retry" {
			return changed("pending", `UPDATE go_archive_index_files SET status='pending',attempts=0,next_attempt_at='',next_check_at='',
				staged_at='',error='',updated_at=? WHERE id=? AND status='failed'`, stamp, id)
		}
		return changed("skipped", `UPDATE go_archive_index_files SET status='skipped',error='Skipped by an administrator',updated_at=?
			WHERE id=? AND status='failed'`, stamp, id)
	case "copy":
		if action == "skip" {
			// A skipped copy stays failed (so nothing is deleted locally
			// because of it) and leaves the failure list.
			return changed("skipped", `UPDATE go_destination_uploads SET error='Skipped by an administrator',updated_at=?
				WHERE id=? AND status='failed'`, stamp, id)
		}
		var sourceKind, day string
		var station int64
		if err := db.QueryRowContext(ctx, `SELECT source_kind,station_id,day FROM go_destination_uploads WHERE id=?`, id).
			Scan(&sourceKind, &station, &day); err != nil {
			return "", err
		}
		if sourceKind == "daily" {
			var dayStatus string
			_ = db.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_days WHERE station_id=? AND day=?`, station, day).Scan(&dayStatus)
			if dayStatus != "uploading" && dayStatus != "failed" {
				return "", errUploadState
			}
			if _, err := db.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='uploading',error='',updated_at=?
				WHERE station_id=? AND day=? AND status='failed'`, stamp, station, day); err != nil {
				return "", err
			}
		}
		return changed("pending", `UPDATE go_destination_uploads SET status='pending',attempts=0,error='',next_attempt_at='',
			updated_at=? WHERE id=? AND status='failed'`, stamp, id)
	}
	return "", errUploadNotFound
}

// prepareUploadRetry does the slow work of retrying upload id before the
// transaction that calls uploadJobAction (see prepareDayRetry).
func (s *Server) prepareUploadRetry(ctx context.Context, id string) error {
	var station int64
	var day string
	err := s.DB.QueryRowContext(ctx, `SELECT station_id,day FROM go_daily_archive_files WHERE id=? AND status='failed'`, id).Scan(&station, &day)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.prepareDayRetry(ctx, station, day)
}

// uploadJobRequest is POST /api/uploads/jobs/{id}/retry|skip.
func (s *Server) uploadJobRequest(w http.ResponseWriter, r *http.Request, user User) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/uploads/jobs/"), "/")
	if len(parts) != 2 || !safeJobID.MatchString(parts[0]) || parts[1] != "retry" && parts[1] != "skip" {
		http.NotFound(w, r)
		return
	}
	if parts[1] == "retry" {
		if err := s.prepareUploadRetry(r.Context(), parts[0]); err != nil {
			log.Printf("upload retry: %v", err)
			failure(w, http.StatusInternalServerError, "The upload queue cannot be changed")
			return
		}
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The upload queue cannot be changed")
		return
	}
	defer tx.Rollback()
	status, err := s.uploadJobAction(r.Context(), tx, parts[0], parts[1])
	switch {
	case errors.Is(err, errUploadNotFound) || errors.Is(err, sql.ErrNoRows):
		failure(w, http.StatusNotFound, "Upload not found")
		return
	case errors.Is(err, errUploadState):
		failure(w, http.StatusConflict, "The upload cannot be changed in its current state")
		return
	case err != nil:
		log.Printf("upload %s: %v", parts[1], err)
		failure(w, http.StatusInternalServerError, "The upload queue cannot be changed")
		return
	}
	if err := tx.Commit(); err != nil {
		failure(w, http.StatusInternalServerError, "The upload queue cannot be changed")
		return
	}
	log.Printf("upload %s: %s by user %d", parts[0], parts[1], user.ID)
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": status})
}

// autoUploadClip queues a finished clip for Archive.org when its
// station's rule uploads clips (upload and rights confirmed). Clips go to
// the monthly item PREFIX-clips-YYYYMM. Audio already uploaded with a
// verified day is not uploaded again. Errors are logged; the clip stays.
func (s *Server) autoUploadClip(ctx context.Context, exportID string) {
	if s.Archive == nil {
		return
	}
	var station int64
	var startText, endText, output, name, prefix, rights string
	var enabled, upload, clips bool
	err := s.DB.QueryRowContext(ctx, `SELECT e.station_id,e.start_time,e.end_time,COALESCE(e.output_path,''),s.name,r.item_prefix,
		r.rights_confirmed_at,r.enabled,r.upload,r.upload_clips FROM export_jobs e JOIN stations s ON s.id=e.station_id
		JOIN go_daily_archive_rules r ON r.station_id=e.station_id WHERE e.id=? AND e.status='completed'`, exportID).
		Scan(&station, &startText, &endText, &output, &name, &prefix, &rights, &enabled, &upload, &clips)
	if err != nil || !enabled || !upload || !clips || rights == "" || !itemPrefix.MatchString(prefix) {
		return
	}
	ext := exportExtension(output)
	start, okStart := parseStoredTime(startText)
	end, okEnd := parseStoredTime(endText)
	if !archiveAudioExtensions[ext] || !okStart || !okEnd {
		return
	}
	if _, _, covered := s.localArchiveCover(ctx, station, start, end); covered {
		return
	}
	item := prefix + "-clips-" + start.UTC().Format("200601")
	if !internetarchive.ValidIdentifier(item) {
		return
	}
	id, err := randomID(18)
	if err != nil {
		return
	}
	title := fmt.Sprintf("%s – clips %s", name, start.UTC().Format("2006-01"))
	description := fmt.Sprintf("Clip of %s from %s to %s UTC, recorded by OASA.", name,
		start.UTC().Format("2006-01-02 15:04:05"), end.UTC().Format("2006-01-02 15:04:05"))
	stamp := s.clock().Format(time.RFC3339Nano)
	result, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO go_archive_jobs
		(id,export_id,item_id,filename,title,description,status,created_at,updated_at,automatic)
		SELECT ?,?,?,?,?,?,'pending',?,?,1 WHERE NOT EXISTS (SELECT 1 FROM go_archive_jobs WHERE export_id=?) AND
		NOT EXISTS (SELECT 1 FROM go_export_publish WHERE job_id=?) AND
		((SELECT count(*) FROM go_archive_jobs WHERE status IN ('pending','uploading','staged','uncertain')) +
		(SELECT count(*) FROM go_archive_segment_jobs WHERE status IN ('pending','uploading','staged','uncertain'))) < 100`,
		id, exportID, item, "oasa-"+id+ext, title, description, stamp, stamp, exportID, exportID)
	if err != nil {
		log.Printf("clip %s: automatic Archive.org upload not queued: %v", exportID, err)
		return
	}
	if n, _ := result.RowsAffected(); n == 1 {
		log.Printf("clip %s: queued for Archive.org item %s", exportID, item)
	}
}

// uploadKindCount is how many files of one kind a station has uploaded
// (verified on Archive.org or at a private destination; a file in both
// counts twice) and how many wait in the queues.
type uploadKindCount struct {
	Kind     string `json:"kind"`
	Uploaded int    `json:"uploaded"`
	Waiting  int    `json:"waiting"`
}

// uploadKinds is the display order of the kinds.
var uploadKinds = []string{"audio", "notes", "transcript", "subtitles", "summary", "translation", "meta", "index", "titlelog", "clip", "segment"}

// stationFileCounts counts a station's uploads by kind: the day files
// (audio, notes, transcripts, subtitles, summaries, translations and
// metadata files), its archive index, title log copies, clips and segments.
func stationFileCounts(ctx context.Context, q rowQuerier, station int64) ([]uploadKindCount, error) {
	rows, err := q.QueryContext(ctx, `SELECT kind,sum(uploaded),sum(waiting) FROM (
		SELECT kind,status IN ('verified','removed') AND item_id!='' AS uploaded,
			status IN ('pending','uploading','staged','uncertain') AS waiting FROM go_daily_archive_files WHERE station_id=?1
		UNION ALL SELECT 'index',status='verified' AND item_id!='',status IN ('pending','uploading','staged','uncertain')
			FROM go_archive_index_files WHERE station_id=?1
		UNION ALL SELECT CASE u.source_kind WHEN 'daily' THEN COALESCE(f.kind,'audio') WHEN 'export' THEN 'clip' ELSE u.source_kind END,
			u.status='verified',u.status IN ('pending','uploading','uncertain')
			FROM go_destination_uploads u LEFT JOIN go_daily_archive_files f ON u.source_kind='daily' AND f.id=u.source_id
			WHERE u.station_id=?1 AND u.status NOT IN ('superseded','deleted')
		UNION ALL SELECT 'clip',j.status='verified',j.status IN ('pending','uploading','staged','uncertain')
			FROM go_archive_jobs j JOIN export_jobs e ON e.id=j.export_id WHERE e.station_id=?1
		UNION ALL SELECT 'segment',j.status='verified',j.status IN ('pending','uploading','staged','uncertain')
			FROM go_archive_segment_jobs j JOIN segments g ON g.id=j.segment_id WHERE g.station_id=?1
		) GROUP BY kind`, station)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]uploadKindCount{}
	for rows.Next() {
		var c uploadKindCount
		if err := rows.Scan(&c.Kind, &c.Uploaded, &c.Waiting); err != nil {
			return nil, err
		}
		counts[c.Kind] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []uploadKindCount{}
	for _, kind := range uploadKinds {
		if c, ok := counts[kind]; ok && c.Uploaded+c.Waiting > 0 {
			out = append(out, c)
		}
	}
	return out, nil
}
