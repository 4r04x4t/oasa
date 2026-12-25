// Package server provides the authenticated Go archiver application.
package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/observer"
	"onlineaudiostreamarchiver/internal/trackstats"
)

// Another program on the server can stall the disk for many seconds, and a
// commit syncs it. A write therefore waits busyTimeout (in milliseconds) for
// another one, and the recorders, the web interface and the background
// workers have enough connections not to queue for one behind the writers.
const (
	busyTimeout         = "15000"
	databaseConnections = 10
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
	dsn := u.String() + "?_busy_timeout=" + busyTimeout + "&_foreign_keys=on&_journal_mode=WAL&_synchronous=FULL&_txlock=immediate"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(databaseConnections)
	db.SetMaxIdleConns(databaseConnections)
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
	if err := migrateTranscriptionPlus(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	if err := migrateLLM(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	if err := migrateDailyArchiveUpdates(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	if err := migrateDailyFirstDay(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	// usage-caps: counters, alert state, storage blocks and reconciliation.
	if _, err := db.ExecContext(ctx, usageSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize database: %w", err)
	}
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
	// transcription-plus: automatic jobs, the model, and holds for the daily
	// Workers AI budget or a busy provider.
	{"go_transcript_jobs", "origin", "TEXT NOT NULL DEFAULT 'manual' CHECK(origin IN ('manual','auto'))"},
	{"go_transcript_jobs", "model", "TEXT NOT NULL DEFAULT ''"},
	{"go_transcript_jobs", "hold_until", "TEXT NOT NULL DEFAULT ''"},
	{"go_transcript_jobs", "hold_reason", "TEXT NOT NULL DEFAULT ''"},
	// storage-destinations: private copies (S3, FTP) chosen per daily rule,
	// comma-separated.
	{"go_daily_archive_rules", "destinations", "TEXT NOT NULL DEFAULT ''"},
	// archiveorg-autoupdate: hourly uploads, later additions, description
	// updates, revisions and the Archive.org pacing state of every job.
	{"go_daily_archive_rules", "period", "TEXT NOT NULL DEFAULT 'day' CHECK(period IN ('day','hour'))"},
	{"go_daily_archive_rules", "update_metadata", "INTEGER NOT NULL DEFAULT 0 CHECK(update_metadata IN (0,1))"},
	{"go_daily_archive_rules", "late_transcripts", "INTEGER NOT NULL DEFAULT 0 CHECK(late_transcripts IN (0,1))"},
	{"go_daily_archive_rules", "late_audio", "INTEGER NOT NULL DEFAULT 0 CHECK(late_audio IN (0,1))"},
	{"go_daily_archive_rules", "skip_partial", "INTEGER NOT NULL DEFAULT 0 CHECK(skip_partial IN (0,1))"},
	{"go_daily_archive_days", "late_until", "TEXT NOT NULL DEFAULT ''"},
	{"go_daily_archive_days", "update_error", "TEXT NOT NULL DEFAULT ''"},
	{"go_daily_archive_days", "overlaps", "TEXT NOT NULL DEFAULT ''"},
	{"go_daily_archive_files", "part", "TEXT NOT NULL DEFAULT 'day'"},
	{"go_daily_archive_files", "revision", "INTEGER NOT NULL DEFAULT 1"},
	{"go_daily_archive_files", "metadata_sha256", "TEXT NOT NULL DEFAULT ''"},
	{"go_daily_archive_files", "duplicate_of", "TEXT NOT NULL DEFAULT ''"},
	{"go_daily_archive_files", "duplicate_md5", "INTEGER NOT NULL DEFAULT 0"},
	{"go_daily_archive_files", "derive", "INTEGER NOT NULL DEFAULT 1"},
	{"go_daily_archive_files", "attempts", "INTEGER NOT NULL DEFAULT 0"},
	{"go_daily_archive_files", "next_attempt_at", "TEXT NOT NULL DEFAULT ''"},
	{"go_daily_archive_files", "next_check_at", "TEXT NOT NULL DEFAULT ''"},
	{"go_daily_archive_files", "staged_at", "TEXT NOT NULL DEFAULT ''"},
	{"go_archive_jobs", "attempts", "INTEGER NOT NULL DEFAULT 0"},
	{"go_archive_jobs", "next_attempt_at", "TEXT NOT NULL DEFAULT ''"},
	{"go_archive_jobs", "next_check_at", "TEXT NOT NULL DEFAULT ''"},
	{"go_archive_jobs", "staged_at", "TEXT NOT NULL DEFAULT ''"},
	{"go_archive_jobs", "duplicate_of", "TEXT NOT NULL DEFAULT ''"},
	{"go_archive_segment_jobs", "attempts", "INTEGER NOT NULL DEFAULT 0"},
	{"go_archive_segment_jobs", "next_attempt_at", "TEXT NOT NULL DEFAULT ''"},
	{"go_archive_segment_jobs", "next_check_at", "TEXT NOT NULL DEFAULT ''"},
	{"go_archive_segment_jobs", "staged_at", "TEXT NOT NULL DEFAULT ''"},
	{"go_archive_segment_jobs", "duplicate_of", "TEXT NOT NULL DEFAULT ''"},
	// archive-indexes: upload the day metadata files and the station index
	// wherever the rule uploads.
	{"go_daily_archive_rules", "upload_indexes", "INTEGER NOT NULL DEFAULT 1 CHECK(upload_indexes IN (0,1))"},
	// backups-offload: why a recording was deleted (retention, daily,
	// manual, moved, offload) and the operation that deleted it.
	{"go_retention_deletions", "reason", "TEXT NOT NULL DEFAULT 'retention'"},
	{"go_retention_deletions", "op_id", "TEXT NOT NULL DEFAULT ''"},
	{"go_segment_offloads", "removal_origin", "TEXT NOT NULL DEFAULT ''"},
	{"go_segment_offloads", "removal_previous", "TEXT NOT NULL DEFAULT ''"},
	// archive-management: a day title set by an admin; renderDay and the
	// Archive.org metadata use it instead of the generated title.
	{"go_daily_archive_days", "title_override", "TEXT NOT NULL DEFAULT ''"},
	// archiveorg-dashboard: bytes sent per Archive.org PUT (uploaded today
	// and in the last 30 days) and the automatic upload of finished clips.
	{"go_archive_puts", "size_bytes", "INTEGER NOT NULL DEFAULT 0"},
	{"go_daily_archive_rules", "upload_clips", "INTEGER NOT NULL DEFAULT 0 CHECK(upload_clips IN (0,1))"},
	// usage-caps: a station's own storage cap and action ("" uses the global
	// action) and its monthly incoming data cap; 0 means no cap.
	{"go_station_options", "storage_cap_bytes", "INTEGER NOT NULL DEFAULT 0 CHECK(storage_cap_bytes>=0)"},
	{"go_station_options", "storage_cap_action", "TEXT NOT NULL DEFAULT '' CHECK(storage_cap_action IN ('','stop','delete-oldest','offload'))"},
	{"go_station_options", "data_cap_in_bytes", "INTEGER NOT NULL DEFAULT 0 CHECK(data_cap_in_bytes>=0)"},
	{"go_daily_archive_parts", "layout_proof_v1", "TEXT NOT NULL DEFAULT ''"},
	// The refresh that last produced a programme; updated_at says when the
	// programme last changed.
	{"go_epg_programmes", "refresh_pass", "TEXT NOT NULL DEFAULT ''"},
	// An administrator retried a day that had failed because recordings are
	// missing on this server: the rest of the day is archived.
	{"go_daily_archive_days", "accept_missing", "INTEGER NOT NULL DEFAULT 0 CHECK(accept_missing IN (0,1))"},
	// A clip queued by the rule's upload_clips, not published by hand: it needs
	// the rule's current rights confirmation until it is sent.
	{"go_archive_jobs", "automatic", "INTEGER NOT NULL DEFAULT 0 CHECK(automatic IN (0,1))"},
	// The encoder choices of the station form's formats (recorder.Sound).
	{"go_station_options", "rate_mode", "TEXT NOT NULL DEFAULT '' CHECK(rate_mode IN ('','vbr','cbr'))"},
	{"go_station_options", "channels", "TEXT NOT NULL DEFAULT '' CHECK(channels IN ('','mono','stereo'))"},
	{"go_station_options", "sample_rate", "INTEGER NOT NULL DEFAULT 0 CHECK(sample_rate BETWEEN 0 AND 192000)"},
	{"go_station_options", "effort", "TEXT NOT NULL DEFAULT '' CHECK(effort IN ('','low','high'))"},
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

// migrateDailyArchiveUpdates numbers duplicate daily file names as
// revisions (only once, before the unique index exists) and creates the
// indexes that use the added columns. No row is deleted.
func migrateDailyArchiveUpdates(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var indexed int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_go_daily_files_revision'`).Scan(&indexed); err != nil {
		return err
	}
	if indexed == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_files SET revision=(SELECT count(*) FROM go_daily_archive_files f2
			WHERE f2.station_id=go_daily_archive_files.station_id AND f2.day=go_daily_archive_files.day AND f2.filename=go_daily_archive_files.filename
			AND (f2.created_at<go_daily_archive_files.created_at OR (f2.created_at=go_daily_archive_files.created_at AND f2.id<=go_daily_archive_files.id)))`); err != nil {
			return err
		}
	}
	for _, statement := range []string{
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_go_daily_files_revision ON go_daily_archive_files(station_id,day,filename,revision)`,
		`CREATE INDEX IF NOT EXISTS idx_go_daily_files_day ON go_daily_archive_files(station_id,day,status)`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// migrateDailyFirstDay moves the first day of uploading rules to the start
// of their unbroken run of scheduled days, once. Earlier versions ignored a
// first day moved back before days already scheduled; without this, the
// update would publish those older days without anyone asking for it now.
func migrateDailyFirstDay(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const key = "daily_first_day_aligned"
	if done, err := getMeta(ctx, tx, key); err != nil || done != "" {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_rules SET first_day=a.day FROM (
		SELECT d.station_id,max(d.day) AS day FROM go_daily_archive_days d WHERE NOT EXISTS (SELECT 1 FROM go_daily_archive_days p
			WHERE p.station_id=d.station_id AND p.day=date(d.day,'-1 day')) GROUP BY d.station_id) a
		WHERE a.station_id=go_daily_archive_rules.station_id AND go_daily_archive_rules.upload=1 AND go_daily_archive_rules.first_day<a.day`)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err == nil && n > 0 {
		log.Printf("daily archive: the first day of %d uploading rules is now the first day that was really scheduled", n)
	}
	if err := setMeta(ctx, tx, key, "1", time.Now()); err != nil {
		return err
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
-- Ends with the rowid, so it gives the newest segment of a station (health, liveness).
CREATE INDEX IF NOT EXISTS idx_segments_station ON segments(station_id);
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
CREATE TABLE IF NOT EXISTS go_export_publish (
  job_id TEXT PRIMARY KEY REFERENCES export_jobs(id) ON DELETE CASCADE,
  item_id TEXT NOT NULL, title TEXT NOT NULL, description TEXT NOT NULL,
  rights_confirmed_at TEXT NOT NULL CHECK(rights_confirmed_at<>'')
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
CREATE TABLE IF NOT EXISTS go_daily_archive_parts (
  station_id INTEGER NOT NULL, day TEXT NOT NULL, part TEXT NOT NULL,
  window_start TEXT NOT NULL, window_end TEXT NOT NULL, status TEXT NOT NULL,
  layout TEXT NOT NULL DEFAULT '', recorded_seconds REAL NOT NULL DEFAULT 0, gap_count INTEGER NOT NULL DEFAULT 0,
  gap_seconds REAL NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', detected_at TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL, PRIMARY KEY(station_id,day,part),
  FOREIGN KEY(station_id,day) REFERENCES go_daily_archive_days(station_id,day) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_go_daily_parts_status ON go_daily_archive_parts(status,station_id,day);
CREATE TABLE IF NOT EXISTS go_daily_source_cleanup_cursor (
  id INTEGER PRIMARY KEY CHECK(id=1), last_segment_id INTEGER NOT NULL DEFAULT 0 CHECK(last_segment_id>=0),
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_daily_archive_metadata (
  station_id INTEGER NOT NULL, day TEXT NOT NULL, item_id TEXT NOT NULL,
  desired_json TEXT NOT NULL DEFAULT '', desired_sha256 TEXT NOT NULL DEFAULT '', desired_at TEXT NOT NULL DEFAULT '',
  published_sha256 TEXT NOT NULL DEFAULT '', published_at TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL CHECK(status IN ('init','current','pending','writing','failed','held')),
  forced INTEGER NOT NULL DEFAULT 0 CHECK(forced IN (0,1)), refresh_requested_at TEXT NOT NULL DEFAULT '',
  attempts INTEGER NOT NULL DEFAULT 0, next_attempt_at TEXT NOT NULL DEFAULT '', task_id TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL, PRIMARY KEY(station_id,day),
  FOREIGN KEY(station_id,day) REFERENCES go_daily_archive_days(station_id,day) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_go_daily_metadata_status ON go_daily_archive_metadata(status,next_attempt_at);
CREATE TABLE IF NOT EXISTS go_archive_metadata_writes (
  id INTEGER PRIMARY KEY AUTOINCREMENT, item_id TEXT NOT NULL, sha256 TEXT NOT NULL, written_at TEXT NOT NULL, outcome TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_archive_metadata_writes_at ON go_archive_metadata_writes(written_at);
CREATE TABLE IF NOT EXISTS go_archive_puts (
  id INTEGER PRIMARY KEY AUTOINCREMENT, item_id TEXT NOT NULL, filename TEXT NOT NULL, sent_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_archive_puts_at ON go_archive_puts(sent_at);
CREATE TABLE IF NOT EXISTS go_archive_queue_state (
  id INTEGER PRIMARY KEY CHECK(id=1), paused_reason TEXT NOT NULL DEFAULT '', paused_at TEXT NOT NULL DEFAULT '',
  key_fingerprint TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_telegram_rights_requests (
  station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE, user_id INTEGER NOT NULL,
  chat_id INTEGER NOT NULL, requested_at TEXT NOT NULL, PRIMARY KEY(station_id,user_id)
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
CREATE TABLE IF NOT EXISTS go_destination_uploads (
  id TEXT PRIMARY KEY, destination TEXT NOT NULL, source_kind TEXT NOT NULL, source_id TEXT NOT NULL,
  station_id INTEGER NOT NULL, day TEXT NOT NULL DEFAULT '', remote_key TEXT NOT NULL, path TEXT NOT NULL,
  sha256 TEXT NOT NULL DEFAULT '', md5 TEXT NOT NULL DEFAULT '', size_bytes INTEGER NOT NULL DEFAULT 0,
  expected_etag TEXT NOT NULL DEFAULT '', multipart_id TEXT NOT NULL DEFAULT '', verify_grade TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL, delete_local INTEGER NOT NULL DEFAULT 0 CHECK(delete_local IN (0,1)),
  local_state TEXT NOT NULL DEFAULT 'kept', attempts INTEGER NOT NULL DEFAULT 0, next_attempt_at TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '', requested_by INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL, verified_at TEXT NOT NULL DEFAULT '', deleted_at TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_go_destination_active ON go_destination_uploads(destination,remote_key)
  WHERE status NOT IN ('failed','deleted','superseded');
CREATE INDEX IF NOT EXISTS idx_go_destination_queue ON go_destination_uploads(status,next_attempt_at);
CREATE INDEX IF NOT EXISTS idx_go_destination_source ON go_destination_uploads(source_kind,source_id);
CREATE INDEX IF NOT EXISTS idx_go_destination_day ON go_destination_uploads(station_id,day) WHERE day!='';
CREATE TABLE IF NOT EXISTS go_archive_indexes (
  station_id INTEGER PRIMARY KEY, sha256 TEXT NOT NULL DEFAULT '', changed_at TEXT NOT NULL DEFAULT '',
  written_at TEXT NOT NULL DEFAULT '', uploaded_day TEXT NOT NULL DEFAULT '', uploaded_sha256 TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS go_archive_index_files (
  id TEXT PRIMARY KEY, station_id INTEGER NOT NULL, item_id TEXT NOT NULL DEFAULT '', filename TEXT NOT NULL, path TEXT NOT NULL,
  sha256 TEXT NOT NULL, size_bytes INTEGER NOT NULL, md5 TEXT NOT NULL DEFAULT '', title TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, error TEXT NOT NULL DEFAULT '', revision INTEGER NOT NULL DEFAULT 1,
  attempts INTEGER NOT NULL DEFAULT 0, next_attempt_at TEXT NOT NULL DEFAULT '', next_check_at TEXT NOT NULL DEFAULT '',
  staged_at TEXT NOT NULL DEFAULT '', duplicate_of TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  UNIQUE(station_id,filename,revision)
);
CREATE INDEX IF NOT EXISTS idx_go_archive_index_files_status ON go_archive_index_files(status,next_attempt_at);
CREATE TABLE IF NOT EXISTS go_backups (
  id INTEGER PRIMARY KEY AUTOINCREMENT, destination TEXT NOT NULL, object_key TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL CHECK(status IN ('requested','running','verified','skipped','failed','pruned','restored')),
  size_bytes INTEGER NOT NULL DEFAULT 0, db_bytes INTEGER NOT NULL DEFAULT 0, db_sha256 TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '', requested_by TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_backups_status ON go_backups(status,created_at);
CREATE TABLE IF NOT EXISTS go_segment_offloads (
  segment_id INTEGER PRIMARY KEY REFERENCES segments(id) ON DELETE CASCADE,
  destination TEXT NOT NULL, object_key TEXT NOT NULL, size_bytes INTEGER NOT NULL, sha256 TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL CHECK(status IN ('pending','verified','failed')),
  local_state TEXT NOT NULL DEFAULT 'present' CHECK(local_state IN ('present','removing','removed','hydrated')),
  removal_origin TEXT NOT NULL DEFAULT '', removal_previous TEXT NOT NULL DEFAULT '',
  verify_grade TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0, next_attempt_at TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, uploaded_at TEXT NOT NULL DEFAULT '', local_changed_at TEXT NOT NULL DEFAULT '',
  UNIQUE(destination,object_key)
);
CREATE INDEX IF NOT EXISTS idx_go_offload_status ON go_segment_offloads(status,next_attempt_at);
CREATE INDEX IF NOT EXISTS idx_go_offload_local ON go_segment_offloads(local_state,local_changed_at);
CREATE TABLE IF NOT EXISTS go_offload_remote_deletions (
  id INTEGER PRIMARY KEY AUTOINCREMENT, destination TEXT NOT NULL, object_key TEXT NOT NULL, station_id INTEGER NOT NULL,
  size_bytes INTEGER NOT NULL DEFAULT 0, reason TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('pending','kept','deleted','failed')),
  attempts INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_offload_remote_pending ON go_offload_remote_deletions(state);
CREATE INDEX IF NOT EXISTS idx_go_offload_remote_key ON go_offload_remote_deletions(object_key,state);
CREATE TABLE IF NOT EXISTS go_offload_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS go_manage_ops (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL CHECK(kind IN ('clip-delete','day-delete','range-delete','range-reassign','range-offload','station-rename','station-delete')),
  station_id INTEGER, target TEXT NOT NULL DEFAULT '', params TEXT NOT NULL DEFAULT '{}',
  status TEXT NOT NULL CHECK(status IN ('awaiting_confirmation','pending','running','failed','completed','cancelled')),
  phase TEXT NOT NULL DEFAULT '', progress TEXT NOT NULL DEFAULT '{}', error TEXT NOT NULL DEFAULT '',
  actor_kind TEXT NOT NULL CHECK(actor_kind IN ('web','telegram','cli','system')), actor TEXT NOT NULL,
  chat_id INTEGER NOT NULL DEFAULT 0, after TEXT NOT NULL DEFAULT '', expires_at TEXT NOT NULL DEFAULT '',
  not_before TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_manage_ops_status ON go_manage_ops(status,created_at);
CREATE TABLE IF NOT EXISTS go_station_maintenance (
  station_id INTEGER PRIMARY KEY, op_id TEXT NOT NULL, since TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_audit_log (
  id INTEGER PRIMARY KEY AUTOINCREMENT, at TEXT NOT NULL,
  actor_kind TEXT NOT NULL CHECK(actor_kind IN ('web','telegram','cli','system')), actor TEXT NOT NULL,
  action TEXT NOT NULL, object_kind TEXT NOT NULL, object_id TEXT NOT NULL, op_id TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL CHECK(outcome IN ('requested','confirmed','completed','failed','cancelled','refused')),
  details TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX IF NOT EXISTS idx_go_audit_at ON go_audit_log(at);
`
