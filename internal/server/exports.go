package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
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
	"slices"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/limits"
)

var safeJobID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// errExportQueueFull is returned by queueExportJob when 100 clips are
// already pending or running.
var errExportQueueFull = errors.New("the export queue is full")

// exportExtension is a clip's file extension. It always comes from the
// immutable on-disk output path, never from the display file name.
func exportExtension(outputPath string) string {
	return strings.ToLower(filepath.Ext(outputPath))
}

// exportOptionMessage is the API error text for an invalid clip option.
func exportOptionMessage(err error) string {
	switch {
	case errors.Is(err, archive.ErrCopyConversion):
		return "The original format cannot be combined with conversion settings"
	case errors.Is(err, archive.ErrBitrate):
		return "This bit rate is not available for the chosen format"
	case errors.Is(err, archive.ErrSampleRate):
		return "This sample rate is not available for the chosen format"
	case errors.Is(err, archive.ErrChannels):
		return "Invalid channel setting"
	case errors.Is(err, archive.ErrMixedFormats):
		return "The selected recordings use more than one format; choose MP3, Opus or FLAC"
	case errors.Is(err, archive.ErrNotCopyable):
		return "Recordings in this format cannot be kept unchanged; choose MP3, Opus or FLAC"
	}
	return "Invalid time range or format"
}

