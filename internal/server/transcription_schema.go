package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"onlineaudiostreamarchiver/internal/aibudget"
)

// transcriptionSchema holds the transcription-plus tables. The added columns
// of go_transcript_jobs are in addedColumns.
const transcriptionSchema = aibudget.Schema + `
CREATE TABLE IF NOT EXISTS go_transcript_line_confidence (
  job_id TEXT NOT NULL REFERENCES go_transcript_jobs(id) ON DELETE CASCADE, seq INTEGER NOT NULL,
  confidence REAL NOT NULL CHECK(confidence > 0 AND confidence <= 1), PRIMARY KEY(job_id,seq)
);
CREATE INDEX IF NOT EXISTS idx_go_transcript_jobs_range ON go_transcript_jobs(station_id,start_time);
CREATE TABLE IF NOT EXISTS go_transcribe_auto (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0,1)),
  mode TEXT NOT NULL DEFAULT 'speech' CHECK(mode IN ('programmes','speech','all')),
  titles TEXT NOT NULL DEFAULT '[]' CHECK(length(titles)<=8192),
  categories TEXT NOT NULL DEFAULT '[]' CHECK(length(categories)<=8192),
  window_start INTEGER NOT NULL DEFAULT 0 CHECK(window_start BETWEEN 0 AND 1439),
  window_end INTEGER NOT NULL DEFAULT 0 CHECK(window_end BETWEEN 0 AND 1439),
  language TEXT NOT NULL DEFAULT 'auto',
  planned_until TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS go_search_docs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL CHECK(kind IN ('transcript','track','programme','llm')),
  ref TEXT NOT NULL, seq INTEGER NOT NULL DEFAULT 0,
  station_id INTEGER NOT NULL, start_epoch REAL NOT NULL, end_epoch REAL NOT NULL,
  UNIQUE(kind,ref,seq)
);
CREATE INDEX IF NOT EXISTS idx_go_search_docs_station ON go_search_docs(station_id,start_epoch);
CREATE TABLE IF NOT EXISTS go_search_state (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

// The full-text index is FTS5 when SQLite has it (build with the
// sqlite_fts5 tag, as the Dockerfiles and install.sh do) and FTS4 otherwise;
// FTS4 is always compiled into the SQLite driver. Each backend has its own
// table, so switching binaries rebuilds the index instead of failing.
const (
	searchFTS5 = "go_search_fts5"
	searchFTS4 = "go_search_fts4"
)

func migrateTranscriptionPlus(ctx context.Context, db *sql.DB) error {
	if err := upgradeSearchKinds(ctx, db); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, transcriptionSchema); err != nil {
		return err
	}
	// The module list decides, not the error of CREATE VIRTUAL TABLE: on a
	// table made by a binary with FTS5, IF NOT EXISTS succeeds without it.
	var modules int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_module_list WHERE name='fts5'`).Scan(&modules); err != nil {
		return fmt.Errorf("full-text index: %w", err)
	}
	backend, create := searchFTS5, ` USING fts5(text, tokenize='unicode61 remove_diacritics 2')`
	if modules == 0 {
		backend, create = searchFTS4, ` USING fts4(text, tokenize=unicode61 "remove_diacritics=2")`
	}
	if _, err := db.ExecContext(ctx, `CREATE VIRTUAL TABLE IF NOT EXISTS `+backend+create); err != nil {
		return fmt.Errorf("full-text index: %w", err)
	}
	var previous string
	err := db.QueryRowContext(ctx, `SELECT value FROM go_search_state WHERE key='backend'`).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if previous == backend {
		return nil
	}
	// A new or different backend: index everything again.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range []string{`DELETE FROM go_search_docs`, `DELETE FROM ` + backend,
		`DELETE FROM go_search_state WHERE key!='backend'`} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_search_state(key,value) VALUES('backend',?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, backend); err != nil {
		return err
	}
	return tx.Commit()
}

// searchBackend returns the full-text table in use.
func searchBackend(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (string, error) {
	var backend string
	if err := q.QueryRowContext(ctx, `SELECT value FROM go_search_state WHERE key='backend'`).Scan(&backend); err != nil {
		return "", err
	}
	if backend != searchFTS5 && backend != searchFTS4 {
		return "", errors.New("unknown full-text index")
	}
	return backend, nil
}
