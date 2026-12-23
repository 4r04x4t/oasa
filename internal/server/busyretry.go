package server

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/mattn/go-sqlite3"
)

// DatabaseBusy reports whether err means that another writer held the
// database lock for longer than the busy timeout, so that a later attempt
// may succeed.
func DatabaseBusy(err error) bool {
	var sqliteErr sqlite3.Error
	return errors.As(err, &sqliteErr) && (sqliteErr.Code == sqlite3.ErrBusy || sqliteErr.Code == sqlite3.ErrLocked)
}

// execRetry executes a statement and repeats it while the database is
// locked, until ctx ends. Queue workers reset interrupted jobs with it when
// they start, at the same moment as long index maintenance.
func (s *Server) execRetry(ctx context.Context, statement string, args ...any) error {
	for waiting := false; ; waiting = true {
		_, err := s.DB.ExecContext(ctx, statement, args...)
		if !DatabaseBusy(err) {
			return err
		}
		if !waiting {
			log.Printf("waiting for another database write to end: %v", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
