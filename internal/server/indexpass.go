package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
)

// maybeRunIndexes rebuilds the archive indexes at most every 10 minutes
// and queues their daily uploads.
func (s *Server) maybeRunIndexes(ctx context.Context) error {
	if !s.ArchiveIndexes || s.Exports == "" {
		return nil
	}
	now := s.clock()
	s.indexMu.Lock()
	due := s.indexPassAt.IsZero() || now.Sub(s.indexPassAt) >= indexInterval || now.Before(s.indexPassAt)
	if due {
		s.indexPassAt = now
	}
	s.indexMu.Unlock()
	if !due {
		return nil
	}
	return s.runIndexes(ctx, now)
}

type indexState struct {
	sha, changed, written, uploadedDay, uploadedSHA string
}

func (s *Server) loadIndexState(ctx context.Context, station int64) (indexState, error) {
	var st indexState
	err := s.DB.QueryRowContext(ctx, `SELECT sha256,changed_at,written_at,uploaded_day,uploaded_sha256 FROM go_archive_indexes WHERE station_id=?`,
		station).Scan(&st.sha, &st.changed, &st.written, &st.uploadedDay, &st.uploadedSHA)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	return st, err
}

// noteIndex records the content hash of an index and returns the time its
// content last changed and whether the local files must be written.
func (s *Server) noteIndex(ctx context.Context, station int64, hash string, now time.Time) (indexState, bool, error) {
	st, err := s.loadIndexState(ctx, station)
	if err != nil {
		return st, false, err
	}
	stamp := now.UTC().Format(time.RFC3339)
	write := st.sha != hash || st.written == ""
	if st.sha != hash || st.changed == "" {
		st.sha, st.changed = hash, stamp
	}
	if write {
		st.written = stamp
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO go_archive_indexes(station_id,sha256,changed_at,written_at) VALUES(?,?,?,?)
		ON CONFLICT(station_id) DO UPDATE SET sha256=excluded.sha256,changed_at=excluded.changed_at,written_at=excluded.written_at`,
		station, st.sha, st.changed, st.written)
	return st, write, err
}

type globalStation struct {
	ID              int64   `json:"id"`
	Name            string  `json:"name"`
	Slug            string  `json:"slug"`
	Index           string  `json:"index"`
	Days            int     `json:"days"`
	TitleDays       int     `json:"title_days"`
	Clips           int     `json:"clips"`
	RecordedSeconds float64 `json:"recorded_seconds"`
	SizeBytes       int64   `json:"size_bytes"`
}

type globalIndex struct {
	GeneratedBy string          `json:"generated_by"`
	UpdatedAt   string          `json:"updated_at"`
	Stations    []globalStation `json:"stations"`
}

// runIndexes writes every station's index and the global index, and
// queues the uploads that are due.
func (s *Server) runIndexes(ctx context.Context, now time.Time) error {
	if err := s.fillDayMD5s(ctx); err != nil {
		log.Printf("archive index: %v", err)
	}
	rules, err := s.dailyRules(ctx, s.DB)
	if err != nil {
		return err
	}
	byStation := map[int64]dailyRule{}
	for _, rule := range rules {
		byStation[rule.StationID] = rule
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM stations ORDER BY id`)
	if err != nil {
		return err
	}
	var stations []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		stations = append(stations, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	global := globalIndex{GeneratedBy: "OASA", Stations: []globalStation{}}
	globalDestinations := map[string]bool{}
	for _, id := range stations {
		if ctx.Err() != nil {
			return nil
		}
		rule, hasRule := byStation[id]
		idx, err := s.buildIndexWithSummaries(ctx, id)
		if err != nil {
			return err
		}
		if len(idx.Entries) == 0 && !(hasRule && rule.Enabled) {
			continue
		}
		hash, err := idx.contentHash()
		if err != nil {
			return err
		}
		st, write, err := s.noteIndex(ctx, id, hash, now)
		if err != nil {
			return err
		}
		idx.UpdatedAt = st.changed
		bodies := map[string][]byte{}
		for _, format := range indexFormats {
			if bodies["index."+format], err = idx.render(format); err != nil {
				return err
			}
		}
		if write {
			for name, body := range bodies {
				if err := writeFileAtomic(filepath.Join(s.Exports, "index", idx.Slug, name), body); err != nil {
					return err
				}
			}
		}
		summary := globalStation{ID: id, Name: idx.Station, Slug: idx.Slug, Index: "index/" + idx.Slug + "/index.json"}
		for _, e := range idx.Entries {
			switch e.Type {
			case "day":
				summary.Days++
				summary.RecordedSeconds += e.DurationSeconds
			case "titles":
				summary.TitleDays++
			case "clip":
				summary.Clips++
			}
			summary.SizeBytes += e.SizeBytes
		}
		global.Stations = append(global.Stations, summary)
		if !hasRule || !rule.Enabled || !rule.UploadIndexes {
			continue
		}
		item := ""
		if rule.Upload && s.Archive != nil && rule.RightsConfirmedAt != "" && itemPrefix.MatchString(rule.ItemPrefix) {
			item = rule.ItemPrefix + "-index"
		}
		var destinations []string
		for _, name := range rule.Destinations {
			if s.Destinations[name] != nil {
				destinations = append(destinations, name)
				globalDestinations[name] = true
			}
		}
		if item == "" && len(destinations) == 0 {
			continue
		}
		title := idx.Station + " – archive index"
		description := fmt.Sprintf("<p>Index of the archive of <b>%s</b> made by OASA (online audio stream archiver): every archived day, "+
			"clip and title log with its status and locations, as JSON, CSV and HTML. It is updated at most once a day.</p>", html.EscapeString(idx.Station))
		if err := s.queueIndexUpload(ctx, indexUpload{station: id, dir: idx.Slug, keyPrefix: "index/" + idx.Slug + "/", item: item,
			destinations: destinations, bodies: bodies, hash: hash, title: title, description: description}, now); err != nil {
			return err
		}
	}
	hash, err := globalHash(global)
	if err != nil {
		return err
	}
	st, write, err := s.noteIndex(ctx, 0, hash, now)
	if err != nil {
		return err
	}
	global.UpdatedAt = st.changed
	body, err := indentedJSON(global)
	if err != nil {
		return err
	}
	if write {
		if err := writeFileAtomic(filepath.Join(s.Exports, "index", "index.json"), body); err != nil {
			return err
		}
	}
	var destinations []string
	for _, name := range destinationNames {
		if globalDestinations[name] {
			destinations = append(destinations, name)
		}
	}
	if len(destinations) == 0 {
		return nil
	}
	return s.queueIndexUpload(ctx, indexUpload{station: 0, dir: "_all", keyPrefix: "index/", destinations: destinations,
		bodies: map[string][]byte{"index.json": body}, hash: hash}, now)
}

func globalHash(g globalIndex) (string, error) {
	g.UpdatedAt = ""
	data, err := indentedJSON(g)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// indexUpload is one index upload: its files go into the Archive.org item
// (when set) and to each destination under keyPrefix.
type indexUpload struct {
	station            int64
	dir, keyPrefix     string
	item               string
	destinations       []string
	bodies             map[string][]byte
	hash               string
	title, description string
}

// queueIndexUpload queues a new revision of an index at most once per UTC
// day and only when its content changed since the last upload. It waits
// while an earlier revision is still being uploaded or verified.
func (s *Server) queueIndexUpload(ctx context.Context, u indexUpload, now time.Time) error {
	st, err := s.loadIndexState(ctx, u.station)
	if err != nil {
		return err
	}
	today := now.UTC().Format(dayLayout)
	if st.uploadedDay == today || st.uploadedSHA == u.hash {
		return nil
	}
	var busy int
	if err := s.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM go_archive_index_files WHERE station_id=? AND status IN ('uploading','staged','uncertain'))
		+ (SELECT count(*) FROM go_destination_uploads WHERE source_kind='index' AND station_id=? AND status IN ('uploading','uncertain','deleting'))`,
		u.station, u.station).Scan(&busy); err != nil {
		return err
	}
	if busy > 0 {
		return nil
	}
	var latest int
	if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(max(revision),0) FROM go_archive_index_files WHERE station_id=?`, u.station).Scan(&latest); err != nil {
		return err
	}
	revision := latest + 1
	dir := filepath.Join(s.Exports, "index", u.dir, "published", "r"+strconv.Itoa(revision))
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	// The files are written and synced before the transaction, so the write
	// lock is not held for as long as a slow disk needs.
	type indexFile struct {
		name, path, sum string
		size            int64
	}
	var files []indexFile
	for _, name := range sortedKeys(u.bodies) {
		path := filepath.Join(dir, name)
		if err := writeSynced(path, u.bodies[name]); err != nil {
			return err
		}
		sum, size, err := fileDigest(path)
		if err != nil {
			return err
		}
		files = append(files, indexFile{name, path, sum, size})
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Earlier revisions that were not uploaded yet are replaced; the newest
	// content overwrites the remote copies of the index.
	if _, err := tx.ExecContext(ctx, `UPDATE go_archive_index_files SET status='superseded',updated_at=? WHERE station_id=?
		AND status IN ('pending','failed','conflict')`, stamp, u.station); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_destination_uploads SET status='superseded',updated_at=? WHERE source_kind='index' AND station_id=?
		AND status IN ('pending','failed','verified')`, stamp, u.station); err != nil {
		return err
	}
	status := "local"
	if u.item != "" {
		status = "pending"
	}
	for _, file := range files {
		random, err := randomID(18)
		if err != nil {
			return err
		}
		id := "idx-" + random
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_archive_index_files(id,station_id,item_id,filename,path,sha256,size_bytes,title,description,
			status,revision,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, u.station, u.item, file.name, file.path, file.sum, file.size,
			u.title, u.description, status, revision, stamp, stamp); err != nil {
			return err
		}
		for _, dest := range u.destinations {
			if _, err := queueDestinationCopy(ctx, tx, destinationCopy{Destination: dest, SourceKind: "index", SourceID: id, Path: file.path,
				RemoteKey: u.keyPrefix + file.name, StationID: u.station}, now); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_archive_indexes SET uploaded_day=?,uploaded_sha256=? WHERE station_id=?`, today, u.hash, u.station); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.pruneIndexRevisions(ctx, u.station, revision)
	return nil
}

