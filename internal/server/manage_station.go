package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Station rename and delete. The name is changed at once. Changing the
// identifier (the folder name) and deleting a station are phased jobs
// that put the station in maintenance: its recorder is stopped and every
// worker skips it until the job is done.

var (
	errDeclaredStation = errors.New("The station is declared in OASA_STATIONS; change the identifier there")
	errSlugInUse       = errors.New("The station identifier is already in use")
	errFolderExists    = errors.New("A folder with the new identifier already exists")
)

type stationRenameParams struct {
	OldSlug string `json:"old_slug"`
	NewSlug string `json:"new_slug"`
}

type stationDeleteParams struct {
	Slug     string   `json:"slug"`
	Children []string `json:"children,omitempty"`
}

// stationPrefixes are the prefixes of a station folder under root, as
// stored paths may use them: the absolute path and the path with
// symbolic links resolved. Each ends with a separator, so "radio-x" never
// matches "radio-x-aac".
func stationPrefixes(root, slug string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(dir string) {
		prefix := filepath.Join(dir, slug) + string(filepath.Separator)
		if dir != "" && !seen[prefix] {
			seen[prefix] = true
			out = append(out, prefix)
		}
	}
	if abs, err := filepath.Abs(root); err == nil {
		add(abs)
	}
	if real, err := filepath.EvalSymlinks(root); err == nil {
		add(real)
	}
	return out
}