// queueExportJob inserts a pending clip and its options in tx, which the
// caller commits. opts must be normalized and ext must be the extension
// opts.Extension returned for the resolved spans. It returns
// errExportQueueFull when 100 clips are pending or running. It returns
// errStorageCap while a storage cap with the stop action refuses clips.
func queueExportJob(ctx context.Context, tx *sql.Tx, exportsDir string, stationID int64, start, end time.Time, title string, opts archive.ExportOptions, ext string) (string, error) {
	if blocked, err := storageBlocked(ctx, tx, stationID); err != nil {
		return "", err
	} else if blocked {
		return "", errStorageCap
	}
	id, err := randomID(18)
	if err != nil {
		return "", err
	}
	id = "go-" + id
	dir, err := filepath.Abs(exportsDir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	filename := id + ext
	result, err := tx.ExecContext(ctx, `INSERT INTO export_jobs
		(id,station_id,title,start_time,end_time,format,bitrate,output_path,output_filename,status,created_at)
		SELECT ?,?,?,?,?,?,?,?,?,'pending',? WHERE
		(SELECT count(*) FROM export_jobs WHERE id LIKE 'go-%' AND status IN ('pending','running')) < 100`,
		id, stationID, title, start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano),
		opts.Format, opts.BitrateText(), filepath.Join(dir, filename), filename, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return "", err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if count != 1 {
		return "", errExportQueueFull
	}
	sourceExtension := ""
	if opts.Format == "copy" {
		sourceExtension = ext
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_export_options(job_id,channels,sample_rate,source_extension) VALUES(?,?,?,?)`,
		id, opts.Channels, opts.SampleRate, sourceExtension); err != nil {
		return "", err
	}
	return id, nil
}

// mp3Clip replaces the original format, when a clip has it only by default and
// the recordings cannot be cut without re-encoding.
func mp3Clip(spans []archive.Span) (archive.ExportOptions, string, error) {
	opts, err := archive.ExportOptions{Format: "mp3"}.Normalize()
	if err != nil {
		return opts, "", err
	}
	ext, err := opts.Extension(spans)
	return opts, ext, err
}

func (s *Server) createExport(w http.ResponseWriter, r *http.Request) {
	var request struct {
		StationID  int64  `json:"station_id"`
		StartTime  string `json:"start_time"`
		EndTime    string `json:"end_time"`
		Format     string `json:"format"`
		Bitrate    string `json:"bitrate"`
		Channels   string `json:"channels"`
		SampleRate int    `json:"sample_rate"`
		Title      string `json:"title"`
		// Publish uploads the finished clip to Archive.org (public).
		Publish *publicationRequest `json:"publish,omitempty"`
	}
	if err := decodeJSON(w, r, &request); err != nil || request.StationID <= 0 || len(request.Title) > 256 {
		failure(w, http.StatusBadRequest, "Invalid export request")
		return
	}
	start, e1 := time.Parse(time.RFC3339Nano, request.StartTime)
	end, e2 := time.Parse(time.RFC3339Nano, request.EndTime)
	if e1 != nil || e2 != nil || !end.After(start) || end.Sub(start) > 12*time.Hour ||
		request.Format != "" && !slices.Contains(archive.ExportFormats, request.Format) {
		failure(w, http.StatusBadRequest, "Invalid time range or format")
		return
	}
	wanted := request.Format
	if wanted == "" {
		request.Format = cmp.Or(s.ClipFormat, "mp3")
	}
	bitrate, err := archive.ParseBitrate(request.Bitrate)
	if err != nil {
		if request.Format == "copy" {
			err = archive.ErrCopyConversion
		}
		failure(w, http.StatusBadRequest, exportOptionMessage(err))
		return
	}
	opts, err := archive.ExportOptions{Format: request.Format, BitrateK: bitrate, Channels: request.Channels, SampleRate: request.SampleRate}.Normalize()
	if err != nil {
		failure(w, http.StatusBadRequest, exportOptionMessage(err))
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
	ext, err := opts.Extension(spans)
	if err != nil && wanted == "" {
		opts, ext, err = mp3Clip(spans)
	}
	if err != nil {
		failure(w, http.StatusBadRequest, exportOptionMessage(err))
		return
	}
	if status, message := s.checkPublication(request.Publish, ext); status != 0 {
		failure(w, status, message)
		return
	}
	if request.Publish != nil && s.refuseArchivedRange(w, r, request.StationID, start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano)) {
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The export cannot be saved")
		return
	}
	defer tx.Rollback()
	id, err := queueExportJob(r.Context(), tx, s.Exports, request.StationID, start, end, request.Title, opts, ext)
	if errors.Is(err, errExportQueueFull) {
		failure(w, http.StatusServiceUnavailable, "The export queue is full")
		return
	}
	if errors.Is(err, errStorageCap) {
		failure(w, http.StatusInsufficientStorage, msgStorageCap)
		return
	}
	if err == nil {
		err = savePublication(r.Context(), tx, id, request.Publish, s.clock())
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("export creation failed: %v", err)
		failure(w, http.StatusInternalServerError, "The export cannot be saved")
		return
	}
	jsonResponse(w, http.StatusAccepted, map[string]string{"id": id, "status": "pending", "format": opts.Format, "extension": ext})
}

// exportOptions describes the clip format matrix for the web interface.
func (s *Server) exportOptions(w http.ResponseWriter, _ *http.Request) {
	formats := make([]map[string]any, 0, len(archive.ExportFormats))
	for _, format := range archive.ExportFormats {
		bitrates := make([]string, 0)
		for _, rate := range archive.ClipBitratesK(format) {
			bitrates = append(bitrates, strconv.Itoa(rate)+"k")
		}
		entry := map[string]any{"id": format, "bitrates": bitrates,
			"default_bitrate": archive.ExportOptions{BitrateK: archive.DefaultBitrateK(format)}.BitrateText(),
			"sample_rates":    archive.ClipSampleRates(format), "channels": archive.ClipChannels(format)}
		if format == "mp3" {
			entry["max_low_rate_bitrate"] = strconv.Itoa(archive.MP3LowRateMaxBitrateK) + "k"
		}
		formats = append(formats, entry)
	}
	jsonResponse(w, http.StatusOK, map[string]any{"formats": formats, "default_format": cmp.Or(s.ClipFormat, "mp3")})
}

const (
	exportPageSize = 100
	maxExportPage  = 1_000_000
)

// listExports serves GET /api/exports: the clips of all stations, newest
// first, in pages of exportPageSize (page=1 without a parameter).
func (s *Server) listExports(w http.ResponseWriter, r *http.Request) {
	page := 1
	if value := r.URL.Query().Get("page"); value != "" {
		var err error
		if page, err = strconv.Atoi(value); err != nil || page < 1 || page > maxExportPage {
			failure(w, http.StatusBadRequest, "Invalid page")
			return
		}
	}
	var total int
	if err := s.DB.QueryRowContext(r.Context(), `SELECT count(*) FROM export_jobs WHERE status!='deleted'`).Scan(&total); err != nil {
		failure(w, http.StatusInternalServerError, "The export list cannot be read")
		return
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT e.id,e.station_id,COALESCE(e.title,''),e.start_time,e.end_time,COALESCE(e.format,''),
		COALESCE(e.bitrate,''),COALESCE(o.channels,'keep'),COALESCE(o.sample_rate,0),COALESCE(e.output_path,''),
		COALESCE(e.output_filename,''),COALESCE(e.file_size,0),e.status,COALESCE(e.error_msg,''),e.created_at
		FROM export_jobs e LEFT JOIN go_export_options o ON o.job_id=e.id WHERE e.status!='deleted'
		ORDER BY e.created_at DESC,e.id DESC LIMIT ? OFFSET ?`, exportPageSize, (page-1)*exportPageSize)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The export list cannot be read")
		return
	}
	defer rows.Close()
	jobs := make([]map[string]any, 0)
	for rows.Next() {
		var id, title, start, end, format, bitrate, channels, path, filename, status, message, created string
		var station, size, sampleRate int64
		if err := rows.Scan(&id, &station, &title, &start, &end, &format, &bitrate, &channels, &sampleRate, &path, &filename,
			&size, &status, &message, &created); err != nil {
			failure(w, http.StatusInternalServerError, "The export list cannot be read")
			return
		}
		ext := exportExtension(path)
		if ext == "" {
			ext = exportExtension(filename)
		}
		contentType, _ := audioContentType(ext)
		jobs = append(jobs, map[string]any{"id": id, "station_id": station, "title": title, "start_time": start, "end_time": end,
			"format": format, "output_filename": filename, "file_size": size, "status": status, "error_msg": message, "created_at": created,
			"bitrate": bitrate, "channels": channels, "sample_rate": sampleRate, "extension": ext, "content_type": contentType})
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The export list cannot be read")
		return
	}
	if err := s.addExportCopies(r.Context(), jobs); err != nil {
		failure(w, http.StatusInternalServerError, "The export list cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"jobs": jobs, "page": page, "page_size": exportPageSize, "total": total,
		"share_link_hours": int(s.shareLength() / time.Hour)})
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
	notAvailable := func() {
		if remote, _ := s.exportNeedsRestore(r.Context(), s.DB, id); remote {
			failure(w, http.StatusConflict, storedRemoteDetail)
			return
		}
		failure(w, http.StatusNotFound, "The export is not available")
	}
	path, err = archive.SafePath(s.Exports, path)
	if err != nil {
		notAvailable()
		return
	}
	file, err := os.Open(path)
	if err != nil {
		notAvailable()
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		failure(w, http.StatusNotFound, "The export is not available")
		return
	}
	filename = filepath.Base(filename)
	if contentType, ok := audioContentType(exportExtension(path)); ok {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, filename, info.ModTime(), file)
}

