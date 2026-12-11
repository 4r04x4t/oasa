package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/server"
)

type legacyFLACSegment struct {
	id       int64
	filename string
	path     string
	start    string
	end      string
	status   string
}

var repairProtectionTables = []string{
	"go_finalized_segments",
	"go_salvaged_segments",
	"go_unindexable_segments",
	"go_archive_segment_jobs",
	"go_destination_uploads",
	"go_segment_offloads",
}

func repairFLACCommand(ctx context.Context, cfg config, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("repair-flac", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	apply := flags.Bool("apply", false, "write validated copies; default is dry-run")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: oasa repair-flac [--apply]")
	}
	return repairLegacyFLAC(ctx, cfg, *apply, out)
}

func repairLegacyFLAC(ctx context.Context, cfg config, apply bool, out io.Writer) (result error) {
	storage, err := existingDirectory(cfg.storage)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	databasePath := filepath.Join(storage, "data.db")
	info, err := os.Lstat(databasePath)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("database is not a regular file")
	}
	recordings, err := existingDirectory(filepath.Join(storage, "recordings"))
	if err != nil {
		return fmt.Errorf("recordings root: %w", err)
	}

	lock, err := server.AcquireLock(storage)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, server.ReleaseLock(lock)) }()
	db, err := openReadOnlyDatabase(ctx, databasePath)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close()) }()

	missingTables, err := missingRepairProtectionTables(ctx, db)
	if err != nil {
		return err
	}
	segments, err := indexedFLACSegments(ctx, db)
	if err != nil {
		return err
	}
	if len(segments) == 0 {
		_, err := fmt.Fprintln(out, "No indexed FLAC segments found.")
		return err
	}

	applyMode := "dry-run"
	if apply {
		applyMode = "apply"
	}
	if _, err := fmt.Fprintf(out, "FLAC repair %s; source files and the archive index are never replaced.\n", applyMode); err != nil {
		return err
	}
	repairDir := filepath.Join(storage, "repair-flac")
	if err := inspectOptionalRepairDirectory(storage, repairDir); err != nil {
		return err
	}

	var eligible, written, skipped, failed int
	var failures []error
	for _, segment := range segments {
		reason := "eligible"
		if len(missingTables) > 0 {
			reason = "upload-protection state unavailable; missing " + strings.Join(missingTables, ", ")
		} else if reason, err = legacyFLACEligibility(ctx, db, recordings, segment); err != nil {
			failed++
			failures = append(failures, fmt.Errorf("segment %d: %w", segment.id, err))
			if _, printErr := fmt.Fprintf(out, "segment %d: failed: %v\n", segment.id, err); printErr != nil {
				failures = append(failures, printErr)
				break
			}
			continue
		}
		if reason != "eligible" {
			skipped++
			if _, err := fmt.Fprintf(out, "segment %d: skipped: %s\n", segment.id, reason); err != nil {
				return errors.Join(errors.Join(failures...), err)
			}
			continue
		}
		destination := filepath.Join(repairDir, fmt.Sprintf("segment-%d.flac", segment.id))
		if _, err := os.Lstat(destination); err == nil {
			skipped++
			if _, err := fmt.Fprintf(out, "segment %d: skipped: output already exists (%s)\n", segment.id, destination); err != nil {
				return errors.Join(errors.Join(failures...), err)
			}
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			failed++
			failures = append(failures, fmt.Errorf("segment %d output: %w", segment.id, err))
			if _, printErr := fmt.Fprintf(out, "segment %d: failed: output path: %v\n", segment.id, err); printErr != nil {
				failures = append(failures, printErr)
				break
			}
			continue
		}
		needsRepair, err := recorder.InspectFLACRepair(ctx, cfg.ffprobe, segment.path)
		if err != nil {
			failed++
			failures = append(failures, fmt.Errorf("segment %d inspection: %w", segment.id, err))
			if _, printErr := fmt.Fprintf(out, "segment %d: failed: inspection: %v\n", segment.id, err); printErr != nil {
				failures = append(failures, printErr)
				break
			}
			continue
		}
		if !needsRepair {
			skipped++
			if _, err := fmt.Fprintf(out, "segment %d: skipped: already standalone\n", segment.id); err != nil {
				return errors.Join(errors.Join(failures...), err)
			}
			continue
		}
		eligible++
		if !apply {
			if _, err := fmt.Fprintf(out, "segment %d: eligible: would write %s\n", segment.id, destination); err != nil {
				return errors.Join(errors.Join(failures...), err)
			}
			continue
		}
		if err := ensureRepairDirectory(storage, repairDir); err != nil {
			failed++
			failures = append(failures, fmt.Errorf("segment %d output directory: %w", segment.id, err))
			if _, printErr := fmt.Fprintf(out, "segment %d: failed: output directory: %v\n", segment.id, err); printErr != nil {
				failures = append(failures, printErr)
				break
			}
			continue
		}
		if _, err := os.Lstat(destination); err == nil {
			skipped++
			if _, err := fmt.Fprintf(out, "segment %d: skipped: output already exists (%s)\n", segment.id, destination); err != nil {
				return errors.Join(errors.Join(failures...), err)
			}
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			failed++
			failures = append(failures, fmt.Errorf("segment %d output: %w", segment.id, err))
			if _, printErr := fmt.Fprintf(out, "segment %d: failed: output path: %v\n", segment.id, err); printErr != nil {
				failures = append(failures, printErr)
				break
			}
			continue
		}
		published, err := recorder.RepairFLACCopy(ctx, cfg.ffmpeg, cfg.ffprobe, segment.path, destination)
		if err != nil {
			if published {
				written++
				failed++
				err = fmt.Errorf("copy published, but cleanup or durability confirmation failed: %w", err)
			} else {
				failed++
			}
			failures = append(failures, fmt.Errorf("segment %d repair: %w", segment.id, err))
			if _, printErr := fmt.Fprintf(out, "segment %d: failed: %v\n", segment.id, err); printErr != nil {
				failures = append(failures, printErr)
				break
			}
			continue
		}
		if !published {
			failed++
			err := errors.New("rewrite did not publish an output")
			failures = append(failures, fmt.Errorf("segment %d: %w", segment.id, err))
			if _, printErr := fmt.Fprintf(out, "segment %d: failed: %v\n", segment.id, err); printErr != nil {
				failures = append(failures, printErr)
				break
			}
			continue
		}
		written++
		if _, err := fmt.Fprintf(out, "segment %d: repaired copy: %s\n", segment.id, destination); err != nil {
			return errors.Join(errors.Join(failures...), err)
		}
	}
	if _, err := fmt.Fprintf(out, "Summary: eligible=%d written=%d skipped=%d failed=%d\n", eligible, written, skipped, failed); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func existingDirectory(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("not a real directory")
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	if resolved != absolute {
		return "", errors.New("directory resolves through a symlink")
	}
	return absolute, nil
}