// rewritePrefix replaces the prefix old with new in table.column for the
// rows matching where. SQLite measures the prefix itself, because substr()
// counts characters and len() bytes.
func rewritePrefix(ctx context.Context, tx *sql.Tx, table, column, where, old, new string, args ...any) (int64, error) {
	query := fmt.Sprintf(`UPDATE %s SET %s = ? || substr(%s, length(?)+1) WHERE substr(%s,1,length(?))=? AND (%s)`, table, column, column, column, where)
	result, err := tx.ExecContext(ctx, query, append([]any{new, old, old, old}, args...)...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// renamedTables are the path columns rewritten by an identifier rename;
// where limits them to the station's rows.
var renamedTables = []struct{ table, column, where string }{
	{"segments", "filepath", "station_id=?"},
	{"go_retention_deletions", "filepath", "station_id=?"},
	{"go_daily_archive_files", "path", "station_id=?"},
	{"go_destination_uploads", "path", "station_id=?"},
	{"go_archive_index_files", "path", "station_id=?"},
}

// checkSlugRename tells whether a station's identifier may change to
// newSlug. checkFolders is false at the database phase, when the folders
// were already renamed by the job.
func (s *Server) checkSlugRename(ctx context.Context, q rowQuerier, id int64, oldSlug, newSlug string, checkFolders bool) (int, error) {
	if s.DeclaredSlugs[oldSlug] {
		return http.StatusConflict, errDeclaredStation
	}
	if !stationSlug.MatchString(newSlug) {
		return http.StatusBadRequest, errors.New("Invalid station identifier")
	}
	var used int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM stations WHERE slug=? AND id!=?`, newSlug, id).Scan(&used); err != nil {
		return http.StatusInternalServerError, err
	}
	if used > 0 || s.DeclaredSlugs[newSlug] {
		return http.StatusConflict, errSlugInUse
	}
	if checkFolders {
		for _, dir := range []string{s.Recordings, filepath.Join(s.Exports, "daily"), filepath.Join(s.Exports, "index")} {
			if dir == "" {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, newSlug)); err == nil || !errors.Is(err, fs.ErrNotExist) {
				return http.StatusConflict, errFolderExists
			}
		}
	}
	// Recordings stored outside <recordings>/<slug>/ (legacy layouts) would
	// be lost by the rename.
	prefixes := stationPrefixes(s.Recordings, oldSlug)
	where := "station_id=?"
	args := []any{id}
	for _, prefix := range prefixes {
		where += " AND substr(filepath,1,length(?))!=?"
		args = append(args, prefix, prefix)
	}
	var outside int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM segments WHERE `+where, args...).Scan(&outside); err != nil {
		return http.StatusInternalServerError, err
	}
	if outside > 0 {
		return http.StatusConflict, fmt.Errorf("%d recordings are stored outside the station folder; the identifier cannot be changed", outside)
	}
	return 0, nil
}

// renameStation serves POST /api/stations/{id}/rename.
func (s *Server) renameStation(w http.ResponseWriter, r *http.Request, id int64, user User) {
	var request struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid station details")
		return
	}
	ctx := r.Context()
	var name, slug string
	err := s.DB.QueryRowContext(ctx, `SELECT name,slug FROM stations WHERE id=?`, id).Scan(&name, &slug)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be changed")
		return
	}
	newName := strings.TrimSpace(request.Name)
	if newName == "" {
		newName = name
	}
	newSlug := strings.TrimSpace(request.Slug)
	if newSlug == "" {
		newSlug = slug
	}
	if utf8.RuneCountInString(newName) > 200 || !utf8.ValidString(newName) || strings.ContainsFunc(newName, unicode.IsControl) {
		failure(w, http.StatusBadRequest, "Invalid station details")
		return
	}
	if s.DeclaredSlugs[slug] && (newName != name || newSlug != slug) {
		failure(w, http.StatusConflict, errDeclaredStation.Error())
		return
	}
	if _, busy, err := underMaintenance(ctx, s.DB, id); err != nil || busy {
		failure(w, http.StatusConflict, "The station is under maintenance; try again when the running operation has finished")
		return
	}
	kind, actor := actorOf(user)
	if newName != name {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The station cannot be changed")
			return
		}
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, `UPDATE stations SET name=? WHERE id=?`, newName, id)
		if err == nil {
			err = writeAudit(ctx, tx, s.clock(), auditEntry{ActorKind: kind, Actor: actor, Action: "station.rename", ObjectKind: "station",
				ObjectID: stationIDText(id), Outcome: "completed", Details: map[string]any{"old_name": name, "new_name": newName}})
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			log.Printf("station rename: %v", err)
			failure(w, http.StatusInternalServerError, "The station cannot be changed")
			return
		}
		s.requestIndexRebuild()
	}
	if newSlug == slug {
		jsonResponse(w, http.StatusOK, map[string]string{"status": "saved"})
		return
	}
	if status, err := s.checkSlugRename(ctx, s.DB, id, slug, newSlug, true); err != nil {
		if status == http.StatusInternalServerError {
			log.Printf("station rename: %v", err)
			failure(w, status, "The station cannot be changed")
			return
		}
		failure(w, status, err.Error())
		return
	}
	opID, err := newOpID()
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be changed")
		return
	}
	params, _ := json.Marshal(stationRenameParams{OldSlug: slug, NewSlug: newSlug})
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be changed")
		return
	}
	defer tx.Rollback()
	err = s.queueOp(ctx, tx, manageOp{ID: opID, Kind: "station-rename", StationID: id, Target: newSlug, Params: params, ActorKind: kind, Actor: actor},
		map[string]any{"old_slug": slug, "new_slug": newSlug})
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("station rename: %v", err)
		failure(w, http.StatusInternalServerError, "The station cannot be changed")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": "queued", "op_id": opID})
}