func sortedKeys(m map[string][]byte) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// pruneIndexRevisions removes the local files of index revisions older
// than the previous one that nothing uploads any more.
func (s *Server) pruneIndexRevisions(ctx context.Context, station int64, revision int) {
	rows, err := s.DB.QueryContext(ctx, `SELECT f.id,f.path FROM go_archive_index_files f WHERE f.station_id=? AND f.revision<?
		AND f.status NOT IN ('pending','uploading','staged','uncertain','removed') AND NOT EXISTS (SELECT 1 FROM go_destination_uploads u
		WHERE u.source_kind='index' AND u.source_id=f.id AND u.status IN ('pending','uploading','uncertain','deleting'))`, station, revision-1)
	if err != nil {
		log.Printf("archive index: %v", err)
		return
	}
	type file struct{ id, path string }
	var files []file
	for rows.Next() {
		var f file
		if rows.Scan(&f.id, &f.path) == nil {
			files = append(files, f)
		}
	}
	rows.Close()
	root := filepath.Join(s.Exports, "index")
	for _, f := range files {
		if path, err := archive.SafePath(root, f.path); err == nil {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				continue
			}
			_ = os.Remove(filepath.Dir(path))
		}
		_, _ = s.DB.ExecContext(ctx, `UPDATE go_archive_index_files SET status=CASE WHEN status='verified' THEN 'removed' ELSE status END,
			updated_at=? WHERE id=?`, s.clock().Format(time.RFC3339Nano), f.id)
	}
}

// fillDayMD5s stores the MD5 of a few day files that were never uploaded
// to Archive.org, so the index can list it. The SHA-256 must match the
// stored one.
func (s *Server) fillDayMD5s(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,path,sha256 FROM go_daily_archive_files WHERE md5='' AND kind IN ('audio','notes')
		AND status NOT IN ('removed','superseded','uploading') ORDER BY random() LIMIT ?`, indexMD5PerPass)
	if err != nil {
		return err
	}
	type file struct{ id, path, sha string }
	var files []file
	for rows.Next() {
		var f file
		if err := rows.Scan(&f.id, &f.path, &f.sha); err != nil {
			rows.Close()
			return err
		}
		files = append(files, f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	root := filepath.Join(s.Exports, "daily")
	for _, f := range files {
		path, err := archive.SafePath(root, f.path)
		if err != nil {
			continue
		}
		md5sum, strong, _, err := uploadFingerprint(ctx, path)
		if err != nil || strong != f.sha {
			continue
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE go_daily_archive_files SET md5=? WHERE id=? AND md5=''`, md5sum, f.id); err != nil {
			return err
		}
	}
	return nil
}
