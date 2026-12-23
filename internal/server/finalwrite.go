package server

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"github.com/mattn/go-sqlite3"
)

// A queue looks at a claimed job again only when its worker starts. The
// writes that end a job therefore wait while another writer holds the
// database for longer than the busy timeout, instead of leaving the job
// marked as running, and its station busy, until the next start.

// finalWriteGrace is how long such a write goes on after its worker was
// stopped, so that shutdown stays bounded.
var finalWriteGrace = 10 * time.Second

// databaseLocked reports whether another writer held the database for longer
// than the busy timeout.
func databaseLocked(err error) bool {
	var busy sqlite3.Error
	return errors.As(err, &busy) && (busy.Code == sqlite3.ErrBusy || busy.Code == sqlite3.ErrLocked)
}

// whileLocked repeats write until it no longer fails because the database
// is locked, or ctx ends.
func whileLocked(ctx context.Context, write func() error) error {
	for waiting := false; ; waiting = true {
		err := write()
		if !databaseLocked(err) {
			return err
		}
		if !waiting {
			log.Printf("a job waits for another database write to end: %v", err)
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// execFinal executes the statement that stores how a job ended. A worker
// that was stopped still gets finalWriteGrace for it.
func (s *Server) execFinal(ctx context.Context, statement string, args ...any) error {
	last, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	grace := finalWriteGrace
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancel) })
	defer stop()
	return whileLocked(last, func() error {
		_, err := s.DB.ExecContext(last, statement, args...)
		return err
	})
}

// beginFinal starts the transaction that stores the result of a job. The
// database handle uses _txlock=immediate, so the transaction holds the write
// lock and its statements do not meet a locked database any more.
func (s *Server) beginFinal(ctx context.Context) (tx *sql.Tx, err error) {
	err = whileLocked(ctx, func() error {
		tx, err = s.DB.BeginTx(ctx, nil)
		return err
	})
	return tx, err
}
