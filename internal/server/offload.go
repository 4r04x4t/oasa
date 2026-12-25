package server

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/backup"
	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/usage"
)

// OffloadConfig copies every finalized or salvaged segment to a private
// destination right after indexing and, optionally, removes the local copy
// later. Remote-only segments stay indexed and are downloaded again on
// demand (materialize).
type OffloadConfig struct {
	Store       destination.Store
	Destination string
	// DeleteLocal removes verified local copies LocalKeep after the end of
	// the segment, unless something still needs them.
	DeleteLocal bool
	LocalKeep   time.Duration
	// CacheBytes bounds the downloaded (hydrated) copies.
	CacheBytes int64
	// DeleteRemote deletes the remote copy when retention or the daily
	// archive deletes the recording.
	DeleteRemote bool
	// Backfill also offloads segments indexed before offload was enabled.
	Backfill bool
	// Err is a configuration or resolve error shown in the status.
	Err error
}

// offloadStamp is a fixed-width UTC time, so stored times sort as text.
const offloadStamp = "2006-01-02T15:04:05.000000000Z"

func stamp(t time.Time) string { return t.UTC().Format(offloadStamp) }

func parseStamp(value string) (time.Time, bool) {
	t, err := time.Parse(offloadStamp, value)
	if err != nil {
		return parseStoredTime(value)
	}
	return t, true
}

// offloadMemory is the in-process state of offload: pins of segments in use,
// downloads in progress and the wake-up channel.
type offloadMemory struct {
	once sync.Once
	// mu guards pins and makes the pin check and the switch to 'removing'
	// atomic.
	mu   sync.Mutex
	pins map[int64]int
	// removing is a lock (one token) held from the switch to 'removing'
	// until 'removed'; waiters give up when their context ends.
	removing  chan struct{}
	hydrateMu sync.Mutex
	hydrating map[int64]chan struct{}
	slots     chan struct{}
	wake      chan struct{}
	state     struct {
		sync.Mutex
		view     offloadStatusView
		alerted  bool
		lastFail string
	}
	skip map[int64]bool
	// lastRemoval is the last segment removeLocalCopies tried when it reached
	// its limit.
	lastRemoval int64
	// lastReclaim is when reclaimLocalCopies last looked at every segment.
	lastReclaim time.Time
}

func (s *Server) offloadMem() *offloadMemory {
	m := &s.offload
	m.once.Do(func() {
		m.pins = map[int64]int{}
		m.hydrating = map[int64]chan struct{}{}
		m.slots = make(chan struct{}, 2)
		m.removing = make(chan struct{}, 1)
		m.wake = make(chan struct{}, 1)
		m.skip = map[int64]bool{}
	})
	return m
}

// lockRemoving takes the removal lock, or returns the context's error
// when it ends first.
func (m *offloadMemory) lockRemoving(ctx context.Context) error {
	select {
	case m.removing <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *offloadMemory) unlockRemoving() { <-m.removing }

// WakeOffload asks the offload worker to look for new segments now.
func (s *Server) WakeOffload() {
	select {
	case s.offloadMem().wake <- struct{}{}:
	default:
	}
}

// pinned reports whether a segment is in use and must keep its local copy.
func (s *Server) pinned(id int64) bool {
	m := s.offloadMem()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pins[id] > 0
}

func (s *Server) pin(ids []int64) func() {
	m := s.offloadMem()
	m.mu.Lock()
	for _, id := range ids {
		m.pins[id]++
	}
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			for _, id := range ids {
				if m.pins[id]--; m.pins[id] <= 0 {
					delete(m.pins, id)
				}
			}
			m.mu.Unlock()
		})
	}
}

// offloadStore returns the store a row was uploaded to.
func (s *Server) offloadStore(name string) destination.Store {
	if s.Offload != nil && s.Offload.Store != nil && s.Offload.Destination == name {
		return s.Offload.Store
	}
	if s.Destinations != nil {
		return s.Destinations[name]
	}
	return nil
}

// offloadNames is the SQL list of destinations that have an offload store.
func (s *Server) offloadNames() []any {
	names := []any{"-", "-"}
	for i, name := range destinationNames {
		if s.offloadStore(name) != nil {
			names[i] = name
		}
	}
	return names
}

// offloadKey is the object name of an offloaded segment. It carries what a
// re-index needs to rebuild the segment row: station, UTC start, duration,
// kind (f finalized, s salvaged) and the SHA-256.
func offloadKey(slug string, start time.Time, duration time.Duration, salvaged bool, sha, ext string) string {
	start = start.UTC()
	kind := "f"
	if salvaged {
		kind = "s"
	}
	return fmt.Sprintf("segments/%s/%s/%s_%d_%s_%s%s", slug, start.Format("2006/01/02"),
		start.Format("20060102T150405.000000000Z"), duration.Milliseconds(), kind, sha, strings.ToLower(ext))
}

var offloadKeyPattern = regexp.MustCompile(`^segments/([A-Za-z0-9_-]{1,101})/([0-9]{4})/([0-9]{2})/([0-9]{2})/` +
	`([0-9]{8}T[0-9]{6}\.[0-9]{9}Z)_([0-9]{1,9})_([fs])_([0-9a-f]{64})(\.[a-z0-9]{1,5})$`)

type offloadKeyInfo struct {
	Slug     string
	Start    time.Time
	Duration time.Duration
	Salvaged bool
	SHA256   string
	Ext      string
}

func parseOffloadKey(key string) (offloadKeyInfo, bool) {
	m := offloadKeyPattern.FindStringSubmatch(key)
	if m == nil {
		return offloadKeyInfo{}, false
	}
	start, err := time.Parse("20060102T150405.000000000Z", m[5])
	if err != nil || start.Format("2006/01/02") != m[2]+"/"+m[3]+"/"+m[4] {
		return offloadKeyInfo{}, false
	}
	ms, err := strconv.ParseInt(m[6], 10, 64)
	if err != nil || ms <= 0 || ms > 24*3600*1000 {
		return offloadKeyInfo{}, false
	}
	return offloadKeyInfo{Slug: m[1], Start: start, Duration: time.Duration(ms) * time.Millisecond, Salvaged: m[7] == "s",
		SHA256: m[8], Ext: m[9]}, true
}

func getMeta(ctx context.Context, q rowQuerier, key string) (string, error) {
	var value string
	err := q.QueryRowContext(ctx, `SELECT value FROM go_offload_meta WHERE key=?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return value, err
}

func setMeta(ctx context.Context, exec sqlExecer, key, value string, now time.Time) error {
	_, err := exec.ExecContext(ctx, `INSERT INTO go_offload_meta(key,value,updated_at) VALUES(?,?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, key, value, stamp(now))
	return err
}

// fileDigests returns the MD5, SHA-256 and size of a file.
func fileDigests(ctx context.Context, path string) (string, string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", "", 0, err
	}
	defer file.Close()
	m, h := md5.New(), sha256.New()
	n, err := io.Copy(io.MultiWriter(m, h), contextReader{ctx: ctx, r: file})
	if err != nil {
		return "", "", 0, err
	}
	return hex.EncodeToString(m.Sum(nil)), hex.EncodeToString(h.Sum(nil)), n, nil
}

func noParts(destination.MultipartState) error { return nil }

// verifyObject checks a stored copy. A size-only check (FTP) is completed by
// reading the copy back and comparing its SHA-256.
func verifyObject(ctx context.Context, store destination.Store, key string, want destination.Fingerprint, etag string) (string, error) {
	grade, ok, err := destination.Verify(ctx, store, key, want, etag)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("the stored copy could not be verified")
	}
	if grade == destination.GradeSize {
		digest := sha256.New()
		n, err := store.Get(ctx, key, digest)
		if err != nil {
			return "", err
		}
		if n != want.Size || hex.EncodeToString(digest.Sum(nil)) != want.SHA256 {
			return "", errors.New("the stored copy differs from the local file")
		}
		grade = destination.GradeDownload
	}
	return grade, nil
}

const msgLocalChanged = "The local audio changed or is missing"

// RunOffload copies new segments to the offload destination, verifies them,
// removes local copies when allowed, deletes tombstoned remote copies and
// re-indexes after a restore. A failing destination never affects
// recording.
func (s *Server) RunOffload(ctx context.Context, notifier LivenessNotifier) error {
	m := s.offloadMem()
	if err := s.finishOffloadRemovals(ctx); err != nil && ctx.Err() == nil {
		log.Printf("offload: unfinished removals: %v", err)
	}
	poll := s.offloadPoll
	if poll <= 0 {
		poll = 30 * time.Second
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-m.wake:
		case <-timer.C:
		}
		if err := s.OffloadPass(ctx); err != nil && ctx.Err() == nil {
			log.Printf("offload: %v", err)
		}
		s.notifyOffload(ctx, notifier)
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(poll)
	}
}

