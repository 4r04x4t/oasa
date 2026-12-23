package server

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// llmSchema holds the llm-summaries-translation tables. Results live in
// data.db, so backups of the data include them.
const llmSchema = `
CREATE TABLE IF NOT EXISTS go_llm_results (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL CHECK(kind IN ('summary','translation','answer')),
  ref TEXT NOT NULL CHECK(length(ref)<=128),
  station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  lang TEXT NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL, prompt_version TEXT NOT NULL,
  text TEXT NOT NULL, tokens_in INTEGER NOT NULL DEFAULT 0, tokens_out INTEGER NOT NULL DEFAULT 0,
  neurons REAL NOT NULL DEFAULT 0, created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_llm_results_ref ON go_llm_results(kind,ref,lang,created_at);
CREATE INDEX IF NOT EXISTS idx_go_llm_results_station ON go_llm_results(station_id,created_at);
CREATE TABLE IF NOT EXISTS go_llm_translation_cache (
  hash TEXT NOT NULL, target TEXT NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL,
  text TEXT NOT NULL, created_at TEXT NOT NULL, PRIMARY KEY(hash,target,provider,model)
);
CREATE TABLE IF NOT EXISTS go_llm_jobs (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL CHECK(kind IN ('summary','translation','answer')),
  ref TEXT NOT NULL CHECK(length(ref)<=128),
  station_id INTEGER NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
  lang TEXT NOT NULL, question TEXT NOT NULL DEFAULT '' CHECK(length(question)<=1000),
  origin TEXT NOT NULL DEFAULT 'manual' CHECK(origin IN ('manual','auto')),
  chat_id INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','running','completed','failed')),
  result_id INTEGER NULL, provider TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
  hold_until TEXT NOT NULL DEFAULT '', hold_reason TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_go_llm_jobs_status ON go_llm_jobs(status,created_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_go_llm_jobs_active ON go_llm_jobs(kind,ref,lang)
  WHERE status IN ('pending','running') AND kind<>'answer';
CREATE INDEX IF NOT EXISTS idx_go_llm_jobs_ref ON go_llm_jobs(ref);
CREATE TABLE IF NOT EXISTS go_llm_auto (
  station_id INTEGER PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
  summarize_day INTEGER NOT NULL DEFAULT 0 CHECK(summarize_day IN (0,1)),
  translate_to TEXT NOT NULL DEFAULT '' CHECK(length(translate_to)<=200),
  summary_language TEXT NOT NULL DEFAULT '',
  in_notes INTEGER NOT NULL DEFAULT 0 CHECK(in_notes IN (0,1)),
  done_until TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL
);
`

func migrateLLM(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, llmSchema)
	return err
}

// upgradeSearchKinds lets the search index hold LLM results (kind 'llm').
// The index is derived data: an index created before this kind existed is
// dropped and rebuilt from its sources.
func upgradeSearchKinds(ctx context.Context, db *sql.DB) error {
	var definition string
	err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='go_search_docs'`).Scan(&definition)
	if errors.Is(err, sql.ErrNoRows) || err == nil && strings.Contains(definition, "'llm'") {
		return nil
	}
	if err != nil {
		return err
	}
	for _, statement := range []string{`DROP TABLE IF EXISTS go_search_docs`, `DROP TABLE IF EXISTS ` + searchFTS5,
		`DROP TABLE IF EXISTS ` + searchFTS4, `DELETE FROM go_search_state`} {
		if _, err := db.ExecContext(ctx, statement); err != nil && !strings.Contains(err.Error(), "no such") {
			return err
		}
	}
	return nil
}