// RunExports processes one durable queue at a time. Call once per database;
// shutdown cancels FFmpeg and leaves the job pending for restart.
func (s *Server) RunExports(ctx context.Context) error {
	if err := s.execRetry(ctx, `UPDATE export_jobs SET status='pending' WHERE id LIKE 'go-%' AND status='running'`); err != nil {
		return err
	}
	// OASA_EXPORT_WORKERS loops claim jobs atomically.
	return s.runQueue(ctx, limits.PoolExports, time.Second, "export queue", s.processNextExport)
}

func (s *Server) processNextExport(ctx context.Context) error {
	if err := s.publishFinishedClips(ctx); err != nil && ctx.Err() == nil {
		log.Printf("requested Archive.org uploads: %v", err)
	}
	var id, startText, endText, format, bitrate, channels, sourceExtension, path string
	var stationID int64
	var sampleRate int
	err := s.DB.QueryRowContext(ctx, `SELECT e.id,e.station_id,e.start_time,e.end_time,COALESCE(e.format,''),COALESCE(e.bitrate,''),
		COALESCE(o.channels,'keep'),COALESCE(o.sample_rate,0),COALESCE(o.source_extension,''),COALESCE(e.output_path,'')
		FROM export_jobs e LEFT JOIN go_export_options o ON o.job_id=e.id
		WHERE e.id LIKE 'go-%' AND e.status='pending' AND `+stationActive("e.station_id")+` ORDER BY e.created_at,e.id LIMIT 1`).Scan(&id, &stationID, &startText, &endText,
		&format, &bitrate, &channels, &sampleRate, &sourceExtension, &path)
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
		return s.failExport(ctx, id, errors.New("invalid stored export timestamps"))
	}
	opts, ext, optsErr := storedExportOptions(format, bitrate, channels, sampleRate, sourceExtension)
	outputDir, err := filepath.Abs(s.Exports)
	if err != nil || optsErr != nil || !safeJobID.MatchString(id) || !strings.HasPrefix(id, "go-") ||
		filepath.Clean(path) != filepath.Join(outputDir, id+ext) {
		return s.failExport(ctx, id, errors.New("invalid stored export destination"))
	}
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return s.failExport(ctx, id, errors.New("export destination is not a regular file"))
		}
		var expectedHash string
		var expectedSize int64
		err = s.DB.QueryRowContext(ctx, "SELECT sha256,size_bytes FROM go_export_artifacts WHERE job_id=?", id).Scan(&expectedHash, &expectedSize)
		if errors.Is(err, sql.ErrNoRows) {
			return s.failExport(ctx, id, errors.New("unverified export destination already exists"))
		}
		if err != nil {
			return err
		}
		hash, size, err := exportFingerprint(ctx, path)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return s.failExport(ctx, id, err)
		}
		if hash != expectedHash || size != expectedSize {
			return s.failExport(ctx, id, errors.New("existing export does not match the saved fingerprint"))
		}
		err = s.execFinal(ctx, "UPDATE export_jobs SET status='completed',file_size=?,error_msg=NULL WHERE id=?", size, id)
		if err == nil {
			s.autoUploadClip(ctx, id)
		}
		return err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return s.failExport(ctx, id, err)
	}
	segments, err := archive.Segments(ctx, s.DB, stationID)
	if err == nil {
		var spans []archive.Span
		spans, err = archive.Resolve(segments, start, end)
		if err == nil && opts.Format == "copy" {
			// The recordings may have changed since the request.
			var current string
			if current, err = archive.CopyExtension(spans); err == nil && current != ext {
				err = fmt.Errorf("%w: %s instead of %s", archive.ErrMixedFormats, current, ext)
			}
		}
		var release func()
		if err == nil {
			// Remote-only segments are downloaded first.
			if release, err = s.materializeSpans(ctx, spans); err == nil {
				defer release()
			}
		}
		if err == nil {
			err = archive.ExportWithOptions(ctx, s.Recordings, path, opts, spans, s.FFmpeg, s.FFprobe, func(tempPath string) error {
				// Clips get the day files' tags before they are fingerprinted.
				s.tagClip(ctx, stationID, tempPath, ext, start, end)
				hash, size, err := exportFingerprint(ctx, tempPath)
				if err != nil {
					return err
				}
				return s.execFinal(ctx, `INSERT INTO go_export_artifacts(job_id,sha256,size_bytes) VALUES(?,?,?)
					ON CONFLICT(job_id) DO UPDATE SET sha256=excluded.sha256,size_bytes=excluded.size_bytes`, id, hash, size)
			})
		}
	}
	// A database that another writer held too long is not the clip's fault:
	// it is made again later, as after a stop.
	if DatabaseBusy(err) {
		log.Printf("export %s: %v; it is tried again", id, err)
	}
	if ctx.Err() != nil || DatabaseBusy(err) {
		return s.execFinal(ctx, "UPDATE export_jobs SET status='pending' WHERE id=?", id)
	}
	if err != nil {
		return s.failExport(ctx, id, err)
	}
	info, err = os.Stat(path)
	if err != nil {
		return s.failExport(ctx, id, err)
	}
	err = s.execFinal(ctx, "UPDATE export_jobs SET status='completed',file_size=?,error_msg=NULL WHERE id=?", info.Size(), id)
	if err == nil {
		s.autoUploadClip(ctx, id)
	}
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