// renameFolder renames root/old to root/new when old exists and new does
// not; done again after a crash it changes nothing.
func renameFolder(root, oldName, newName string) error {
	if root == "" {
		return nil
	}
	from, to := filepath.Join(root, oldName), filepath.Join(root, newName)
	_, oldErr := os.Lstat(from)
	_, newErr := os.Lstat(to)
	switch {
	case errors.Is(oldErr, fs.ErrNotExist):
		return nil
	case oldErr != nil:
		return oldErr
	case newErr == nil:
		return failOp("Both the old and the new station folder exist; resolve it by hand")
	case !errors.Is(newErr, fs.ErrNotExist):
		return newErr
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return syncDirectory(root)
}

// restartUnprotected sends a rename or deletion that has changed nothing yet
// back to its first phase when the station is not in this job's maintenance
// any more. A failure lifts the maintenance and the station records again, so
// a retried job has to wait and stop the recorder once more.
func (s *Server) restartUnprotected(ctx context.Context, op *manageOp) error {
	if op.Phase == "" || !unchangedPhase(op.Phase) {
		return nil
	}
	owner, _, err := underMaintenance(ctx, s.DB, op.StationID)
	if err != nil || owner == op.ID {
		return err
	}
	return s.setPhase(ctx, op, "")
}

// keepRecordingIntent makes a recorder that was started without an intent row
// (autostart) start again after the maintenance.
func (s *Server) keepRecordingIntent(ctx context.Context, station int64) error {
	if s.Recorders == nil {
		return nil
	}
	state, _, _ := s.Recorders.Snapshot(station)
	if state == "stopped" || state == "failed" || state == "unavailable" || state == "" {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO go_station_intents(station_id,desired,last_attempt,error) VALUES(?,1,0,'')
		ON CONFLICT(station_id) DO NOTHING`, station)
	return err
}

// opStationRename changes a station's identifier and folders.
func (s *Server) opStationRename(ctx context.Context, op *manageOp) error {
	var p stationRenameParams
	if err := json.Unmarshal(op.Params, &p); err != nil || !stationSlug.MatchString(p.OldSlug) || !stationSlug.MatchString(p.NewSlug) {
		return failOp("Invalid operation parameters")
	}
	station := op.StationID
	if err := s.restartUnprotected(ctx, op); err != nil {
		return err
	}
	if op.Phase == "" {
		if err := s.enterMaintenance(ctx, station, op.ID); err != nil {
			return err
		}
		if err := s.keepRecordingIntent(ctx, station); err != nil {
			return err
		}
		if err := s.setPhase(ctx, op, "maintenance"); err != nil {
			return err
		}
	}
	if op.Phase == "maintenance" || op.Phase == "stopping" {
		if err := s.quiesceStation(ctx, op, station); err != nil {
			return err
		}
		if err := s.setPhase(ctx, op, "wait"); err != nil {
			return err
		}
	}
	started := op.Phase == "wait"
	if started {
		// Saved before the first folder moves: from here on the station may be
		// half renamed, so it stays in maintenance until the job is done.
		if err := s.setPhase(ctx, op, "renaming"); err != nil {
			return err
		}
	}
	if op.Phase == "renaming" {
		if err := renameFolder(s.Recordings, p.OldSlug, p.NewSlug); err != nil {
			_, oldErr := os.Lstat(filepath.Join(s.Recordings, p.OldSlug))
			_, newErr := os.Lstat(filepath.Join(s.Recordings, p.NewSlug))
			if oldErr == nil && (started || errors.Is(newErr, fs.ErrNotExist)) {
				// Nothing was moved: the station may record again. With both
				// folders, an earlier attempt may have moved the recordings.
				return errors.Join(err, s.setPhase(ctx, op, "wait"))
			}
			return err
		}
		if err := s.setPhase(ctx, op, "recordings-dir"); err != nil {
			return err
		}
	}
	if op.Phase == "recordings-dir" {
		for _, dir := range []string{"daily", "index"} {
			if s.Exports == "" {
				break
			}
			if err := renameFolder(filepath.Join(s.Exports, dir), p.OldSlug, p.NewSlug); err != nil {
				return err
			}
		}
		if err := s.setPhase(ctx, op, "daily-dir"); err != nil {
			return err
		}
	}
	if op.Phase == "daily-dir" {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT slug FROM stations WHERE id=?`, station).Scan(&current); err != nil {
			return err
		}
		rewritten := map[string]int64{}
		if current == p.OldSlug {
			if status, err := s.checkSlugRename(ctx, tx, station, p.OldSlug, p.NewSlug, false); status == http.StatusInternalServerError {
				return err
			} else if err != nil {
				return failOp(err.Error())
			}
			if _, err := tx.ExecContext(ctx, `UPDATE stations SET slug=? WHERE id=?`, p.NewSlug, station); err != nil {
				return err
			}
			roots := []string{s.Recordings}
			if s.Exports != "" {
				roots = append(roots, filepath.Join(s.Exports, "daily"), filepath.Join(s.Exports, "index"))
			}
			for _, t := range renamedTables {
				for _, root := range roots {
					oldPrefixes := stationPrefixes(root, p.OldSlug)
					newPrefixes := stationPrefixes(root, p.NewSlug)
					for i := range oldPrefixes {
						if i >= len(newPrefixes) {
							break
						}
						n, err := rewritePrefix(ctx, tx, t.table, t.column, t.where, oldPrefixes[i], newPrefixes[i], station)
						if err != nil {
							return err
						}
						rewritten[t.table] += n
					}
				}
			}
			if exists, err := tableExists(ctx, tx, "go_telegram_documents"); err != nil {
				return err
			} else if exists && s.Exports != "" {
				for _, dir := range []string{"daily", "index"} {
					oldPrefixes := stationPrefixes(filepath.Join(s.Exports, dir), p.OldSlug)
					newPrefixes := stationPrefixes(filepath.Join(s.Exports, dir), p.NewSlug)
					for i := range oldPrefixes {
						if i < len(newPrefixes) {
							n, err := rewritePrefix(ctx, tx, "go_telegram_documents", "path", "1=1", oldPrefixes[i], newPrefixes[i])
							if err != nil {
								return err
							}
							rewritten["go_telegram_documents"] += n
						}
					}
				}
			}
		}
		if err := leaveMaintenance(ctx, tx, station); err != nil {
			return err
		}
		if err := writeAudit(ctx, tx, s.clock(), auditEntry{ActorKind: "system", Actor: "worker", Action: "station.rename", ObjectKind: "station",
			ObjectID: stationIDText(station), OpID: op.ID, Outcome: "completed",
			Details: map[string]any{"old_slug": p.OldSlug, "new_slug": p.NewSlug, "rewritten_rows": rewritten}}); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		op.Phase = "db"
		s.requestIndexRebuild()
	}
	return nil
}

