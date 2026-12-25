package server

import (
	"context"
	"crypto/rand"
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
	"onlineaudiostreamarchiver/internal/destination"
)

// Private copies to S3-compatible storage or an FTP server. Copies are a
// durable queue (go_destination_uploads) worked by one goroutine. A copy
// is never public. Local files are removed only after their copy was
// verified with a checksum or by reading it back.

// destinationNames are the fixed destinations, in display order.
var destinationNames = []string{destination.NameS3, destination.NameFTP}

const (
	maxActiveCopies    = 200
	maxCopyAttempts    = 8
	copyStampLayout    = "2006-01-02T15:04:05.000000000Z"
	lastCopyDetail     = "No other matching copy could be confirmed"
	storedRemoteDetail = "The clip is stored only at a destination; restore it first"
)

var (
	errDuplicateCopy = errors.New("this file is already copied to that name")
	errCopyQueueFull = errors.New("the upload queue is full")
	copyBackoff      = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour}
)

// copyStamp formats times that are compared as text (next_attempt_at).
func copyStamp(t time.Time) string { return t.UTC().Format(copyStampLayout) }

func validDestinationName(name string) bool {
	return name == destination.NameS3 || name == destination.NameFTP
}

// destinationLabel is the short operator name of a destination.
func destinationLabel(name string) string {
	if name == destination.NameFTP {
		return "FTP"
	}
	return "S3"
}

type destinationCopy struct {
	Destination, SourceKind, SourceID, Path, RemoteKey, Day string
	StationID                                               int64
	DeleteLocal                                             bool
	RequestedBy                                             int64
}

// queueDestinationCopy adds a pending copy inside tx. It returns
// errCopyQueueFull when 200 copies other than those of day files are active
// (a daily backlog must neither fail days nor hold up manual copies) and
// errDuplicateCopy when a live copy already uses the remote name.
func queueDestinationCopy(ctx context.Context, tx *sql.Tx, c destinationCopy, now time.Time) (string, error) {
	if !validDestinationName(c.Destination) || !destination.ValidKey(c.RemoteKey) ||
		c.SourceKind != "export" && c.SourceKind != "segment" && c.SourceKind != "daily" && c.SourceKind != "index" && c.SourceKind != "titlelog" {
		return "", fmt.Errorf("invalid destination copy %s %s", c.Destination, c.SourceKind)
	}
	random, err := randomID(18)
	if err != nil {
		return "", err
	}
	id := "du-" + random
	stamp := now.UTC().Format(time.RFC3339Nano)
	result, err := tx.ExecContext(ctx, `INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,day,
		remote_key,path,status,delete_local,requested_by,created_at,updated_at)
		SELECT ?,?,?,?,?,?,?,?,'pending',?,?,?,? WHERE
		?='daily' OR (SELECT count(*) FROM go_destination_uploads WHERE source_kind!='daily'
			AND status IN ('pending','uploading','uncertain','deleting'))<?`,
		id, c.Destination, c.SourceKind, c.SourceID, c.StationID, c.Day, c.RemoteKey, c.Path, c.DeleteLocal, c.RequestedBy,
		stamp, stamp, c.SourceKind, maxActiveCopies)
	if err != nil {
		var sqliteErr sqlite3.Error
		if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
			return "", errDuplicateCopy
		}
		return "", err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return "", errCopyQueueFull
	}
	return id, nil
}

// dailyRemoteKey is daily/<slug>/<YYYY>/<filename>.
func dailyRemoteKey(slug, day, filename string) string {
	year := day
	if len(day) >= 4 {
		year = day[:4]
	}
	return "daily/" + slug + "/" + year + "/" + filename
}

// segmentRemoteKey is segment-copies/<slug>/<YYYY-MM-DD>/<basename>.
func segmentRemoteKey(slug string, start time.Time, path string) string {
	return "segment-copies/" + slug + "/" + start.UTC().Format(dayLayout) + "/" + filepath.Base(path)
}

// revisionKey inserts ".rN" before the extension.
func revisionKey(key string, n int) string {
	ext := filepath.Ext(key)
	return strings.TrimSuffix(key, ext) + ".r" + strconv.Itoa(n) + ext
}

// laterRevisionKey is the name n revisions after key: a.r2.mp3 follows
// a.mp3, and a.r3.mp3 follows a.r2.mp3.
func laterRevisionKey(key string, n int) string {
	ext := filepath.Ext(key)
	base, revision := strings.TrimSuffix(key, ext), 1
	if i := strings.LastIndex(base, ".r"); i > 0 {
		if r, err := strconv.Atoi(base[i+2:]); err == nil && r > 1 {
			base, revision = base[:i], r
		}
	}
	return revisionKey(base+ext, revision+n)
}

// exportRemoteKey is clips/<slug>/<YYYY-MM-DD>/<export-id><ext>.
func exportRemoteKey(ctx context.Context, q rowQuerier, exportID string) (string, error) {
	var slug, start, outputPath string
	if err := q.QueryRowContext(ctx, `SELECT s.slug,e.start_time,COALESCE(e.output_path,'') FROM export_jobs e
		JOIN stations s ON s.id=e.station_id WHERE e.id=?`, exportID).Scan(&slug, &start, &outputPath); err != nil {
		return "", err
	}
	at, ok := parseStoredTime(start)
	if !ok {
		return "", errors.New("invalid clip start")
	}
	key := "clips/" + slug + "/" + at.Format(dayLayout) + "/" + exportID + exportExtension(outputPath)
	if !destination.ValidKey(key) {
		return "", errors.New("invalid remote name")
	}
	return key, nil
}

// exportStoredRemotely reports whether a clip's local file was moved to a
// destination.
func exportStoredRemotely(ctx context.Context, q rowQuerier, exportID string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM go_destination_uploads WHERE source_kind='export' AND source_id=?
		AND local_state IN ('removing','removed','restoring')`, exportID).Scan(&n)
	return n > 0, err
}

// exportFileGone reports whether a clip's file is missing from the exports
// directory (which itself must be there).
func exportFileGone(exports, path string) bool {
	if _, err := os.Stat(exports); err != nil || path == "" {
		return false
	}
	_, err := archive.SafePath(exports, path)
	return errors.Is(err, os.ErrNotExist)
}

// exportLost reports whether a finished clip's file is gone although it was
// not moved, as after a restore onto an empty disk, and a verified private
// copy can bring it back.
func (s *Server) exportLost(ctx context.Context, q rowQuerier, exportID string) (bool, error) {
	var path string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(output_path,'') FROM export_jobs WHERE id=? AND status='completed'
		AND EXISTS (SELECT 1 FROM go_destination_uploads WHERE source_kind='export' AND source_id=export_jobs.id AND status='verified')`,
		exportID).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return exportFileGone(s.Exports, path), nil
}

// exportNeedsRestore reports whether a clip is stored only at a destination,
// because it was moved there or its local file was lost.
func (s *Server) exportNeedsRestore(ctx context.Context, q rowQuerier, exportID string) (bool, error) {
	if remote, err := exportStoredRemotely(ctx, q, exportID); err != nil || remote {
		return remote, err
	}
	return s.exportLost(ctx, q, exportID)
}

func (s *Server) destinationState(name string) map[string]any {
	d := s.Destinations[name]
	if d == nil {
		return map[string]any{"name": name, "configured": false}
	}
	info := d.Info()
	return map[string]any{"name": name, "configured": true, "label": info.Label, "encrypted": info.Encrypted,
		"verify": info.VerifyMode, "grade": info.Grade, "warning": info.Warning}
}

