package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

var safeJobID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

func (s *Server) createExport(w http.ResponseWriter, r *http.Request) {
	var request struct {
		StationID int64  `json:"station_id"`
		StartTime string `json:"start_time"`
		EndTime   string `json:"end_time"`
		Format    string `json:"format"`
		Bitrate   string `json:"bitrate"`
		Title     string `json:"title"`
	}
	if err := decodeJSON(w, r, &request); err != nil || request.StationID <= 0 || len(request.Title) > 256 {
		failure(w, http.StatusBadRequest, "Invalid export request")
		return
	}
	start, e1 := time.Parse(time.RFC3339Nano, request.StartTime)
	end, e2 := time.Parse(time.RFC3339Nano, request.EndTime)
	if e1 != nil || e2 != nil || !end.After(start) || end.Sub(start) > 12*time.Hour || (request.Format != "mp3" && request.Format != "opus" && request.Format != "flac") {
		failure(w, http.StatusBadRequest, "Invalid time range or format")
		return
	}
	if request.Bitrate != "" && request.Bitrate != "192k" {
		failure(w, http.StatusBadRequest, "Only the 192k export bit rate is supported")
		return
	}
	segments, err := archive.Segments(r.Context(), s.DB, request.StationID)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The archive index cannot be read")
		return
	}
	spans, err := archive.Resolve(segments, start, end)
	if err != nil || len(spans) > 256 {
		failure(w, http.StatusBadRequest, "The selected time range is incomplete or has too many segments")
		return
	}
	var queued int
	if err := s.DB.QueryRowContext(r.Context(), "SELECT count(*) FROM export_jobs WHERE id LIKE 'go-%' AND status IN ('pending','running')").Scan(&queued); err != nil {
		failure(w, http.StatusInternalServerError, "The export queue cannot be read")
		return
	}
	if queued >= 100 {
		failure(w, http.StatusServiceUnavailable, "The export queue is full")
		return
	}
	random := make([]byte, 18)
	if _, err := rand.Read(random); err != nil {
		failure(w, http.StatusInternalServerError, "The export cannot be started")
		return
	}
	id := "go-" + base64.RawURLEncoding.EncodeToString(random)
	outputDir, err := filepath.Abs(s.Exports)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The export directory is not available")
		return
	}
	if err := os.MkdirAll(outputDir, 0700); err != nil {
		log.Printf("export directory: %v", err)
		failure(w, http.StatusInternalServerError, "The export directory is not available")
		return
	}
	filename := id + "." + request.Format
	path := filepath.Join(outputDir, filename)
	_, err = s.DB.ExecContext(r.Context(), `INSERT INTO export_jobs
		(id,station_id,title,start_time,end_time,format,bitrate,output_path,output_filename,status,created_at)
		VALUES (?,?,?,?,?,?,?, ?,?,'pending',?)`, id, request.StationID, request.Title, start.UTC().Format(time.RFC3339Nano),
		end.UTC().Format(time.RFC3339Nano), request.Format, "192k", path, filename, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		failure(w, http.StatusInternalServerError, "The export cannot be saved")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"id": id, "status": "pending"})
}

func (s *Server) listExports(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,station_id,COALESCE(title,''),start_time,end_time,format,
		COALESCE(output_filename,''),COALESCE(file_size,0),status,COALESCE(error_msg,''),created_at FROM export_jobs ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The export list cannot be read")
		return
	}
	defer rows.Close()
	jobs := make([]map[string]any, 0)
	for rows.Next() {
		var id, title, start, end, format, filename, status, message, created string
		var station, size int64
		if err := rows.Scan(&id, &station, &title, &start, &end, &format, &filename, &size, &status, &message, &created); err != nil {
			failure(w, http.StatusInternalServerError, "The export list cannot be read")
			return
		}
		jobs = append(jobs, map[string]any{"id": id, "station_id": station, "title": title, "start_time": start, "end_time": end,
			"format": format, "output_filename": filename, "file_size": size, "status": status, "error_msg": message, "created_at": created})
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The export list cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"jobs": jobs})
}

func (s *Server) downloadExport(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/exports/"), "/download")
	s.serveExport(w, r, id)
}

func (s *Server) serveExport(w http.ResponseWriter, r *http.Request, id string) {
	if !safeJobID.MatchString(id) {
		failure(w, http.StatusBadRequest, "Invalid export ID")
		return
	}
	var path, filename, status string
	err := s.DB.QueryRowContext(r.Context(), `SELECT COALESCE(output_path,''),COALESCE(output_filename,''),status
		FROM export_jobs WHERE id=?`, id).Scan(&path, &filename, &status)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != "completed" {
		failure(w, http.StatusNotFound, "Export not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The export cannot be read")
		return
	}
	path, err = archive.SafePath(s.Exports, path)
	if err != nil {
		failure(w, http.StatusNotFound, "The export is not available")
		return
	}
	file, err := os.Open(path)
	if err != nil {
		failure(w, http.StatusNotFound, "The export is not available")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		failure(w, http.StatusNotFound, "The export is not available")
		return
	}
	filename = filepath.Base(filename)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, filename, info.ModTime(), file)
}

