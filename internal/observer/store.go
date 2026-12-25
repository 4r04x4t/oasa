package observer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/useragent"
)

// Schema creates the observer tables. The stations table must exist.
const Schema = `
CREATE TABLE IF NOT EXISTS go_observed_servers (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  base_url TEXT NOT NULL UNIQUE CHECK(length(base_url)<=2048),
  kind TEXT NOT NULL DEFAULT 'auto',
  label TEXT NOT NULL DEFAULT '' CHECK(length(label)<=200),
  interval_seconds INTEGER NOT NULL DEFAULT 30 CHECK(interval_seconds BETWEEN 10 AND 86400),
  enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  user_agent TEXT NOT NULL DEFAULT '' CHECK(length(user_agent)<=256),
  declared INTEGER NOT NULL DEFAULT 0 CHECK(declared IN (0,1)),
  last_ok_at TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT '',
  failures INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_observed_mounts (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  server_id INTEGER NOT NULL REFERENCES go_observed_servers(id) ON DELETE CASCADE,
  mount TEXT NOT NULL, listen_url TEXT NOT NULL DEFAULT '', name TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '', genre TEXT NOT NULL DEFAULT '', codec TEXT NOT NULL DEFAULT '',
  content_type TEXT NOT NULL DEFAULT '', bitrate INTEGER NOT NULL DEFAULT 0, sample_rate INTEGER NOT NULL DEFAULT 0,
  channels INTEGER NOT NULL DEFAULT 0, listeners INTEGER NOT NULL DEFAULT 0, peak INTEGER NOT NULL DEFAULT 0,
  title TEXT NOT NULL DEFAULT '', title_since TEXT NOT NULL DEFAULT '', stream_start TEXT NOT NULL DEFAULT '',
  server_url TEXT NOT NULL DEFAULT '', online INTEGER NOT NULL DEFAULT 1 CHECK(online IN (0,1)),
  first_seen TEXT NOT NULL, last_seen TEXT NOT NULL,
  UNIQUE(server_id,mount)
);
CREATE TABLE IF NOT EXISTS go_observed_samples (
  mount_id INTEGER NOT NULL REFERENCES go_observed_mounts(id) ON DELETE CASCADE,
  at INTEGER NOT NULL, listeners INTEGER NOT NULL, listeners_avg REAL NOT NULL,
  hourly INTEGER NOT NULL DEFAULT 0 CHECK(hourly IN (0,1))
);
CREATE INDEX IF NOT EXISTS idx_go_observed_samples ON go_observed_samples(mount_id,at);
CREATE INDEX IF NOT EXISTS idx_go_observed_samples_raw ON go_observed_samples(hourly,at);
CREATE TABLE IF NOT EXISTS go_observed_titles (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  mount_id INTEGER NOT NULL REFERENCES go_observed_mounts(id) ON DELETE CASCADE,
  at INTEGER NOT NULL, title TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_observed_titles ON go_observed_titles(mount_id,at);
CREATE TABLE IF NOT EXISTS go_observed_links (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  mount_id INTEGER NOT NULL REFERENCES go_observed_mounts(id) ON DELETE CASCADE,
  title_source TEXT NOT NULL DEFAULT 'stream' CHECK(title_source IN ('stream','status')),
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_observed_links_mount ON go_observed_links(mount_id);
`

// Migrate creates the observer tables if they are missing.
func Migrate(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, Schema)
	return err
}

// Limits of the stored settings.
const (
	DefaultInterval = 30
	MinInterval     = 10
	MaxInterval     = 86400
	// MaxBackoff is the longest wait after repeated errors.
	MaxBackoff = 30 * time.Minute
	// RawSampleAge is how long one sample per poll is kept before hourly
	// downsampling.
	RawSampleAge = 48 * time.Hour
	// DefaultRetentionDays is the default of OASA_OBSERVER_RETENTION_DAYS.
	DefaultRetentionDays = 90
)

// ServerSettings is what an admin sets for an observed server.
type ServerSettings struct {
	BaseURL   string `json:"base_url"`
	Label     string `json:"label"`
	Interval  int    `json:"interval_seconds"`
	Enabled   bool   `json:"enabled"`
	UserAgent string `json:"user_agent"`
	// kind is decided by the address (Centova) or "auto".
	kind string
}

