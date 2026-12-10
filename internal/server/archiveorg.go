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
	if decodeJSON(w, r, &request) != nil || !safeJobID.MatchString(exportID) ||
		!request.valid() {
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
	if err != nil || id < 1 || strconv.FormatInt(id, 10) != raw || decodeJSON(w, r, &request) != nil || !request.valid() {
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

func (s *Server) archiveJobs(w http.ResponseWriter, r *http.Request) {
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
		jobs = append(jobs, map[string]string{"id": id, "export_id": exportID, "item_id": item, "filename": name,
			"title": title, "status": status, "error": message, "created_at": created, "updated_at": updated})
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The upload queue cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"configured": s.Archive != nil, "jobs": jobs})
}

// RunArchiveUploads must run once on the durable worker, independently of capture.
// Interrupted uploads are uncertain and are never blindly replayed.
func (s *Server) RunArchiveUploads(ctx context.Context) error {
	if s.Archive == nil {
		return errors.New("Archive.org is not configured")
	}
	for _, table := range []string{"go_archive_jobs", "go_archive_segment_jobs", "go_daily_archive_files"} {
		if _, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET status='uncertain',
			error='The upload was interrupted; waiting for verification',updated_at=? WHERE status='uploading'`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.processArchiveUpload(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Archive.org queue: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *Server) processArchiveUpload(ctx context.Context) error {
	if s.Archive == nil {
		return errors.New("Archive.org is not configured")
	}
	var id, sourceID, item, name, title, description, path, sourceStatus, kind string
	var attestedSize, attestedModified int64
	// path and the attested values are read here to keep the query; the
	// checks themselves are in resolveUploadSource.
	err := s.DB.QueryRowContext(ctx, `SELECT kind,id,source_id,item_id,filename,title,description,path,source_status,attested_size,attested_modified FROM (
		SELECT 'export' AS kind,j.id,j.export_id AS source_id,j.item_id,j.filename,j.title,j.description,
			COALESCE(e.output_path,'') AS path,e.status AS source_status,0 AS attested_size,0 AS attested_modified,j.created_at
			FROM go_archive_jobs j JOIN export_jobs e ON e.id=j.export_id WHERE j.status='pending'
		UNION ALL
		SELECT 'segment',j.id,CAST(j.segment_id AS TEXT),j.item_id,j.filename,j.title,j.description,
			s.filepath,s.status,f.size_bytes,f.mtime_ns,j.created_at FROM go_archive_segment_jobs j
			JOIN segments s ON s.id=j.segment_id JOIN go_finalized_segments f ON f.segment_id=s.id WHERE j.status='pending'
		UNION ALL
		SELECT 'daily',f.id,f.id,f.item_id,f.filename,f.title,f.description,f.path,'completed',f.size_bytes,0,f.created_at
			FROM go_daily_archive_files f WHERE f.status='pending'
		) ORDER BY created_at,id LIMIT 1`).
		Scan(&kind, &id, &sourceID, &item, &name, &title, &description, &path, &sourceStatus, &attestedSize, &attestedModified)
	if errors.Is(err, sql.ErrNoRows) {
		if err := s.verifyArchiveUpload(ctx, "go_archive_jobs"); err != nil {
			return err
		}
		if err := s.verifyArchiveUpload(ctx, "go_archive_segment_jobs"); err != nil {
			return err
		}
		return s.verifyArchiveUpload(ctx, "go_daily_archive_files")
	}
	if err != nil {
		return err
	}
	table := map[string]string{"export": "go_archive_jobs", "segment": "go_archive_segment_jobs", "daily": "go_daily_archive_files"}[kind]
	if sourceStatus != "completed" {
		return s.archiveJobStatus(ctx, table, id, "failed", "The local audio is no longer complete")
	}
	src, message, err := s.resolveUploadSource(ctx, kind, sourceID)
	if err != nil {
		return err
	}
	if message != "" {
		return s.archiveJobStatus(ctx, table, id, "failed", message)
	}
	path, before, checksum, size := src.Path, src.Before, src.MD5, src.Size
	metadata := internetarchive.Metadata{Title: title, Description: description}
	if kind == "daily" {
		var day, station string
		if err := s.DB.QueryRowContext(ctx, `SELECT f.day,s.name FROM go_daily_archive_files f
			JOIN stations s ON s.id=f.station_id WHERE f.id=?`, id).Scan(&day, &station); err != nil {
			return err
		}
		metadata = dailyUploadMetadata(title, description, day, station)
	}
	// Where the station broadcasts from (coverage and station-* fields);
	// nothing is added when no location is set.
	stationQuery := map[string]string{
		"daily":   `SELECT station_id FROM go_daily_archive_files WHERE id=?`,
		"export":  `SELECT COALESCE(station_id,0) FROM export_jobs WHERE id=?`,
		"segment": `SELECT station_id FROM segments WHERE id=?`,
	}[kind]
	stationKey := sourceID
	if kind == "daily" {
		stationKey = id
	}
	var stationID int64
	if err := s.DB.QueryRowContext(ctx, stationQuery, stationKey).Scan(&stationID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if stationID > 0 {
		location, err := loadStationLocation(ctx, s.DB, stationID)
		if err != nil {
			return err
		}
		metadata.Extra = location.archiveMetadata()
	}
	result, err := s.DB.ExecContext(ctx, `UPDATE `+table+` SET status='uploading',md5=?,size_bytes=?,error='',updated_at=?
		WHERE id=? AND status='pending'`, checksum, size, time.Now().UTC().Format(time.RFC3339Nano), id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return err
	}
	uploadCtx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	err = s.Archive.Upload(uploadCtx, item, name, path, metadata)
	after, statErr := os.Stat(path)
	if err != nil || statErr != nil || !os.SameFile(before, after) || after.Size() != size || !before.ModTime().Equal(after.ModTime()) {
		if err != nil {
			log.Printf("Archive.org job %s upload: %v", id, err)
		}
		return s.archiveJobStatus(context.Background(), table, id, "uncertain", "The upload state is uncertain; waiting for verification")
	}
	return s.archiveJobStatus(context.Background(), table, id, "staged", "Processing and verification are in progress")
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
	if err != nil || statErr != nil || !os.SameFile(before, after) || before.Size() != size || after.Size() != size || !before.ModTime().Equal(after.ModTime()) {
		return src, "The local audio has changed or cannot be read", nil
	}
	if (kind == "daily" || kind == "export" && src.ExpectSHA256 != "") && (strongHash != src.ExpectSHA256 || size != src.ExpectSize) {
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

func (s *Server) verifyArchiveUpload(ctx context.Context, table string) error {
	var id, item, name, checksum string
	var size int64
	cutoff := time.Now().UTC().Add(-30 * time.Second).Format(time.RFC3339Nano)
	err := s.DB.QueryRowContext(ctx, `SELECT id,item_id,filename,md5,size_bytes FROM `+table+`
		WHERE status IN ('staged','uncertain') AND md5!='' AND updated_at<=?
		ORDER BY updated_at,id LIMIT 1`, cutoff).Scan(&id, &item, &name, &checksum, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	verified, err := s.Archive.Verify(ctx, item, name, checksum, size)
	if err != nil {
		log.Printf("Archive.org job %s verification: %v", id, err)
		_, updateErr := s.DB.ExecContext(ctx, "UPDATE "+table+" SET error=?,updated_at=? WHERE id=?",
			"Archive.org verification failed; retrying", time.Now().UTC().Format(time.RFC3339Nano), id)
		return updateErr
	}
	if verified {
		return s.archiveJobStatus(ctx, table, id, "verified", "")
	}
	_, err = s.DB.ExecContext(ctx, "UPDATE "+table+" SET updated_at=? WHERE id=?", time.Now().UTC().Format(time.RFC3339Nano), id)
	return err
}

func (s *Server) archiveJobStatus(ctx context.Context, table, id, status, message string) error {
	_, err := s.DB.ExecContext(ctx, "UPDATE "+table+" SET status=?,error=?,updated_at=? WHERE id=?",
		status, message, time.Now().UTC().Format(time.RFC3339Nano), id)
	if err != nil {
		return fmt.Errorf("save Archive.org job status: %w", err)
	}
	return nil
}
