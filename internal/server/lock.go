package server

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
)

// ErrStorageInUse means that another process manages the storage.
var ErrStorageInUse = errors.New("storage is already in use or cannot be locked")

// AcquireLock prevents two oasa processes from managing the same storage.
// The SQLite lock is released automatically if the process exits.
// A held lock is not DatabaseBusy: its owner keeps it for as long as it runs.
func AcquireLock(storage string) (*sql.DB, error) {
	dir, err := filepath.Abs(storage)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, ".oasa-process-lock.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite3", u.String()+"?_busy_timeout=0")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("BEGIN EXCLUSIVE"); err != nil {
		db.Close()
		return nil, fmt.Errorf("%w: %v", ErrStorageInUse, err)
	}
	return db, nil
}

func ReleaseLock(db *sql.DB) error {
	if db == nil {
		return errors.New("no storage lock")
	}
	_, rollbackErr := db.Exec("ROLLBACK")
	return errors.Join(rollbackErr, db.Close())
}