// Validation errors; their texts are shown in the interface.
var (
	ErrInvalidLabel     = errors.New("The label may have at most 200 characters")
	ErrInvalidInterval  = errors.New("The polling interval must be 10 to 86400 seconds")
	ErrInvalidUserAgent = errors.New("The User-Agent may contain only printable ASCII characters, at most 256.")
	ErrInvalidAddress   = errors.New("Enter the http:// or https:// address of the server, without credentials and not an /admin/ page")
)

// Normalize checks and cleans the settings in place.
func (s *ServerSettings) Normalize() error {
	base, kind, err := NormalizeBaseURL(s.BaseURL)
	if err != nil {
		return ErrInvalidAddress
	}
	s.BaseURL, s.kind = base, kind
	if s.kind == "" {
		s.kind = KindAuto
	}
	s.Label = strings.TrimSpace(s.Label)
	if !utf8.ValidString(s.Label) || utf8.RuneCountInString(s.Label) > 200 || strings.ContainsAny(s.Label, "\r\n\x00") {
		return ErrInvalidLabel
	}
	if s.Interval == 0 {
		s.Interval = DefaultInterval
	}
	if s.Interval < MinInterval || s.Interval > MaxInterval {
		return ErrInvalidInterval
	}
	ua, err := useragent.Normalize(s.UserAgent)
	if err != nil {
		return ErrInvalidUserAgent
	}
	s.UserAgent = ua
	return nil
}

// ErrDuplicate is returned when the base URL is already observed.
var ErrDuplicate = errors.New("This server is already observed")

// ErrNotFound is returned for an unknown server, mount or link.
var ErrNotFound = errors.New("not found")

// ErrDeclared is returned when a declared server would be removed.
var ErrDeclared = errors.New("This server is declared in OASA_SERVERS; remove it there")

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// CreateServer stores a new observed server; settings must be normalized.
func CreateServer(ctx context.Context, q execer, s ServerSettings, now time.Time) (int64, error) {
	var exists int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM go_observed_servers WHERE base_url=?`, s.BaseURL).Scan(&exists)
	if err == nil {
		return 0, ErrDuplicate
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	result, err := q.ExecContext(ctx, `INSERT INTO go_observed_servers(base_url,kind,label,interval_seconds,enabled,user_agent,created_at)
		VALUES(?,?,?,?,?,?,?)`, s.BaseURL, s.kindOrAuto(), s.Label, s.Interval, s.Enabled, s.UserAgent, stamp(now))
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (s ServerSettings) kindOrAuto() string {
	if s.kind == "" {
		return KindAuto
	}
	return s.kind
}

// UpdateServer changes a server's settings. A new base URL detects the kind
// again and starts a clean error count.
func UpdateServer(ctx context.Context, q execer, id int64, s ServerSettings) error {
	var current string
	if err := q.QueryRowContext(ctx, `SELECT base_url FROM go_observed_servers WHERE id=?`, id).Scan(&current); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if current != s.BaseURL {
		var other int
		err := q.QueryRowContext(ctx, `SELECT 1 FROM go_observed_servers WHERE base_url=? AND id<>?`, s.BaseURL, id).Scan(&other)
		if err == nil {
			return ErrDuplicate
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = q.ExecContext(ctx, `UPDATE go_observed_servers SET base_url=?,kind=?,failures=0,last_error='' WHERE id=?`,
			s.BaseURL, s.kindOrAuto(), id)
		if err != nil {
			return err
		}
	}
	_, err := q.ExecContext(ctx, `UPDATE go_observed_servers SET label=?,interval_seconds=?,enabled=?,user_agent=? WHERE id=?`,
		s.Label, s.Interval, s.Enabled, s.UserAgent, id)
	return err
}

// DeleteServer removes a server with its mounts, samples, titles and
// station links. Stations themselves are kept.
func DeleteServer(ctx context.Context, q execer, id int64) error {
	var declared bool
	if err := q.QueryRowContext(ctx, `SELECT declared FROM go_observed_servers WHERE id=?`, id).Scan(&declared); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if declared {
		return ErrDeclared
	}
	_, err := q.ExecContext(ctx, `DELETE FROM go_observed_servers WHERE id=?`, id)
	return err
}

// ServerInfo is a server as the interface lists it.
type ServerInfo struct {
	ID        int64  `json:"id"`
	BaseURL   string `json:"base_url"`
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	Interval  int    `json:"interval_seconds"`
	Enabled   bool   `json:"enabled"`
	UserAgent string `json:"user_agent"`
	Declared  bool   `json:"declared"`
	LastOKAt  string `json:"last_ok_at"`
	LastError string `json:"last_error"`
	Failures  int    `json:"failures"`
	CreatedAt string `json:"created_at"`
	Mounts    int    `json:"mounts"`
	Online    int    `json:"online"`
	Listeners int    `json:"listeners"`
}

// DisplayName is the label, or the base URL without a label.
func (s ServerInfo) DisplayName() string {
	if s.Label != "" {
		return s.Label
	}
	return s.BaseURL
}

const serverColumns = `s.id,s.base_url,s.kind,s.label,s.interval_seconds,s.enabled,s.user_agent,s.declared,s.last_ok_at,s.last_error,
	s.failures,s.created_at,(SELECT count(*) FROM go_observed_mounts m WHERE m.server_id=s.id),
	(SELECT count(*) FROM go_observed_mounts m WHERE m.server_id=s.id AND m.online=1),
	(SELECT COALESCE(sum(listeners),0) FROM go_observed_mounts m WHERE m.server_id=s.id AND m.online=1)`

func scanServer(row interface{ Scan(...any) error }) (ServerInfo, error) {
	var s ServerInfo
	err := row.Scan(&s.ID, &s.BaseURL, &s.Kind, &s.Label, &s.Interval, &s.Enabled, &s.UserAgent, &s.Declared,
		&s.LastOKAt, &s.LastError, &s.Failures, &s.CreatedAt, &s.Mounts, &s.Online, &s.Listeners)
	return s, err
}

// ListServers returns every observed server.
func ListServers(ctx context.Context, q execer) ([]ServerInfo, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+serverColumns+` FROM go_observed_servers s ORDER BY lower(CASE WHEN s.label='' THEN s.base_url ELSE s.label END),s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	servers := []ServerInfo{}
	for rows.Next() {
		s, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		servers = append(servers, s)
	}
	return servers, rows.Err()
}