// stationDeleteCounts counts what is stored for one station.
func (s *Server) stationDeleteCounts(ctx context.Context, id int64) (map[string]any, error) {
	var segments, clips, days, dayFiles, transcripts, metadataRows, published, copies, offloaded int64
	var segmentBytes, clipBytes, dailyBytes int64
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM segments WHERE station_id=?1),
		(SELECT COALESCE(sum(size_bytes),0) FROM segments WHERE station_id=?1),
		(SELECT count(*) FROM export_jobs WHERE station_id=?1 AND status!='deleted'),
		(SELECT COALESCE(sum(file_size),0) FROM export_jobs WHERE station_id=?1 AND status!='deleted'),
		(SELECT count(*) FROM go_daily_archive_days WHERE station_id=?1),
		(SELECT count(*) FROM go_daily_archive_files WHERE station_id=?1 AND status NOT IN ('removed','superseded','remote_deleted')),
		(SELECT COALESCE(sum(size_bytes),0) FROM go_daily_archive_files WHERE station_id=?1 AND status NOT IN ('removed','superseded','remote_deleted')),
		(SELECT count(*) FROM go_transcript_jobs WHERE station_id=?1),
		(SELECT count(*) FROM metadata_logs WHERE station_id=?1),
		(SELECT count(*) FROM go_archive_segment_jobs j JOIN segments g ON g.id=j.segment_id WHERE g.station_id=?1 AND j.status='verified'),
		(SELECT count(*) FROM go_destination_uploads WHERE station_id=?1 AND status='verified'),
		(SELECT count(*) FROM go_segment_offloads o JOIN segments g ON g.id=o.segment_id WHERE g.station_id=?1 AND o.status='verified')`, id).
		Scan(&segments, &segmentBytes, &clips, &clipBytes, &days, &dayFiles, &dailyBytes, &transcripts, &metadataRows, &published, &copies, &offloaded)
	if err != nil {
		return nil, err
	}
	return map[string]any{"segments": segments, "segment_bytes": segmentBytes, "clips": clips, "clip_bytes": clipBytes,
		"daily_days": days, "daily_files": dayFiles, "daily_bytes": dailyBytes, "transcripts": transcripts,
		"metadata_rows": metadataRows, "published_segments": published, "remote_copies": copies, "offloaded_segments": offloaded}, nil
}

// stationDeletePreview counts what deleting a station removes; its extra
// streams are deleted with it and have their own counts.
func (s *Server) stationDeletePreview(ctx context.Context, id int64) (map[string]any, error) {
	var name, slug string
	if err := s.DB.QueryRowContext(ctx, `SELECT name,slug FROM stations WHERE id=?`, id).Scan(&name, &slug); err != nil {
		return nil, err
	}
	inFlight, err := s.archiveJobsInFlight(ctx, id)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT s.id,s.name FROM go_station_streams l JOIN stations s ON s.id=l.station_id WHERE l.parent_id=? ORDER BY s.id`, id)
	if err != nil {
		return nil, err
	}
	var ids []int64
	var names []string
	for rows.Next() {
		var streamID int64
		var streamName string
		if err := rows.Scan(&streamID, &streamName); err != nil {
			rows.Close()
			return nil, err
		}
		ids, names = append(ids, streamID), append(names, streamName)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	streams := []map[string]any{}
	for i, stream := range ids {
		counts, err := s.stationDeleteCounts(ctx, stream)
		if err != nil {
			return nil, err
		}
		counts["id"], counts["name"] = stream, names[i]
		streams = append(streams, counts)
	}
	preview, err := s.stationDeleteCounts(ctx, id)
	if err != nil {
		return nil, err
	}
	for key, value := range map[string]any{"kind": "station-delete", "station_id": id, "name": name, "slug": slug,
		"archive_jobs_in_flight": inFlight, "extra_streams": streams, "declared": s.DeclaredSlugs[slug]} {
		preview[key] = value
	}
	return preview, nil
}

