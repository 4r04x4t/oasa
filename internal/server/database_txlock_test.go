package server

import (
	"context"
	"testing"
	"time"
)

// The main handle starts transactions as IMMEDIATE (a read-then-write
// indexing transaction waits instead of failing), while the Telegram
// command handle starts them deferred, so a command that only reads does
// not block the recorder's writes.
func TestDatabaseTransactionLockModes(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDatabase(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	commandDB, err := OpenCommandDatabase(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer commandDB.Close()
	if _, err := OpenCommandDatabase(t.TempDir()); err == nil {
		t.Fatal("a command handle opened a database that OpenDatabase did not prepare")
	}
	write := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := db.ExecContext(ctx, `INSERT INTO go_settings(key,value,updated_at) VALUES('k'||random(),'v','now')`)
		return err
	}

	tx, err := commandDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := tx.QueryRow(`SELECT count(*) FROM stations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if err := write(); err != nil {
		t.Fatalf("a reading command transaction blocked a writer: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := write(); err == nil {
		t.Fatal("the main handle's transaction did not take the write lock at BEGIN")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
}