func (s *Server) destinationsState(w http.ResponseWriter, _ *http.Request, user User) {
	list := make([]map[string]any, 0, len(destinationNames))
	for _, name := range destinationNames {
		state := s.destinationState(name)
		if user.Role != "admin" {
			state = map[string]any{"name": name, "configured": state["configured"]}
		}
		list = append(list, state)
	}
	jsonResponse(w, http.StatusOK, map[string]any{"destinations": list, "archiveorg": map[string]bool{"configured": s.Archive != nil}})
}

// publicReader is implemented by stores that can check anonymous reads.
type publicReader interface {
	PublicReadable(ctx context.Context, key string) (bool, error)
}

type testStep struct {
	Step  string `json:"step"`
	OK    bool   `json:"ok"`
	Grade string `json:"grade,omitempty"`
	Error string `json:"error,omitempty"`
}

// testDestination writes, verifies, reads, lists and deletes a 1 KiB probe.
func (s *Server) testDestination(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/destinations/"), "/test")
	d := s.Destinations[name]
	if !validDestinationName(name) || d == nil {
		failure(w, http.StatusNotFound, "The destination is not configured")
		return
	}
	var body struct{}
	if err := decodeJSON(w, r, &body); err != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	if !s.destTestBusy.CompareAndSwap(false, true) {
		failure(w, http.StatusTooManyRequests, "A destination test is already running")
		return
	}
	defer s.destTestBusy.Store(false)
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	random := make([]byte, 8)
	_, _ = rand.Read(random)
	key := ".oasa-probe-" + hex.EncodeToString(random) + ".txt"
	data := []byte(strings.Repeat("OASA destination test. This object is deleted right away.\n", 18)[:1024])
	file, err := os.CreateTemp("", "oasa-probe-*.txt")
	if err != nil {
		failure(w, http.StatusInternalServerError, "The test file cannot be created")
		return
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil || file.Close() != nil {
		failure(w, http.StatusInternalServerError, "The test file cannot be created")
		return
	}
	md5sum, sha, size, err := uploadFingerprint(ctx, file.Name())
	if err != nil {
		failure(w, http.StatusInternalServerError, "The test file cannot be created")
		return
	}
	want := destination.Fingerprint{Size: size, MD5: md5sum, SHA256: sha}
	var steps []testStep
	fail := func(step string, err error) {
		steps = append(steps, testStep{Step: step, Error: destination.Message(err)})
		log.Printf("destination %s test, %s: %v", name, step, err)
	}
	publicRead := false
	uploaded := false
	receipt, err := d.Put(ctx, key, file.Name(), want, nil)
	if err != nil {
		fail("upload", err)
	} else {
		uploaded = true
		steps = append(steps, testStep{Step: "upload", OK: true})
		grade, ok, err := destination.Verify(ctx, d, key, want, receipt.ExpectedETag)
		switch {
		case err != nil:
			fail("verify", err)
		case !ok:
			fail("verify", &destination.Error{Message: "The stored copy differs from the test file"})
		default:
			steps = append(steps, testStep{Step: "verify", OK: true, Grade: grade})
		}
		digest := sha256.New()
		n, err := d.Get(ctx, key, digest)
		switch {
		case err != nil:
			fail("download", err)
		case n != size || hex.EncodeToString(digest.Sum(nil)) != sha:
			fail("download", &destination.Error{Message: "The stored copy differs from the test file"})
		default:
			steps = append(steps, testStep{Step: "download", OK: true})
		}
		prefix := key
		if d.Info().Kind == destination.NameFTP {
			prefix = ""
		}
		objects, _, err := d.List(ctx, prefix, "", 1000)
		found := false
		for _, o := range objects {
			found = found || o.Key == key
		}
		switch {
		case err != nil:
			fail("list", err)
		case !found:
			fail("list", &destination.Error{Message: "The test file is missing from the list"})
		default:
			steps = append(steps, testStep{Step: "list", OK: true})
		}
		if reader, ok := d.(publicReader); ok {
			if public, err := reader.PublicReadable(ctx, key); err == nil && public {
				publicRead = true
			}
		}
	}
	if uploaded {
		if err := d.Delete(ctx, key); err != nil {
			fail("delete", err)
		} else {
			steps = append(steps, testStep{Step: "delete", OK: true})
		}
	}
	ok := true
	message := ""
	for _, step := range steps {
		if !step.OK {
			ok = false
			if message == "" {
				message = step.Error
			}
		}
	}
	jsonResponse(w, http.StatusOK, map[string]any{"ok": ok, "public_read": publicRead, "steps": steps, "error": message})
}

func (s *Server) listDestinationObjects(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role != "admin" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/destinations/"), "/objects")
	d := s.Destinations[name]
	if !validDestinationName(name) || d == nil {
		failure(w, http.StatusNotFound, "The destination is not configured")
		return
	}
	prefix := r.URL.Query().Get("prefix")
	after := r.URL.Query().Get("after")
	if prefix != "" && !destination.ValidKey(strings.TrimSuffix(prefix, "/")) || len(after) > 1024 {
		failure(w, http.StatusBadRequest, "Invalid name prefix")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	objects, next, err := d.List(ctx, prefix, after, 200)
	if err != nil {
		log.Printf("destination %s list: %v", name, err)
		failure(w, http.StatusBadGateway, destination.Message(err))
		return
	}
	list := make([]map[string]any, 0, len(objects))
	for _, o := range objects {
		item := map[string]any{"key": o.Key, "size_bytes": o.Size}
		if !o.Modified.IsZero() {
			item["modified"] = o.Modified.UTC().Format(time.RFC3339)
		}
		list = append(list, item)
	}
	jsonResponse(w, http.StatusOK, map[string]any{"objects": list, "next": next})
}

// uploadsList is the unified view of Archive.org uploads and private copies.
// Like /api/destinations and /api/uploads/overview, it keeps the remote
// keys and error messages (hosts, paths, provider answers) for admins.
func (s *Server) uploadsList(w http.ResponseWriter, r *http.Request, user User) {
	admin := user.Role == "admin"
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,destination,source,station_id,target,status,error,size_bytes,verify_grade,
		local_state,created_at,updated_at FROM (
		SELECT id,destination,source_kind||':'||source_id AS source,station_id,remote_key AS target,status,error,size_bytes,verify_grade,
			local_state,created_at,updated_at FROM go_destination_uploads
		UNION ALL SELECT j.id,'archiveorg','export:'||j.export_id,COALESCE(e.station_id,0),j.item_id||'/'||j.filename,j.status,j.error,
			j.size_bytes,'','kept',j.created_at,j.updated_at FROM go_archive_jobs j LEFT JOIN export_jobs e ON e.id=j.export_id
		UNION ALL SELECT j.id,'archiveorg','segment:'||j.segment_id,COALESCE(g.station_id,0),j.item_id||'/'||j.filename,j.status,j.error,
			j.size_bytes,'','kept',j.created_at,j.updated_at FROM go_archive_segment_jobs j LEFT JOIN segments g ON g.id=j.segment_id
		UNION ALL SELECT id,'archiveorg','daily:'||id,station_id,item_id||'/'||filename,status,error,size_bytes,'','kept',created_at,updated_at
			FROM go_daily_archive_files WHERE item_id!='' AND status NOT IN ('local')
		) ORDER BY created_at DESC LIMIT 200`)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The upload queue cannot be read")
		return
	}
	defer rows.Close()
	list := make([]map[string]any, 0)
	for rows.Next() {
		var id, dest, source, target, status, message, grade, local, created, updated string
		var station, size int64
		if err := rows.Scan(&id, &dest, &source, &station, &target, &status, &message, &size, &grade, &local, &created, &updated); err != nil {
			failure(w, http.StatusInternalServerError, "The upload queue cannot be read")
			return
		}
		if !admin {
			target, message = "", ""
		}
		list = append(list, map[string]any{"id": id, "destination": dest, "source": source, "station_id": station, "target": target,
			"status": status, "error": message, "size_bytes": size, "verify_grade": grade, "local_state": local,
			"created_at": created, "updated_at": updated})
	}
	if err := rows.Err(); err != nil {
		failure(w, http.StatusInternalServerError, "The upload queue cannot be read")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]any{"uploads": list})
}

type sendRequest struct {
	Destination string `json:"destination"`
	Move        bool   `json:"move"`
	Password    string `json:"password"`
}

// queueCopyResponse answers a queueDestinationCopy result.
func queueCopyResponse(w http.ResponseWriter, tx *sql.Tx, id string, err error) {
	switch {
	case errors.Is(err, errDuplicateCopy):
		failure(w, http.StatusConflict, "This file is already copied there")
	case errors.Is(err, errCopyQueueFull):
		failure(w, http.StatusServiceUnavailable, "The upload queue is full")
	case err != nil:
		log.Printf("destination copy: %v", err)
		failure(w, http.StatusInternalServerError, "The copy cannot be saved")
	default:
		if err := tx.Commit(); err != nil {
			failure(w, http.StatusInternalServerError, "The copy cannot be saved")
			return
		}
		jsonResponse(w, http.StatusAccepted, map[string]string{"id": id, "status": "pending"})
	}
}

func (s *Server) sendExport(w http.ResponseWriter, r *http.Request, user User) {
	exportID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/exports/"), "/send")
	var request sendRequest
	if decodeJSON(w, r, &request) != nil || !safeJobID.MatchString(exportID) || !validDestinationName(request.Destination) {
		failure(w, http.StatusBadRequest, "Invalid copy request")
		return
	}
	if s.Destinations[request.Destination] == nil {
		failure(w, http.StatusServiceUnavailable, "The destination is not configured")
		return
	}
	if request.Move {
		if request.Password == "" {
			failure(w, http.StatusForbidden, "Enter your current password to delete the local clip")
			return
		}
		if err := s.confirmPassword(r.Context(), user, request.Password); err != nil {
			confirmFailure(w, err)
			return
		}
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The copy cannot be saved")
		return
	}
	defer tx.Rollback()
	var status, outputPath string
	var station int64
	err = tx.QueryRowContext(r.Context(), `SELECT status,COALESCE(output_path,''),COALESCE(station_id,0) FROM export_jobs WHERE id=?`, exportID).
		Scan(&status, &outputPath, &station)
	remote, remoteErr := s.exportNeedsRestore(r.Context(), tx, exportID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (status != "completed" || remote) {
		failure(w, http.StatusNotFound, "Completed clip not found or not stored here")
		return
	}
	if err != nil || remoteErr != nil {
		failure(w, http.StatusInternalServerError, "The export cannot be read")
		return
	}
	if !archiveAudioExtensions[exportExtension(outputPath)] {
		failure(w, http.StatusBadRequest, "The export format is not supported")
		return
	}
	key, err := exportRemoteKey(r.Context(), tx, exportID)
	if err != nil {
		failure(w, http.StatusBadRequest, "The clip cannot be named at the destination")
		return
	}
	id, err := queueDestinationCopy(r.Context(), tx, destinationCopy{Destination: request.Destination, SourceKind: "export",
		SourceID: exportID, Path: outputPath, RemoteKey: key, StationID: station, DeleteLocal: request.Move, RequestedBy: user.ID}, s.clock())
	queueCopyResponse(w, tx, id, err)
}

func (s *Server) sendSegment(w http.ResponseWriter, r *http.Request, user User) {
	raw := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/segments/"), "/send")
	segmentID, err := strconv.ParseInt(raw, 10, 64)
	var request sendRequest
	if err != nil || segmentID < 1 || strconv.FormatInt(segmentID, 10) != raw || decodeJSON(w, r, &request) != nil ||
		!validDestinationName(request.Destination) || request.Move {
		failure(w, http.StatusBadRequest, "Invalid copy request")
		return
	}
	if s.Destinations[request.Destination] == nil {
		failure(w, http.StatusServiceUnavailable, "The destination is not configured")
		return
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		failure(w, http.StatusInternalServerError, "The copy cannot be saved")
		return
	}
	defer tx.Rollback()
	var path, slug, start string
	var station int64
	err = tx.QueryRowContext(r.Context(), `SELECT g.filepath,g.station_id,s.slug,g.start_time FROM segments g
		JOIN go_finalized_segments f ON f.segment_id=g.id JOIN stations s ON s.id=g.station_id
		WHERE g.id=? AND g.status='completed'`, segmentID).Scan(&path, &station, &slug, &start)
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Verified segment not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The segment cannot be read")
		return
	}
	if !archiveAudioExtensions[strings.ToLower(filepath.Ext(path))] {
		failure(w, http.StatusBadRequest, "The segment format is not supported")
		return
	}
	at, ok := parseStoredTime(start)
	key := segmentRemoteKey(slug, at, path)
	if !ok || !destination.ValidKey(key) {
		failure(w, http.StatusBadRequest, "The segment cannot be named at the destination")
		return
	}
	id, err := queueDestinationCopy(r.Context(), tx, destinationCopy{Destination: request.Destination, SourceKind: "segment",
		SourceID: strconv.FormatInt(segmentID, 10), Path: path, RemoteKey: key, StationID: station, RequestedBy: user.ID}, s.clock())
	queueCopyResponse(w, tx, id, err)
}

type copyRow struct {
	id, dest, kind, sourceID, day, key, path, sha, md5, etag, multipart, grade, status, local string
	station, size                                                                             int64
	attempts                                                                                  int
	deleteLocal                                                                               bool
}

const copyColumns = `id,destination,source_kind,source_id,day,remote_key,path,sha256,md5,expected_etag,multipart_id,verify_grade,
	status,local_state,station_id,size_bytes,attempts,delete_local`

func scanCopy(row interface{ Scan(...any) error }) (copyRow, error) {
	var c copyRow
	err := row.Scan(&c.id, &c.dest, &c.kind, &c.sourceID, &c.day, &c.key, &c.path, &c.sha, &c.md5, &c.etag, &c.multipart, &c.grade,
		&c.status, &c.local, &c.station, &c.size, &c.attempts, &c.deleteLocal)
	return c, err
}

type localCopyEvidence struct {
	path string
	info os.FileInfo
	sha  string
	size int64
}

func (s *Server) localCopyPath(ctx context.Context, q rowQuerier, c copyRow) (string, error) {
	var root, query string
	switch c.kind {
	case "export":
		if c.local != "kept" {
			return "", nil
		}
		root, query = s.Exports, `SELECT COALESCE(output_path,'') FROM export_jobs WHERE id=? AND status='completed'`
	case "segment":
		root, query = s.Recordings, `SELECT filepath FROM segments WHERE id=? AND status='completed'`
	case "daily":
		root, query = filepath.Join(s.Exports, "daily"), `SELECT path FROM go_daily_archive_files WHERE id=? AND status!='removed'`
	default:
		return "", nil
	}
	var local string
	err := q.QueryRowContext(ctx, query, c.sourceID).Scan(&local)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	path, err := archive.SafePath(root, local)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return path, err
}

func (s *Server) fingerprintLocalCopy(ctx context.Context, c copyRow) (*localCopyEvidence, error) {
	path, err := s.localCopyPath(ctx, s.DB, c)
	if err != nil || path == "" {
		return nil, err
	}
	before, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, sha, size, err := fileDigests(ctx, path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	after, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return nil, nil
	}
	return &localCopyEvidence{path: path, info: after, sha: sha, size: size}, nil
}

// otherCopyRemains reports whether another copy matches c's fingerprint.
func (s *Server) otherCopyRemains(ctx context.Context, q rowQuerier, c copyRow, local *localCopyEvidence) (bool, error) {
	if len(c.sha) != 64 || c.size <= 0 {
		return false, nil
	}
	if _, err := hex.DecodeString(c.sha); err != nil {
		return false, nil
	}
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM go_destination_uploads WHERE source_kind=? AND source_id=?
		AND id!=? AND status='verified' AND verify_grade IN ('checksum','download')
		AND lower(sha256)=lower(?) AND size_bytes=?`, c.kind, c.sourceID, c.id, c.sha, c.size).Scan(&n); err != nil || n > 0 {
		return n > 0, err
	}
	validMD5 := len(c.md5) == 32
	if validMD5 {
		_, err := hex.DecodeString(c.md5)
		validMD5 = err == nil
	}
	switch c.kind {
	case "export":
		if validMD5 {
			if err := q.QueryRowContext(ctx, `SELECT count(*) FROM go_archive_jobs WHERE export_id=? AND status='verified'
				AND lower(md5)=lower(?) AND size_bytes=?`, c.sourceID, c.md5, c.size).Scan(&n); err != nil || n > 0 {
				return n > 0, err
			}
		}
	case "segment":
		if validMD5 {
			if err := q.QueryRowContext(ctx, `SELECT count(*) FROM go_archive_segment_jobs WHERE segment_id=? AND status='verified'
				AND lower(md5)=lower(?) AND size_bytes=?`, c.sourceID, c.md5, c.size).Scan(&n); err != nil || n > 0 {
				return n > 0, err
			}
		}
	case "daily":
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_files WHERE id=? AND item_id!=''
			AND status IN ('verified','removed') AND lower(sha256)=lower(?) AND size_bytes=?`,
			c.sourceID, c.sha, c.size).Scan(&n); err != nil || n > 0 {
			return n > 0, err
		}
	}
	if local == nil || !strings.EqualFold(local.sha, c.sha) || local.size != c.size {
		return false, nil
	}
	path, err := s.localCopyPath(ctx, q, c)
	if err != nil {
		return false, err
	}
	if path != local.path {
		return false, nil
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(local.info, info) && local.info.Size() == info.Size() && local.info.ModTime().Equal(info.ModTime()), nil
}

// requestRemoteCopyDeletion checks and changes copy state in one write
// transaction, so concurrent deletions cannot both count the other copy.
func (s *Server) requestRemoteCopyDeletion(ctx context.Context, id string, confirmed bool, stamp string) (sql.Result, bool, error) {
	var local *localCopyEvidence
	if !confirmed {
		c, err := scanCopy(s.DB.QueryRowContext(ctx, `SELECT `+copyColumns+` FROM go_destination_uploads WHERE id=?`, id))
		if err != nil {
			return nil, false, err
		}
		if c.status == "verified" && len(c.sha) == 64 && c.size > 0 {
			local, err = s.fingerprintLocalCopy(ctx, c)
			if err != nil {
				return nil, false, err
			}
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	c, err := scanCopy(tx.QueryRowContext(ctx, `SELECT `+copyColumns+` FROM go_destination_uploads WHERE id=?`, id))
	if err != nil {
		return nil, false, err
	}
	if !confirmed && (c.status == "failed" || c.status == "uncertain") {
		return nil, true, nil
	}
	if c.status == "verified" && !confirmed {
		remains, err := s.otherCopyRemains(ctx, tx, c, local)
		if err != nil {
			return nil, false, err
		}
		if !remains {
			return nil, true, nil
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE go_destination_uploads SET status='deleting',error='',next_attempt_at='',updated_at=?
		WHERE id=? AND status IN ('verified','failed','uncertain') AND local_state IN ('kept','removed')`, stamp, id)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return result, false, nil
}

func (s *Server) destinationUploadAction(w http.ResponseWriter, r *http.Request, user User) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/destination-uploads/"), "/")
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "du-") || !safeJobID.MatchString(parts[0]) {
		http.NotFound(w, r)
		return
	}
	var request struct {
		Password          string `json:"password"`
		LastCopyConfirmed bool   `json:"last_copy_confirmed"`
	}
	if err := decodeJSON(w, r, &request); err != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	ctx := r.Context()
	c, err := scanCopy(s.DB.QueryRowContext(ctx, `SELECT `+copyColumns+` FROM go_destination_uploads WHERE id=?`, parts[0]))
	if errors.Is(err, sql.ErrNoRows) {
		failure(w, http.StatusNotFound, "Copy not found")
		return
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The copy cannot be read")
		return
	}
	now := s.clock()
	stamp := now.Format(time.RFC3339Nano)
	changed := func(result sql.Result, err error, status string) {
		var sqliteErr sqlite3.Error
		if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
			failure(w, http.StatusConflict, "Another copy uses this name")
			return
		}
		if err != nil {
			failure(w, http.StatusInternalServerError, "The copy cannot be changed")
			return
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			failure(w, http.StatusConflict, "The copy cannot be changed in its current state")
			return
		}
		key := "status"
		if parts[1] == "restore" {
			key = "local_state"
		}
		jsonResponse(w, http.StatusAccepted, map[string]string{key: status})
	}
	switch parts[1] {
	case "retry":
		if c.kind == "daily" {
			var day string
			_ = s.DB.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_days WHERE station_id=? AND day=?`, c.station, c.day).Scan(&day)
			if day != "uploading" && day != "failed" {
				failure(w, http.StatusConflict, "Retry the day in the daily archive instead")
				return
			}
			tx, err := s.DB.BeginTx(ctx, nil)
			if err != nil {
				failure(w, http.StatusInternalServerError, "The copy cannot be changed")
				return
			}
			defer tx.Rollback()
			result, err := tx.ExecContext(ctx, `UPDATE go_destination_uploads SET status='pending',attempts=0,error='',next_attempt_at='',
				updated_at=? WHERE id=? AND status='failed'`, stamp, c.id)
			if err == nil {
				_, err = tx.ExecContext(ctx, `UPDATE go_daily_archive_days SET status='uploading',error='',updated_at=?
					WHERE station_id=? AND day=? AND status='failed'`, stamp, c.station, c.day)
			}
			if err == nil {
				if n, _ := result.RowsAffected(); n == 1 {
					err = tx.Commit()
				}
			}
			changed(result, err, "pending")
			return
		}
		result, err := s.DB.ExecContext(ctx, `UPDATE go_destination_uploads SET status='pending',attempts=0,error='',next_attempt_at='',
			updated_at=? WHERE id=? AND status='failed'`, stamp, c.id)
		changed(result, err, "pending")
	case "cancel":
		if c.status == "deleting" {
			status, set := givenUpDeletion(c)
			result, err := s.DB.ExecContext(ctx, `UPDATE go_destination_uploads SET `+set+`,error='Cancelled',updated_at=?
				WHERE id=? AND status='deleting'`, stamp, c.id)
			if err == nil {
				if n, _ := result.RowsAffected(); n == 1 {
					kind, actor := actorOf(user)
					if auditErr := writeAudit(ctx, s.DB, now, auditEntry{ActorKind: kind, Actor: actor, Action: "copy.delete_remote",
						ObjectKind: "copy", ObjectID: c.id, Outcome: "cancelled", Details: map[string]any{"destination": c.dest}}); auditErr != nil {
						log.Printf("audit log: %v", auditErr)
					}
				}
			}
			changed(result, err, status)
			return
		}
		result, err := s.DB.ExecContext(ctx, `UPDATE go_destination_uploads SET status='failed',error='Cancelled',updated_at=?
			WHERE id=? AND status IN ('pending','failed')`, stamp, c.id)
		changed(result, err, "failed")
	case "delete-remote":
		if c.status != "verified" && c.status != "failed" && c.status != "uncertain" || c.local == "removing" || c.local == "restoring" {
			failure(w, http.StatusConflict, "The copy cannot be changed in its current state")
			return
		}
		if request.Password == "" {
			failure(w, http.StatusForbidden, "Enter your current password to delete the remote copy")
			return
		}
		if err := s.confirmPassword(ctx, user, request.Password); err != nil {
			confirmFailure(w, err)
			return
		}
		result, lastCopy, err := s.requestRemoteCopyDeletion(ctx, c.id, request.LastCopyConfirmed, stamp)
		if lastCopy {
			jsonResponse(w, http.StatusConflict, map[string]any{"detail": lastCopyDetail, "last_copy": true})
			return
		}
		if err == nil {
			log.Printf("destination copy %s (%s): remote deletion requested by user %d", c.id, c.dest, user.ID)
			kind, actor := actorOf(user)
			if auditErr := writeAudit(ctx, s.DB, s.clock(), auditEntry{ActorKind: kind, Actor: actor, Action: "copy.delete_remote",
				ObjectKind: "copy", ObjectID: c.id, Outcome: "confirmed", Details: map[string]any{"destination": c.dest}}); auditErr != nil {
				log.Printf("audit log: %v", auditErr)
			}
		}
		changed(result, err, "deleting")
	case "restore":
		// A clip that was moved here, or whose local file was lost.
		lost, err := s.exportLost(ctx, s.DB, c.sourceID)
		if err != nil {
			failure(w, http.StatusInternalServerError, "The export cannot be read")
			return
		}
		result, err := s.DB.ExecContext(ctx, `UPDATE go_destination_uploads SET local_state='restoring',error='',next_attempt_at='',updated_at=?
			WHERE id=? AND source_kind='export' AND status='verified' AND (local_state='removed' OR local_state='kept' AND ?
				AND NOT EXISTS (SELECT 1 FROM go_destination_uploads o WHERE o.source_kind='export' AND o.source_id=go_destination_uploads.source_id
					AND o.local_state='restoring'))`, stamp, c.id, lost)
		changed(result, err, "restoring")
	default:
		http.NotFound(w, r)
	}
}

// RunDestinationUploads works the copy queue until ctx ends. Interrupted
// uploads become uncertain and are verified before anything is sent again.
func (s *Server) RunDestinationUploads(ctx context.Context) error {
	if s.Exports != "" {
		temps, _ := filepath.Glob(filepath.Join(s.Exports, ".restore-*"))
		for _, temp := range temps {
			_ = os.Remove(temp)
		}
	}
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.destinationPass(ctx); err != nil && ctx.Err() == nil {
			log.Printf("destination copies: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// configuredList is the SQL list of configured destination names.
func (s *Server) configuredList() []any {
	names := []any{"-", "-"}
	for i, name := range destinationNames {
		if s.Destinations[name] != nil {
			names[i] = name
		}
	}
	return names
}

// destinationPass does one step of each kind of queue work. A failed step
// does not keep the others from running.
func (s *Server) destinationPass(ctx context.Context) error {
	now := s.clock()
	// A pass waits for all its uploads, so a copy still 'uploading' here was
	// interrupted, or its last status write failed: it is verified first.
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_destination_uploads SET status='uncertain',
		error='The upload was interrupted; waiting for verification',next_attempt_at='',updated_at=? WHERE status='uploading'`,
		now.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	configured := s.configuredList()
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_destination_uploads SET error='The destination '||destination||' is not configured'
		WHERE status IN ('pending','uncertain','deleting') AND destination NOT IN (?,?)
		AND error!='The destination '||destination||' is not configured'`, configured...); err != nil {
		return err
	}
	pick := func(where string, args ...any) (copyRow, bool, error) {
		c, err := scanCopy(s.DB.QueryRowContext(ctx, `SELECT `+copyColumns+` FROM go_destination_uploads WHERE `+where+
			` AND destination IN (?,?) AND `+stationActive("go_destination_uploads.station_id")+` ORDER BY created_at,id LIMIT 1`, append(args, configured...)...))
		if errors.Is(err, sql.ErrNoRows) {
			return c, false, nil
		}
		return c, err == nil, err
	}
	due := copyStamp(now)
	steps := []struct {
		where string
		args  []any
		run   func(context.Context, copyRow) error
	}{
		{"status='deleting' AND next_attempt_at<=?", []any{due}, s.finishRemoteDelete},
		{"status='superseded' AND multipart_id!='' AND next_attempt_at<=?", []any{due}, s.abortSupersededCopy},
		{"status='uncertain' AND next_attempt_at<=?", []any{due}, s.verifyDestinationCopy},
		{"status='pending' AND next_attempt_at<=?", []any{due}, nil},
		{"status='verified' AND local_state='restoring' AND source_kind='export' AND next_attempt_at<=?", []any{due}, s.restoreLocalCopy},
	}
	var errs []error
	for _, step := range steps {
		if ctx.Err() != nil {
			return nil
		}
		if step.run == nil {
			errs = append(errs, s.uploadPendingCopies(ctx, step.where, append(step.args, configured...)))
			continue
		}
		c, ok, err := pick(step.where, step.args...)
		if ok {
			err = step.run(ctx, c)
		}
		errs = append(errs, err)
	}
	if ctx.Err() != nil {
		return nil
	}
	return errors.Join(append(errs, s.applyLocalMoves(ctx))...)
}

// uploadPendingCopies uploads the oldest pending copies, up to
// OASA_UPLOAD_PARALLEL at a time per destination: each upload holds a slot
// of its destination's upload pool, which the capacity panel shows. Without
// limits (tests) one copy is uploaded per pass, as before.
func (s *Server) uploadPendingCopies(ctx context.Context, where string, args []any) error {
	width := 0
	if s.Limits == nil {
		width = 1
	}
	for _, name := range destinationNames {
		if s.Destinations[name] != nil && s.Limits != nil {
			width += s.Limits.UploadPool(name).Workers()
		}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT `+copyColumns+` FROM go_destination_uploads WHERE `+where+
		` AND destination IN (?,?) AND `+stationActive("go_destination_uploads.station_id")+` ORDER BY created_at,id LIMIT ?`,
		append(args, max(width, 1))...)
	if err != nil {
		return err
	}
	var copies []copyRow
	for rows.Next() {
		c, err := scanCopy(rows)
		if err != nil {
			rows.Close()
			return err
		}
		copies = append(copies, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	errs := make([]error, len(copies))
	indexes := make([]int, len(copies))
	for i := range indexes {
		indexes[i] = i
	}
	parallelEach(len(copies), indexes, func(i int) {
		release, err := s.Limits.UploadPool(copies[i].dest).Acquire(ctx)
		if err != nil {
			return
		}
		defer release()
		errs[i] = s.uploadDestinationCopy(ctx, copies[i])
	})
	return errors.Join(errs...)
}

// setCopy changes a copy's status only if it still has the expected one.
func (s *Server) setCopy(ctx context.Context, id, from string, set string, args ...any) error {
	err := s.execFinal(ctx, `UPDATE go_destination_uploads SET `+set+`,updated_at=? WHERE id=? AND status=?`,
		append(args, s.clock().Format(time.RFC3339Nano), id, from)...)
	if err != nil {
		return fmt.Errorf("save copy %s status: %w", id, err)
	}
	return nil
}

// retryLater sends a copy back to pending with backoff, or fails it after
// maxCopyAttempts; its message then no longer promises another try. The multipart
// ID stays: a partial upload that could not be removed over a lost connection is
// aborted before the next try.
func (s *Server) retryLater(ctx context.Context, c copyRow, from string, cause error) error {
	attempts := c.attempts + 1
	message := destination.Message(cause)
	if attempts >= maxCopyAttempts {
		message = strings.TrimSuffix(strings.TrimSuffix(message, "; retrying"), "; it will be sent again")
		return s.setCopy(ctx, c.id, from, "status='failed',attempts=?,error=?", attempts, message)
	}
	wait := copyBackoff[min(attempts-1, len(copyBackoff)-1)]
	return s.setCopy(ctx, c.id, from, "status='pending',attempts=?,error=?,next_attempt_at=?",
		attempts, message, copyStamp(s.clock().Add(wait)))
}

func (c copyRow) fingerprint() destination.Fingerprint {
	return destination.Fingerprint{Size: c.size, MD5: c.md5, SHA256: c.sha}
}

func (s *Server) uploadDestinationCopy(ctx context.Context, c copyRow) error {
	d := s.Destinations[c.dest]
	if c.multipart != "" {
		if err := d.Abort(ctx, c.key, c.multipart); err != nil {
			log.Printf("destination copy %s (%s): aborting an earlier upload: %v", c.id, c.dest, err)
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case destination.CapReached(err):
				return s.holdCopy(ctx, c.id, "pending", c.dest)
			case !destination.Permanent(err):
				return s.retryLater(ctx, c, "pending", err)
			}
			// The destination refuses to remove it, now and later: go on
			// without.
		}
		if err := s.setCopy(ctx, c.id, "pending", "multipart_id=''"); err != nil {
			return err
		}
	}
	src, message, err := s.resolveUploadSource(ctx, c.kind, c.sourceID)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		// Only this copy waits; the pass goes on with its other steps.
		log.Printf("destination copy %s (%s): %v", c.id, c.dest, err)
		return s.retryLater(ctx, c, "pending", &destination.Error{Message: sourceUnavailableMessage, Err: err})
	}
	defer src.release()
	if c.kind == "export" && message == "" {
		if remote, err := exportStoredRemotely(ctx, s.DB, c.sourceID); err != nil {
			return err
		} else if remote {
			message = "The local audio is not available"
		}
	}
	if message != "" {
		return s.setCopy(ctx, c.id, "pending", "status='failed',error=?", message)
	}
	// usage-caps: the whole upload and its check must fit the caps;
	// otherwise it is held, never failed.
	release, held := s.Usage.PlanUpload(c.dest, src.Size)
	if held != "" {
		return s.holdCopy(ctx, c.id, "pending", c.dest)
	}
	uploaded := false
	defer func() { release(uploaded) }()
	if c.kind == "daily" && c.sha == "" {
		if done, err := s.keepUnknownCopy(ctx, d, &c, src); err != nil || done {
			return err
		}
	}
	// Reading the file takes time: the station's files may be on the move
	// since (a rename or a deletion).
	result, err := s.DB.ExecContext(ctx, `UPDATE go_destination_uploads SET status='uploading',md5=?,sha256=?,size_bytes=?,error='',
		updated_at=? WHERE id=? AND status='pending' AND `+stationActive("go_destination_uploads.station_id"), src.MD5, src.SHA256, src.Size,
		s.clock().Format(time.RFC3339Nano), c.id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return err
	}
	if !src.unchanged() {
		log.Printf("destination copy %s (%s): the file moved or changed while its upload was prepared; it is prepared again", c.id, c.dest)
		return s.setCopy(ctx, c.id, "uploading", "status='pending'")
	}
	c.md5, c.sha, c.size, c.status = src.MD5, src.SHA256, src.Size, "uploading"
	want := c.fingerprint()
	receipt, err := d.Put(ctx, c.key, src.Path, want, func(state destination.MultipartState) error {
		_, err := s.DB.ExecContext(ctx, `UPDATE go_destination_uploads SET multipart_id=?,updated_at=? WHERE id=? AND status='uploading'`,
			state.UploadID, s.clock().Format(time.RFC3339Nano), c.id)
		return err
	})
	if err != nil {
		log.Printf("destination copy %s (%s) upload: %v", c.id, c.dest, err)
		switch {
		case destination.CapReached(err):
			return s.holdCopy(ctx, c.id, "uploading", c.dest)
		case ctx.Err() != nil:
			return s.setCopy(ctx, c.id, "uploading", "status='uncertain',error=?,next_attempt_at=''",
				"The upload was interrupted; waiting for verification")
		case destination.Permanent(err):
			return s.setCopy(ctx, c.id, "uploading", "status='failed',error=?", destination.Message(err))
		}
		return s.retryLater(ctx, c, "uploading", err)
	}
	uploaded = true
	if err := s.setCopy(ctx, c.id, "uploading", "expected_etag=?,multipart_id=''", receipt.ExpectedETag); err != nil {
		return err
	}
	grade, ok, err := destination.Verify(ctx, d, c.key, want, receipt.ExpectedETag)
	if err != nil || !ok {
		if err != nil {
			log.Printf("destination copy %s (%s) verification: %v", c.id, c.dest, err)
		}
		return s.setCopy(ctx, c.id, "uploading", "status='uncertain',error=?,next_attempt_at=?",
			"The copy is not confirmed yet; waiting for verification", copyStamp(s.clock().Add(time.Minute)))
	}
	stamp := s.clock().Format(time.RFC3339Nano)
	return s.setCopy(ctx, c.id, "uploading", "status='verified',verify_grade=?,verified_at=?,error=''", grade, stamp)
}