// OffloadPass runs one round of the offload worker.
func (s *Server) OffloadPass(ctx context.Context) error {
	var failures []error
	if c := s.Offload; c != nil && c.Err == nil && c.Store != nil {
		if err := s.enqueueOffloads(ctx, 200); err != nil {
			failures = append(failures, fmt.Errorf("queue: %w", err))
		}
		if err := s.uploadPending(ctx, 20); err != nil {
			failures = append(failures, fmt.Errorf("upload: %w", err))
		}
		if c.DeleteLocal {
			if err := s.removeLocalCopies(ctx, 1000); err != nil {
				failures = append(failures, fmt.Errorf("local removal: %w", err))
			}
		}
		if c.DeleteRemote {
			if err := s.deleteRemoteTombstones(ctx); err != nil {
				failures = append(failures, fmt.Errorf("remote deletion: %w", err))
			}
		}
		if pending, err := getMeta(ctx, s.DB, "reindex_pending"); err != nil {
			failures = append(failures, err)
		} else if pending == "1" {
			// A recorder that is still looking for recordings on the disk may
			// find the same ones; the next pass then knows them.
			if recovering, err := s.recoveringStations(ctx); err != nil {
				failures = append(failures, err)
			} else if len(recovering) == 0 {
				if err := s.runReindex(ctx); err != nil {
					failures = append(failures, fmt.Errorf("re-index: %w", err))
				}
			}
		}
	}
	if err := s.reclaimLocalCopies(ctx, 1000); err != nil {
		failures = append(failures, fmt.Errorf("returned copies: %w", err))
	}
	if err := s.evictHydrated(ctx); err != nil {
		failures = append(failures, fmt.Errorf("cache: %w", err))
	}
	if err := s.refreshOffloadStatus(ctx); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// enqueueOffloads records new segments to upload, with their SHA-256 and
// object name.
func (s *Server) enqueueOffloads(ctx context.Context, limit int) error {
	c := s.Offload
	now := s.clock()
	boundKey := "first_segment_id:" + c.Destination
	bound, err := getMeta(ctx, s.DB, boundKey)
	if err != nil {
		return err
	}
	if bound == "" {
		var maxID int64
		if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM segments`).Scan(&maxID); err != nil {
			return err
		}
		bound = strconv.FormatInt(maxID, 10)
		if err := setMeta(ctx, s.DB, boundKey, bound, now); err != nil {
			return err
		}
	}
	lower, _ := strconv.ParseInt(bound, 10, 64)
	if c.Backfill {
		lower = 0
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT g.id,g.filepath,g.start_time,COALESCE(g.end_time,''),COALESCE(g.size_bytes,0),st.slug,
		COALESCE(f.size_bytes,-1),COALESCE(f.mtime_ns,0),v.segment_id IS NOT NULL
		FROM segments g JOIN stations st ON st.id=g.station_id
		LEFT JOIN go_finalized_segments f ON f.segment_id=g.id LEFT JOIN go_salvaged_segments v ON v.segment_id=g.id
		LEFT JOIN go_segment_offloads o ON o.segment_id=g.id
		WHERE g.status='completed' AND o.segment_id IS NULL AND (f.segment_id IS NOT NULL OR v.segment_id IS NOT NULL) AND g.id>?
		AND `+stationActive("g.station_id")+`
		ORDER BY g.id LIMIT ?`, lower, limit+len(s.offloadMem().skip))
	if err != nil {
		return err
	}
	type candidate struct {
		id                     int64
		stored, slug           string
		start, end             time.Time
		size, fSize, fMtime    int64
		salvaged, okStart, okE bool
	}
	var list []candidate
	for rows.Next() {
		var c candidate
		var startText, endText string
		if err := rows.Scan(&c.id, &c.stored, &startText, &endText, &c.size, &c.slug, &c.fSize, &c.fMtime, &c.salvaged); err != nil {
			rows.Close()
			return err
		}
		c.start, c.okStart = parseStoredTime(startText)
		c.end, c.okE = parseStoredTime(endText)
		list = append(list, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	m := s.offloadMem()
	queued := 0
	for _, cand := range list {
		if queued >= limit || ctx.Err() != nil {
			break
		}
		if m.skip[cand.id] || !cand.okStart || !cand.okE || !cand.end.After(cand.start) {
			continue
		}
		// A segment that was moved or deleted, or whose station is being
		// changed, since the list was read is looked at again in a later pass.
		fail := func() error {
			_, err := s.DB.ExecContext(ctx, `INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,sha256,status,error,created_at)
				SELECT g.id,?,?,0,'','failed',?,? FROM segments g WHERE g.id=? AND g.filepath=? AND `+stationActive("g.station_id")+`
				ON CONFLICT DO NOTHING`, c.Destination, fmt.Sprintf("failed/%d", cand.id), msgLocalChanged, stamp(now), cand.id, cand.stored)
			return err
		}
		path, err := archive.SafePath(s.Recordings, cand.stored)
		if err != nil {
			if err := fail(); err != nil {
				return err
			}
			continue
		}
		info, err := os.Stat(path)
		if err != nil || (!cand.salvaged && (info.Size() != cand.fSize || info.ModTime().UnixNano() != cand.fMtime)) ||
			(cand.salvaged && cand.size > 0 && info.Size() != cand.size) {
			if err := fail(); err != nil {
				return err
			}
			continue
		}
		_, sha, size, err := fileDigests(ctx, path)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := fail(); err != nil {
				return err
			}
			continue
		}
		key := offloadKey(cand.slug, cand.start, cand.end.Sub(cand.start), cand.salvaged, sha, filepath.Ext(path))
		if !destination.ValidKey(key) {
			m.skip[cand.id] = true
			continue
		}
		result, err := s.DB.ExecContext(ctx, `INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,sha256,status,error,created_at)
			VALUES(?,?,?,?,?,'pending','',?) ON CONFLICT DO NOTHING`, cand.id, c.Destination, key, size, sha, stamp(now))
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			// Another segment has the same object name; keep it local.
			m.skip[cand.id] = true
			log.Printf("offload: segment %d has the same object name as another segment; it stays local", cand.id)
		}
		queued++
	}
	return nil
}

type offloadRow struct {
	id             int64
	dest, key, sha string
	size           int64
	attempts       int
	stored         string
	fSize, fMtime  int64
	salvaged       bool
}

func backoff(attempts int) time.Duration {
	d := time.Minute
	for i := 0; i < attempts && d < time.Hour; i++ {
		d *= 2
	}
	return min(d, time.Hour)
}

// uploadPending uploads and verifies due rows; network errors retry with
// back-off forever, local changes fail the row. Rows of a destination that
// is not configured keep waiting for it and say so.
func (s *Server) uploadPending(ctx context.Context, batch int) error {
	configured := s.offloadNames()
	if _, err := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET error='The destination '||destination||' is not configured'
		WHERE status='pending' AND destination NOT IN (?,?)
		AND error!='The destination '||destination||' is not configured'`, configured...); err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT o.segment_id,o.destination,o.object_key,o.sha256,o.size_bytes,o.attempts,g.filepath,
		COALESCE(f.size_bytes,-1),COALESCE(f.mtime_ns,0),v.segment_id IS NOT NULL
		FROM go_segment_offloads o JOIN segments g ON g.id=o.segment_id
		LEFT JOIN go_finalized_segments f ON f.segment_id=g.id LEFT JOIN go_salvaged_segments v ON v.segment_id=g.id
		WHERE o.status='pending' AND o.destination IN (?,?) AND (o.next_attempt_at='' OR o.next_attempt_at<=?) AND `+stationActive("g.station_id")+`
		ORDER BY o.next_attempt_at,o.segment_id LIMIT ?`, append(configured, stamp(s.clock()), batch)...)
	if err != nil {
		return err
	}
	var list []offloadRow
	for rows.Next() {
		var r offloadRow
		if err := rows.Scan(&r.id, &r.dest, &r.key, &r.sha, &r.size, &r.attempts, &r.stored, &r.fSize, &r.fMtime, &r.salvaged); err != nil {
			rows.Close()
			return err
		}
		list = append(list, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var failures []error
	for _, r := range list {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.uploadOne(ctx, r); err != nil {
			failures = append(failures, fmt.Errorf("segment %d: %w", r.id, err))
		}
	}
	return errors.Join(failures...)
}

func (s *Server) uploadOne(ctx context.Context, r offloadRow) error {
	store := s.offloadStore(r.dest)
	if store == nil {
		return nil
	}
	// A segment that was moved or deleted, or whose station is being changed,
	// since the row was read stays pending for a later pass.
	fail := func(message string) error {
		_, err := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET status='failed',error=? WHERE segment_id=? AND status='pending'
			AND EXISTS (SELECT 1 FROM segments g WHERE g.id=segment_id AND g.filepath=? AND `+stationActive("g.station_id")+`)`,
			message, r.id, r.stored)
		return err
	}
	path, err := archive.SafePath(s.Recordings, r.stored)
	if err != nil {
		return fail(msgLocalChanged)
	}
	info, err := os.Stat(path)
	if err != nil || (!r.salvaged && (info.Size() != r.fSize || info.ModTime().UnixNano() != r.fMtime)) {
		return fail(msgLocalChanged)
	}
	md5Hex, sha, size, err := fileDigests(ctx, path)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fail(msgLocalChanged)
	}
	if sha != r.sha || size != r.size {
		return fail(msgLocalChanged)
	}
	want := destination.Fingerprint{Size: size, MD5: md5Hex, SHA256: sha}
	// usage-caps: a held upload waits without counting an attempt.
	release, held := s.Usage.PlanUpload(r.dest, size)
	if held != "" {
		return s.holdOffload(ctx, r)
	}
	uploaded := false
	defer func() { release(uploaded) }()
	receipt, err := store.Put(ctx, r.key, path, want, noParts)
	grade := ""
	if err == nil {
		grade, err = verifyObject(ctx, store, r.key, want, receipt.ExpectedETag)
	}
	now := s.clock()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if destination.CapReached(err) {
			return s.holdOffload(ctx, r)
		}
		var de *destination.Error
		if errors.As(err, &de) && de.Permanent && strings.Contains(de.Message, "local file") {
			return fail(msgLocalChanged)
		}
		message := destination.Message(err)
		if !errors.As(err, &de) && !errors.Is(err, destination.ErrNotFound) {
			message = "The copy could not be verified"
		}
		_, dbErr := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET attempts=attempts+1,next_attempt_at=?,error=? WHERE segment_id=?`,
			stamp(now.Add(backoff(r.attempts+1))), message, r.id)
		s.offloadMem().state.Lock()
		s.offloadMem().state.lastFail = message
		s.offloadMem().state.Unlock()
		return errors.Join(err, dbErr)
	}
	uploaded = true
	_, err = s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET status='verified',verify_grade=?,uploaded_at=?,error='',next_attempt_at=''
		WHERE segment_id=?`, grade, stamp(now), r.id)
	return err
}

// removeLocalCopies removes verified local copies older than LocalKeep that
// nothing protects and nobody uses. One pass tries at most limit removals,
// because each reads the remote copy back; the next pass goes on after the
// last one tried.
func (s *Server) removeLocalCopies(ctx context.Context, limit int) error {
	c := s.Offload
	now := s.clock()
	m := s.offloadMem()
	rows, err := s.DB.QueryContext(ctx, `SELECT o.segment_id,g.station_id,g.start_time,COALESCE(g.end_time,'')
		FROM go_segment_offloads o JOIN segments g ON g.id=o.segment_id
		WHERE o.status='verified' AND o.local_state='present' AND o.verify_grade IN ('checksum','download')
		AND o.destination IN (?,?)
		ORDER BY o.segment_id<=?,o.segment_id`, append(s.offloadNames(), m.lastRemoval)...)
	if err != nil {
		return err
	}
	m.lastRemoval = 0
	type localCopy struct {
		station int64
		cand    retentionCandidate
	}
	var list []localCopy
	for rows.Next() {
		var item localCopy
		var startText, endText string
		if err := rows.Scan(&item.cand.id, &item.station, &startText, &endText); err != nil {
			rows.Close()
			return err
		}
		var okS, okE bool
		item.cand.start, okS = parseStoredTime(startText)
		item.cand.end, okE = parseStoredTime(endText)
		if !okS || !okE || !item.cand.end.Before(now.Add(-c.LocalKeep)) {
			continue
		}
		list = append(list, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var failures []error
	stations := map[int64]*retentionProtections{} // nil: unknown, everything is kept
	tried := 0
	for _, item := range list {
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		protections, ok := stations[item.station]
		if !ok {
			if p, err := loadProtections(ctx, s.DB, item.station, now); err != nil {
				failures = append(failures, err)
			} else {
				protections = &p
			}
			stations[item.station] = protections
		}
		if protections == nil || protections.protects(item.cand) {
			continue
		}
		if err := s.removeLocal(ctx, item.cand.id); err != nil {
			failures = append(failures, fmt.Errorf("segment %d: %w", item.cand.id, err))
		}
		if tried++; tried >= limit {
			m.lastRemoval = item.cand.id
			break
		}
	}
	return errors.Join(failures...)
}

// removeLocal removes a verified local copy through the crash-safe
// present → removing → removed sequence.
func (s *Server) removeLocal(ctx context.Context, id int64) error {
	_, err := s.startLocalRemoval(ctx, id, nil)
	return err
}

type automaticRemoval struct {
	station   int64
	candidate retentionCandidate
	reason    string
	capScope  int64
	capAction string
	capLimit  int64
	capPolicy capPolicySnapshot
}

type capPolicySnapshot struct {
	globalAction, globalLimit string
	stationAction             string
	stationLimit              int64
}

func readCapPolicy(ctx context.Context, q rowQuerier, station int64) (capPolicySnapshot, error) {
	var p capPolicySnapshot
	err := q.QueryRowContext(ctx, `SELECT
		COALESCE((SELECT value FROM go_settings WHERE key='OASA_STORAGE_CAP_ACTION'),''),
		COALESCE((SELECT value FROM go_settings WHERE key='OASA_STORAGE_CAP'),''),
		COALESCE((SELECT storage_cap_action FROM go_station_options WHERE station_id=?),''),
		COALESCE((SELECT storage_cap_bytes FROM go_station_options WHERE station_id=?),0)`, station, station).
		Scan(&p.globalAction, &p.globalLimit, &p.stationAction, &p.stationLimit)
	return p, err
}

func (s *Server) startLocalRemoval(ctx context.Context, id int64, automatic *automaticRemoval) (bool, error) {
	if automatic != nil && (automatic.candidate.id != id || automatic.reason != "retention" && automatic.reason != "cap" && automatic.reason != "daily") {
		return false, errors.New("invalid automatic removal request")
	}
	if automatic != nil && automatic.reason == "cap" {
		if s.Usage == nil {
			return false, errors.New("storage caps are unavailable")
		}
		cfg := s.Usage.Config()
		automatic.capAction, automatic.capLimit = cfg.StorageAction, cfg.StorageCap
	}
	m := s.offloadMem()
	if err := m.lockRemoving(ctx); err != nil {
		return false, err
	}
	defer m.unlockRemoving()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	m.mu.Lock()
	if m.pins[id] > 0 {
		m.mu.Unlock()
		return false, nil
	}
	if automatic != nil {
		matches, err := candidateStillMatches(ctx, tx, automatic.station, automatic.candidate)
		if err != nil || !matches {
			m.mu.Unlock()
			return false, err
		}
		if automatic.reason == "cap" {
			policy, err := readCapPolicy(ctx, tx, automatic.station)
			if err != nil {
				m.mu.Unlock()
				return false, err
			}
			automatic.capPolicy = policy
			action, limit := automatic.capAction, automatic.capLimit
			if automatic.capScope != 0 {
				limit = policy.stationLimit
				if policy.stationAction != "" {
					action = policy.stationAction
				}
			}
			if action != usage.ActionDeleteOldest || limit <= 0 {
				m.mu.Unlock()
				return false, nil
			}
		}
	}
	var previous string
	err = tx.QueryRowContext(ctx, `SELECT local_state FROM go_segment_offloads
		WHERE segment_id=? AND status='verified' AND verify_grade IN ('checksum','download')
		AND local_state IN ('present','hydrated')`, id).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		m.mu.Unlock()
		return false, nil
	}
	if err != nil {
		m.mu.Unlock()
		return false, err
	}
	origin := ""
	if automatic != nil {
		origin = automatic.reason
	}
	result, err := tx.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state='removing',local_changed_at=?,
		removal_origin=?,removal_previous=?
		WHERE segment_id=? AND status='verified' AND verify_grade IN ('checksum','download') AND local_state=?`,
		stamp(s.clock()), origin, previous, id, previous)
	if err != nil {
		m.mu.Unlock()
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		m.mu.Unlock()
		return false, err
	}
	err = tx.Commit()
	m.mu.Unlock()
	if err != nil {
		return false, err
	}
	var removed bool
	err = s.completeRemoval(ctx, id, previous, automatic, false, &removed)
	if err != nil && ctx.Err() != nil && automatic != nil {
		recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		recoveryErr := s.recoverInterruptedRemoval(recoveryCtx, id)
		cancel()
		err = errors.Join(err, recoveryErr)
	}
	return removed, err
}