// GetServer returns one server.
func GetServer(ctx context.Context, q execer, id int64) (ServerInfo, error) {
	s, err := scanServer(q.QueryRowContext(ctx, `SELECT `+serverColumns+` FROM go_observed_servers s WHERE s.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

// Link ties a station to an observed mount.
type Link struct {
	StationID   int64  `json:"station_id"`
	StationName string `json:"station_name"`
	TitleSource string `json:"title_source"`
}

// StoredMount is a mount with what was last seen of it.
type StoredMount struct {
	ID       int64 `json:"id"`
	ServerID int64 `json:"server_id"`
	Mount
	Online     bool   `json:"online"`
	TitleSince string `json:"title_since"`
	FirstSeen  string `json:"first_seen"`
	LastSeen   string `json:"last_seen"`
	Links      []Link `json:"links"`
}

const mountColumns = `id,server_id,mount,listen_url,name,description,genre,codec,content_type,bitrate,sample_rate,channels,
	listeners,peak,title,title_since,stream_start,server_url,online,first_seen,last_seen`

func scanMount(row interface{ Scan(...any) error }) (StoredMount, error) {
	var m StoredMount
	err := row.Scan(&m.ID, &m.ServerID, &m.Mount.Mount, &m.ListenURL, &m.Name, &m.Description, &m.Genre, &m.Codec, &m.ContentType,
		&m.Bitrate, &m.SampleRate, &m.Channels, &m.Listeners, &m.Peak, &m.Title, &m.TitleSince, &m.StreamStart, &m.ServerURL,
		&m.Online, &m.FirstSeen, &m.LastSeen)
	m.Links = []Link{}
	return m, err
}

// ListMounts returns a server's mounts, online first, with their links.
// limit 0 means all.
func ListMounts(ctx context.Context, q execer, serverID int64, limit, offset int) ([]StoredMount, error) {
	query := `SELECT ` + mountColumns + ` FROM go_observed_mounts WHERE server_id=? ORDER BY online DESC,mount,id`
	args := []any{serverID}
	if limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		args = append(args, limit, offset)
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	mounts := []StoredMount{}
	for rows.Next() {
		m, err := scanMount(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		mounts = append(mounts, m)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	// The links of all the server's mounts in one query.
	rows, err = q.QueryContext(ctx, `SELECT l.mount_id,l.station_id,s.name,l.title_source FROM go_observed_links l
		JOIN stations s ON s.id=l.station_id JOIN go_observed_mounts m ON m.id=l.mount_id
		WHERE m.server_id=? ORDER BY s.name,s.id`, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byMount := map[int64][]Link{}
	for rows.Next() {
		var mount int64
		var l Link
		if err := rows.Scan(&mount, &l.StationID, &l.StationName, &l.TitleSource); err != nil {
			return nil, err
		}
		byMount[mount] = append(byMount[mount], l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range mounts {
		if links := byMount[mounts[i].ID]; links != nil {
			mounts[i].Links = links
		}
	}
	return mounts, nil
}

// GetMount returns one mount with its links.
func GetMount(ctx context.Context, q execer, id int64) (StoredMount, error) {
	m, err := scanMount(q.QueryRowContext(ctx, `SELECT `+mountColumns+` FROM go_observed_mounts WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, err
	}
	m.Links, err = mountLinks(ctx, q, id)
	return m, err
}

func mountLinks(ctx context.Context, q execer, mountID int64) ([]Link, error) {
	rows, err := q.QueryContext(ctx, `SELECT l.station_id,s.name,l.title_source FROM go_observed_links l
		JOIN stations s ON s.id=l.station_id WHERE l.mount_id=? ORDER BY s.name,s.id`, mountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	links := []Link{}
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.StationID, &l.StationName, &l.TitleSource); err != nil {
			return nil, err
		}
		links = append(links, l)
	}
	return links, rows.Err()
}

