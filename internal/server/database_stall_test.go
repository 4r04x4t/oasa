package server

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Recorders, the web interface and the background workers share the database,
// and another program on the server can keep the disk busy for a while.

func openOther(t *testing.T, storage, timeout string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(storage, "data.db")+"?_foreign_keys=on&_txlock=immediate&_busy_timeout="+timeout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestDatabaseHasConnectionsForEveryWorker(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Held at once, as writers that wait for the disk hold them.
	var held []*sql.Conn
	for i := range 8 {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("connection %d: %v", i+1, err)
		}
		held = append(held, conn)
	}
	for _, conn := range held {
		conn.Close()
	}
	// They are kept, not opened again for every burst.
	if idle := db.Stats().Idle; idle < 8 {
		t.Fatalf("%d connections kept", idle)
	}
}

func TestDatabaseWriteOutlastsAStalledWriter(t *testing.T) {
	storage := t.TempDir()
	ctx := context.Background()
	db, err := OpenDatabase(ctx, storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := openOther(t, storage, "100").Begin()
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(7 * time.Second)
		_ = tx.Rollback()
	}()
	_, err = db.ExecContext(ctx, `UPDATE stations SET name=name`)
	<-released
	if err != nil {
		t.Fatalf("a write during a 7 s stall: %v", err)
	}
}

// Writing and syncing files takes as long as the disk needs, so it happens
// before the write lock is taken, not while every other writer waits for it.
func TestIndexFilesAreWrittenOutsideTheTransaction(t *testing.T) {
	storage := t.TempDir()
	ctx := context.Background()
	db, err := OpenDatabase(ctx, storage)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, filepath.Join(storage, "recordings"), filepath.Join(storage, "exports"), false)
	tx, err := openOther(t, storage, "100").Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	s.DB = openOther(t, storage, "100")
	err = s.queueIndexUpload(ctx, indexUpload{dir: "_all", keyPrefix: "index/", hash: "h", title: "Index",
		bodies: map[string][]byte{"index.html": []byte("<html></html>")}}, time.Now())
	if !DatabaseBusy(err) {
		t.Fatalf("queued while the database was held: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Exports, "index", "_all", "published", "r1", "index.html")); err != nil {
		t.Fatalf("the file was not written before the lock was asked for: %v", err)
	}
}