// archiveJobsInFlight counts unfinished uploads of a station's clips,
// segments and days (Archive.org and private copies).
func (s *Server) archiveJobsInFlight(ctx context.Context, id int64) (int64, error) {
	var n int64
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM go_archive_jobs j JOIN export_jobs e ON e.id=j.export_id WHERE e.station_id=?1
			AND j.status IN ('pending','uploading','staged','uncertain')) +
		(SELECT count(*) FROM go_archive_segment_jobs j JOIN segments g ON g.id=j.segment_id WHERE g.station_id=?1
			AND j.status IN ('pending','uploading','staged','uncertain')) +
		(SELECT count(*) FROM go_daily_archive_files WHERE station_id=?1 AND status IN ('pending','uploading','staged','uncertain')) +
		(SELECT count(*) FROM go_destination_uploads WHERE station_id=?1 AND status IN ('uploading','deleting'))`, id).Scan(&n)
	return n, err
}

// deleteStation serves POST /api/stations/{id}/delete.
func (s *Server) deleteStation(w http.ResponseWriter, r *http.Request, id int64, user User) {
	var request struct {
		Password       string `json:"password"`
		ConfirmSlug    string `json:"confirm_slug"`
		IncludeStreams bool   `json:"include_streams"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	ctx := r.Context()
	var slug string
	var parent int64
	err := s.DB.QueryRowContext(ctx, `SELECT s.slug,COALESCE(l.parent_id,0) FROM stations s LEFT JOIN go_station_streams l ON l.station_id=s.id
		WHERE s.id=?`, id).Scan(&slug, &parent)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Station not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be deleted")
		return
	}
	if request.ConfirmSlug != slug {
		failure(w, http.StatusBadRequest, "Type the station identifier to confirm")
		return
	}
	if err := s.confirmPassword(ctx, user, request.Password); err != nil {
		confirmFailure(w, err)
		return
	}
	stations := []int64{id}
	rows, err := s.DB.QueryContext(ctx, `SELECT station_id FROM go_station_streams WHERE parent_id=? ORDER BY station_id`, id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be deleted")
		return
	}
	var streams []int64
	for rows.Next() {
		var stream int64
		if rows.Scan(&stream) == nil {
			streams = append(streams, stream)
		}
	}
	rows.Close()
	if len(streams) > 0 && !request.IncludeStreams {
		failure(w, http.StatusConflict, "Delete its extra streams first, or include them")
		return
	}
	stations = append(stations, streams...)
	for _, station := range stations {
		var stationSlugText string
		_ = s.DB.QueryRowContext(ctx, `SELECT slug FROM stations WHERE id=?`, station).Scan(&stationSlugText)
		if s.DeclaredSlugs[stationSlugText] {
			failure(w, http.StatusConflict, "The station is declared in OASA_STATIONS; remove it there first")
			return
		}
		if n, err := s.archiveJobsInFlight(ctx, station); err != nil {
			failure(w, http.StatusInternalServerError, "The station cannot be deleted")
			return
		} else if n > 0 {
			failure(w, http.StatusConflict, "Archive.org uploads of this station are still in progress")
			return
		}
		if _, busy, err := underMaintenance(ctx, s.DB, station); err != nil || busy {
			failure(w, http.StatusConflict, "The station is under maintenance; try again when the running operation has finished")
			return
		}
	}
	preview, err := s.stationDeletePreview(ctx, id)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be deleted")
		return
	}
	counts := map[int64]map[string]any{id: preview}
	for _, stream := range preview["extra_streams"].([]map[string]any) {
		counts[stream["id"].(int64)] = stream
	}
	// removed is what the audit log says about the deletion of one station.
	removed := func(station int64, slug string) map[string]any {
		c := counts[station]
		return map[string]any{"slug": slug, "segments": c["segments"], "segment_bytes": c["segment_bytes"], "clips": c["clips"],
			"daily_days": c["daily_days"]}
	}
	kind, actor := actorOf(user)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The station cannot be deleted")
		return
	}
	defer tx.Rollback()
	var children []string
	for _, stream := range streams {
		childID, err := newOpID()
		if err == nil {
			var childSlug string
			_ = tx.QueryRowContext(ctx, `SELECT slug FROM stations WHERE id=?`, stream).Scan(&childSlug)
			params, _ := json.Marshal(stationDeleteParams{Slug: childSlug})
			details := removed(stream, childSlug)
			details["parent_station_id"] = id
			err = s.queueOp(ctx, tx, manageOp{ID: childID, Kind: "station-delete", StationID: stream, Target: childSlug, Params: params,
				ActorKind: kind, Actor: actor}, details)
		}
		if err != nil {
			log.Printf("station delete: %v", err)
			failure(w, http.StatusInternalServerError, "The station cannot be deleted")
			return
		}
		children = append(children, childID)
	}
	opID, err := newOpID()
	if err == nil {
		params, _ := json.Marshal(stationDeleteParams{Slug: slug, Children: children})
		details := removed(id, slug)
		details["extra_streams"] = len(streams)
		err = s.queueOp(ctx, tx, manageOp{ID: opID, Kind: "station-delete", StationID: id, Target: slug, Params: params, ActorKind: kind, Actor: actor},
			details)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("station delete: %v", err)
		failure(w, http.StatusInternalServerError, "The station cannot be deleted")
		return
	}
	if children == nil {
		children = []string{}
	}
	jsonResponse(w, http.StatusAccepted, map[string]any{"status": "queued", "op_id": opID, "child_op_ids": children})
}

