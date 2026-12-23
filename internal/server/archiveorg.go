package server

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/internetarchive"
)

type publicationRequest struct {
	ItemID      string `json:"item_id"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Rights      bool   `json:"rights_confirmed"`
}

func (request publicationRequest) valid() bool {
	return internetarchive.ValidIdentifier(request.ItemID) && request.Rights &&
		strings.TrimSpace(request.Title) != "" && len(request.Title) <= 1024 && len(request.Description) <= 8192
}

// archiveAudioExtensions are the audio file types published to Archive.org.
var archiveAudioExtensions = map[string]bool{".mp3": true, ".aac": true, ".opus": true, ".ogg": true, ".m4a": true, ".flac": true}

func (s *Server) publishExport(w http.ResponseWriter, r *http.Request) {
	if s.Archive == nil {
		failure(w, http.StatusServiceUnavailable, "Archive.org is not configured")
		return
	}
	exportID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/exports/"), "/publish")
	var request publicationRequest
	if decodeJSON(w, r, &request) != nil || !safeJobID.MatchString(exportID) {
		failure(w, http.StatusBadRequest, "Invalid publishing details or missing rights confirmation")
		return
	}
	if !internetarchive.ValidIdentifier(request.ItemID) {
		failure(w, http.StatusBadRequest, invalidItemIDMessage)
		return
	}
	if !request.valid() {
		failure(w, http.StatusBadRequest, "Invalid publishing details or missing rights confirmation")
		return
	}
	var status, outputPath string
	if err := s.DB.QueryRowContext(r.Context(), "SELECT status,COALESCE(output_path,'') FROM export_jobs WHERE id=?", exportID).Scan(&status, &outputPath); errors.Is(err, sql.ErrNoRows) || err == nil && status != "completed" {
		failure(w, http.StatusNotFound, "Completed export not found")
		return
	} else if err != nil {
		failure(w, http.StatusInternalServerError, "The export cannot be read")
		return
	}
	// Clips in the original format keep their container (.aac, .ogg, ...).
	ext := exportExtension(outputPath)
	if !archiveAudioExtensions[ext] {
		failure(w, http.StatusBadRequest, "The export format is not supported")
		return
	}
	var station int64
	var startText, endText string
	if err := s.DB.QueryRowContext(r.Context(), `SELECT COALESCE(station_id,0),start_time,end_time FROM export_jobs WHERE id=?`, exportID).
		Scan(&station, &startText, &endText); err == nil && s.refuseArchivedRange(w, r, station, startText, endText) {
		return
	}
	id, err := randomID(18)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The upload cannot be started")
		return
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	result, err := s.DB.ExecContext(r.Context(), `INSERT INTO go_archive_jobs
		(id,export_id,item_id,filename,title,description,status,created_at,updated_at)
		SELECT ?,?,?,?,?,?,'pending',?,? WHERE
		((SELECT count(*) FROM go_archive_jobs WHERE status IN ('pending','uploading','staged','uncertain')) +
		(SELECT count(*) FROM go_archive_segment_jobs WHERE status IN ('pending','uploading','staged','uncertain'))) < 100`,
		id, exportID, request.ItemID, "oasa-"+id+ext, request.Title, request.Description, now, now)
	if err != nil {
		var sqliteErr sqlite3.Error
		if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
			failure(w, http.StatusConflict, "This export is already queued for that item")
		} else {
			log.Printf("archive job creation failed: %v", err)
			failure(w, http.StatusInternalServerError, "The upload cannot be saved")
		}
		return
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		failure(w, http.StatusServiceUnavailable, "The upload queue is full")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"id": id, "status": "pending"})
}

func (s *Server) publishSegment(w http.ResponseWriter, r *http.Request) {
	if s.Archive == nil {
		failure(w, http.StatusServiceUnavailable, "Archive.org is not configured")
		return
	}
	raw := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/segments/"), "/publish")
	id, err := strconv.ParseInt(raw, 10, 64)
	var request publicationRequest
	if err != nil || id < 1 || strconv.FormatInt(id, 10) != raw || decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid publishing details or missing rights confirmation")
		return
	}
	if !internetarchive.ValidIdentifier(request.ItemID) {
		failure(w, http.StatusBadRequest, invalidItemIDMessage)
		return
	}
	if !request.valid() {
		failure(w, http.StatusBadRequest, "Invalid publishing details or missing rights confirmation")
		return
	}
	var path string
	err = s.DB.QueryRowContext(r.Context(), `SELECT s.filepath FROM segments s
		JOIN go_finalized_segments f ON f.segment_id=s.id WHERE s.id=? AND s.status='completed'`, id).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Verified segment not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The segment cannot be read")
		return
	}
	extension := strings.ToLower(filepath.Ext(path))
	if !archiveAudioExtensions[extension] {
		failure(w, http.StatusBadRequest, "The segment format is not supported")
		return
	}
	var station int64
	var startText, endText string
	if err := s.DB.QueryRowContext(r.Context(), `SELECT station_id,start_time,COALESCE(end_time,'') FROM segments WHERE id=?`, id).
		Scan(&station, &startText, &endText); err == nil && s.refuseArchivedRange(w, r, station, startText, endText) {
		return
	}
	jobID, err := randomID(18)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The upload cannot be started")
		return
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	result, err := s.DB.ExecContext(r.Context(), `INSERT INTO go_archive_segment_jobs
		(id,segment_id,item_id,filename,title,description,status,created_at,updated_at)
		SELECT ?,?,?,?,?,?,'pending',?,? WHERE
		((SELECT count(*) FROM go_archive_jobs WHERE status IN ('pending','uploading','staged','uncertain')) +
		(SELECT count(*) FROM go_archive_segment_jobs WHERE status IN ('pending','uploading','staged','uncertain'))) < 100`,
		jobID, id, request.ItemID, "oasa-"+jobID+extension, request.Title, request.Description, now, now)
	if err != nil {
		var sqliteErr sqlite3.Error
		if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
			failure(w, http.StatusConflict, "This segment is already queued for that item")
		} else {
			log.Printf("segment archive job creation failed: %v", err)
			failure(w, http.StatusInternalServerError, "The upload cannot be saved")
		}
		return
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		failure(w, http.StatusServiceUnavailable, "The upload queue is full")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"id": jobID, "status": "pending"})
}

// archiveJobs lists the Archive.org jobs of clips and segments; their error
// messages are for admins, as in /api/uploads.
func (s *Server) archiveJobs(w http.ResponseWriter, r *http.Request, user User) {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,source,item_id,filename,title,status,error,created_at,updated_at FROM (
		SELECT id,export_id AS source,item_id,filename,title,status,error,created_at,updated_at FROM go_archive_jobs
		UNION ALL SELECT id,'segment:' || segment_id,item_id,filename,title,status,error,created_at,updated_at FROM go_archive_segment_jobs
		) ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The upload queue cannot be read")
		return
	}
	defer rows.Close()
	jobs := make([]map[string]string, 0)
	for rows.Next() {
		var id, exportID, item, name, title, status, message, created, updated string
		if err := rows.Scan(&id, &exportID, &item, &name, &title, &status, &message, &created, &updated); err != nil {
			failure(w, http.StatusInternalServerError, "The upload queue cannot be read")
			return
		}
		if user.Role != "admin" {
			message = ""
		}
		jobs = append(jobs, map[string]string{"id": id, "export_id": exportID, "item_id": item, "filename": name,
			"title": title, "status": status, "error": message, "created_at": created, "updated_at": updated})
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The upload queue cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"configured": s.Archive != nil, "jobs": jobs, "queue": s.archiveQueueState(r.Context())})
}

// uploadSource is a checked local file to upload, with its fingerprint.
type uploadSource struct {
	Path   string
	Before os.FileInfo
	// ExpectSHA256 and ExpectSize are the recorded checksum and size, if
	// any (clip artifacts and daily files).
	ExpectSHA256 string
	ExpectSize   int64
	// Attested is the finalized size and mtime of a segment.
	Attested *struct{ Size, ModNS int64 }
	// MD5, SHA256 and Size are the file's fingerprint, taken now.
	MD5, SHA256 string
	Size        int64
	// Release unpins a downloaded segment; nil when nothing is pinned.
	Release func()
}

func (u uploadSource) release() {
	if u.Release != nil {
		u.Release()
	}
}

// unchanged reports whether Path is still the file that was fingerprinted.
func (u uploadSource) unchanged() bool {
	now, err := os.Stat(u.Path)
	return err == nil && os.SameFile(u.Before, now) && now.Size() == u.Size && now.ModTime().Equal(u.Before.ModTime())
}

// resolveUploadSource checks the local file of an upload source ("export",
// "segment" or "daily") and fingerprints it. A non-empty message means the
// source cannot be uploaded and is the operator-facing reason. Both the
// Archive.org and the destination workers use it.
func (s *Server) resolveUploadSource(ctx context.Context, kind, sourceID string) (uploadSource, string, error) {
	var src uploadSource
	var root, path, status string
	var attestedSize, attestedModified int64
	var err error
	switch kind {
	case "export":
		root = s.Exports
		err = s.DB.QueryRowContext(ctx, `SELECT status,COALESCE(output_path,'') FROM export_jobs WHERE id=?`, sourceID).Scan(&status, &path)
		if err == nil {
			err = s.DB.QueryRowContext(ctx, "SELECT sha256,size_bytes FROM go_export_artifacts WHERE job_id=?", sourceID).
				Scan(&src.ExpectSHA256, &src.ExpectSize)
			if errors.Is(err, sql.ErrNoRows) {
				err = nil
			}
		}
	case "segment":
		root = s.Recordings
		err = s.DB.QueryRowContext(ctx, `SELECT s.filepath,s.status,f.size_bytes,f.mtime_ns FROM segments s
			JOIN go_finalized_segments f ON f.segment_id=s.id WHERE s.id=?`, sourceID).Scan(&path, &status, &attestedSize, &attestedModified)
		src.Attested = &struct{ Size, ModNS int64 }{attestedSize, attestedModified}
	case "daily":
		root, status = filepath.Join(s.Exports, "daily"), "completed"
		err = s.DB.QueryRowContext(ctx, `SELECT path,sha256,size_bytes,status FROM go_daily_archive_files WHERE id=?`, sourceID).
			Scan(&path, &src.ExpectSHA256, &src.ExpectSize, &status)
		if err == nil && status != "removed" {
			status = "completed"
		}
	case "index":
		root, status = filepath.Join(s.Exports, "index"), "completed"
		err = s.DB.QueryRowContext(ctx, `SELECT path,sha256,size_bytes,status FROM go_archive_index_files WHERE id=?`, sourceID).
			Scan(&path, &src.ExpectSHA256, &src.ExpectSize, &status)
		if err == nil && status != "removed" {
			status = "completed"
		}
	case "titlelog":
		var ok bool
		root, status = s.Recordings, "completed"
		if path, ok, err = s.titleLogSource(ctx, sourceID); err == nil && !ok {
			err = sql.ErrNoRows
		}
	default:
		return src, "", fmt.Errorf("unknown upload source %q", kind)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return src, "The local audio is not available", nil
	}
	if err != nil {
		return src, "", err
	}
	if status != "completed" {
		return src, "The local audio is no longer complete", nil
	}
	if kind == "segment" {
		// A segment stored only at the offload destination is downloaded
		// back first, with its finalized mtime, and pinned until released.
		id, _ := strconv.ParseInt(sourceID, 10, 64)
		release, err := s.materialize(ctx, []archive.Segment{{ID: id, Path: path}})
		if err != nil {
			return src, "", err
		}
		src.Release = release
		defer func() {
			if src.Path == "" {
				release()
			}
		}()
	}
	path, err = archive.SafePath(root, path)
	if err != nil {
		return src, "The local audio is not available", nil
	}
	before, err := os.Stat(path)
	if err != nil {
		return src, "The local audio cannot be read", nil
	}
	if kind == "segment" && (before.Size() != attestedSize || before.ModTime().UnixNano() != attestedModified) {
		return src, "The finalized segment has changed", nil
	}
	checksum, strongHash, size, err := uploadFingerprint(ctx, path)
	after, statErr := os.Stat(path)
	if ctx.Err() != nil {
		return src, "", ctx.Err()
	}
	if errors.Is(statErr, os.ErrNotExist) {
		// Renamed with its station, or deleted, while it was read: the next
		// try tells which.
		return src, "", fmt.Errorf("the local audio went away while it was read: %w", statErr)
	}
	if err != nil || statErr != nil || !os.SameFile(before, after) || before.Size() != size || after.Size() != size || !before.ModTime().Equal(after.ModTime()) {
		return src, "The local audio has changed or cannot be read", nil
	}
	if (kind == "daily" || kind == "index" || kind == "export" && src.ExpectSHA256 != "") && (strongHash != src.ExpectSHA256 || size != src.ExpectSize) {
		return src, "The local export differs from the original", nil
	}
	src.Path, src.Before, src.MD5, src.SHA256, src.Size = path, before, checksum, strongHash, size
	return src, "", nil
}

func uploadFingerprint(ctx context.Context, path string) (string, string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", "", 0, err
	}
	defer file.Close()
	digest := md5.New()
	strong := sha256.New()
	size, err := io.Copy(io.MultiWriter(digest, strong), contextReader{ctx: ctx, r: file})
	if err != nil || size == 0 {
		return "", "", 0, errors.New("cannot fingerprint export")
	}
	return hex.EncodeToString(digest.Sum(nil)), hex.EncodeToString(strong.Sum(nil)), size, nil
}

func (s *Server) archiveJobStatus(ctx context.Context, table, id, status, message string) error {
	_, err := s.DB.ExecContext(ctx, "UPDATE "+table+" SET status=?,error=?,updated_at=? WHERE id=?",
		status, message, s.clock().Format(time.RFC3339Nano), id)
	if err != nil {
		return fmt.Errorf("save Archive.org job status: %w", err)
	}
	return nil
}

// refuseArchivedRange answers 409 when the range is already inside a day
// part this database verified on Archive.org: such audio is never queued
// again (local check, no network).
func (s *Server) refuseArchivedRange(w http.ResponseWriter, r *http.Request, station int64, startText, endText string) bool {
	start, okStart := parseStoredTime(startText)
	end, okEnd := parseStoredTime(endText)
	if station <= 0 || !okStart || !okEnd || !end.After(start) {
		return false
	}
	item, where, ok := s.localArchiveCover(r.Context(), station, start, end)
	if !ok {
		return false
	}
	jsonResponse(w, http.StatusConflict, map[string]string{"detail": "This audio is already on Archive.org", "item_id": item, "position": where,
		"url": "https://archive.org/details/" + item})
	return true
}

// localArchiveCover finds a verified uploaded part that recorded the whole
// range without a gap, and returns its item and the file position.
func (s *Server) localArchiveCover(ctx context.Context, station int64, start, end time.Time) (string, string, bool) {
	for day := utcMidnight(start); day.Before(end); day = day.AddDate(0, 0, 1) {
		var item string
		if err := s.DB.QueryRowContext(ctx, `SELECT item_id FROM go_daily_archive_days WHERE station_id=? AND day=? AND item_id!=''
			AND status IN ('verified','updating','hourly','uploading')`, station, day.Format(dayLayout)).Scan(&item); err != nil {
			continue
		}
		parts, err := loadParts(ctx, s.DB, station, day.Format(dayLayout))
		if err != nil {
			continue
		}
		last := end.Add(-time.Millisecond)
		for _, p := range parts {
			if p.Status != "verified" {
				continue
			}
			from, to := p.Layout.offset(start), p.Layout.offset(last)
			if from >= 0 && to >= 0 && (to-from)-last.Sub(start) < 100*time.Millisecond && last.Sub(start)-(to-from) < 100*time.Millisecond {
				return item, p.Layout.File + " " + clock(from), true
			}
		}
	}
	return "", "", false
}