// keepUnknownCopy looks at the name of a day file's copy before anything is
// sent there. A database restored from an older backup does not know the
// copies made after that backup, and they may be the better ones. The same
// content is adopted (done); next to different content the copy gets the next
// free .rN name, or takes over the verified copy with the same content that
// an earlier try stored there. Names this database sent something to are its
// own: an unfinished or failed copy there is replaced.
func (s *Server) keepUnknownCopy(ctx context.Context, d Destination, c *copyRow, src uploadSource) (bool, error) {
	want := destination.Fingerprint{Size: src.Size, MD5: src.MD5, SHA256: src.SHA256}
	key := c.key
	for n := 1; n < 100; n++ {
		var active, sent int
		if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(sum(status NOT IN ('failed','deleted','superseded')),0),
			COALESCE(sum(status!='deleted' AND sha256!=''),0) FROM go_destination_uploads WHERE destination=? AND remote_key=? AND id!=?`,
			c.dest, key, c.id).Scan(&active, &sent); err != nil {
			return true, err
		}
		if n == 1 && sent > 0 {
			return false, nil
		}
		if active == 0 {
			object, err := d.Stat(ctx, key)
			grade, same, found := "", false, err == nil
			if err == nil && object.Size == src.Size {
				grade, same, err = destination.Verify(ctx, d, key, want, "")
			}
			switch {
			case ctx.Err() != nil:
				return true, ctx.Err()
			case same:
				log.Printf("destination copy %s (%s): the same file is already stored; it is not sent again", c.id, c.dest)
				return true, s.setCopy(ctx, c.id, "pending", `remote_key=?,md5=?,sha256=?,size_bytes=?,status='verified',verify_grade=?,
					verified_at=?,error=''`, key, src.MD5, src.SHA256, src.Size, grade, s.clock().Format(time.RFC3339Nano))
			case errors.Is(err, destination.ErrNotFound):
				if key == c.key {
					return false, nil
				}
				log.Printf("destination copy %s (%s): another version of the file is already stored; it is kept", c.id, c.dest)
				c.key = key
				return false, s.setCopy(ctx, c.id, "pending", "remote_key=?", key)
			case destination.CapReached(err):
				return true, s.holdCopy(ctx, c.id, "pending", c.dest)
			case err != nil:
				log.Printf("destination copy %s (%s): looking for an earlier copy: %v", c.id, c.dest, err)
				if !destination.Permanent(err) {
					return true, s.retryLater(ctx, *c, "pending", err)
				}
				if n > 1 || found {
					return true, s.setCopy(ctx, c.id, "pending", "status='failed',error=?", destination.Message(err))
				}
				// S3 answers "forbidden" for a missing object without the
				// right to list; otherwise the upload tells what is wrong.
				return false, nil
			}
		} else if done, err := s.takeOverCopy(ctx, *c, key, src); err != nil || done {
			return true, err
		}
		key = laterRevisionKey(c.key, n)
	}
	return true, s.setCopy(ctx, c.id, "pending", "status='failed',error=?", "Another copy uses this name")
}

// takeOverCopy gives the verified copy named key to c's file when it has the
// same content, as insertDailyFile does, instead of storing the file again.
func (s *Server) takeOverCopy(ctx context.Context, c copyRow, key string, src uploadSource) (bool, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	stamp := s.clock().Format(time.RFC3339Nano)
	result, err := tx.ExecContext(ctx, `UPDATE go_destination_uploads SET (source_id,path,station_id,day)=(SELECT source_id,path,station_id,day
		FROM go_destination_uploads WHERE id=?1),updated_at=?2 WHERE destination=?3 AND remote_key=?4 AND source_kind='daily' AND status='verified'
		AND sha256=?5 AND size_bytes=?6 AND EXISTS (SELECT 1 FROM go_destination_uploads WHERE id=?1 AND status='pending')`,
		c.id, stamp, c.dest, key, src.SHA256, src.Size)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_destination_uploads SET status='superseded',error='',updated_at=? WHERE id=?`, stamp, c.id); err != nil {
		return false, err
	}
	log.Printf("destination copy %s (%s): the same file is already stored; it is not sent again", c.id, c.dest)
	return true, tx.Commit()
}

