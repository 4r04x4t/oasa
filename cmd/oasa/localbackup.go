package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	"onlineaudiostreamarchiver/internal/backup"
)

// localBackupName matches the copies that "oasa backup" writes, and nothing
// else in their folder.
var localBackupName = regexp.MustCompile(`^oasa-\d{8}T\d{6}Z\.db$`)

// localBackup writes a checked copy of the database into a folder and keeps the
// newest ones. The service may be running.
func localBackup(ctx context.Context, cfg config, args []string, now time.Time, out io.Writer) error {
	keep := 14
	switch {
	case len(args) == 1:
	case len(args) == 3 && args[1] == "--keep":
		n, err := strconv.Atoi(args[2])
		if err != nil || n < 1 {
			return errors.New("--keep needs a number of at least 1")
		}
		keep = n
	default:
		return errors.New("usage: oasa backup DIR [--keep N]")
	}
	dir, err := filepath.Abs(args[0])
	if err != nil {
		return err
	}
	source, err := filepath.Abs(filepath.Join(cfg.storage, "data.db"))
	if err != nil {
		return err
	}
	// mode=rw: a wrong storage folder must fail, not get an empty database.
	// The wait is long because a busy disk can hold a write for a while.
	u := url.URL{Scheme: "file", Path: source}
	db, err := sql.Open("sqlite3", u.String()+"?mode=rw&_busy_timeout=60000")
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("open %s: %w", source, err)
	}
	snapshot, _, size, err := backup.Snapshot(ctx, db, dir)
	if err != nil {
		return err
	}
	defer os.Remove(snapshot)
	if err := backup.ValidateDatabase(ctx, snapshot); err != nil {
		return fmt.Errorf("the copy failed its check: %w", err)
	}
	target := filepath.Join(dir, "oasa-"+now.UTC().Format("20060102T150405Z")+".db")
	if err := os.Rename(snapshot, target); err != nil {
		return err
	}
	// Old copies go only after the new one is in place.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && localBackupName.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	for _, name := range names[:max(len(names)-keep, 0)] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(out, "%s (%d bytes)\n", target, size)
	return err
}
