// Package server provides the authenticated Go archiver application.
package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/trackstats"
)

// OpenDatabase opens an existing legacy database without changing its records,
// or creates the compatible schema for a new installation.
func OpenDatabase(ctx context.Context, storage string) (*sql.DB, error) {
	storage, err := filepath.Abs(storage)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(storage, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(storage, "data.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	// _txlock=immediate: transactions that read and then write take the
	// write lock at BEGIN, so a concurrent writer makes them wait for the
	// busy timeout instead of failing with "database is locked" when they
	// try to upgrade a read snapshot.
	db, err := sql.Open("sqlite3", databaseDSN(u, "immediate"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize database: %w", err)
	}
	if err := migrateDailyRules(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	if err := migrateAddedColumns(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	// icecast-observer: observed servers, mounts, samples and links.
	if err := observer.Migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	// track-stats: the per-day cache of the track statistics.
	if _, err := db.ExecContext(ctx, trackstats.Schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize database: %w", err)
	}
	return db, nil
}

// databaseDSN returns the connection string of the database file u with the
// given transaction lock mode ("immediate" or "deferred").
func databaseDSN(u url.URL, txlock string) string {
	return u.String() + "?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL&_synchronous=FULL&_txlock=" + txlock
}

// OpenCommandDatabase opens a second handle of the database that
// OpenDatabase has already prepared, with deferred transactions, for the
// Telegram dispatcher. A command runs inside the dispatcher's transaction
// and may read for up to the track statistics' Telegram budget; with
// IMMEDIATE transactions it would hold the write lock for that time and
// make the recorder's indexing wait. A deferred transaction takes the write
// lock only at its first write, after the command has finished reading.
func OpenCommandDatabase(storage string) (*sql.DB, error) {
	storage, err := filepath.Abs(storage)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(storage, "data.db")
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", databaseDSN(url.URL{Scheme: "file", Path: path}, "deferred"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	return db, nil
}

// addedColumns are columns added to existing tables after their CREATE
// TABLE statement was first released. They are not in the schema's CREATE
// statements, so new and old databases take the same path. Features append
// entries in release order.
var addedColumns = []struct{ table, column, ddl string }{
	{"go_station_sources", "profile", "TEXT NOT NULL DEFAULT ''"},
	// station-timezone: display time zone and location of a station.
	{"go_station_options", "timezone", "TEXT NOT NULL DEFAULT '' CHECK(length(timezone)<=64)"},
	{"go_station_options", "location", "TEXT NOT NULL DEFAULT '' CHECK(length(location)<=200)"},
	{"go_station_options", "country", "TEXT NOT NULL DEFAULT '' CHECK(country='' OR (length(country)=2 AND country=upper(country)))"},
	{"go_station_options", "latitude", "REAL NULL CHECK(latitude IS NULL OR latitude BETWEEN -90 AND 90)"},
	{"go_station_options", "longitude", "REAL NULL CHECK((latitude IS NULL)=(longitude IS NULL) AND (longitude IS NULL OR longitude BETWEEN -180 AND 180))"},
	// metadata-dynamics: metadata-only capture, the title log format, title
	// parsing options and the change flags of stored titles.
	{"go_station_options", "capture", "TEXT NOT NULL DEFAULT 'audio' CHECK(capture IN ('audio','metadata'))"},
	{"go_station_options", "metadata_log", "TEXT NOT NULL DEFAULT 'timestamps' CHECK(metadata_log IN ('timestamps','tracklist'))"},
	{"go_station_options", "title_order", "TEXT NOT NULL DEFAULT 'artist-title' CHECK(title_order IN ('artist-title','title-artist','auto'))"},
	{"go_station_options", "title_ignore", "TEXT NOT NULL DEFAULT '[]' CHECK(length(title_ignore)<=8192)"},
	{"metadata_logs", "no_title", "INTEGER NOT NULL DEFAULT 0"},
	{"metadata_logs", "flap", "INTEGER NOT NULL DEFAULT 0"},
	{"metadata_logs", "late", "INTEGER NOT NULL DEFAULT 0"},
	{"metadata_logs", "ignored", "INTEGER NOT NULL DEFAULT 0"},
	{"metadata_logs", "stream_url", "TEXT NOT NULL DEFAULT ''"},
	{"metadata_logs", "source", "TEXT NOT NULL DEFAULT ''"},
	{"go_metadata_coverage", "carried_id", "INTEGER NULL"},
	// track-stats: opt-in track play statistics and their counting rules.
	{"go_station_options", "track_stats", "INTEGER NOT NULL DEFAULT 0 CHECK(track_stats IN (0,1))"},
	{"go_station_options", "track_stats_strip", "INTEGER NOT NULL DEFAULT 1 CHECK(track_stats_strip IN (0,1))"},
	{"go_station_options", "track_stats_min_seconds", "INTEGER NOT NULL DEFAULT 60 CHECK(track_stats_min_seconds BETWEEN 0 AND 3600)"},
	{"go_station_options", "track_stats_ignore", "TEXT NOT NULL DEFAULT '[]' CHECK(length(track_stats_ignore)<=8192)"},
}

// migrateAddedColumns adds the missing addedColumns in one transaction.
func migrateAddedColumns(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range addedColumns {
		if err := addColumnIfMissing(ctx, tx, c.table, c.column, c.ddl); err != nil {
			return fmt.Errorf("add %s.%s: %w", c.table, c.column, err)
		}
	}
	return tx.Commit()
}

// addColumnIfMissing adds a column to a table of an older database; existing
// rows get the column's default. table and column are trusted constants.
func addColumnIfMissing(ctx context.Context, tx *sql.Tx, table, column, ddl string) error {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		if name == column {
			found = true
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if found {
		return nil
	}
	_, err = tx.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN "+column+" "+ddl)
	return err
}

// migrateDailyRules rebuilds the daily archive rule table of databases made
// before the "auto" format and the delete_recordings column existed; SQLite
// cannot change a CHECK constraint in place. Rules are kept.
func migrateDailyRules(ctx context.Context, db *sql.DB) error {
	var definition string
	if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='go_daily_archive_rules'`).Scan(&definition); err != nil {
		return err
	}
	if strings.Contains(definition, "'auto'") {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`ALTER TABLE go_daily_archive_rules RENAME TO go_daily_archive_rules_old`,
		`CREATE TABLE go_daily_archive_rules (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  enabled INTEGER NOT NULL CHECK(enabled IN (0,1)), upload INTEGER NOT NULL CHECK(upload IN (0,1)),
  item_prefix TEXT NOT NULL DEFAULT '', format TEXT NOT NULL CHECK(format IN ('auto','flac','original')),
  first_day TEXT NOT NULL, delete_after_verify INTEGER NOT NULL DEFAULT 0 CHECK(delete_after_verify IN (0,1)),
  rights_confirmed_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL,
  delete_recordings INTEGER NOT NULL DEFAULT 0 CHECK(delete_recordings IN (0,1))
)`,
		`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,delete_after_verify,rights_confirmed_at,updated_at)
			SELECT station_id,enabled,upload,item_prefix,format,first_day,delete_after_verify,rights_confirmed_at,updated_at FROM go_daily_archive_rules_old`,
		`DROP TABLE go_daily_archive_rules_old`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const schema = `
CREATE TABLE IF NOT EXISTS users (
  id INTEGER PRIMARY KEY AUTOINCREMENT, identifier TEXT UNIQUE NOT NULL,
  password_hash TEXT NOT NULL, salt TEXT NOT NULL, role TEXT DEFAULT 'admin',
  created_at TEXT NOT NULL, last_login TEXT
);
CREATE TABLE IF NOT EXISTS go_approved_users (
  user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS stations (
  id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, slug TEXT UNIQUE NOT NULL,
  stream_url TEXT NOT NULL, description TEXT DEFAULT '', mode TEXT DEFAULT 'bypass',
  transcode_codec TEXT DEFAULT 'opus', bitrate TEXT DEFAULT '96k',
  segment_minutes INTEGER DEFAULT 5, auto_start INTEGER DEFAULT 1,
  retention_days INTEGER DEFAULT 30, is_recording INTEGER DEFAULT 0, created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS segments (
  id INTEGER PRIMARY KEY AUTOINCREMENT, station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  filename TEXT NOT NULL, filepath TEXT NOT NULL, start_time TEXT NOT NULL, end_time TEXT,
  duration_sec REAL DEFAULT 0, size_bytes INTEGER DEFAULT 0, codec TEXT DEFAULT 'unknown',
  status TEXT DEFAULT 'completed', created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_segments_station_time ON segments(station_id,start_time);
CREATE INDEX IF NOT EXISTS idx_segments_filepath ON segments(filepath);
CREATE TABLE IF NOT EXISTS go_finalized_segments (
  segment_id INTEGER PRIMARY KEY REFERENCES segments(id) ON DELETE CASCADE,
  size_bytes INTEGER NOT NULL, mtime_ns INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS metadata_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT, station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  artist TEXT DEFAULT '', title TEXT DEFAULT '', raw_text TEXT NOT NULL,
  timestamp TEXT NOT NULL, timestamp_epoch REAL NOT NULL, duration_sec REAL DEFAULT 0, created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_meta_station_epoch ON metadata_logs(station_id,timestamp_epoch);
CREATE INDEX IF NOT EXISTS idx_meta_artist_title ON metadata_logs(artist,title);
CREATE TABLE IF NOT EXISTS go_metadata_coverage (
  id INTEGER PRIMARY KEY AUTOINCREMENT, station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  start_epoch REAL NOT NULL, end_epoch REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_metadata_coverage ON go_metadata_coverage(station_id,start_epoch,end_epoch);
CREATE TABLE IF NOT EXISTS export_jobs (
  id TEXT PRIMARY KEY, station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  title TEXT, start_time TEXT NOT NULL, end_time TEXT NOT NULL, format TEXT DEFAULT 'mp3',
  bitrate TEXT DEFAULT '192k', output_path TEXT, output_filename TEXT, file_size INTEGER DEFAULT 0,
  status TEXT DEFAULT 'pending', error_msg TEXT, created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_exports_created ON export_jobs(created_at DESC);
CREATE TABLE IF NOT EXISTS go_export_artifacts (
  job_id TEXT PRIMARY KEY REFERENCES export_jobs(id) ON DELETE CASCADE,
  sha256 TEXT NOT NULL, size_bytes INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS go_export_options (
  job_id TEXT PRIMARY KEY REFERENCES export_jobs(id) ON DELETE CASCADE,
  channels TEXT NOT NULL DEFAULT 'keep' CHECK(channels IN ('keep','mono','stereo')),
  sample_rate INTEGER NOT NULL DEFAULT 0 CHECK(sample_rate=0 OR sample_rate BETWEEN 8000 AND 192000),
  source_extension TEXT NOT NULL DEFAULT '' CHECK(source_extension IN ('','.mp3','.aac','.opus','.ogg','.flac'))
);
CREATE TABLE IF NOT EXISTS go_archive_jobs (
  id TEXT PRIMARY KEY, export_id TEXT NOT NULL REFERENCES export_jobs(id),
  item_id TEXT NOT NULL, filename TEXT NOT NULL, title TEXT NOT NULL, description TEXT NOT NULL,
  status TEXT NOT NULL, md5 TEXT NOT NULL DEFAULT '', size_bytes INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  UNIQUE(item_id,export_id), UNIQUE(item_id,filename)
);
CREATE TABLE IF NOT EXISTS go_archive_segment_jobs (
  id TEXT PRIMARY KEY, segment_id INTEGER NOT NULL REFERENCES go_finalized_segments(segment_id),
  item_id TEXT NOT NULL, filename TEXT NOT NULL, title TEXT NOT NULL, description TEXT NOT NULL,
  status TEXT NOT NULL, md5 TEXT NOT NULL DEFAULT '', size_bytes INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  UNIQUE(item_id,segment_id), UNIQUE(item_id,filename)
);
CREATE TABLE IF NOT EXISTS station_profiles (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  profile TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_station_sources (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  codec TEXT NOT NULL, bit_rate INTEGER NOT NULL DEFAULT 0, channels INTEGER NOT NULL DEFAULT 0,
  sample_rate INTEGER NOT NULL DEFAULT 0, decision TEXT NOT NULL, probed_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_salvaged_segments (
  segment_id INTEGER PRIMARY KEY REFERENCES segments(id) ON DELETE CASCADE,
  reason TEXT NOT NULL, created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_unindexable_segments (
  filepath TEXT PRIMARY KEY, station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  start_time TEXT NOT NULL, end_time TEXT NOT NULL, reason TEXT NOT NULL, attempts INTEGER NOT NULL,
  size_bytes INTEGER NOT NULL, mtime_ns INTEGER NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS go_unindexable_segments_station ON go_unindexable_segments(station_id, start_time);
CREATE TABLE IF NOT EXISTS go_transcript_jobs (
  id TEXT PRIMARY KEY, station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  start_time TEXT NOT NULL, end_time TEXT NOT NULL, language TEXT NOT NULL, engine TEXT NOT NULL,
  status TEXT NOT NULL, chunks_done INTEGER NOT NULL DEFAULT 0, chunks_total INTEGER NOT NULL,
  error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_transcript_status ON go_transcript_jobs(status,created_at);
CREATE TABLE IF NOT EXISTS go_transcript_lines (
  job_id TEXT NOT NULL REFERENCES go_transcript_jobs(id) ON DELETE CASCADE, seq INTEGER NOT NULL,
  start_epoch REAL NOT NULL, end_epoch REAL NOT NULL, text TEXT NOT NULL, PRIMARY KEY(job_id,seq)
);
CREATE TABLE IF NOT EXISTS go_retention_policies (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  enabled_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_retention_deletions (
  id INTEGER PRIMARY KEY AUTOINCREMENT, station_id INTEGER NOT NULL, filepath TEXT NOT NULL,
  start_time TEXT NOT NULL, end_time TEXT NOT NULL, size_bytes INTEGER NOT NULL DEFAULT 0,
  deleted_at TEXT NOT NULL, file_removed INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_go_retention_pending ON go_retention_deletions(file_removed);
CREATE INDEX IF NOT EXISTS idx_go_retention_path ON go_retention_deletions(filepath);
CREATE TABLE IF NOT EXISTS go_daily_archive_rules (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  enabled INTEGER NOT NULL CHECK(enabled IN (0,1)), upload INTEGER NOT NULL CHECK(upload IN (0,1)),
  item_prefix TEXT NOT NULL DEFAULT '', format TEXT NOT NULL CHECK(format IN ('auto','flac','original')),
  first_day TEXT NOT NULL, delete_after_verify INTEGER NOT NULL DEFAULT 0 CHECK(delete_after_verify IN (0,1)),
  rights_confirmed_at TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL,
  delete_recordings INTEGER NOT NULL DEFAULT 0 CHECK(delete_recordings IN (0,1))
);
CREATE TABLE IF NOT EXISTS go_daily_archive_days (
  station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE, day TEXT NOT NULL,
  status TEXT NOT NULL, error TEXT NOT NULL DEFAULT '', item_id TEXT NOT NULL DEFAULT '',
  recorded_seconds REAL NOT NULL DEFAULT 0, gap_count INTEGER NOT NULL DEFAULT 0, gap_seconds REAL NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL, PRIMARY KEY(station_id,day)
);
CREATE TABLE IF NOT EXISTS go_daily_archive_files (
  id TEXT PRIMARY KEY, station_id INTEGER NOT NULL, day TEXT NOT NULL, kind TEXT NOT NULL,
  item_id TEXT NOT NULL DEFAULT '', filename TEXT NOT NULL, path TEXT NOT NULL,
  sha256 TEXT NOT NULL, size_bytes INTEGER NOT NULL, title TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL, md5 TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  FOREIGN KEY(station_id,day) REFERENCES go_daily_archive_days(station_id,day) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS go_station_streams (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  parent_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  label TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_settings (
  key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_station_intents (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  desired INTEGER NOT NULL CHECK(desired IN (0,1)),
  last_attempt INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS share_tokens (
  id TEXT PRIMARY KEY, token_hash TEXT UNIQUE NOT NULL,
  export_id TEXT NOT NULL REFERENCES export_jobs(id) ON DELETE CASCADE,
  expires_at TEXT NOT NULL, created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_daily_share_tokens (
  id TEXT PRIMARY KEY, token_hash TEXT UNIQUE NOT NULL,
  daily_file_id TEXT NOT NULL REFERENCES go_daily_archive_files(id) ON DELETE CASCADE,
  expires_at TEXT NOT NULL, created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_daily_share_expires ON go_daily_share_tokens(expires_at);
CREATE TABLE IF NOT EXISTS go_station_options (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  user_agent TEXT NOT NULL DEFAULT '' CHECK(length(user_agent)<=256),
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_epg_sources (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  kind TEXT NOT NULL CHECK(kind IN ('jsonld','ics','html','xmltv','stream','hls_id3')),
  label TEXT NOT NULL DEFAULT '', url TEXT NOT NULL DEFAULT '', config TEXT NOT NULL DEFAULT '{}',
  user_agent TEXT NOT NULL DEFAULT '' CHECK(length(user_agent)<=256),
  enabled INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
  priority INTEGER NOT NULL DEFAULT 100 CHECK(priority BETWEEN 1 AND 1000),
  refresh_seconds INTEGER NOT NULL DEFAULT 0,
  declared INTEGER NOT NULL DEFAULT 0 CHECK(declared IN (0,1)),
  etag TEXT NOT NULL DEFAULT '', last_modified TEXT NOT NULL DEFAULT '', content_sha256 TEXT NOT NULL DEFAULT '',
  last_attempt TEXT NOT NULL DEFAULT '', last_success TEXT NOT NULL DEFAULT '', next_due TEXT NOT NULL DEFAULT '',
  failures INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '', last_count INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_epg_sources_due ON go_epg_sources(enabled,next_due);
CREATE INDEX IF NOT EXISTS idx_go_epg_sources_station ON go_epg_sources(station_id);
CREATE TABLE IF NOT EXISTS go_epg_programmes (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  source_id INTEGER REFERENCES go_epg_sources(id) ON DELETE SET NULL,
  source_kind TEXT NOT NULL, source_label TEXT NOT NULL DEFAULT '', priority INTEGER NOT NULL DEFAULT 100,
  external_id TEXT NOT NULL,
  title TEXT NOT NULL, subtitle TEXT NOT NULL DEFAULT '', description TEXT NOT NULL DEFAULT '',
  category TEXT NOT NULL DEFAULT '', url TEXT NOT NULL DEFAULT '',
  start_epoch REAL NOT NULL, end_epoch REAL NOT NULL, start_time TEXT NOT NULL, end_time TEXT NOT NULL,
  end_estimated INTEGER NOT NULL DEFAULT 0 CHECK(end_estimated IN (0,1)),
  observed INTEGER NOT NULL DEFAULT 0 CHECK(observed IN (0,1)),
  first_seen TEXT NOT NULL, updated_at TEXT NOT NULL,
  CHECK(end_epoch > start_epoch), UNIQUE(source_id,external_id)
);
CREATE INDEX IF NOT EXISTS idx_go_epg_programmes_station ON go_epg_programmes(station_id,start_epoch);
CREATE INDEX IF NOT EXISTS idx_go_epg_programmes_source ON go_epg_programmes(source_id,start_epoch);
CREATE TABLE IF NOT EXISTS go_epg_observations (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  source_id INTEGER NOT NULL REFERENCES go_epg_sources(id) ON DELETE CASCADE,
  at_epoch REAL NOT NULL, value TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_epg_observations ON go_epg_observations(source_id,at_epoch);
`