func (s *Server) failExport(ctx context.Context, id string, cause error) error {
	log.Printf("export %s failed: %v", id, cause)
	err := s.execFinal(ctx, "UPDATE export_jobs SET status='failed',error_msg=? WHERE id=?", exportFailure(cause), id)
	if err != nil {
		return fmt.Errorf("save export failure: %w", err)
	}
	return nil
}

// exportFailure is the user-visible reason a clip failed. It never contains
// paths; anything unexpected points to the server log.
func exportFailure(err error) string {
	switch {
	case errors.Is(err, errHydrateSpace):
		return msgHydrateSpace
	case errors.Is(err, errHydrate):
		return "Remote audio could not be downloaded"
	case errors.Is(err, archive.ErrMixedSources):
		return "The selected recordings use different codecs or audio settings; choose MP3, Opus or FLAC"
	case errors.Is(err, archive.ErrMixedFormats):
		return "The selected recordings use more than one format; choose MP3, Opus or FLAC"
	case errors.Is(err, archive.ErrNotCopyable):
		return "Recordings in this format cannot be kept unchanged; choose MP3, Opus or FLAC"
	}
	return "Export failed; details are in the server log"
}

// storedExportOptions rebuilds a queued clip's options and its file
// extension. Jobs from before clip options have no options row (keep, keep)
// and always store 192k, which FLAC never used.
func storedExportOptions(format, bitrate, channels string, sampleRate int, sourceExtension string) (archive.ExportOptions, string, error) {
	opts := archive.ExportOptions{Format: format, Channels: channels, SampleRate: sampleRate}
	if format == "mp3" || format == "opus" {
		rate, err := archive.ParseBitrate(bitrate)
		if err != nil {
			return opts, "", err
		}
		opts.BitrateK = rate
	}
	opts, err := opts.Normalize()
	if err != nil {
		return opts, "", err
	}
	ext := "." + format
	if format == "copy" {
		if !archive.IsCopyExtension(sourceExtension) {
			return opts, "", errors.New("invalid stored source extension")
		}
		ext = sourceExtension
	}
	return opts, ext, nil
}

