package server

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"testing"
	"time"
)

const batchedLines = 30000

// batchedDeletionServer is a server with one station, 50 transcripts of 600
// lines each and their search index entries.
func batchedDeletionServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	backend, err := searchBackend(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Talk','talk','https://invalid.example','2026-01-01T00:00:00Z')`,
		`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i<49)
			INSERT INTO go_transcript_jobs(id,station_id,start_time,end_time,language,engine,status,chunks_done,chunks_total,created_at,updated_at)
			SELECT 'tr-'||i,1,'2026-01-01T00:00:00Z','2026-01-01T01:00:00Z','hu','local','completed',6,6,'2026-01-01T00:00:00Z','x' FROM c`,
		`WITH RECURSIVE c(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM c WHERE i<599)
			INSERT INTO go_transcript_lines(job_id,seq,start_epoch,end_epoch,text) SELECT j.id,c.i,c.i*6,c.i*6+6,'egy mondat '||c.i FROM go_transcript_jobs j,c`,
		`INSERT INTO go_search_docs(kind,ref,seq,station_id,start_epoch,end_epoch) SELECT 'transcript',job_id,seq,1,start_epoch,end_epoch FROM go_transcript_lines`,
		`INSERT INTO ` + backend + `(rowid,text) SELECT d.id,l.text FROM go_search_docs d JOIN go_transcript_lines l ON l.job_id=d.ref AND l.seq=d.seq`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%v\n%s", err, statement)
		}
	}
	return New(db, filepath.Join(dir, "recordings"), filepath.Join(dir, "exports"), false)
}

// partlyDone runs work and reports whether another connection ever saw the
// table while only some of its rows were gone, that is, whether the work
// was committed in more than one transaction.
func partlyDone(t *testing.T, s *Server, table string, work func() error) bool {
	t.Helper()
	reader, err := sql.Open("sqlite3", "file:"+filepath.Join(filepath.Dir(s.Recordings), "data.db")+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	rows := func() (n int) {
		if err := reader.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Error(err)
		}
		return n
	}
	if n := rows(); n != batchedLines {
		t.Fatalf("%s holds %d rows before the test", table, n)
	}
	done := make(chan error, 1)
	go func() { done <- work() }()
	seen := false
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			if n := rows(); n != 0 {
				t.Fatalf("%d rows of %s are left", n, table)
			}
			return seen
		default:
			if n := rows(); n > 0 && n < batchedLines {
				seen = true
			}
		}
	}
}

// The hourly cleanup of the search index holds the only write lock of the
// database. After a transcribed station is deleted it has a great deal to
// remove (27 s for a million lines), and every other write gives up after
// 5 s, so it must release the lock between batches.
func TestSearchIndexCleanupReleasesTheWriteLockBetweenBatches(t *testing.T) {
	s := batchedDeletionServer(t)
	if _, err := s.DB.Exec(`DELETE FROM go_transcript_jobs`); err != nil {
		t.Fatal(err)
	}
	if !partlyDone(t, s, "go_search_docs", func() error { return s.cleanupSearchIndex(context.Background()) }) {
		t.Errorf("%d orphaned entries were deleted in one write transaction", batchedLines)
	}
}

// A station deletion removes segments and titles in batches; its transcripts
// must not be left to the cascade of the last transaction.
func TestStationDeletionRemovesTranscriptLinesInBatches(t *testing.T) {
	s := batchedDeletionServer(t)
	op := &manageOp{ID: "op-batches", Kind: "station-delete", StationID: 1, Phase: "archive-history", Params: []byte(`{"slug":"talk"}`)}
	if !partlyDone(t, s, "go_transcript_lines", func() error {
		for {
			err := s.opStationDelete(context.Background(), op)
			var later retryLater
			if !errors.As(err, &later) {
				return err
			}
			time.Sleep(later.after)
		}
	}) {
		t.Errorf("%d transcript lines were deleted in one write transaction", batchedLines)
	}
}

// Indexing the titles of an existing archive takes minutes. Other writers
// (segment indexing, logins, job updates) wait at most 15 seconds for the
// write lock, so the catch-up has to let a waiting writer in after a batch or
// two, however slow the machine is.
func TestTitleCatchUpLetsAWaitingWriterInBetweenBatches(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const titles, waits, allowed = 80_000, 8, 3 * searchBatch
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,segment_minutes,created_at) VALUES(1,'Radio','radio','https://radio.example/live',5,'x');
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO metadata_logs(station_id,artist,title,raw_text,timestamp,timestamp_epoch,duration_sec,created_at)
		SELECT 1,'Artist '||(i%3000),'Song '||(i%9000),'Artist '||(i%3000)||' - Song '||(i%9000),'x',1700000000+i*180,180,'x' FROM n`, titles); err != nil {
		t.Fatal(err)
	}
	s := New(db, filepath.Join(dir, "recordings"), filepath.Join(dir, "exports"), false)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.indexTitles(ctx) }()
	defer func() { cancel(); <-done }()

	// A patient writer of its own, so that a long wait is measured and does
	// not end as "database is locked".
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, "data.db")}
	other, err := sql.Open("sqlite3", u.String()+"?_busy_timeout=120000&_journal_mode=WAL&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	docs := func(q interface{ QueryRow(string, ...any) *sql.Row }) (n int) {
		t.Helper()
		if err := q.QueryRow(`SELECT count(*) FROM go_search_docs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for docs(other) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	for i := 0; i < waits; i++ {
		before, asked := docs(other), time.Now()
		if before >= titles-allowed {
			break // the catch-up is nearly over: nothing left to wait for
		}
		tx, err := other.Begin()
		if err != nil {
			t.Fatal(err)
		}
		waited, after := time.Since(asked), docs(tx)
		if _, err := tx.Exec(`UPDATE stations SET is_recording=1 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if after-before > allowed {
			t.Fatalf("write %d waited %s while %d more titles were indexed; want at most %d", i+1, waited.Round(time.Millisecond), after-before, allowed)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