func offloadDeletionSnapshot(ctx context.Context, q rowQuerier, key string) (int64, int64, error) {
	var active, completed int64
	err := q.QueryRowContext(ctx, `SELECT
		COALESCE(sum(CASE WHEN state IN ('pending','failed') THEN 1 ELSE 0 END),0),
		COALESCE(sum(CASE WHEN state='deleted' THEN 1 ELSE 0 END),0)
		FROM go_offload_remote_deletions WHERE object_key=?`, key).Scan(&active, &completed)
	return active, completed, err
}

func (s *Server) completeRemoval(ctx context.Context, id int64, previous string, automatic *automaticRemoval, recoveringAutomatic bool, removed *bool) error {
	var dest, key, stored, sha, status, grade string
	var size int64
	err := s.DB.QueryRowContext(ctx, `SELECT o.destination,o.object_key,o.size_bytes,g.filepath,o.sha256,o.status,o.verify_grade FROM go_segment_offloads o
		JOIN segments g ON g.id=o.segment_id WHERE o.segment_id=? AND o.local_state='removing'`, id).Scan(&dest, &key, &size, &stored, &sha, &status, &grade)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	path := filepath.Clean(stored)
	if !filepath.IsAbs(path) || !withinRoot(s.Recordings, path) {
		return fmt.Errorf("segment %d is outside the recordings directory", id)
	}
	if recoveringAutomatic {
		if _, pathErr := archive.SafePath(s.Recordings, stored); pathErr == nil {
			_, err := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state=?,removal_origin='',removal_previous=''
				WHERE segment_id=? AND local_state='removing' AND status=? AND destination=? AND object_key=? AND sha256=? AND size_bytes=?`,
				previous, id, status, dest, key, sha, size)
			return err
		} else if !errors.Is(pathErr, fs.ErrNotExist) {
			return fmt.Errorf("segment %d: %w", id, pathErr)
		}
	}
	failLocal := func(cause error) error {
		_, dbErr := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state='present',status='failed',error=?,
			removal_origin='',removal_previous=''
			WHERE segment_id=? AND local_state='removing' AND status=? AND destination=? AND object_key=? AND sha256=? AND size_bytes=?`,
			msgLocalChanged, id, status, dest, key, sha, size)
		return errors.Join(cause, dbErr)
	}
	if status != "verified" || (grade != destination.GradeChecksum && grade != destination.GradeDownload) || len(sha) != 64 || size <= 0 {
		return failLocal(fmt.Errorf("segment %d has no strongly verified offload", id))
	}
	activeDeletes, completedDeletes, err := offloadDeletionSnapshot(ctx, s.DB, key)
	if err != nil {
		return err
	}
	if activeDeletes != 0 {
		_, dbErr := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state=?,removal_origin='',removal_previous=''
			WHERE segment_id=? AND local_state='removing' AND status=? AND destination=? AND object_key=? AND sha256=? AND size_bytes=?`,
			previous, id, status, dest, key, sha, size)
		return errors.Join(fmt.Errorf("segment %d has a conflicting remote deletion", id), dbErr)
	}
	var before os.FileInfo
	safePath, pathErr := archive.SafePath(s.Recordings, stored)
	if pathErr == nil {
		if recoveringAutomatic {
			_, err := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state=?,removal_origin='',removal_previous=''
				WHERE segment_id=? AND local_state='removing' AND status=? AND destination=? AND object_key=? AND sha256=? AND size_bytes=?`,
				previous, id, status, dest, key, sha, size)
			return err
		}
		path = safePath
		before, pathErr = os.Stat(path)
		if pathErr == nil && !before.Mode().IsRegular() {
			pathErr = errors.New("local audio is not a regular file")
		}
		if pathErr == nil {
			_, localSHA, localSize, digestErr := fileDigests(ctx, path)
			if digestErr != nil {
				pathErr = digestErr
			} else if localSHA != sha || localSize != size {
				pathErr = errors.New(msgLocalChanged)
			}
		}
	}
	if pathErr != nil && !errors.Is(pathErr, fs.ErrNotExist) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return failLocal(fmt.Errorf("segment %d: %w", id, pathErr))
	}
	if errors.Is(pathErr, fs.ErrNotExist) {
		parent, err := filepath.EvalSymlinks(filepath.Dir(path))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			// The folder is gone too, as after a restore into an empty
			// directory: there is no local copy, so only the remote one counts.
		case err != nil || !withinRoot(s.Recordings, filepath.Join(parent, filepath.Base(path))):
			return fmt.Errorf("segment %d: local parent directory is unavailable", id)
		default:
			path = filepath.Join(parent, filepath.Base(path))
		}
	}
	store := s.offloadStore(dest)
	if store == nil {
		_, dbErr := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state='present',removal_origin='',removal_previous=''
			WHERE segment_id=? AND local_state='removing' AND status=? AND destination=? AND object_key=? AND sha256=? AND size_bytes=?`,
			id, status, dest, key, sha, size)
		return errors.Join(errors.New("the offload destination is not configured"), dbErr)
	}
	digest := sha256.New()
	n, err := store.Get(ctx, key, digest)
	if err != nil || n != size || hex.EncodeToString(digest.Sum(nil)) != sha {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if before == nil && (errors.Is(err, destination.ErrNotFound) || err == nil) {
			return failLocal(fmt.Errorf("segment %d has no confirmed local or remote copy", id))
		}
		set := `local_state='present',removal_origin='',removal_previous=''`
		if errors.Is(err, destination.ErrNotFound) || err == nil {
			set += `,status='pending',attempts=0,next_attempt_at='',error='The remote copy is missing; uploading again'`
		}
		_, dbErr := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET `+set+`
			WHERE segment_id=? AND local_state='removing' AND status=? AND destination=? AND object_key=? AND sha256=? AND size_bytes=?`,
			id, status, dest, key, sha, size)
		if err == nil || errors.Is(err, destination.ErrNotFound) {
			return dbErr
		}
		return errors.Join(err, dbErr)
	}
	capChanged := false
	if automatic != nil && automatic.reason == "cap" {
		cfg := s.Usage.Config()
		capChanged = cfg.StorageAction != automatic.capAction || cfg.StorageCap != automatic.capLimit
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var currentDest, currentKey, currentStored, currentSHA, currentStatus, currentGrade, localState, startText, endText string
	var currentSize, station int64
	err = tx.QueryRowContext(ctx, `SELECT o.destination,o.object_key,o.size_bytes,g.filepath,o.sha256,o.status,o.verify_grade,
		o.local_state,g.station_id,g.start_time,COALESCE(g.end_time,'') FROM go_segment_offloads o
		JOIN segments g ON g.id=o.segment_id WHERE o.segment_id=?`, id).
		Scan(&currentDest, &currentKey, &currentSize, &currentStored, &currentSHA, &currentStatus, &currentGrade, &localState, &station, &startText, &endText)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("segment %d offload changed during local removal", id)
	}
	if err != nil {
		return err
	}
	reset := func(cause error, state string) error {
		if localState == "removing" {
			if _, err := tx.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state=?,removal_origin='',removal_previous=''
				WHERE segment_id=? AND local_state='removing'`, state, id); err != nil {
				return errors.Join(cause, err)
			}
		}
		return errors.Join(cause, tx.Commit())
	}
	if currentDest != dest || currentKey != key || currentStored != stored || currentSHA != sha || currentSize != size ||
		currentStatus != status || currentGrade != grade || localState != "removing" {
		return reset(fmt.Errorf("segment %d offload changed during local removal", id), "present")
	}
	activeDeletes, currentCompletedDeletes, err := offloadDeletionSnapshot(ctx, tx, key)
	if err != nil {
		return err
	}
	if activeDeletes != 0 || currentCompletedDeletes != completedDeletes {
		return reset(fmt.Errorf("segment %d has a conflicting remote deletion", id), previous)
	}
	if automatic != nil {
		matches, err := candidateStillMatches(ctx, tx, automatic.station, automatic.candidate)
		if err != nil {
			return err
		}
		if !matches || !s.RetentionDelete {
			return reset(nil, previous)
		}
		if automatic.reason == "cap" {
			policy, err := readCapPolicy(ctx, tx, automatic.station)
			if err != nil {
				return err
			}
			if capChanged || policy != automatic.capPolicy {
				return reset(nil, previous)
			}
		}
		if automatic.reason == "daily" {
			var enabled int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM go_daily_archive_rules
				WHERE station_id=? AND enabled=1 AND delete_recordings=1`, automatic.station).Scan(&enabled); err != nil {
				return err
			}
			if enabled == 0 {
				return reset(nil, previous)
			}
		}
		if automatic.reason == "cap" || automatic.reason == "daily" {
			checker, err := newDailyCoverageChecker(ctx, tx, automatic.station)
			if err != nil {
				return err
			}
			verified, err := checker.covers(ctx, automatic.candidate)
			if err != nil {
				return err
			}
			if !verified {
				return reset(nil, previous)
			}
		}
		if automatic.reason == "retention" {
			var days int
			err := tx.QueryRowContext(ctx, `SELECT s.retention_days FROM stations s
				JOIN go_retention_policies p ON p.station_id=s.id WHERE s.id=?`, automatic.station).Scan(&days)
			if errors.Is(err, sql.ErrNoRows) {
				return reset(nil, previous)
			}
			if err != nil {
				return err
			}
			if days < 1 || days > 3650 || !automatic.candidate.end.Before(s.clock().Add(-time.Duration(days)*24*time.Hour)) {
				return reset(nil, previous)
			}
		}
	}
	if before != nil {
		start, okStart := parseStoredTime(startText)
		end, okEnd := parseStoredTime(endText)
		if !okStart || !okEnd {
			return reset(fmt.Errorf("segment %d has unreadable times", id), "present")
		}
		protections, err := loadProtections(ctx, tx, station, s.clock())
		if err != nil {
			return err
		}
		protections.offload = nil
		if protections.protects(retentionCandidate{id: id, start: start, end: end}) || s.pinned(id) {
			return reset(nil, previous)
		}
		currentPath, pathErr := archive.SafePath(s.Recordings, stored)
		after, statErr := os.Stat(path)
		if pathErr != nil || currentPath != path || statErr != nil || !os.SameFile(before, after) ||
			before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
			if _, err := tx.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state='present',status='failed',error=?,
				removal_origin='',removal_previous='' WHERE segment_id=?`, msgLocalChanged, id); err != nil {
				return err
			}
			return errors.Join(fmt.Errorf("segment %d: %s", id, msgLocalChanged), tx.Commit())
		}
	}
	didRemove := false
	if before == nil {
		if _, err := os.Lstat(path); err == nil {
			return reset(fmt.Errorf("segment %d: %s", id, msgLocalChanged), "present")
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else {
		err := os.Remove(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		didRemove = err == nil
	}
	if err := syncDirectory(filepath.Dir(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state='removed',local_changed_at=?,
		removal_origin='',removal_previous='' WHERE segment_id=?`,
		stamp(s.clock()), id)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if removed != nil {
		*removed = didRemove
	}
	return nil
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// finishOffloadRemovals completes removals interrupted by a crash. The
// remote copy is checked again first: the crash may have come before that
// check, and without a confirmed copy the local file stays.
func (s *Server) finishOffloadRemovals(ctx context.Context) error {
	m := s.offloadMem()
	if err := m.lockRemoving(ctx); err != nil {
		return err
	}
	defer m.unlockRemoving()

	rows, err := s.DB.QueryContext(ctx, `SELECT segment_id,removal_origin,removal_previous
		FROM go_segment_offloads WHERE local_state='removing' ORDER BY segment_id`)
	if err != nil {
		return err
	}
	type pendingRemoval struct {
		id               int64
		origin, previous string
	}
	var pending []pendingRemoval
	for rows.Next() {
		var item pendingRemoval
		if err := rows.Scan(&item.id, &item.origin, &item.previous); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, item)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var failures []error
	for _, item := range pending {
		automatic := item.origin == "retention" || item.origin == "cap" || item.origin == "daily"
		if item.origin != "" && !automatic {
			failures = append(failures, fmt.Errorf("segment %d has an unknown removal origin", item.id))
			continue
		}
		if item.previous != "present" && item.previous != "hydrated" {
			if automatic {
				failures = append(failures, fmt.Errorf("segment %d has an unknown previous local state", item.id))
				continue
			}
			item.previous = "present"
		}
		if err := s.completeRemoval(ctx, item.id, item.previous, nil, automatic, nil); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// recoverInterruptedRemoval is called with the removal lock held.
func (s *Server) recoverInterruptedRemoval(ctx context.Context, id int64) error {
	var origin, previous string
	err := s.DB.QueryRowContext(ctx, `SELECT removal_origin,removal_previous FROM go_segment_offloads
		WHERE segment_id=? AND local_state='removing'`, id).Scan(&origin, &previous)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if origin != "" && origin != "retention" && origin != "cap" && origin != "daily" {
		return fmt.Errorf("segment %d has an unknown removal origin", id)
	}
	if previous != "present" && previous != "hydrated" {
		if origin != "" {
			return fmt.Errorf("segment %d has an unknown previous local state", id)
		}
		previous = "present"
	}
	return s.completeRemoval(ctx, id, previous, nil, true, nil)
}

// hydrationLimit is OASA_OFFLOAD_CACHE. It also applies while offload is off,
// because remote-only segments are downloaded as long as their destination
// is configured.
func (s *Server) hydrationLimit() int64 {
	if s.Offload != nil && s.Offload.CacheBytes > 0 {
		return s.Offload.CacheBytes
	}
	if s.OffloadCache > 0 {
		return s.OffloadCache
	}
	return 1 << 30
}

// reclaimLocalCopies marks files of remote-only segments that are on the
// disk after all as downloaded copies, so that evictHydrated checks and
// removes them. They reappear when the recordings volume was detached while
// their segments became due for removal. It looks at the start of the worker
// and once a day. One pass takes back at most limit copies, because each
// eviction reads the remote copy back; the next pass goes on.
func (s *Server) reclaimLocalCopies(ctx context.Context, limit int) error {
	m := s.offloadMem()
	now := s.clock()
	if !m.lastReclaim.IsZero() && now.Sub(m.lastReclaim) < 24*time.Hour {
		return nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT o.segment_id,g.filepath,o.size_bytes,o.sha256 FROM go_segment_offloads o
		JOIN segments g ON g.id=o.segment_id WHERE o.local_state='removed' AND o.status='verified' AND o.destination IN (?,?)`, s.offloadNames()...)
	if err != nil {
		return err
	}
	type removedCopy struct {
		id, size    int64
		stored, sha string
	}
	var list []removedCopy
	for rows.Next() {
		var c removedCopy
		if err := rows.Scan(&c.id, &c.stored, &c.size, &c.sha); err != nil {
			rows.Close()
			return err
		}
		list = append(list, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	found := 0
	for _, c := range list {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if info, err := os.Lstat(c.stored); err != nil || !info.Mode().IsRegular() || info.Size() != c.size {
			continue
		}
		path, err := archive.SafePath(s.Recordings, c.stored)
		if err != nil {
			continue
		}
		// A file with other content is not a copy; it stays as it is.
		if _, sha, _, err := fileDigests(ctx, path); err != nil || sha != c.sha {
			continue
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state='hydrated',local_changed_at=?
			WHERE segment_id=? AND local_state='removed'`, stamp(now), c.id); err != nil {
			return err
		}
		if found++; found >= limit {
			return nil
		}
	}
	m.lastReclaim = now
	return nil
}

// evictHydrated removes downloaded copies older than OffloadCacheKeep, then
// the oldest ones while the cache exceeds its limit.
func (s *Server) evictHydrated(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT segment_id,size_bytes,local_changed_at FROM go_segment_offloads
		WHERE local_state='hydrated' AND status='verified' ORDER BY local_changed_at,segment_id`)
	if err != nil {
		return err
	}
	type cached struct {
		id   int64
		size int64
		at   time.Time
	}
	var list []cached
	var total int64
	for rows.Next() {
		var c cached
		var at string
		if err := rows.Scan(&c.id, &c.size, &at); err != nil {
			rows.Close()
			return err
		}
		c.at, _ = parseStamp(at)
		list = append(list, c)
		total += c.size
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	limit, keep := s.hydrationLimit(), orDefault(s.OffloadCacheKeep, time.Hour)
	now := s.clock()
	var failures []error
	for _, c := range list {
		if !(now.Sub(c.at) > keep || total > limit) || s.pinned(c.id) {
			continue
		}
		if err := s.removeLocal(ctx, c.id); err != nil {
			failures = append(failures, err)
			continue
		}
		var state string
		err := s.DB.QueryRowContext(ctx, `SELECT local_state FROM go_segment_offloads WHERE segment_id=?`, c.id).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("segment %d: %w", c.id, err))
			continue
		}
		if state == "removed" {
			total -= c.size
		}
	}
	return errors.Join(failures...)
}

// deleteRemoteTombstones deletes explicitly removed recordings' remote copies.
// Legacy automatic deletions are held for inspection, not retried.
func (s *Server) deleteRemoteTombstones(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,destination,object_key,attempts,updated_at FROM go_offload_remote_deletions
		WHERE state='pending' AND destination IN (?,?) AND reason NOT IN ('retention','cap','daily') ORDER BY id LIMIT 50`, s.offloadNames()...)
	if err != nil {
		return err
	}
	type stone struct {
		id            int64
		dest, key, at string
		attempts      int
	}
	var list []stone
	for rows.Next() {
		var st stone
		if err := rows.Scan(&st.id, &st.dest, &st.key, &st.attempts, &st.at); err != nil {
			rows.Close()
			return err
		}
		list = append(list, st)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	now := s.clock()
	var failures []error
	for _, st := range list {
		if at, ok := parseStamp(st.at); ok && st.attempts > 0 && now.Before(at.Add(backoff(st.attempts))) {
			continue
		}
		store := s.offloadStore(st.dest)
		if store == nil {
			continue
		}
		if !strings.HasPrefix(st.key, "segments/") || !destination.ValidKey(st.key) {
			s.DB.ExecContext(ctx, `UPDATE go_offload_remote_deletions SET state='failed',error='Invalid object name',updated_at=? WHERE id=?`,
				stamp(now), st.id)
			continue
		}
		var references int
		if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM go_segment_offloads WHERE object_key=?`, st.key).Scan(&references); err != nil {
			failures = append(failures, err)
			continue
		}
		if references != 0 {
			failures = append(failures, fmt.Errorf("offload remote deletion %d conflicts with an indexed segment", st.id))
			continue
		}
		if err := store.Delete(ctx, st.key); err != nil {
			state := "pending"
			if st.attempts+1 >= 10 {
				state = "failed"
			}
			_, dbErr := s.DB.ExecContext(ctx, `UPDATE go_offload_remote_deletions SET state=?,attempts=attempts+1,error=?,updated_at=? WHERE id=?`,
				state, destination.Message(err), stamp(now), st.id)
			failures = append(failures, errors.Join(err, dbErr))
			continue
		}
		if _, err := s.DB.ExecContext(ctx, `UPDATE go_offload_remote_deletions SET state='deleted',error='',updated_at=? WHERE id=?`,
			stamp(now), st.id); err != nil {
			return err
		}
	}
	return errors.Join(failures...)
}

// materialize makes sure the local files of segs exist, downloading
// remote-only copies to their original paths (with the original SHA-256
// and mtime), and pins them until release is called.
func (s *Server) materialize(ctx context.Context, segs []archive.Segment) (func(), error) {
	seen := map[int64]bool{}
	var ids []int64
	for _, seg := range segs {
		if seg.ID > 0 && !seen[seg.ID] {
			seen[seg.ID] = true
			ids = append(ids, seg.ID)
		}
	}
	release := s.pin(ids)
	if err := s.checkHydrationSpace(ctx, ids); err != nil {
		release()
		return nil, err
	}
	for _, id := range ids {
		if err := s.hydrate(ctx, id); err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}

// checkHydrationSpace refuses to download the missing segments of ids when
// they do not fit on the volume. More than OASA_OFFLOAD_CACHE must also leave
// the minimum of free space to the recorders.
func (s *Server) checkHydrationSpace(ctx context.Context, ids []int64) error {
	var missing int64
	for _, id := range ids {
		h, ok, err := s.hydrateState(ctx, id)
		if err != nil {
			return err
		}
		if !ok || h.status != "verified" {
			continue
		}
		if _, err := os.Stat(h.stored); err != nil {
			missing += h.size
		}
	}
	if missing <= 0 {
		return nil
	}
	free, total, err := s.diskFree(s.Recordings)
	if err != nil || total == 0 {
		return nil
	}
	need := uint64(missing)
	if missing > s.hydrationLimit() {
		need += s.MinFree.threshold(total)
	}
	if free < need {
		return fmt.Errorf("%w: %w (%d bytes to download, %d bytes free)", errHydrate, errHydrateSpace, missing, free)
	}
	return nil
}

// materializeSpans is materialize for the segments of spans.
func (s *Server) materializeSpans(ctx context.Context, spans []archive.Span) (func(), error) {
	segs := make([]archive.Segment, 0, len(spans))
	for _, span := range spans {
		segs = append(segs, span.Segment)
	}
	return s.materialize(ctx, segs)
}

type hydrateRow struct {
	dest, key, sha, state, status, stored string
	size, mtime                           int64
}

// hydrationDirectory creates and opens the destination directory beneath the
// recordings root without following a symlink outside it.
func hydrationDirectory(recordings, path string) (*os.Root, *os.Root, *os.File, string, string, error) {
	root, err := os.OpenRoot(recordings)
	if err != nil {
		return nil, nil, nil, "", "", err
	}
	fail := func(err error) (*os.Root, *os.Root, *os.File, string, string, error) {
		root.Close()
		return nil, nil, nil, "", "", err
	}
	rel, err := filepath.Rel(recordings, path)
	if err != nil || !fs.ValidPath(filepath.ToSlash(rel)) {
		return fail(errors.New("invalid segment path"))
	}
	dir := filepath.Dir(rel)
	if dir != "." {
		current := ""
		for _, part := range strings.Split(dir, string(filepath.Separator)) {
			current = filepath.Join(current, part)
			if err := root.Mkdir(current, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
				return fail(err)
			}
		}
	}
	parent, err := root.OpenRoot(dir)
	if err != nil {
		return fail(err)
	}
	dirFile, err := parent.Open(".")
	if err != nil {
		parent.Close()
		return fail(err)
	}
	return root, parent, dirFile, dir, filepath.Base(rel), nil
}

func (s *Server) hydrateState(ctx context.Context, id int64) (hydrateRow, bool, error) {
	var h hydrateRow
	err := s.DB.QueryRowContext(ctx, `SELECT o.destination,o.object_key,o.sha256,o.local_state,o.status,g.filepath,o.size_bytes,
		COALESCE(f.mtime_ns,0) FROM go_segment_offloads o JOIN segments g ON g.id=o.segment_id
		LEFT JOIN go_finalized_segments f ON f.segment_id=g.id WHERE o.segment_id=?`, id).
		Scan(&h.dest, &h.key, &h.sha, &h.state, &h.status, &h.stored, &h.size, &h.mtime)
	if errors.Is(err, sql.ErrNoRows) {
		return h, false, nil
	}
	return h, err == nil, err
}

var (
	errHydrate      = errors.New("the segment could not be downloaded from the offload destination")
	errHydrateSpace = errors.New("not enough free disk space")
)

const msgHydrateSpace = "Not enough free disk space for the remote audio"

func (s *Server) hydrate(ctx context.Context, id int64) error {
	m := s.offloadMem()
	for attempt := 0; attempt < 5; attempt++ {
		h, ok, err := s.hydrateState(ctx, id)
		if err != nil || !ok {
			return err
		}
		switch h.state {
		case "present", "hydrated":
			if _, err := os.Stat(h.stored); err == nil || h.status != "verified" {
				return nil
			}
		case "removing":
			// Wait for the removal in progress, then download.
			if err := m.lockRemoving(ctx); err != nil {
				return err
			}
			err := s.recoverInterruptedRemoval(ctx, id)
			m.unlockRemoving()
			if err != nil {
				return fmt.Errorf("recovering interrupted segment removal: %w", err)
			}
			continue
		}
		m.hydrateMu.Lock()
		if wait, busy := m.hydrating[id]; busy {
			m.hydrateMu.Unlock()
			select {
			case <-wait:
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}
		done := make(chan struct{})
		m.hydrating[id] = done
		m.hydrateMu.Unlock()
		// Another download may have finished between the first state read
		// and claiming this segment. Re-read while owning the single flight.
		h, ok, err = s.hydrateState(ctx, id)
		retry := false
		if err == nil && ok {
			switch h.state {
			case "present", "hydrated":
				if _, statErr := os.Stat(h.stored); statErr != nil && h.status == "verified" {
					err = s.download(ctx, id)
				}
			case "removing":
				retry = true
			default:
				err = s.download(ctx, id)
			}
		}
		m.hydrateMu.Lock()
		delete(m.hydrating, id)
		close(done)
		m.hydrateMu.Unlock()
		if retry {
			continue
		}
		return err
	}
	return errHydrate
}

// hydratingStation reports whether a segment of the station is being
// downloaded or waits for a download slot.
func (s *Server) hydratingStation(ctx context.Context, station int64) (bool, error) {
	m := s.offloadMem()
	m.hydrateMu.Lock()
	ids := make([]int64, 0, len(m.hydrating))
	for id := range m.hydrating {
		ids = append(ids, id)
	}
	m.hydrateMu.Unlock()
	for _, id := range ids {
		var owner int64
		err := s.DB.QueryRowContext(ctx, `SELECT station_id FROM segments WHERE id=?`, id).Scan(&owner)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if err == nil && owner == station {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) download(ctx context.Context, id int64) error {
	m := s.offloadMem()
	select {
	case m.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-m.slots }()
	// Once the station's folder is about to be renamed or deleted no download may
	// begin: it would bring the old folder back. An earlier one is waited for.
	if moving, err := s.stationMoving(ctx, id); err != nil {
		return err
	} else if moving {
		return fmt.Errorf("%w: its station is being renamed or deleted", errHydrate)
	}
	// The segment may have been deleted or moved while this waited; its old
	// folder must not come back.
	h, ok, err := s.hydrateState(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: the segment was deleted", errHydrate)
	}
	store := s.offloadStore(h.dest)
	if store == nil {
		return fmt.Errorf("%w: the destination %s is not configured", errHydrate, h.dest)
	}
	path := filepath.Clean(h.stored)
	recordings, ok := rootOf(s.Recordings, path)
	if !filepath.IsAbs(path) || !ok {
		return fmt.Errorf("%w: the segment path is outside the recordings directory", errHydrate)
	}
	root, parent, dirFile, dir, base, err := hydrationDirectory(recordings, path)
	if err != nil {
		return fmt.Errorf("%w: opening the local destination: %v", errHydrate, err)
	}
	defer root.Close()
	defer parent.Close()
	defer dirFile.Close()
	dirInfo, err := dirFile.Stat()
	if err != nil {
		return err
	}
	descriptorDir := fmt.Sprintf("/proc/self/fd/%d", dirFile.Fd())
	procInfo, err := os.Stat(descriptorDir)
	if err != nil {
		return fmt.Errorf("%w: /proc/self/fd is required for safe hydration: %v", errHydrate, err)
	}
	if !os.SameFile(dirInfo, procInfo) {
		return fmt.Errorf("%w: /proc/self/fd is required for safe hydration", errHydrate)
	}
	name, err := randomID(8)
	if err != nil {
		return err
	}
	temp := ".hydrate-" + name
	file, err := parent.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	tempInfo, err := file.Stat()
	if err != nil {
		return errors.Join(err, file.Close(), parent.Remove(temp))
	}
	defer func() {
		current, err := parent.Lstat(temp)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			log.Printf("offload: checking temporary copy for segment %d: %v", id, err)
		case !os.SameFile(tempInfo, current):
			log.Printf("offload: temporary copy for segment %d changed; leaving it for inspection", id)
		default:
			if err := parent.Remove(temp); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Printf("offload: removing temporary copy for segment %d: %v", id, err)
			}
		}
	}()
	digest := sha256.New()
	n, err := store.Get(ctx, h.key, io.MultiWriter(file, digest))
	if err == nil && (n != h.size || h.sha != "" && hex.EncodeToString(digest.Sum(nil)) != h.sha) {
		err = errors.New("the downloaded copy differs")
	}
	if err == nil && h.mtime > 0 {
		t := time.Unix(0, h.mtime)
		err = os.Chtimes(fmt.Sprintf("/proc/self/fd/%d", file.Fd()), t, t)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("%w: %v", errHydrate, err)
	}
	if current, err := parent.Lstat(temp); err != nil || !os.SameFile(tempInfo, current) {
		return errors.Join(fmt.Errorf("%w: the temporary copy changed before publication", errHydrate), err)
	}
	if err := os.Link(filepath.Join(descriptorDir, temp), filepath.Join(descriptorDir, base)); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		before, statErr := parent.Lstat(base)
		if statErr != nil {
			return fmt.Errorf("%w: checking the existing local destination: %v", errHydrate, statErr)
		}
		if !before.Mode().IsRegular() || before.Size() != n {
			return fmt.Errorf("%w: the local destination already exists with different or unsafe content", errHydrate)
		}
		existing, openErr := parent.Open(base)
		if openErr != nil {
			return fmt.Errorf("%w: checking the existing local destination: %v", errHydrate, openErr)
		}
		opened, statErr := existing.Stat()
		if statErr != nil || !os.SameFile(before, opened) {
			return errors.Join(fmt.Errorf("%w: the local destination changed during verification", errHydrate), statErr, existing.Close())
		}
		existingDigest := sha256.New()
		existingSize, digestErr := io.Copy(existingDigest, contextReader{ctx: ctx, r: existing})
		closeErr := existing.Close()
		if digestErr != nil {
			return fmt.Errorf("%w: checking the existing local destination: %v", errHydrate, digestErr)
		}
		if closeErr != nil {
			return closeErr
		}
		after, statErr := parent.Lstat(base)
		if statErr != nil || !os.SameFile(before, after) ||
			before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) ||
			existingSize != n || !bytes.Equal(existingDigest.Sum(nil), digest.Sum(nil)) {
			return fmt.Errorf("%w: the local destination already exists with different or unsafe content", errHydrate)
		}
	} else if linked, err := parent.Lstat(base); err != nil || !os.SameFile(tempInfo, linked) {
		return errors.Join(fmt.Errorf("%w: the published copy changed during verification", errHydrate), err)
	}
	currentDir, err := root.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("%w: the local destination directory changed: %v", errHydrate, err)
	}
	currentInfo, statErr := currentDir.Stat(".")
	closeErr := currentDir.Close()
	if statErr != nil || closeErr != nil || !os.SameFile(dirInfo, currentInfo) {
		return errors.Join(fmt.Errorf("%w: the local destination directory changed", errHydrate), statErr, closeErr)
	}
	if err := dirFile.Sync(); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET local_state='hydrated',local_changed_at=?
		WHERE segment_id=? AND local_state='removed'`, stamp(s.clock()), id)
	return err
}

// offloadLocation reports, per segment of a station, where its audio is:
// local, remote (only at the destination) or cached (downloaded), and the
// upload status.
func (s *Server) offloadLocation(ctx context.Context, stationID int64) (map[int64][2]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT o.segment_id,o.status,o.local_state FROM go_segment_offloads o
		JOIN segments g ON g.id=o.segment_id WHERE g.station_id=?`, stationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := map[int64][2]string{}
	for rows.Next() {
		var id int64
		var status, state string
		if err := rows.Scan(&id, &status, &state); err != nil {
			return nil, err
		}
		stored := "local"
		switch state {
		case "removed", "removing":
			stored = "remote"
		case "hydrated":
			stored = "cached"
		}
		result[id] = [2]string{stored, status}
	}
	return result, rows.Err()
}

// Results for one object that a repeated re-index would only meet again.
var (
	errReindexDeletion = errors.New("offload reindex: remote object has a pending or failed deletion")
	errReindexDamaged  = errors.New("offload reindex: remote object differs from its name or listed size")
)

// skippedObjects counts the unusable objects in err. ok is false when err
// holds anything else, such as a network failure.
func skippedObjects(err error) (n int, ok bool) {
	if err == errReindexDeletion || err == errReindexDamaged {
		return 1, true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			m, ok := skippedObjects(inner)
			if !ok {
				return 0, false
			}
			n += m
		}
		return n, true
	case interface{ Unwrap() error }:
		return skippedObjects(e.Unwrap())
	}
	return 0, false
}

// ReindexOffloaded lists the destination day by day from fromDay to today
// and adds index rows for offloaded segments this database does not know
// (for example those uploaded after the restored backup was made). A known
// segment whose upload the database missed is linked to its copy when its
// local file is gone.
func (s *Server) ReindexOffloaded(ctx context.Context, fromDay time.Time) (int, error) {
	c := s.Offload
	if c == nil || c.Store == nil {
		return 0, errors.New("offload is not configured")
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT id,slug FROM stations ORDER BY id`)
	if err != nil {
		return 0, err
	}
	stations := map[string]int64{}
	var slugs []string
	for rows.Next() {
		var id int64
		var slug string
		if err := rows.Scan(&id, &slug); err != nil {
			rows.Close()
			return 0, err
		}
		if stationSlug.MatchString(slug) {
			stations[slug] = id
			slugs = append(slugs, slug)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	root, err := filepath.Abs(s.Recordings)
	if err != nil {
		return 0, err
	}
	today := utcMidnight(s.clock())
	total := 0
	var failures []error
	for _, slug := range slugs {
		for day := utcMidnight(fromDay); !day.After(today); day = day.AddDate(0, 0, 1) {
			objects, err := backup.ListAll(ctx, c.Store, "segments/"+slug+"/"+day.Format("2006/01/02")+"/")
			if err != nil {
				return total, err
			}
			n, err := s.reindexDay(ctx, stations[slug], slug, root, objects)
			total += n
			if err != nil {
				if ctx.Err() != nil {
					return total, ctx.Err()
				}
				failures = append(failures, fmt.Errorf("offload reindex %s %s: %w", slug, day.Format(dayLayout), err))
			}
		}
	}
	return total, errors.Join(failures...)
}

func (s *Server) reindexDay(ctx context.Context, stationID int64, slug, root string, objects []destination.Object) (int, error) {
	if len(objects) == 0 {
		return 0, nil
	}
	if s.Offload == nil || s.Offload.Store == nil {
		return 0, errors.New("offload is not configured")
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
	type verifiedObject struct {
		object    destination.Object
		info      offloadKeyInfo
		completed int64
	}
	var verified []verifiedObject
	var failures []error
	added := 0
	for _, o := range objects {
		info, ok := parseOffloadKey(o.Key)
		if !ok || info.Slug != slug || o.Size <= 0 {
			continue
		}
		known, err := s.reindexKnown(ctx, s.DB, o.Key, stationID, info.Start.Format(time.RFC3339Nano))
		if err != nil {
			return 0, err
		}
		if known > 0 {
			recovered, err := s.recoverKnown(ctx, stationID, o, info)
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if err != nil {
				failures = append(failures, err)
			} else if recovered {
				added++
			}
			continue
		}
		active, completed, err := offloadDeletionSnapshot(ctx, s.DB, o.Key)
		if err != nil {
			return 0, err
		}
		if active != 0 {
			failures = append(failures, fmt.Errorf("%s: %w", o.Key, errReindexDeletion))
			continue
		}
		if err := s.readBack(ctx, o, info); err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			failures = append(failures, err)
			continue
		}
		verified = append(verified, verifiedObject{o, info, completed})
	}
	if len(verified) == 0 {
		return added, errors.Join(failures...)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := s.clock()
	for _, v := range verified {
		o, info := v.object, v.info
		active, completed, err := offloadDeletionSnapshot(ctx, tx, o.Key)
		if err != nil {
			return 0, err
		}
		if active != 0 || completed != v.completed {
			failures = append(failures, errors.New("offload reindex: remote object changed deletion state during readback"))
			continue
		}
		start := info.Start.Format(time.RFC3339Nano)
		known, err := s.reindexKnown(ctx, tx, o.Key, stationID, start)
		if err != nil {
			return 0, err
		}
		if known > 0 {
			continue
		}
		base := filepath.Base(o.Key)
		path := filepath.Join(root, slug, "offloaded", info.Start.Format("2006"), info.Start.Format("01"), info.Start.Format("02"), base)
		end := info.Start.Add(info.Duration)
		result, err := tx.ExecContext(ctx, `INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
			VALUES(?,?,?,?,?,?,?,?,'completed',?)`, stationID, base, path, start, end.Format(time.RFC3339Nano), info.Duration.Seconds(),
			o.Size, strings.TrimPrefix(info.Ext, "."), now.UTC().Format(time.RFC3339Nano))
		if err != nil {
			return 0, err
		}
		id, err := result.LastInsertId()
		if err != nil {
			return 0, err
		}
		if info.Salvaged {
			_, err = tx.ExecContext(ctx, `INSERT INTO go_salvaged_segments(segment_id,reason,created_at) VALUES(?,?,?)`,
				id, "restored from the offload destination", now.UTC().Format(time.RFC3339Nano))
		} else {
			_, err = tx.ExecContext(ctx, `INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES(?,?,?)`,
				id, o.Size, info.Start.UnixNano())
		}
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,sha256,status,
			local_state,verify_grade,created_at,uploaded_at,local_changed_at) VALUES(?,?,?,?,?,'verified','removed','download',?,?,?)`,
			id, s.Offload.Destination, o.Key, o.Size, info.SHA256, stamp(now), stamp(now), stamp(now)); err != nil {
			return 0, err
		}
		added++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return added, errors.Join(failures...)
}

// reindexKnown counts what keeps an object out of the re-index: its offload
// row, a segment with the same start, or its deletion by an administrator
// who kept the remote copy.
func (s *Server) reindexKnown(ctx context.Context, q rowQuerier, key string, stationID int64, start string) (int, error) {
	var known int
	err := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM go_segment_offloads WHERE destination=? AND object_key=?)+
		(SELECT count(*) FROM segments WHERE station_id=? AND start_time=?)+
		(SELECT count(*) FROM go_offload_remote_deletions WHERE object_key=? AND state='kept' AND reason NOT IN ('retention','cap','daily'))`,
		s.Offload.Destination, key, stationID, start, key).Scan(&known)
	return known, err
}

// readBack downloads o and compares it with its name and listed size.
func (s *Server) readBack(ctx context.Context, o destination.Object, info offloadKeyInfo) error {
	digest := sha256.New()
	n, err := s.Offload.Store.Get(ctx, o.Key, digest)
	if err != nil {
		return fmt.Errorf("offload reindex: readback failed: %s", destination.Message(err))
	}
	if n != o.Size || hex.EncodeToString(digest.Sum(nil)) != info.SHA256 {
		return fmt.Errorf("%s: %w", o.Key, errReindexDamaged)
	}
	return nil
}

// recoverKnown makes a known segment remote-only when o is its copy, its
// local file is gone and the database knows of no verified upload, as after
// the restore of a backup that was taken before the upload. It reports
// whether it did.
func (s *Server) recoverKnown(ctx context.Context, stationID int64, o destination.Object, info offloadKeyInfo) (bool, error) {
	var id int64
	var stored, endText string
	var salvaged bool
	err := s.DB.QueryRowContext(ctx, `SELECT g.id,g.filepath,COALESCE(g.end_time,''),v.segment_id IS NOT NULL
		FROM segments g LEFT JOIN go_salvaged_segments v ON v.segment_id=g.id LEFT JOIN go_segment_offloads f ON f.segment_id=g.id
		WHERE g.station_id=? AND g.start_time=? AND g.status='completed' AND COALESCE(g.size_bytes,0) IN (0,?)
		AND COALESCE(f.status,'')!='verified' AND COALESCE(f.sha256,'') IN ('',?)
		AND NOT EXISTS (SELECT 1 FROM go_segment_offloads x WHERE x.destination=? AND x.object_key=? AND x.segment_id!=g.id)
		ORDER BY g.id LIMIT 1`, stationID, info.Start.Format(time.RFC3339Nano), o.Size, info.SHA256, s.Offload.Destination, o.Key).
		Scan(&id, &stored, &endText, &salvaged)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	end, ok := parseStoredTime(endText)
	if !ok || offloadKey(info.Slug, info.Start, end.Sub(info.Start), salvaged, info.SHA256, filepath.Ext(stored)) != o.Key ||
		!withinRoot(s.Recordings, stored) {
		return false, nil
	}
	if _, err := os.Lstat(stored); !errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	active, completed, err := offloadDeletionSnapshot(ctx, s.DB, o.Key)
	if err != nil {
		return false, err
	}
	if active != 0 {
		return false, fmt.Errorf("%s: %w", o.Key, errReindexDeletion)
	}
	if err := s.readBack(ctx, o, info); err != nil {
		return false, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	active, current, err := offloadDeletionSnapshot(ctx, tx, o.Key)
	if err != nil {
		return false, err
	}
	if active != 0 || current != completed {
		return false, errors.New("offload reindex: remote object changed deletion state during readback")
	}
	now := stamp(s.clock())
	result, err := tx.ExecContext(ctx, `INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,sha256,status,
		local_state,verify_grade,created_at,uploaded_at,local_changed_at)
		SELECT id,?,?,?,?,'verified','removed','download',?,?,? FROM segments WHERE id=?
		ON CONFLICT(segment_id) DO UPDATE SET destination=excluded.destination,object_key=excluded.object_key,
		size_bytes=excluded.size_bytes,sha256=excluded.sha256,status='verified',local_state='removed',verify_grade='download',
		error='',next_attempt_at='',uploaded_at=excluded.uploaded_at,local_changed_at=excluded.local_changed_at
		WHERE status!='verified'`, s.Offload.Destination, o.Key, o.Size, info.SHA256, now, now, now, id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

// runReindex performs a requested re-index and records its outcome. Objects
// that cannot be used are counted and do not keep it pending; after any
// other failure it is tried again with back-off.
func (s *Server) runReindex(ctx context.Context) error {
	now := s.clock()
	if next, err := getMeta(ctx, s.DB, "reindex_next_at"); err != nil {
		return err
	} else if t, ok := parseStamp(next); ok && now.Before(t) {
		return nil
	}
	from := now.AddDate(0, 0, -2)
	request, err := getMeta(ctx, s.DB, "reindex_request")
	if err != nil {
		return err
	}
	requested, err := getMeta(ctx, s.DB, "reindex_from_day")
	if err != nil {
		return err
	}
	if day, err := time.Parse(dayLayout, requested); err == nil {
		from = day
	} else {
		var last string
		if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(uploaded_at),'') FROM go_segment_offloads`).Scan(&last); err != nil {
			return err
		}
		if t, ok := parseStamp(last); ok && t.Before(from) {
			from = t
		}
		if restored, _ := getMeta(ctx, s.DB, "restored_at"); restored != "" {
			if t, ok := parseStamp(restored); ok && t.AddDate(0, 0, -2).Before(from) {
				from = t.AddDate(0, 0, -2)
			}
		}
	}
	n, err := s.ReindexOffloaded(ctx, from)
	skipped := 0
	if err != nil {
		var ok bool
		if skipped, ok = skippedObjects(err); !ok {
			if ctx.Err() != nil {
				return err
			}
			return errors.Join(err, s.delayReindex(ctx, request, from))
		}
		log.Printf("offload: re-index: %d objects skipped: %v", skipped, err)
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	results := map[string]string{"reindexed_segments": strconv.Itoa(n), "reindex_skipped": strconv.Itoa(skipped)}
	if current, err := getMeta(ctx, tx, "reindex_request"); err != nil {
		return err
	} else if current == request {
		// Otherwise another re-index was requested meanwhile; it runs next.
		results["reindex_pending"], results["reindex_from_day"] = "0", ""
		results["reindex_attempts"], results["reindex_next_at"] = "0", ""
	}
	for key, value := range results {
		if err := setMeta(ctx, tx, key, value, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if n > 0 {
		log.Printf("offload: %d segments re-indexed from the destination", n)
	}
	return nil
}

// delayReindex postpones the failed re-index of request. It keeps the first
// day, which would otherwise move with the uploads and re-indexed segments
// of the meantime. When another re-index was requested meanwhile, it changes
// nothing, so that one runs next.
func (s *Server) delayReindex(ctx context.Context, request string, from time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if current, err := getMeta(ctx, tx, "reindex_request"); err != nil || current != request {
		return err
	}
	value, err := getMeta(ctx, tx, "reindex_attempts")
	if err != nil {
		return err
	}
	attempts, _ := strconv.Atoi(value)
	now := s.clock()
	if err := errors.Join(setMeta(ctx, tx, "reindex_from_day", from.UTC().Format(dayLayout), now),
		setMeta(ctx, tx, "reindex_attempts", strconv.Itoa(attempts+1), now),
		setMeta(ctx, tx, "reindex_next_at", stamp(now.Add(backoff(attempts))), now)); err != nil {
		return err
	}
	return tx.Commit()
}

// offloadStatusView is the cached offload state for health and the API.
type offloadStatusView struct {
	State          string `json:"state"`
	Pending        int64  `json:"pending"`
	Verified       int64  `json:"verified"`
	Failed         int64  `json:"failed"`
	OldestPending  string `json:"oldest_pending_at"`
	LastError      string `json:"last_error"`
	LocalRemoved   int64  `json:"local_removed"`
	RemoteBytes    int64  `json:"remote_bytes"`
	Hydrated       int64  `json:"hydrated"`
	HydratedBytes  int64  `json:"hydrated_bytes"`
	oldestPendingT time.Time
}

func (s *Server) offloadStatus(ctx context.Context) (offloadStatusView, error) {
	var v offloadStatusView
	var oldest string
	err := s.DB.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(status='pending'),0),COALESCE(SUM(status='verified'),0),COALESCE(SUM(status='failed'),0),
		COALESCE(MIN(CASE WHEN status='pending' THEN created_at END),''),
		COALESCE(SUM(local_state='removed'),0),COALESCE(SUM(CASE WHEN status='verified' THEN size_bytes ELSE 0 END),0),
		COALESCE(SUM(local_state='hydrated'),0),COALESCE(SUM(CASE WHEN local_state='hydrated' THEN size_bytes ELSE 0 END),0)
		FROM go_segment_offloads`).Scan(&v.Pending, &v.Verified, &v.Failed, &oldest, &v.LocalRemoved, &v.RemoteBytes, &v.Hydrated, &v.HydratedBytes)
	if err != nil {
		return v, err
	}
	if t, ok := parseStamp(oldest); ok {
		v.oldestPendingT = t
		v.OldestPending = t.Format(time.RFC3339)
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE((SELECT error FROM go_segment_offloads WHERE error!='' ORDER BY next_attempt_at DESC LIMIT 1),'')`).
		Scan(&v.LastError); err != nil {
		return v, err
	}
	c := s.Offload
	switch {
	case c == nil:
		v.State = "off"
	case c.Err != nil || c.Store == nil:
		v.State = "failing"
	case v.Failed > 0 || !v.oldestPendingT.IsZero() && s.clock().Sub(v.oldestPendingT) > orDefault(s.OffloadBacklog, time.Hour):
		v.State = "backlog"
	default:
		v.State = "ok"
	}
	return v, nil
}

func (s *Server) refreshOffloadStatus(ctx context.Context) error {
	v, err := s.offloadStatus(ctx)
	if err != nil {
		return err
	}
	m := s.offloadMem()
	m.state.Lock()
	m.state.view = v
	m.state.Unlock()
	return nil
}

func (s *Server) cachedOffloadStatus() offloadStatusView {
	m := s.offloadMem()
	m.state.Lock()
	defer m.state.Unlock()
	v := m.state.view
	if s.Offload == nil {
		v.State = "off"
	} else if v.State == "" {
		v.State = "ok"
	}
	return v
}

func (s *Server) notifyOffload(ctx context.Context, notifier LivenessNotifier) {
	notifier = s.alerts(alertOffload, notifier)
	if notifier == nil {
		return
	}
	m := s.offloadMem()
	m.state.Lock()
	v, alerted := m.state.view, m.state.alerted
	m.state.Unlock()
	var message string
	switch {
	case v.State == "backlog" && !alerted:
		since := "–"
		if !v.oldestPendingT.IsZero() {
			since = v.oldestPendingT.Format(time.RFC3339)
		}
		message = i18n.Tf(s.Language, "Offload is behind: %d segments wait for upload, the oldest since %s. Local copies are kept until they are uploaded.",
			v.Pending+v.Failed, since)
	case v.State == "ok" && alerted:
		message = i18n.T(s.Language, "Offload has caught up.")
	default:
		return
	}
	if err := notifier.Notify(ctx, message); err != nil {
		if ctx.Err() == nil {
			log.Printf("offload alert: %v", err)
		}
		return
	}
	m.state.Lock()
	m.state.alerted = v.State == "backlog"
	m.state.Unlock()
}

func (s *Server) retryOffload(w http.ResponseWriter, r *http.Request) {
	if s.Offload == nil {
		failure(w, http.StatusServiceUnavailable, "Offload is not configured")
		return
	}
	var request struct{}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	result, err := s.DB.ExecContext(r.Context(), `UPDATE go_segment_offloads SET status='pending',attempts=0,next_attempt_at='',error=''
		WHERE status='failed' AND sha256!=''`)
	var n int64
	if err == nil {
		n, err = result.RowsAffected()
	}
	if err == nil {
		_, err = s.DB.ExecContext(r.Context(), `UPDATE go_offload_remote_deletions SET state='pending',attempts=0,error='',updated_at=?
			WHERE state='failed'`, stamp(s.clock()))
	}
	if err == nil {
		// Segments whose local file was missing are looked at again.
		_, err = s.DB.ExecContext(r.Context(), `DELETE FROM go_segment_offloads WHERE status='failed' AND sha256=''`)
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The uploads cannot be retried")
		return
	}
	s.WakeOffload()
	jsonResponse(w, http.StatusOK, map[string]any{"status": "queued", "segments": n})
}

func (s *Server) requestReindex(w http.ResponseWriter, r *http.Request) {
	if s.Offload == nil {
		failure(w, http.StatusServiceUnavailable, "Offload is not configured")
		return
	}
	var request struct {
		FromDay string `json:"from_day"`
	}
	if decodeJSON(w, r, &request) != nil {
		failure(w, http.StatusBadRequest, "Invalid request")
		return
	}
	if request.FromDay != "" {
		day, err := time.Parse(dayLayout, request.FromDay)
		now := s.clock()
		if err != nil || day.Before(utcMidnight(now).AddDate(0, 0, -400)) || day.After(now) {
			failure(w, http.StatusBadRequest, "The first day must be a date at most 400 days ago")
			return
		}
	}
	// The token tells a running re-index that this one was requested meanwhile.
	token, err := randomID(8)
	var tx *sql.Tx
	if err == nil {
		tx, err = s.DB.BeginTx(r.Context(), nil)
	}
	if err == nil {
		defer tx.Rollback()
		now := s.clock()
		err = errors.Join(setMeta(r.Context(), tx, "reindex_pending", "1", now), setMeta(r.Context(), tx, "reindex_from_day", request.FromDay, now),
			setMeta(r.Context(), tx, "reindex_attempts", "0", now), setMeta(r.Context(), tx, "reindex_next_at", "", now),
			setMeta(r.Context(), tx, "reindex_request", token, now))
		if err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		failure(w, http.StatusInternalServerError, "The re-index cannot be queued")
		return
	}
	s.WakeOffload()
	jsonResponse(w, http.StatusAccepted, map[string]string{"status": "queued"})
}

// holdOffload postpones a segment's upload while a usage cap of its
// destination is reached, without counting an attempt.
func (s *Server) holdOffload(ctx context.Context, r offloadRow) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE go_segment_offloads SET next_attempt_at=?,error=? WHERE segment_id=? AND status='pending'`,
		stamp(s.Usage.HoldUntil(r.dest)), msgCapHeld, r.id)
	return err
}