// RunExports processes one durable queue at a time. Call once per database;
// shutdown cancels FFmpeg and leaves the job pending for restart.
func (s *Server) RunExports(ctx context.Context) error {
	if _, err := s.DB.ExecContext(ctx, `UPDATE export_jobs SET status='pending' WHERE id LIKE 'go-%' AND status='running'`); err != nil {
		return err
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := s.processNextExport(ctx); err != nil && ctx.Err() == nil {
			log.Printf("export queue: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *Server) processNextExport(ctx context.Context) error {
	var id, startText, endText, format, path string
	var stationID int64
	err := s.DB.QueryRowContext(ctx, `SELECT id,station_id,start_time,end_time,format,output_path FROM export_jobs
		WHERE id LIKE 'go-%' AND status='pending' ORDER BY created_at,id LIMIT 1`).Scan(&id, &stationID, &startText, &endText, &format, &path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	result, err := s.DB.ExecContext(ctx, "UPDATE export_jobs SET status='running' WHERE id=? AND status='pending'", id)
	if err != nil {
		return err
	}
	claimed, err := result.RowsAffected()
	if err != nil || claimed != 1 {
		return err
	}
	start, e1 := time.Parse(time.RFC3339Nano, startText)
	end, e2 := time.Parse(time.RFC3339Nano, endText)
	if e1 != nil || e2 != nil {
		return s.failExport(id, errors.New("invalid stored export timestamps"))
	}
	outputDir, err := filepath.Abs(s.Exports)
	if err != nil || !safeJobID.MatchString(id) || !strings.HasPrefix(id, "go-") ||
		(format != "mp3" && format != "opus" && format != "flac") || filepath.Clean(path) != filepath.Join(outputDir, id+"."+format) {
		return s.failExport(id, errors.New("invalid stored export destination"))
	}
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return s.failExport(id, errors.New("export destination is not a regular file"))
		}
		var expectedHash string
		var expectedSize int64
		err = s.DB.QueryRowContext(ctx, "SELECT sha256,size_bytes FROM go_export_artifacts WHERE job_id=?", id).Scan(&expectedHash, &expectedSize)
		if errors.Is(err, sql.ErrNoRows) {
			return s.failExport(id, errors.New("unverified export destination already exists"))
		}
		if err != nil {
			return err
		}
		hash, size, err := exportFingerprint(ctx, path)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return s.failExport(id, err)
		}
		if hash != expectedHash || size != expectedSize {
			return s.failExport(id, errors.New("existing export does not match the saved fingerprint"))
		}
		_, err = s.DB.ExecContext(ctx, "UPDATE export_jobs SET status='completed',file_size=?,error_msg=NULL WHERE id=?", size, id)
		return err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return s.failExport(id, err)
	}
	segments, err := archive.Segments(ctx, s.DB, stationID)
	if err == nil {
		var spans []archive.Span
		spans, err = archive.Resolve(segments, start, end)
		if err == nil {
			err = archive.ExportWithToolsPrepared(ctx, s.Recordings, path, format, spans, s.FFmpeg, s.FFprobe, func(tempPath string) error {
				hash, size, err := exportFingerprint(ctx, tempPath)
				if err != nil {
					return err
				}
				_, err = s.DB.ExecContext(ctx, `INSERT INTO go_export_artifacts(job_id,sha256,size_bytes) VALUES(?,?,?)
					ON CONFLICT(job_id) DO UPDATE SET sha256=excluded.sha256,size_bytes=excluded.size_bytes`, id, hash, size)
				return err
			})
		}
	}
	if ctx.Err() != nil {
		_, updateErr := s.DB.ExecContext(context.Background(), "UPDATE export_jobs SET status='pending' WHERE id=?", id)
		return updateErr
	}
	if err != nil {
		return s.failExport(id, err)
	}
	info, err = os.Stat(path)
	if err != nil {
		return s.failExport(id, err)
	}
	_, err = s.DB.ExecContext(ctx, "UPDATE export_jobs SET status='completed',file_size=?,error_msg=NULL WHERE id=?", info.Size(), id)
	return err
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func exportFingerprint(ctx context.Context, path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	digest := sha256.New()
	size, err := io.Copy(digest, contextReader{ctx: ctx, r: file})
	if err != nil {
		return "", 0, err
	}
	if size == 0 {
		return "", 0, errors.New("empty export")
	}
	return hex.EncodeToString(digest.Sum(nil)), size, nil
}

func (s *Server) failExport(id string, cause error) error {
	log.Printf("export %s failed: %v", id, cause)
	_, err := s.DB.ExecContext(context.Background(), "UPDATE export_jobs SET status='failed',error_msg=? WHERE id=?", "Export failed; details are in the server log", id)
	if err != nil {
		return fmt.Errorf("save export failure: %w", err)
	}
	return nil
}
