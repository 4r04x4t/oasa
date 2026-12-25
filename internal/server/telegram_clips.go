package server

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

func (h *TelegramCommands) queueClip(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	fields := strings.Fields(argument)
	if len(fields) != 3 && len(fields) != 4 || h.Exports == "" {
		return i18n.T(h.Language, "Clip requests are unavailable or the request is invalid."), nil
	}
	// Three fields: /clip and the clip of a search hit name no format.
	format := cmp.Or(h.ClipFormat, "mp3")
	if len(fields) == 4 {
		format = fields[3]
	}
	opts, err := archive.ExportOptions{Format: format}.Normalize()
	if err != nil {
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
	ext, err := opts.Extension(spans)
	if err != nil && len(fields) == 3 {
		opts, ext, err = mp3Clip(spans)
	}
	if errors.Is(err, archive.ErrMixedFormats) {
		return i18n.T(h.Language, "The selected recordings use more than one format; choose MP3, Opus or FLAC"), nil
	}
	if err != nil {
		return i18n.T(h.Language, "Recordings in this format cannot be kept unchanged; choose MP3, Opus or FLAC"), nil
	}
	id, err := queueExportJob(ctx, tx, h.Exports, station, start, end, i18n.T(h.Language, "Telegram clip"), opts, ext)
	if errors.Is(err, errExportQueueFull) {
		return i18n.T(h.Language, "The export queue is full."), nil
	}
	if errors.Is(err, errStorageCap) {
		return i18n.T(h.Language, msgStorageCap), nil
	}
	if err != nil {
		return "", err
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

// shareLink stores a share link for a file and returns the lines that hand it
// over. The caller decides who may see it.
func (h *TelegramCommands) shareLink(ctx context.Context, tx *sql.Tx, table, target string, now time.Time) (string, error) {
	length := orDefault(h.ShareLinkLength, 24*time.Hour)
	_, token, _, err := insertShare(ctx, tx, table, target, length, now)
	if err != nil {
		return "", err
	}
	return i18n.Tf(h.Language, "Link valid for %d h, usable by anyone who has it:", int(length/time.Hour)) + "\n" + h.PublicURL + "/share/" + token, nil
}

// shareClip answers /share JOB with a bearer link. Like the links
// of /get and /day it follows the downloads policy and is only given to an
// admin in a private chat: anyone who sees a link can use it.
func (h *TelegramCommands) shareClip(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate) (string, error) {
	id := u.Argument
	switch {
	case telegram.NormalizeDownloads(h.Downloads) == "off":
		return i18n.T(h.Language, "Downloading through the bot is turned off."), nil
	case !u.Admin:
		return i18n.T(h.Language, "Ask an admin in a private chat for a download link."), nil
	case u.ChatID != u.UserID:
		return i18n.T(h.Language, "Download links are only sent in a private chat with the bot."), nil
	}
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
	return h.shareLink(ctx, tx, "share_tokens", id, time.Now())
}

// queueSend queues a private copy of a completed, locally stored clip
// ("go-… s3"). The bot only copies; moving or deleting needs the current
// password in the web interface.
func (h *TelegramCommands) queueSend(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	fields := strings.Fields(argument)
	if len(fields) != 2 || !safeJobID.MatchString(fields[0]) || !validDestinationName(fields[1]) {
		return i18n.T(h.Language, "Completed clip not found."), nil
	}
	id, dest := fields[0], fields[1]
	if !h.Destinations[dest] {
		return i18n.T(h.Language, "This destination is not configured."), nil
	}
	var status, outputPath string
	var station int64
	err := tx.QueryRowContext(ctx, `SELECT status,COALESCE(output_path,''),COALESCE(station_id,0) FROM export_jobs WHERE id=?`, id).
		Scan(&status, &outputPath, &station)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != "completed" {
		return i18n.T(h.Language, "Completed clip not found."), nil
	}
	if err != nil {
		return "", err
	}
	if remote, err := exportStoredRemotely(ctx, tx, id); err != nil {
		return "", err
	} else if remote || !archiveAudioExtensions[exportExtension(outputPath)] {
		return i18n.T(h.Language, "Completed clip not found."), nil
	}
	key, err := exportRemoteKey(ctx, tx, id)
	if err != nil {
		return i18n.T(h.Language, "Completed clip not found."), nil
	}
	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}
	_, err = queueDestinationCopy(ctx, tx, destinationCopy{Destination: dest, SourceKind: "export", SourceID: id, Path: outputPath,
		RemoteKey: key, StationID: station}, now)
	switch {
	case errors.Is(err, errDuplicateCopy):
		return i18n.T(h.Language, "This clip is already being copied there."), nil
	case errors.Is(err, errCopyQueueFull):
		return i18n.T(h.Language, "The upload queue is full."), nil
	case err != nil:
		return "", err
	}
	return i18n.T(h.Language, "The copy has been queued."), nil
}
