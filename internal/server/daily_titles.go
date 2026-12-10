package server

import (
	"context"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/metadata"
)

// renderTitleDay archives a day of a titles-only station: the day's title
// log with timestamps, rendered from the database, as the day's only file
// (kind "notes"). No audio is rendered or uploaded. A day without any
// observed title is "empty".
func (s *Server) renderTitleDay(ctx context.Context, station int64, day string, start time.Time, name, slug, about string,
	rule dailyRule) (string, error) {
	rows, _, err := loadTracks(ctx, s.DB, station, start, start.Add(24*time.Hour), 1)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "empty", nil
	}
	file, err := stationTitleLog(ctx, s.DB, station, day, metadata.FormatTimestamps)
	if err != nil {
		return "", err
	}
	compact := strings.ReplaceAll(day, "-", "")
	item := slug + "-" + compact
	upload := rule.Upload && s.Archive != nil
	if rule.Upload {
		item = rule.ItemPrefix + "-" + compact
	}
	dir := filepath.Join(s.Exports, "daily", slug)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, item+"-titles.txt")
	_ = os.Remove(path)
	if err := writeSynced(path, file.Content); err != nil {
		return "", err
	}
	title := fmt.Sprintf("%s – %s titles (UTC)", name, day)
	if utf8.RuneCountInString(title) > 200 {
		title = string([]rune(title)[:200])
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<p>Titles observed on the stream of <b>%s</b> on %s (UTC). The station collects titles only; no audio is archived.</p>",
		html.EscapeString(name), day)
	if about != "" {
		fmt.Fprintf(&b, "<p>%s</p>", html.EscapeString(about))
	}
	b.WriteString("<p>Times are observation times in UTC. A line with \"-\" marks a time without a title.</p>")
	status, fileStatus := "local", "local"
	if upload {
		status, fileStatus = "uploading", "pending"
	}
	itemID := ""
	if rule.Upload {
		itemID = item
	}
	sum, size, err := fileDigest(path)
	if err != nil {
		return "", err
	}
	random, err := randomID(18)
	if err != nil {
		return "", err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_daily_archive_files WHERE station_id=? AND day=?`, station, day); err != nil {
		return "", err
	}
	now := s.clock().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,
		title,description,status,created_at,updated_at) VALUES(?,?,?,'notes',?,?,?,?,?,?,?,?,?,?)`,
		"day-"+random, station, day, itemID, filepath.Base(path), path, sum, size, title, b.String(), fileStatus, now, now); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE go_daily_archive_days SET item_id=? WHERE station_id=? AND day=?`, itemID, station, day); err != nil {
		return "", err
	}
	return status, tx.Commit()
}