// SetLink links a station to a mount, replacing an earlier link of that
// station. titleSource is "stream" (titles from the audio stream as usual,
// status titles are added) or "status" (titles from status polling only;
// for metadata-only stations).
func SetLink(ctx context.Context, q execer, stationID, mountID int64, titleSource string, now time.Time) error {
	if titleSource != "stream" && titleSource != "status" {
		return errors.New("invalid title source")
	}
	var one int
	if err := q.QueryRowContext(ctx, `SELECT 1 FROM go_observed_mounts WHERE id=?`, mountID).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	if err := q.QueryRowContext(ctx, `SELECT 1 FROM stations WHERE id=?`, stationID).Scan(&one); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO go_observed_links(station_id,mount_id,title_source,created_at) VALUES(?,?,?,?)
		ON CONFLICT(station_id) DO UPDATE SET mount_id=excluded.mount_id,title_source=excluded.title_source,created_at=excluded.created_at`,
		stationID, mountID, titleSource, stamp(now))
	return err
}

// ImportLink links a station to a mount of the server baseURL from a config
// export, replacing an earlier link of that station. A mount that was not
// seen here yet is stored as offline: the first poll that finds it fills it
// in, and until then the station reads the stream.
func ImportLink(ctx context.Context, q execer, stationID int64, baseURL, mount, titleSource string, now time.Time) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO go_observed_mounts(server_id,mount,online,first_seen,last_seen)
		SELECT id,?,0,?,? FROM go_observed_servers WHERE base_url=? ON CONFLICT(server_id,mount) DO NOTHING`,
		mount, stamp(now), stamp(now), baseURL); err != nil {
		return err
	}
	var id int64
	err := q.QueryRowContext(ctx, `SELECT m.id FROM go_observed_mounts m JOIN go_observed_servers s ON s.id=m.server_id
		WHERE s.base_url=? AND m.mount=?`, baseURL, mount).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	return SetLink(ctx, q, stationID, id, titleSource, now)
}

// RemoveLink unlinks a station from a mount.
func RemoveLink(ctx context.Context, q execer, stationID, mountID int64) error {
	result, err := q.ExecContext(ctx, `DELETE FROM go_observed_links WHERE station_id=? AND mount_id=?`, stationID, mountID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, ErrNotFound)
	}
	return nil
}