// verifyDestinationCopy checks an uncertain copy: verified copies are kept,
// missing or different ones are sent again later.
func (s *Server) verifyDestinationCopy(ctx context.Context, c copyRow) error {
	d := s.Destinations[c.dest]
	if c.multipart != "" {
		if err := d.Abort(ctx, c.key, c.multipart); err != nil {
			log.Printf("destination copy %s (%s): aborting an interrupted upload: %v", c.id, c.dest, err)
			return s.setCopy(ctx, c.id, "uncertain", "error=?,next_attempt_at=?", destination.Message(err),
				copyStamp(s.clock().Add(time.Minute)))
		}
		if err := s.setCopy(ctx, c.id, "uncertain", "multipart_id=''"); err != nil {
			return err
		}
	}
	if c.size <= 0 || c.sha == "" {
		return s.setCopy(ctx, c.id, "uncertain", "status='pending',error=''")
	}
	grade, ok, err := destination.Verify(ctx, d, c.key, c.fingerprint(), c.etag)
	if ctx.Err() != nil {
		// The worker is stopping; the check is repeated at the next start.
		return nil
	}
	if err != nil {
		log.Printf("destination copy %s (%s) verification: %v", c.id, c.dest, err)
		return s.setCopy(ctx, c.id, "uncertain", "error=?,next_attempt_at=?", destination.Message(err), copyStamp(s.clock().Add(time.Minute)))
	}
	if ok {
		return s.setCopy(ctx, c.id, "uncertain", "status='verified',verify_grade=?,verified_at=?,error=''", grade,
			s.clock().Format(time.RFC3339Nano))
	}
	return s.retryLater(ctx, c, "uncertain", &destination.Error{Message: "The copy is missing or differs; it will be sent again"})
}

