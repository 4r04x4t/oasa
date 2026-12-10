package server

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"sync"
	"time"
)

// llmPartTarget marks the map-step results of long summaries and questions
// in go_llm_translation_cache (no new table): they are kept only until the
// run finishes, or for llmPartKeep if it never does.
const llmPartTarget = "part"

const llmPartKeep = 7 * 24 * time.Hour

// llmPartCache keeps the partial summaries and extracted passages of one
// run, so a run held by the Workers AI budget or a rate limit resumes after
// the chunks it already paid for. It implements llm.PartCache.
type llmPartCache struct {
	db       *sql.DB
	provider string
	model    string
	now      time.Time
	mu       sync.Mutex
	keys     []string
}

func (s *Server) newPartCache(provider, model string) *llmPartCache {
	return &llmPartCache{db: s.DB, provider: provider, model: model, now: s.clock()}
}

func (c *llmPartCache) GetPart(ctx context.Context, key string) (string, bool) {
	var text string
	err := c.db.QueryRowContext(ctx, `SELECT text FROM go_llm_translation_cache WHERE hash=? AND target=? AND provider=? AND model=?`,
		key, llmPartTarget, c.provider, c.model).Scan(&text)
	if err != nil {
		return "", false
	}
	c.remember(key)
	return text, true
}

func (c *llmPartCache) PutPart(ctx context.Context, key, text string) {
	// The part is kept even when the run is cancelled right after it.
	_, err := c.db.ExecContext(context.WithoutCancel(ctx), `INSERT INTO go_llm_translation_cache(hash,target,provider,model,text,created_at)
		VALUES(?,?,?,?,?,?) ON CONFLICT(hash,target,provider,model) DO UPDATE SET text=excluded.text,created_at=excluded.created_at`,
		key, llmPartTarget, c.provider, c.model, text, c.now.UTC().Format(time.RFC3339Nano))
	if err == nil {
		c.remember(key)
	}
}

func (c *llmPartCache) remember(key string) {
	c.mu.Lock()
	c.keys = append(c.keys, key)
	c.mu.Unlock()
}

// done removes the parts of a finished run.
func (c *llmPartCache) done(ctx context.Context) {
	c.mu.Lock()
	keys := c.keys
	c.keys = nil
	c.mu.Unlock()
	for _, key := range keys {
		_, _ = c.db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM go_llm_translation_cache WHERE hash=? AND target=? AND provider=? AND model=?`,
			key, llmPartTarget, c.provider, c.model)
	}
}

// pruneLLMParts removes the parts of runs that never finished.
func pruneLLMParts(ctx context.Context, db *sql.DB, now time.Time) error {
	rows, err := db.QueryContext(ctx, `SELECT hash,created_at FROM go_llm_translation_cache WHERE target=?`, llmPartTarget)
	if err != nil {
		return err
	}
	var old []string
	for rows.Next() {
		var hash, created string
		if err := rows.Scan(&hash, &created); err != nil {
			rows.Close()
			return err
		}
		if at, err := time.Parse(time.RFC3339Nano, created); err != nil || now.Sub(at) > llmPartKeep {
			old = append(old, hash)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, hash := range old {
		if _, err := db.ExecContext(ctx, `DELETE FROM go_llm_translation_cache WHERE target=? AND hash=?`, llmPartTarget, hash); err != nil {
			return err
		}
	}
	return nil
}

// unindexOlderLLMResults removes the search entries of the earlier results
// of the same kind, range and language as result id.
func unindexOlderLLMResults(ctx context.Context, tx *sql.Tx, kind, ref, lang string, id int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM go_llm_results WHERE kind=? AND ref=? AND lang=? AND id<>?`, kind, ref, lang, id)
	if err != nil {
		return err
	}
	var older []int64
	for rows.Next() {
		var other int64
		if err := rows.Scan(&other); err != nil {
			rows.Close()
			return err
		}
		older = append(older, other)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, other := range older {
		if err := deleteSearchDocs(ctx, tx, "llm", strconv.FormatInt(other, 10)); err != nil {
			return err
		}
	}
	return nil
}