// addExportCopies adds each clip's private copies and whether the clip is
// still stored here. A verified copy of a clip whose file was lost is shown
// like that of a moved clip, so it can be restored. The page restores from the
// first copy, so one that could not be restored comes last.
func (s *Server) addExportCopies(ctx context.Context, jobs []map[string]any) error {
	if len(jobs) == 0 {
		return nil
	}
	byID := make(map[string]map[string]any, len(jobs))
	args := make([]any, 0, len(jobs))
	for _, job := range jobs {
		id := job["id"].(string)
		byID[id] = job
		job["copies"] = []map[string]string{}
		job["stored_locally"] = true
		args = append(args, id)
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT u.id,u.source_id,u.destination,u.status,u.local_state,COALESCE(e.output_path,'')
		FROM go_destination_uploads u JOIN export_jobs e ON e.id=u.source_id WHERE u.source_kind='export' AND u.status NOT IN ('superseded')
		AND u.source_id IN (?`+strings.Repeat(",?", len(args)-1)+`) ORDER BY u.status='verified' AND u.error!='',u.created_at`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, source, dest, status, local, path string
		if err := rows.Scan(&id, &source, &dest, &status, &local, &path); err != nil {
			return err
		}
		job := byID[source]
		if local == "kept" && status == "verified" && job["status"] == "completed" && exportFileGone(s.Exports, path) {
			local = "removed"
		}
		job["copies"] = append(job["copies"].([]map[string]string), map[string]string{"id": id, "destination": dest, "status": status,
			"local_state": local})
		if local != "kept" {
			job["stored_locally"] = false
		}
	}
	return rows.Err()
}