// givenUpDeletion is the state of a copy whose remote deletion was cancelled
// or refused. Whether the object still exists is not known, so the copy is
// 'failed': nothing local is deleted because of it, and nothing is sent again
// by itself. When it is the only copy of a clip it is 'uncertain' instead: it
// is looked up again and, if it is still there, can be restored.
func givenUpDeletion(c copyRow) (status, set string) {
	if c.local == "removed" {
		return "uncertain", "status='uncertain',next_attempt_at=''"
	}
	return "failed", "status='failed'"
}

func (s *Server) finishRemoteDelete(ctx context.Context, c copyRow) error {
	d := s.Destinations[c.dest]
	err := d.Delete(ctx, c.key)
	if err == nil && c.multipart != "" {
		if err = d.Abort(ctx, c.key, c.multipart); destination.Permanent(err) {
			log.Printf("destination copy %s (%s): aborting an unfinished upload: %v", c.id, c.dest, err)
			err = nil
		}
	}
	if err != nil {
		log.Printf("destination copy %s (%s) deletion: %v", c.id, c.dest, err)
		if destination.Permanent(err) {
			// Trying again cannot help; an endless deletion would keep the
			// clip and the station from being deleted.
			_, set := givenUpDeletion(c)
			if err := s.setCopy(ctx, c.id, "deleting", set+",error=?", destination.Message(err)); err != nil {
				return err
			}
			return writeAudit(context.WithoutCancel(ctx), s.DB, s.clock(), auditEntry{ActorKind: "system", Actor: "worker",
				Action: "copy.delete_remote", ObjectKind: "copy", ObjectID: c.id, Outcome: "failed",
				Details: map[string]any{"destination": c.dest, "error": destination.Message(err)}})
		}
		return s.setCopy(ctx, c.id, "deleting", "error=?,next_attempt_at=?", destination.Message(err), copyStamp(s.clock().Add(time.Minute)))
	}
	stamp := s.clock().Format(time.RFC3339Nano)
	log.Printf("destination copy %s (%s): remote copy deleted", c.id, c.dest)
	return s.setCopy(ctx, c.id, "deleting", "status='deleted',deleted_at=?,error='',multipart_id=''", stamp)
}

