package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/i18n"
)

func (h *TelegramCommands) queueClip(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	fields := strings.Fields(argument)
	if len(fields) != 3 || h.Exports == "" {
		return i18n.T(h.Language, "Clip requests are unavailable or the request is invalid."), nil
	}
	station, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || station <= 0 {
		return i18n.T(h.Language, "Invalid station or time range."), nil
	}
	zone, loc, err := loadStationZone(ctx, tx, station)
	if err != nil {
		return "", err
	}
	start, startErr := parseStationTime(fields[1], loc)
	if startErr != nil {
		return h.timeError(fields[1], zone, loc, startErr, "Invalid station or time range."), nil
	}
	end, endErr := parseStationTime(fields[2], loc)
	if endErr != nil {
		return h.timeError(fields[2], zone, loc, endErr, "Invalid station or time range."), nil
	}
	if !end.After(start) || end.Sub(start) > 12*time.Hour {
		return i18n.T(h.Language, "Invalid station or time range."), nil
	}
	segments, err := archive.Segments(ctx, tx, station)
	if err != nil {
		return "", err
	}
	spans, err := archive.Resolve(segments, start, end)
	if err != nil || len(spans) > 256 {
		return i18n.T(h.Language, "The selected time range is incomplete or has too many segments."), nil
	}
	id, err := randomID(18)
	if err != nil {
		return "", err
	}
	id = "go-" + id
	dir, err := filepath.Abs(h.Exports)
	if err != nil {
		return "", err
	}
	name := id + ".mp3"
	result, err := tx.ExecContext(ctx, `INSERT INTO export_jobs
		(id,station_id,title,start_time,end_time,format,bitrate,output_path,output_filename,status,created_at)
		SELECT ?,?,?,?,?,?,?,?,?,'pending',? WHERE
		(SELECT count(*) FROM export_jobs WHERE id LIKE 'go-%' AND status IN ('pending','running')) < 100`,
		id, station, i18n.T(h.Language, "Telegram clip"), start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano),
		"mp3", "192k", filepath.Join(dir, name), name, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return "", err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return "", err
	}
	if count != 1 {
		return i18n.T(h.Language, "The export queue is full."), nil
	}
	return i18n.Tf(h.Language, "The clip has been queued: %s\nStatus: /jobs", id) + "\n" +
		i18n.Tf(h.Language, "Time range: %s", stationRange(start, end, loc, true)), nil
}

// timeError explains why a typed time was refused: it does not exist or
// occurs twice in the station's zone because of a clock change, or else the
// caller's generic message.
func (h *TelegramCommands) timeError(value, zone string, loc *time.Location, err error, generic string) string {
	var ambiguous *ambiguousTimeError
	switch {
	case errors.Is(err, errNonexistentLocalTime):
		return i18n.Tf(h.Language, "%[1]s does not exist in the station's time zone %[2]s (clock change).", value, zone)
	case errors.As(err, &ambiguous):
		return i18n.Tf(h.Language, "%[1]s occurs twice in the station's time zone %[2]s (clock change); use %[3]s or %[4]s.", value, zone,
			ambiguous.Earlier.In(loc).Format(time.RFC3339), ambiguous.Later.In(loc).Format(time.RFC3339))
	}
	return i18n.T(h.Language, generic)
}

func (h *TelegramCommands) shareClip(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	if h.PublicURL == "" {
		return i18n.T(h.Language, "The public HTTPS address is not configured."), nil
	}
	if !safeJobID.MatchString(id) || !strings.HasPrefix(id, "go-") {
		return i18n.T(h.Language, "Invalid clip ID."), nil
	}
	var status string
	err := tx.QueryRowContext(ctx, "SELECT status FROM export_jobs WHERE id=?", id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != "completed" {
		return i18n.T(h.Language, "Completed clip not found."), nil
	}
	if err != nil {
		return "", err
	}
	token, err := randomID(32)
	if err != nil {
		return "", err
	}
	shareID, err := randomID(18)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	hash := sha256.Sum256([]byte(token))
	_, err = tx.ExecContext(ctx, `INSERT INTO share_tokens(id,token_hash,export_id,expires_at,created_at)
		VALUES(?,?,?,?,?)`, shareID, hex.EncodeToString(hash[:]), id,
		now.Add(24*time.Hour).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	if err != nil {
		return "", err
	}
	return i18n.T(h.Language, "Link valid for 24 hours, usable by anyone who has it:") + "\n" + h.PublicURL + "/share/" + token, nil
}
