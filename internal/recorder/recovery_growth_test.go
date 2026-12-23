package recorder

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

// recoveryQueries counts the queries sent to SQLite and keeps the plan steps
// that read a whole table, a whole index or all segments of a station.
type recoveryQueries struct {
	mu    sync.Mutex
	n     int
	reads []string
}

type recoveryCountingConn struct {
	*sqlite3.SQLiteConn
	q *recoveryQueries
}

func (c *recoveryCountingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.q.mu.Lock()
	defer c.q.mu.Unlock()
	c.q.n++
	if rows, err := c.SQLiteConn.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args); err == nil {
		row := make([]driver.Value, len(rows.Columns()))
		for rows.Next(row) == nil {
			step, _ := row[len(row)-1].(string)
			if strings.HasPrefix(step, "SCAN ") && !strings.HasPrefix(step, "SCAN sqlite_") || strings.HasSuffix(step, "(station_id=?)") {
				c.q.reads = append(c.q.reads, step+" in "+strings.Join(strings.Fields(query), " "))
			}
		}
		rows.Close()
	}
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

type recoveryCountingConnector struct {
	dsn string
	q   *recoveryQueries
}

func (c recoveryCountingConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := (&sqlite3.SQLiteDriver{}).Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &recoveryCountingConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), q: c.q}, nil
}

func (c recoveryCountingConnector) Driver() driver.Driver { return &sqlite3.SQLiteDriver{} }

// Manager.Start records nothing until Worker.Recover has returned, so the
// audio broadcast meanwhile is lost at every start. Recovery of runs that are
// already indexed and finalized must therefore stay cheap: a fixed number of
// queries for each run directory, not one or more for every segment ever
// recorded, and none that reads the whole archive index.
func TestRecoveryOfFinalizedRunsDoesNotQueryEverySegment(t *testing.T) {
	root := t.TempDir()
	queries := &recoveryQueries{}
	db := sql.OpenDB(recoveryCountingConnector{dsn: filepath.Join(root, "index.db"), q: queries})
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE segments (id INTEGER PRIMARY KEY, station_id INTEGER, filename TEXT, filepath TEXT,
		start_time TEXT, end_time TEXT, duration_sec REAL, size_bytes INTEGER, codec TEXT, status TEXT, created_at TEXT);
		CREATE INDEX idx_segments_station_time ON segments(station_id,start_time);
		CREATE INDEX idx_segments_filepath ON segments(filepath);
		CREATE TABLE go_finalized_segments(segment_id INTEGER PRIMARY KEY,size_bytes INTEGER,mtime_ns INTEGER);
		CREATE TABLE go_salvaged_segments(segment_id INTEGER PRIMARY KEY,reason TEXT,created_at TEXT);
		CREATE TABLE go_segment_offloads(segment_id INTEGER PRIMARY KEY, local_state TEXT);
		CREATE TABLE go_retention_deletions(id INTEGER PRIMARY KEY, station_id INTEGER, filepath TEXT, file_removed INTEGER);
		CREATE INDEX idx_go_retention_path ON go_retention_deletions(filepath)`); err != nil {
		t.Fatal(err)
	}
	const runs, perRun = 3, 288
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for r := 0; r < runs; r++ {
		dir := filepath.Join(root, "station", fmt.Sprintf("run-%d", r))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		anchor := stamp.Add(time.Duration(r) * 24 * time.Hour)
		var manifest strings.Builder
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < perRun; i++ {
			name := fmt.Sprintf("segment-%09d.mp3", i)
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte("audio"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			start := anchor.Add(time.Duration(i) * 5 * time.Minute)
			result, err := tx.Exec(`INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
				VALUES(1,?,?,?,?,300,5,'mp3','completed','x')`, name, path, start.Format(time.RFC3339Nano), start.Add(5*time.Minute).Format(time.RFC3339Nano))
			if err != nil {
				t.Fatal(err)
			}
			id, _ := result.LastInsertId()
			if _, err := tx.Exec(`INSERT INTO go_finalized_segments VALUES(?,5,?)`, id, stamp.UnixNano()); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&manifest, "%s,%d.000000,%d.000000\n", name, i*300, i*300+300)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := saveCheckpoint(dir, runAnchor{Version: 1, UTC: anchor, TrustedUS: perRun * 300e6}, true); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "segments.csv"), []byte(manifest.String()), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, salvageMarker), []byte(`{"version":1}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	queries.n, queries.reads = 0, nil
	w := &Worker{DB: db, Root: root, FFmpeg: "missing-ffmpeg", FFprobe: "missing-ffprobe"}
	if err := w.Recover(context.Background(), Station{ID: 1, Slug: "station"}); err != nil {
		t.Fatal(err)
	}
	if n := queries.n; n > runs*20 {
		t.Errorf("recovery of %d finished runs with %d finalized segments ran %d queries before recording could start; want at most %d",
			runs, runs*perRun, n, runs*20)
	}
	if len(queries.reads) > 0 {
		t.Fatalf("%d of the queries read the whole archive index, for example %s", len(queries.reads), queries.reads[0])
	}
}