// StationTitleSource returns how a station gets its titles: "stream" (the
// default, also for unlinked stations) or "status", with the linked mount.
// The recorder of a metadata-only station (capture='metadata') consults it
// at every start (through recorder.Manager.TitleSource): with "status" it
// opens no audio connection at all and relies on the observer's titles.
func StationTitleSource(ctx context.Context, q execer, stationID int64) (string, int64, error) {
	var source string
	var mount int64
	err := q.QueryRowContext(ctx, `SELECT title_source,mount_id FROM go_observed_links WHERE station_id=?`, stationID).Scan(&source, &mount)
	if errors.Is(err, sql.ErrNoRows) {
		return "stream", 0, nil
	}
	return source, mount, err
}

// Sample is one listener count; hourly samples hold the hour's maximum and
// average.
type Sample struct {
	At        int64   `json:"at"`
	Listeners int     `json:"listeners"`
	Average   float64 `json:"average"`
	Hourly    bool    `json:"hourly"`
}

// Samples returns a mount's samples since from, oldest first.
func Samples(ctx context.Context, q execer, mountID int64, from time.Time, limit int) ([]Sample, error) {
	rows, err := q.QueryContext(ctx, `SELECT at,listeners,listeners_avg,hourly FROM go_observed_samples
		WHERE mount_id=? AND at>=? ORDER BY at,hourly DESC LIMIT ?`, mountID, from.Unix(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	samples := []Sample{}
	for rows.Next() {
		var s Sample
		if err := rows.Scan(&s.At, &s.Listeners, &s.Average, &s.Hourly); err != nil {
			return nil, err
		}
		samples = append(samples, s)
	}
	return samples, rows.Err()
}

// ListenerSparks returns, per mount, the most listeners in each span of
// seconds since from, oldest first: [span start, listeners] pairs for the
// sparklines. It aggregates in SQL for all mounts of a server at once
// (mountID 0) or for one mount, so no raw samples leave the database.
func ListenerSparks(ctx context.Context, q execer, serverID, mountID int64, from time.Time, span int64) (map[int64][][2]int64, error) {
	if span < 1 {
		span = 1
	}
	start := from.Unix()
	query := `SELECT s.mount_id,?+((s.at-?)/?)*?,max(s.listeners) FROM go_observed_samples s
		WHERE s.mount_id IN (SELECT id FROM go_observed_mounts WHERE server_id=?) AND s.at>=?
		GROUP BY s.mount_id,(s.at-?)/? ORDER BY 1,2`
	args := []any{start, start, span, span, serverID, start, start, span}
	if mountID != 0 {
		query = `SELECT s.mount_id,?+((s.at-?)/?)*?,max(s.listeners) FROM go_observed_samples s
			WHERE s.mount_id=? AND s.at>=? GROUP BY s.mount_id,(s.at-?)/? ORDER BY 1,2`
		args = []any{start, start, span, span, mountID, start, start, span}
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sparks := map[int64][][2]int64{}
	for rows.Next() {
		var mount, at, listeners int64
		if err := rows.Scan(&mount, &at, &listeners); err != nil {
			return nil, err
		}
		sparks[mount] = append(sparks[mount], [2]int64{at, listeners})
	}
	return sparks, rows.Err()
}

// TitleEntry is one title change of a mount.
type TitleEntry struct {
	At    int64  `json:"at"`
	Title string `json:"title"`
}

// Titles returns a mount's title history since from, newest first.
func Titles(ctx context.Context, q execer, mountID int64, from time.Time, limit, offset int) ([]TitleEntry, error) {
	rows, err := q.QueryContext(ctx, `SELECT at,title FROM go_observed_titles WHERE mount_id=? AND at>=?
		ORDER BY at DESC,id DESC LIMIT ? OFFSET ?`, mountID, from.Unix(), limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	titles := []TitleEntry{}
	for rows.Next() {
		var t TitleEntry
		if err := rows.Scan(&t.At, &t.Title); err != nil {
			return nil, err
		}
		titles = append(titles, t)
	}
	return titles, rows.Err()
}

// TitleEvent is a title change of a linked station, delivered after the
// poll is stored. Missing means the status has no title for the mount.
type TitleEvent struct {
	StationID   int64
	MountID     int64
	TitleSource string
	Title       string
	Missing     bool
	At          time.Time
}

// RecordFailure stores a failed poll of baseURL and returns the new error
// count. When the server is disabled or its address has changed since the
// poll started, nothing is stored and ErrNotFound is returned; baseURL ""
// skips those checks.
func RecordFailure(ctx context.Context, db *sql.DB, serverID int64, baseURL, message string) (int, error) {
	if len(message) > 500 {
		message = message[:500]
	}
	message = strings.ToValidUTF8(message, "")
	var failures int
	err := db.QueryRowContext(ctx, `UPDATE go_observed_servers SET last_error=?,failures=failures+1 WHERE id=? AND (?='' OR (base_url=? AND enabled=1))
		RETURNING failures`, message, serverID, baseURL, baseURL).Scan(&failures)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return failures, err
}

// RecordResult stores a successful poll: the server state, every mount's
// fields, one listener sample per online mount, and title changes. It
// returns the title events of linked stations. When result.BaseURL is set
// and the server was disabled or its address changed since the poll started,
// nothing is stored and ErrNotFound is returned.
func RecordResult(ctx context.Context, db *sql.DB, serverID int64, result Result, now time.Time) ([]TitleEvent, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	at := now.Unix()
	var failures int
	err = tx.QueryRowContext(ctx, `UPDATE go_observed_servers SET last_ok_at=?,last_error='',
		kind=CASE WHEN ?<>'' THEN ? ELSE kind END WHERE id=? AND (?='' OR (base_url=? AND enabled=1))
		RETURNING failures`, stamp(now), result.Kind, result.Kind, serverID, result.BaseURL, result.BaseURL).Scan(&failures)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_observed_servers SET failures=0 WHERE id=?`, serverID); err != nil {
		return nil, err
	}
	var events []TitleEvent
	if result.NotModified {
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_observed_samples(mount_id,at,listeners,listeners_avg,hourly)
			SELECT id,?,listeners,listeners,0 FROM go_observed_mounts WHERE server_id=? AND online=1`, at, serverID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE go_observed_mounts SET last_seen=? WHERE server_id=? AND online=1`, stamp(now), serverID); err != nil {
			return nil, err
		}
		// A 304 confirms the cached titles again after an outage, even though
		// it does not represent a new title change.
		if failures > 0 {
			rows, err := tx.QueryContext(ctx, `SELECT l.station_id,m.id,m.title FROM go_observed_links l
				JOIN go_observed_mounts m ON m.id=l.mount_id
				WHERE m.server_id=? AND m.online=1 AND l.title_source='status' ORDER BY l.station_id`, serverID)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var e TitleEvent
				if err := rows.Scan(&e.StationID, &e.MountID, &e.Title); err != nil {
					rows.Close()
					return nil, err
				}
				e.TitleSource, e.Missing, e.At = "status", e.Title == "", now
				events = append(events, e)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return nil, err
			}
		}
		return events, tx.Commit()
	}
	seen := map[int64]bool{}
	for _, m := range result.Mounts {
		var id int64
		var previous string
		var wasOnline bool
		err := tx.QueryRowContext(ctx, `SELECT id,title,online FROM go_observed_mounts WHERE server_id=? AND mount=?`, serverID, m.Mount).
			Scan(&id, &previous, &wasOnline)
		isNew := errors.Is(err, sql.ErrNoRows)
		if err != nil && !isNew {
			return nil, err
		}
		changed := isNew || previous != m.Title || !wasOnline
		if isNew {
			res, err := tx.ExecContext(ctx, `INSERT INTO go_observed_mounts(server_id,mount,first_seen,last_seen) VALUES(?,?,?,?)`,
				serverID, m.Mount, stamp(now), stamp(now))
			if err != nil {
				return nil, err
			}
			if id, err = res.LastInsertId(); err != nil {
				return nil, err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE go_observed_mounts SET listen_url=?,name=?,description=?,genre=?,codec=?,content_type=?,
			bitrate=?,sample_rate=?,channels=?,listeners=?,peak=?,title=?,stream_start=?,server_url=?,online=1,last_seen=?,
			title_since=CASE WHEN title<>? OR title_since='' OR online=0 THEN ? ELSE title_since END WHERE id=?`,
			m.ListenURL, m.Name, m.Description, m.Genre, m.Codec, m.ContentType, m.Bitrate, m.SampleRate, m.Channels,
			m.Listeners, m.Peak, m.Title, m.StreamStart, m.ServerURL, stamp(now), m.Title, stamp(now), id); err != nil {
			return nil, err
		}
		seen[id] = true
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_observed_samples(mount_id,at,listeners,listeners_avg,hourly) VALUES(?,?,?,?,0)`,
			id, at, m.Listeners, m.Listeners); err != nil {
			return nil, err
		}
		if changed && m.Title != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO go_observed_titles(mount_id,at,title) VALUES(?,?,?)`, id, at, m.Title); err != nil {
				return nil, err
			}
		}
		links, err := linkSources(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		for _, link := range links {
			switch {
			case m.Title == "" && link.TitleSource == "status":
				events = append(events, TitleEvent{StationID: link.StationID, MountID: id, TitleSource: link.TitleSource, Missing: true, At: now})
			case m.Title != "" && (changed || (failures > 0 && link.TitleSource == "status")):
				events = append(events, TitleEvent{StationID: link.StationID, MountID: id, TitleSource: link.TitleSource, Title: m.Title, At: now})
			}
		}
	}
	// Mounts that disappeared are offline until they come back.
	rows, err := tx.QueryContext(ctx, `SELECT id FROM go_observed_mounts WHERE server_id=? AND online=1`, serverID)
	if err != nil {
		return nil, err
	}
	var gone []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		if !seen[id] {
			gone = append(gone, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for _, id := range gone {
		if _, err := tx.ExecContext(ctx, `UPDATE go_observed_mounts SET online=0,listeners=0 WHERE id=?`, id); err != nil {
			return nil, err
		}
	}
	// Status-title stations whose mount is not on the page (gone now, or
	// already offline before a restart) have no title: they fall back.
	missing, err := StatusLinkEvents(ctx, tx, serverID, seen, now)
	if err != nil {
		return nil, err
	}
	return append(events, missing...), tx.Commit()
}

// StatusLinkEvents returns a Missing title event for every title_source
// "status" station linked to a mount of the server, except the mounts in
// skip. It is used when a poll fails or a mount is not on the status page.
func StatusLinkEvents(ctx context.Context, q execer, serverID int64, skip map[int64]bool, now time.Time) ([]TitleEvent, error) {
	rows, err := q.QueryContext(ctx, `SELECT l.station_id,l.mount_id FROM go_observed_links l
		JOIN go_observed_mounts m ON m.id=l.mount_id WHERE m.server_id=? AND l.title_source='status' ORDER BY l.mount_id,l.station_id`, serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []TitleEvent
	for rows.Next() {
		var station, mount int64
		if err := rows.Scan(&station, &mount); err != nil {
			return nil, err
		}
		if !skip[mount] {
			events = append(events, TitleEvent{StationID: station, MountID: mount, TitleSource: "status", Missing: true, At: now})
		}
	}
	return events, rows.Err()
}

func linkSources(ctx context.Context, tx *sql.Tx, mountID int64) ([]Link, error) {
	rows, err := tx.QueryContext(ctx, `SELECT station_id,title_source FROM go_observed_links WHERE mount_id=? ORDER BY station_id`, mountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var links []Link
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.StationID, &l.TitleSource); err != nil {
			return nil, err
		}
		links = append(links, l)
	}
	return links, rows.Err()
}

// Maintain downsamples samples older than 48 hours to hourly maximum and
// average, and removes samples, titles and unlinked offline mounts older
// than the retention.
func Maintain(ctx context.Context, db *sql.DB, now time.Time, retentionDays int) error {
	if retentionDays <= 0 {
		retentionDays = DefaultRetentionDays
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cutoff := now.Add(-RawSampleAge).Unix() / 3600 * 3600
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_observed_samples(mount_id,at,listeners,listeners_avg,hourly)
		SELECT mount_id,(at/3600)*3600,max(listeners),avg(listeners),1 FROM go_observed_samples
		WHERE hourly=0 AND at<? GROUP BY mount_id,at/3600`, cutoff); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_observed_samples WHERE hourly=0 AND at<?`, cutoff); err != nil {
		return err
	}
	oldest := now.AddDate(0, 0, -retentionDays)
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_observed_samples WHERE at<?`, oldest.Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_observed_titles WHERE at<?`, oldest.Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_observed_mounts WHERE online=0 AND last_seen<?
		AND id NOT IN (SELECT mount_id FROM go_observed_links)`, stamp(oldest)); err != nil {
		return err
	}
	return tx.Commit()
}

// ServerSpec is one entry of OASA_SERVERS, and the form the config export
// uses.
type ServerSpec struct {
	BaseURL   string `json:"base_url"`
	Label     string `json:"label,omitempty"`
	Interval  int    `json:"interval,omitempty"`
	Enabled   *bool  `json:"enabled,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
}

func (spec ServerSpec) settings() ServerSettings {
	enabled := spec.Enabled == nil || *spec.Enabled
	return ServerSettings{BaseURL: spec.BaseURL, Label: spec.Label, Interval: spec.Interval, Enabled: enabled, UserAgent: spec.UserAgent}
}

// ParseServerSpecs validates OASA_SERVERS, a JSON array of servers.
func ParseServerSpecs(value string) ([]ServerSpec, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	var specs []ServerSpec
	if err := decoder.Decode(&specs); err != nil {
		return nil, fmt.Errorf("OASA_SERVERS must be a JSON array of servers: %v", err)
	}
	seen := map[string]bool{}
	for i := range specs {
		s := specs[i].settings()
		if err := s.Normalize(); err != nil {
			return nil, fmt.Errorf("OASA_SERVERS server %d: %v", i+1, err)
		}
		if seen[s.BaseURL] {
			return nil, fmt.Errorf("OASA_SERVERS server %d: base_url is listed twice", i+1)
		}
		seen[s.BaseURL] = true
		specs[i].BaseURL, specs[i].UserAgent, specs[i].Interval, specs[i].Label = s.BaseURL, s.UserAgent, s.Interval, s.Label
	}
	return specs, nil
}

// SyncServers creates or updates the servers declared in OASA_SERVERS and
// marks them declared. Servers not listed are left alone; nothing is ever
// deleted.
func SyncServers(ctx context.Context, db *sql.DB, specs []ServerSpec, now time.Time) error {
	return upsertServers(ctx, db, specs, now, true)
}

// ExportServers returns every observed server in OASA_SERVERS form. The
// configuration export includes this list under "observed_servers".
func ExportServers(ctx context.Context, q execer) ([]ServerSpec, error) {
	servers, err := ListServers(ctx, q)
	if err != nil {
		return nil, err
	}
	specs := make([]ServerSpec, 0, len(servers))
	for _, s := range servers {
		enabled := s.Enabled
		specs = append(specs, ServerSpec{BaseURL: s.BaseURL, Label: s.Label, Interval: s.Interval, Enabled: &enabled, UserAgent: s.UserAgent})
	}
	return specs, nil
}

// ImportServers creates or updates servers from a config export; they are
// not marked declared. The configuration import calls this with its
// "observed_servers" list after ParseServerSpecs validation.
func ImportServers(ctx context.Context, db *sql.DB, specs []ServerSpec, now time.Time) error {
	return upsertServers(ctx, db, specs, now, false)
}

func upsertServers(ctx context.Context, db *sql.DB, specs []ServerSpec, now time.Time, declared bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if declared {
		// A server removed from OASA_SERVERS becomes an ordinary one.
		if _, err := tx.ExecContext(ctx, `UPDATE go_observed_servers SET declared=0 WHERE declared=1`); err != nil {
			return err
		}
	}
	for i, spec := range specs {
		s := spec.settings()
		if err := s.Normalize(); err != nil {
			return fmt.Errorf("server %d: %w", i+1, err)
		}
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM go_observed_servers WHERE base_url=?`, s.BaseURL).Scan(&id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if id, err = CreateServer(ctx, tx, s, now); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if err := UpdateServer(ctx, tx, id, s); err != nil {
				return err
			}
		}
		if declared {
			if _, err := tx.ExecContext(ctx, `UPDATE go_observed_servers SET declared=1 WHERE id=?`, id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}