// opStationDelete deletes a station in phases: maintenance, wait, children
// (extra streams), clips, archive-history, index, files, row.
func (s *Server) opStationDelete(ctx context.Context, op *manageOp) error {
	var p stationDeleteParams
	if err := json.Unmarshal(op.Params, &p); err != nil || !stationSlug.MatchString(p.Slug) {
		return failOp("Invalid operation parameters")
	}
	station := op.StationID
	var exists int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM stations WHERE id=?`, station).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 && op.Phase != "files" && op.Phase != "index" {
		// Deleted already (a repeated run after the last phase).
		return nil
	}
	next := func(phase string) error { return s.setPhase(ctx, op, phase) }
	if err := s.restartUnprotected(ctx, op); err != nil {
		return err
	}
	if op.Phase == "" {
		if err := s.enterMaintenance(ctx, station, op.ID); err != nil {
			return err
		}
		// The station still wants to record: the job can be cancelled or fail
		// until the first thing is deleted.
		if err := s.keepRecordingIntent(ctx, station); err != nil {
			return err
		}
		if err := next("maintenance"); err != nil {
			return err
		}
	}
	if unchangedPhase(op.Phase) {
		// The extra streams first: their own running work can take hours, and
		// this station keeps recording until then.
		for _, child := range p.Children {
			var status string
			if err := s.DB.QueryRowContext(ctx, `SELECT status FROM go_manage_ops WHERE id=?`, child).Scan(&status); err != nil {
				return err
			}
			switch status {
			case "completed":
			case "failed", "cancelled":
				return failOp("An extra stream could not be deleted; retry it first")
			default:
				return retryIn(5 * time.Second)
			}
		}
	}
	if op.Phase == "maintenance" || op.Phase == "stopping" {
		if err := s.quiesceStation(ctx, op, station); err != nil {
			return err
		}
		if n, err := s.archiveJobsInFlight(ctx, station); err != nil {
			return err
		} else if n > 0 {
			if err := leaveMaintenance(ctx, s.DB, station); err != nil {
				return err
			}
			return failOp("Archive.org uploads of this station are still in progress")
		}
		if err := next("wait"); err != nil {
			return err
		}
	}
	if op.Phase == "wait" {
		if err := recordIntent(ctx, s.DB, station, false); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := next("children"); err != nil {
			return err
		}
	}
	if op.Phase == "children" {
		if err := s.deleteStationClips(ctx, op, station); err != nil {
			return err
		}
		if err := next("clips"); err != nil {
			return err
		}
	}
	if op.Phase == "clips" {
		if err := s.deleteStationHistory(ctx, op, station); err != nil {
			return err
		}
		if err := next("archive-history"); err != nil {
			return err
		}
	}
	if op.Phase == "archive-history" {
		more, err := s.deleteStationIndex(ctx, op, station)
		if err != nil {
			return err
		}
		if more {
			return retryIn(0)
		}
		if err := next("index"); err != nil {
			return err
		}
	}
	if op.Phase == "index" {
		short := opShort(op.ID)
		roots := []string{s.Recordings}
		if s.Exports != "" {
			roots = append(roots, filepath.Join(s.Exports, "daily"), filepath.Join(s.Exports, "index"))
		}
		for _, root := range roots {
			if root == "" {
				continue
			}
			from, to := filepath.Join(root, p.Slug), filepath.Join(root, ".oasa-deleting-"+short)
			if _, err := os.Lstat(from); err == nil {
				if !withinRoot(root, from) {
					return failOp("The station folder is outside the storage directory")
				}
				if err := os.Rename(from, to); err != nil {
					return err
				}
			}
			if _, err := os.Lstat(to); err == nil {
				if !withinRoot(root, to) {
					return failOp("The station folder is outside the storage directory")
				}
				if err := os.RemoveAll(to); err != nil {
					return err
				}
			}
		}
		if err := next("files"); err != nil {
			return err
		}
	}
	if op.Phase == "files" {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, statement := range []string{
			`DELETE FROM go_archive_indexes WHERE station_id=?`,
			`DELETE FROM go_archive_jobs WHERE export_id IN (SELECT id FROM export_jobs WHERE station_id=?)`,
			`DELETE FROM stations WHERE id=?`,
			`DELETE FROM go_station_maintenance WHERE station_id=?`,
		} {
			if _, err := tx.ExecContext(ctx, statement, station); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		op.Phase = "row"
		s.requestIndexRebuild()
	}
	return nil
}

// deleteStationClips deletes every clip of the station (files, share
// links); the clip rows go with the station row.
func (s *Server) deleteStationClips(ctx context.Context, op *manageOp, station int64) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM export_jobs WHERE station_id=? AND status!='deleted'`, station)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range ids {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE export_jobs SET status='deleting' WHERE id=? AND status!='deleted'`, id); err == nil {
			for _, statement := range []string{`DELETE FROM share_tokens WHERE export_id=?`, `DELETE FROM go_export_artifacts WHERE job_id=?`} {
				if _, err = tx.ExecContext(ctx, statement, id); err != nil {
					break
				}
			}
			if err == nil {
				err = tx.Commit()
			}
		}
		tx.Rollback()
		if err != nil {
			return err
		}
		if err := s.deleteClipFiles(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// deleteStationHistory records the station's finished Archive.org jobs and
// private copies in the audit log and removes the job rows (their foreign
// keys do not cascade). Remote copies stay where they are.
func (s *Server) deleteStationHistory(ctx context.Context, op *manageOp, station int64) error {
	list := func(query string) ([]string, error) {
		rows, err := s.DB.QueryContext(ctx, query, station)
		if err != nil {
			return nil, err
		}
		out := []string{}
		for rows.Next() {
			var item, name string
			if err := rows.Scan(&item, &name); err != nil {
				rows.Close()
				return nil, err
			}
			if len(out) < 1000 {
				out = append(out, item+"/"+name)
			}
		}
		return out, errors.Join(rows.Err(), rows.Close())
	}
	segmentItems, err := list(`SELECT j.item_id,j.filename FROM go_archive_segment_jobs j JOIN segments g ON g.id=j.segment_id WHERE g.station_id=?`)
	if err != nil {
		return err
	}
	clipItems, err := list(`SELECT j.item_id,j.filename FROM go_archive_jobs j JOIN export_jobs e ON e.id=j.export_id WHERE e.station_id=?`)
	if err != nil {
		return err
	}
	copies, err := list(`SELECT destination,remote_key FROM go_destination_uploads WHERE station_id=? AND status='verified'`)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := writeAudit(ctx, tx, s.clock(), auditEntry{ActorKind: "system", Actor: "worker", Action: "station.delete", ObjectKind: "archive-history",
		ObjectID: stationIDText(station), OpID: op.ID, Outcome: "completed",
		Details: map[string]any{"archive_org_segment_files": segmentItems, "archive_org_clip_files": clipItems, "private_copies": copies}}); err != nil {
		return err
	}
	for _, statement := range []string{
		`DELETE FROM go_archive_segment_jobs WHERE segment_id IN (SELECT id FROM segments WHERE station_id=?)`,
		`DELETE FROM go_archive_jobs WHERE export_id IN (SELECT id FROM export_jobs WHERE station_id=?)`,
		`UPDATE go_destination_uploads SET status='superseded' WHERE station_id=? AND status NOT IN ('verified','deleted','superseded','failed')`,
		`DELETE FROM go_archive_index_files WHERE station_id=? AND status NOT IN ('verified')`,
	} {
		if _, err := tx.ExecContext(ctx, statement, station); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// deleteStationIndex deletes the station's segment rows (batches of 500,
// tombstoning offloaded remote copies first), track history and transcript
// lines (batches of 5000), and reports whether more remain. Left to the
// cascade of the station row, they would hold the write lock for seconds.
func (s *Server) deleteStationIndex(ctx context.Context, op *manageOp, station int64) (bool, error) {
	for i := 0; i < 20; i++ {
		rows, err := s.DB.QueryContext(ctx, `SELECT id FROM segments WHERE station_id=? ORDER BY id LIMIT 500`, station)
		if err != nil {
			return false, err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return false, err
			}
			ids = append(ids, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return false, err
		}
		if len(ids) == 0 {
			break
		}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		err = s.tombstoneRemoteCopies(ctx, tx, station, ids, "manual")
		if err == nil {
			// A segment may have been published since deleteStationHistory; its
			// job would keep the segment row for good (the key does not cascade).
			_, err = tx.ExecContext(ctx, `DELETE FROM go_archive_segment_jobs WHERE segment_id IN (SELECT id FROM segments WHERE station_id=?)`, station)
		}
		for _, id := range ids {
			if err != nil {
				break
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM segments WHERE id=? AND station_id=?`, id, station)
		}
		if err == nil {
			err = tx.Commit()
		}
		tx.Rollback()
		if err != nil {
			return false, err
		}
		op.Progress.Done += len(ids)
	}
	var left int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM segments WHERE station_id=?`, station).Scan(&left); err != nil {
		return false, err
	}
	if left > 0 {
		_ = s.saveProgress(ctx, op)
		return true, nil
	}
	for _, statement := range []string{
		`DELETE FROM metadata_logs WHERE id IN (SELECT id FROM metadata_logs WHERE station_id=? LIMIT 5000)`,
		`DELETE FROM go_metadata_coverage WHERE id IN (SELECT id FROM go_metadata_coverage WHERE station_id=? LIMIT 5000)`,
		`DELETE FROM go_transcript_line_confidence WHERE rowid IN (SELECT c.rowid FROM go_transcript_line_confidence c
			JOIN go_transcript_jobs j ON j.id=c.job_id WHERE j.station_id=? LIMIT 5000)`,
		`DELETE FROM go_transcript_lines WHERE rowid IN (SELECT l.rowid FROM go_transcript_lines l
			JOIN go_transcript_jobs j ON j.id=l.job_id WHERE j.station_id=? LIMIT 5000)`,
	} {
		result, err := s.DB.ExecContext(ctx, statement, station)
		if err != nil {
			return false, err
		}
		if n, _ := result.RowsAffected(); n == 5000 {
			return true, nil
		}
	}
	return false, nil
}