// abortSupersededCopy removes the partial upload that a replaced copy left.
func (s *Server) abortSupersededCopy(ctx context.Context, c copyRow) error {
	if err := s.Destinations[c.dest].Abort(ctx, c.key, c.multipart); err != nil {
		log.Printf("destination copy %s (%s): aborting an unfinished upload: %v", c.id, c.dest, err)
		if ctx.Err() != nil || !destination.Permanent(err) {
			return s.setCopy(ctx, c.id, "superseded", "next_attempt_at=?", copyStamp(s.clock().Add(time.Hour)))
		}
	}
	return s.setCopy(ctx, c.id, "superseded", "multipart_id=''")
}

// applyLocalMoves removes the local clip of verified moves and finishes
// interrupted removals. Accepted uploads of the clip that still need the
// file finish first.
func (s *Server) applyLocalMoves(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE go_destination_uploads SET local_state='removing',updated_at=?
		WHERE status='verified' AND delete_local=1 AND local_state='kept' AND source_kind='export'
		AND verify_grade IN ('checksum','download')
		AND NOT EXISTS (SELECT 1 FROM go_archive_jobs j WHERE j.export_id=go_destination_uploads.source_id
			AND j.status IN ('pending','uploading','staged','uncertain'))
		AND NOT EXISTS (SELECT 1 FROM go_destination_uploads o WHERE o.source_kind='export' AND o.source_id=go_destination_uploads.source_id
			AND o.id!=go_destination_uploads.id AND o.status IN ('pending','uploading','uncertain'))`,
		s.clock().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	return s.finishLocalRemoval(ctx)
}

// finishLocalRemoval removes local clips whose state is 'removing', but
// only if the file still has the uploaded checksum.
func (s *Server) finishLocalRemoval(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT u.id,u.sha256,COALESCE(e.output_path,'') FROM go_destination_uploads u
		LEFT JOIN export_jobs e ON e.id=u.source_id WHERE u.local_state='removing' AND u.source_kind='export' LIMIT 10`)
	if err != nil {
		return err
	}
	type removal struct{ id, sha, path string }
	var list []removal
	for rows.Next() {
		var r removal
		if err := rows.Scan(&r.id, &r.sha, &r.path); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, r := range list {
		state, message := "removed", ""
		path, err := archive.SafePath(s.Exports, r.path)
		if err == nil {
			_, sum, _, fpErr := uploadFingerprint(ctx, path)
			switch {
			case ctx.Err() != nil:
				return nil
			case fpErr != nil:
				if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
					state, message = "kept", "The local clip cannot be read; it was kept"
				}
			case sum != r.sha:
				state, message = "kept", "The local clip changed after the copy; it was kept"
			default:
				if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE go_destination_uploads SET local_state=?,error=?,updated_at=?
			WHERE id=? AND local_state='removing'`, state, message, s.clock().Format(time.RFC3339Nano), r.id); err != nil {
			return err
		}
		if state == "removed" {
			log.Printf("destination copy %s: the local clip was removed after verification", r.id)
		}
	}
	return nil
}

// restoreLocalCopy downloads a moved or lost clip back to its original path.
func (s *Server) restoreLocalCopy(ctx context.Context, c copyRow) error {
	d := s.Destinations[c.dest]
	var outputPath string
	if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(output_path,'') FROM export_jobs WHERE id=?`, c.sourceID).Scan(&outputPath); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return s.setCopy(ctx, c.id, "verified", "local_state='removed',error=?", "The clip no longer exists")
		}
		return err
	}
	target, err := restoreTarget(s.Exports, outputPath)
	if err != nil {
		return s.setCopy(ctx, c.id, "verified", "local_state='removed',error=?", "The local audio is not available")
	}
	later := func(message string) error {
		return s.setCopy(ctx, c.id, "verified", "error=?,next_attempt_at=?", message, copyStamp(s.clock().Add(time.Minute)))
	}
	temp := filepath.Join(s.Exports, ".restore-"+c.id)
	file, err := os.OpenFile(temp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return later("The clip cannot be written here")
	}
	defer os.Remove(temp)
	digest := sha256.New()
	n, err := d.Get(ctx, c.key, io.MultiWriter(file, digest))
	syncErr := file.Sync()
	closeErr := file.Close()
	if err != nil {
		log.Printf("destination copy %s (%s) restore: %v", c.id, c.dest, err)
		if errors.Is(err, destination.ErrNotFound) {
			return s.setCopy(ctx, c.id, "verified", "local_state='removed',error=?", "The copy was not found")
		}
		return later(destination.Message(err))
	}
	if syncErr != nil || closeErr != nil {
		return later("The clip cannot be written here")
	}
	if n != c.size || hex.EncodeToString(digest.Sum(nil)) != c.sha {
		return s.setCopy(ctx, c.id, "verified", "local_state='removed',error=?", "The copy differs from the original; it was not restored")
	}
	if _, err := os.Stat(target); err == nil {
		// The clip itself may be back already, restored from another copy.
		if _, sum, _, err := uploadFingerprint(ctx, target); err != nil || sum != c.sha {
			return later("A file already exists at the clip's place")
		}
	} else if err := os.Rename(temp, target); err != nil {
		return later("The clip cannot be written here")
	}
	log.Printf("destination copy %s (%s): the clip was restored", c.id, c.dest)
	// The clip is here again for all of its copies, not only for this one.
	if _, err := s.DB.ExecContext(context.WithoutCancel(ctx), `UPDATE go_destination_uploads SET local_state='kept',delete_local=0,
		error=CASE WHEN local_state='restoring' THEN '' ELSE error END,updated_at=? WHERE source_kind='export' AND source_id=?
		AND local_state IN ('removed','restoring')`, s.clock().Format(time.RFC3339Nano), c.sourceID); err != nil {
		return fmt.Errorf("save the restored clip %s: %w", c.sourceID, err)
	}
	return nil
}