func openReadOnlyDatabase(ctx context.Context, path string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite3", u.String()+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open database read-only: %w", err)
	}
	return db, nil
}

func missingRepairProtectionTables(ctx context.Context, db *sql.DB) ([]string, error) {
	var missing []string
	for _, table := range repairProtectionTables {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&count); err != nil {
			return nil, err
		}
		if count == 0 {
			missing = append(missing, table)
		}
	}
	return missing, nil
}

func indexedFLACSegments(ctx context.Context, db *sql.DB) ([]legacyFLACSegment, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,filename,filepath,start_time,COALESCE(end_time,''),COALESCE(status,'')
		FROM segments WHERE lower(filename) LIKE '%.flac' OR lower(filepath) LIKE '%.flac' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var segments []legacyFLACSegment
	for rows.Next() {
		var segment legacyFLACSegment
		if err := rows.Scan(&segment.id, &segment.filename, &segment.path, &segment.start, &segment.end, &segment.status); err != nil {
			return nil, err
		}
		segments = append(segments, segment)
	}
	return segments, rows.Err()
}

func legacyFLACEligibility(ctx context.Context, db *sql.DB, recordings string, segment legacyFLACSegment) (string, error) {
	if segment.status != "completed" {
		return "segment is not confirmed closed", nil
	}
	start, startErr := time.Parse(time.RFC3339Nano, segment.start)
	end, endErr := time.Parse(time.RFC3339Nano, segment.end)
	if startErr != nil || endErr != nil || !end.After(start) {
		return "segment timing is absent or ambiguous", nil
	}
	if segment.filename == "" || filepath.Base(segment.path) != segment.filename {
		return "indexed filename does not match the path", nil
	}
	path, err := filepath.Abs(segment.path)
	if err != nil {
		return "invalid indexed path", nil
	}
	relative, err := filepath.Rel(recordings, path)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return "path is outside the configured recordings root", nil
	}

	for _, check := range []struct {
		table  string
		query  string
		args   []any
		reason string
	}{
		{"go_archive_segment_jobs", `SELECT count(*) FROM go_archive_segment_jobs WHERE segment_id=?`, []any{segment.id}, "segment has Archive.org upload history"},
		{"go_destination_uploads", `SELECT count(*) FROM go_destination_uploads WHERE (source_kind='segment' AND source_id=?) OR path=?`, []any{fmt.Sprint(segment.id), segment.path}, "segment has destination upload history"},
		{"go_segment_offloads", `SELECT count(*) FROM go_segment_offloads WHERE segment_id=?`, []any{segment.id}, "segment has offload history"},
		{"go_finalized_segments", `SELECT count(*) FROM go_finalized_segments WHERE segment_id=?`, []any{segment.id}, "segment has a finalization record"},
		{"go_salvaged_segments", `SELECT count(*) FROM go_salvaged_segments WHERE segment_id=?`, []any{segment.id}, "segment was salvaged"},
		{"go_unindexable_segments", `SELECT count(*) FROM go_unindexable_segments WHERE filepath=?`, []any{segment.path}, "segment has an unresolved indexing failure"},
	} {
		var count int
		if err := db.QueryRowContext(ctx, check.query, check.args...).Scan(&count); err != nil {
			return "", fmt.Errorf("%s protection check: %w", check.table, err)
		}
		if count != 0 {
			return check.reason, nil
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "indexed source is missing or unreadable", nil
	}
	if !info.Mode().IsRegular() {
		return "indexed source is not a regular file", nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return "indexed source path resolves through a symlink", nil
	}
	return "eligible", nil
}

func ensureRepairDirectory(storage, repairDir string) error {
	if err := inspectOptionalRepairDirectory(storage, repairDir); err != nil {
		return err
	}
	if err := os.Mkdir(repairDir, 0700); err == nil {
		dir, err := os.Open(storage)
		if err != nil {
			return err
		}
		syncErr := dir.Sync()
		closeErr := dir.Close()
		if err := errors.Join(syncErr, closeErr); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	_, err := existingDirectory(repairDir)
	return err
}

func inspectOptionalRepairDirectory(storage, repairDir string) error {
	if filepath.Dir(repairDir) != storage {
		return errors.New("repair output must be directly under the storage root")
	}
	info, err := os.Lstat(repairDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("repair output path is not a real directory")
	}
	resolved, err := filepath.EvalSymlinks(repairDir)
	if err != nil {
		return err
	}
	if resolved != repairDir {
		return errors.New("repair output directory resolves through a symlink")
	}
	return nil
}