// dailyCopy is a destination copy of a daily file, as shown in the daily
// archive.
type dailyCopy struct {
	ID          string `json:"id"`
	Destination string `json:"destination"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	VerifyGrade string `json:"verify_grade,omitempty"`
}

// DestinationWorkPending reports whether any copy still needs the worker
// (for example after a destination was removed from the settings).
func DestinationWorkPending(ctx context.Context, db *sql.DB) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM go_destination_uploads WHERE status IN ('pending','uploading','uncertain','deleting')
		OR local_state IN ('removing','restoring')`).Scan(&n)
	return n > 0, err
}

// restoreTarget resolves where a removed clip goes back: its directory
// must exist inside root, and the file itself must not.
func restoreTarget(root, path string) (string, error) {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(resolvedRoot, path)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(resolvedRoot, dir)
	base := filepath.Base(path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) ||
		base == "." || base == ".." || base == string(filepath.Separator) {
		return "", errors.New("path is outside the exports directory")
	}
	return filepath.Join(dir, base), nil
}

// holdCopy puts a copy back to pending because a usage cap is reached. It
// keeps its attempts and an unfinished multipart upload (aborted before the
// next try) and is checked again in five minutes or at the reset.
func (s *Server) holdCopy(ctx context.Context, id, from, dest string) error {
	return s.setCopy(ctx, id, from, "status='pending',error=?,next_attempt_at=?", msgCapHeld, copyStamp(s.Usage.HoldUntil(dest)))
}
