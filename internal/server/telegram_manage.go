package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

// Archive management from Telegram (OASA_TELEGRAM_MANAGE): admins delete
// clips, days and time ranges in two steps. The command creates a job
// 'op-tg<update id>' awaiting confirmation, bound to the requesting admin
// and chat for 10 minutes; /confirm (or the Confirm button) queues it.
// Like every handler, these only read and write inside the transaction.

const telegramConfirmWindow = 10 * time.Minute

func (h *TelegramCommands) manage(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	if !h.Manage {
		return i18n.T(h.Language, "Archive management from Telegram is turned off in the settings."), nil
	}
	switch update.Command {
	case "ops":
		return h.listOps(ctx, tx)
	case "confirm":
		return h.confirmOp(ctx, tx, update)
	case "cancel_op":
		return h.cancelOp(ctx, tx, update)
	case "delete_clip":
		return h.requestClipDelete(ctx, tx, update)
	case "delete_day":
		return h.requestDayDelete(ctx, tx, update)
	case "delete_range":
		return h.requestRangeDelete(ctx, tx, update)
	}
	return "", nil
}

func telegramOp(update telegram.AcceptedUpdate, kind string, station int64, target string, params any, now time.Time) manageOp {
	raw, _ := json.Marshal(params)
	return manageOp{ID: "op-tg" + strconv.FormatInt(update.ID, 10), Kind: kind, StationID: station, Target: target, Params: raw,
		Status: "awaiting_confirmation", ActorKind: "telegram", Actor: strconv.FormatInt(update.UserID, 10), ChatID: update.ChatID,
		ExpiresAt: stamp(now.Add(telegramConfirmWindow))}
}

func (h *TelegramCommands) confirmHint(id string) string {
	return i18n.Tf(h.Language, "Send /confirm %s or tap Confirm within 10 minutes.", id)
}

// queueTelegramOp inserts the job; a repeated update finds it already there.
func (h *TelegramCommands) queueTelegramOp(ctx context.Context, tx *sql.Tx, op manageOp, details map[string]any) error {
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM go_manage_ops WHERE id=?`, op.ID).Scan(&exists); err != nil || exists > 0 {
		return err
	}
	return insertOp(ctx, tx, h.now(), op, details)
}

func (h *TelegramCommands) requestClipDelete(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	id := update.Argument
	var title, status string
	var station, size int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(title,''),status,station_id,COALESCE(file_size,0) FROM export_jobs WHERE id=?`, id).
		Scan(&title, &status, &station, &size)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (status == "deleted" || status == "deleting") {
		return i18n.T(h.Language, "Clip not found."), nil
	}
	if err != nil {
		return "", err
	}
	if message := clipDeleteBlockedSQL(ctx, tx, id, status); message != "" {
		return i18n.T(h.Language, message), nil
	}
	var shares int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM share_tokens WHERE export_id=?`, id).Scan(&shares); err != nil {
		return "", err
	}
	op := telegramOp(update, "clip-delete", station, id, clipParams{Previous: status}, h.now())
	if err := h.queueTelegramOp(ctx, tx, op, map[string]any{"title": title, "bytes": size}); err != nil {
		return "", err
	}
	if title == "" {
		title = id
	}
	return i18n.Tf(h.Language, "Delete the clip %s (%s, %d share links)? Copies already on Archive.org stay public.", title,
		sizeText(size), shares) + "\n" + h.confirmHint(op.ID), nil
}

// clipDeleteBlockedSQL is clipDeleteBlocked without file system checks.
func clipDeleteBlockedSQL(ctx context.Context, q rowQuerier, id, status string) string {
	if status == "running" {
		return "The clip is being made; try again when it has finished"
	}
	var busy int
	_ = q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM go_archive_jobs WHERE export_id=?1 AND status IN ('pending','uploading','staged','uncertain'))
		+ (SELECT count(*) FROM go_destination_uploads WHERE source_kind='export' AND source_id=?1 AND status IN ('uploading','deleting'))`, id).Scan(&busy)
	if busy > 0 {
		return "The clip is being uploaded to Archive.org; try again when it has finished"
	}
	return ""
}

func (h *TelegramCommands) requestDayDelete(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	parts := strings.Split(update.Argument, ":")
	station, day, ok := telegram.ParseStationDay(strings.Join(parts[:min(2, len(parts))], ":"))
	if !ok || day == "" {
		return i18n.T(h.Language, "Invalid station or day."), nil
	}
	remote := len(parts) == 3 && parts[2] == "remote"
	if remote && !h.ArchiveRemoteDelete {
		return i18n.T(h.Language, "Deleting files on Archive.org is turned off in the settings"), nil
	}
	var status string
	err := tx.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_days WHERE station_id=? AND day=?`, station, day).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return i18n.T(h.Language, "Day not found"), nil
	}
	if err != nil {
		return "", err
	}
	if busy, err := dayDeleteBusy(ctx, tx, station, day, status); err != nil {
		return "", err
	} else if busy {
		return i18n.T(h.Language, "The day cannot be deleted while it is being archived or uploaded"), nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT filename,item_id,md5,status FROM go_daily_archive_files WHERE station_id=? AND day=?
		AND status NOT IN ('superseded','remote_deleted') ORDER BY filename LIMIT 20`, station, day)
	if err != nil {
		return "", err
	}
	var lines []string
	for rows.Next() {
		var name, item, md5, fileStatus string
		if err := rows.Scan(&name, &item, &md5, &fileStatus); err != nil {
			rows.Close()
			return "", err
		}
		line := "• " + name
		if (dayFileRow{item: item, md5: md5, status: fileStatus}).onArchiveOrg() {
			line += " " + i18n.T(h.Language, "(public on Archive.org)")
		}
		lines = append(lines, line)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", err
	}
	op := telegramOp(update, "day-delete", station, day, dayDeleteParams{Local: true, Remote: remote}, h.now())
	if err := h.queueTelegramOp(ctx, tx, op, map[string]any{"local": true, "remote": remote, "files": len(lines)}); err != nil {
		return "", err
	}
	question := i18n.Tf(h.Language, "Delete the local files of day %s of station %d?", day, station)
	if remote {
		question = i18n.Tf(h.Language, "Delete day %s of station %d locally and on Archive.org? The item page stays.", day, station)
	}
	return question + "\n" + strings.Join(lines, "\n") + "\n" + h.confirmHint(op.ID), nil
}

// dayDeleteBusy is true while a day is being archived or uploaded.
func dayDeleteBusy(ctx context.Context, q rowQuerier, station int64, day, status string) (bool, error) {
	if status == "rendering" || status == "uploading" || status == "hourly" || status == "updating" {
		return true, nil
	}
	var busy int
	err := q.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM go_daily_archive_files WHERE station_id=?1 AND day=?2 AND status IN ('pending','uploading','staged','uncertain')) +
		(SELECT count(*) FROM go_destination_uploads WHERE source_kind='daily' AND station_id=?1 AND day=?2 AND status IN ('pending','uploading','deleting')) +
		(SELECT count(*) FROM go_manage_ops WHERE kind='day-delete' AND station_id=?1 AND target=?2 AND status IN ('pending','running'))`,
		station, day).Scan(&busy)
	return busy > 0, err
}

func (h *TelegramCommands) requestRangeDelete(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	fields := strings.Fields(update.Argument)
	if len(fields) != 3 {
		return i18n.T(h.Language, "Invalid station or time range."), nil
	}
	station, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || station <= 0 {
		return i18n.T(h.Language, "Invalid station or time range."), nil
	}
	zone, loc, err := loadStationZone(ctx, tx, station)
	if errors.Is(err, sql.ErrNoRows) {
		return i18n.T(h.Language, "Invalid station or time range."), nil
	}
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
	if !end.After(start) || end.Sub(start) > 7*24*time.Hour {
		return i18n.T(h.Language, "Invalid station or time range."), nil
	}
	if _, busy, err := underMaintenance(ctx, tx, station); err != nil {
		return "", err
	} else if busy {
		return i18n.T(h.Language, "The station is under maintenance; try again when the running operation has finished"), nil
	}
	count, bytes, protected, protectedBytes, err := rangeSummarySQL(ctx, tx, station, start.UTC(), end.UTC(), h.now())
	if err != nil {
		return "", err
	}
	if count == 0 {
		return i18n.T(h.Language, "Nothing in this range can be deleted"), nil
	}
	params := rangeParams{Start: start.UTC().Format(time.RFC3339Nano), End: end.UTC().Format(time.RFC3339Nano)}
	op := telegramOp(update, "range-delete", station, "0", params, h.now())
	if err := h.queueTelegramOp(ctx, tx, op, map[string]any{"start": params.Start, "end": params.End, "candidates": count, "bytes": bytes}); err != nil {
		return "", err
	}
	return i18n.Tf(h.Language, "Delete %d recordings (%s) of station %d? %d recordings (%s) are kept because clips, transcripts, the daily archive or uploads still need them.",
		count, sizeText(bytes), station, protected, sizeText(protectedBytes)) + "\n" + h.confirmHint(op.ID), nil
}

// rangeSummarySQL counts the segments a range delete would remove, from
// the database alone.
func rangeSummarySQL(ctx context.Context, q rowQuerier, station int64, start, end, now time.Time) (int, int64, int, int64, error) {
	protections, err := loadProtections(ctx, q, station, now)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	rows, err := q.QueryContext(ctx, `SELECT id,start_time,COALESCE(end_time,''),COALESCE(size_bytes,0) FROM segments
		WHERE station_id=? AND status='completed' AND start_time<? AND COALESCE(end_time,start_time)>?`,
		station, end.Format(time.RFC3339Nano), start.Add(-24*time.Hour).Format(time.RFC3339Nano))
	if err != nil {
		return 0, 0, 0, 0, err
	}
	defer rows.Close()
	filter := rangeFilter(start, end)
	var count, protected int
	var bytes, protectedBytes int64
	for rows.Next() {
		var c retentionCandidate
		var startText, endText string
		if err := rows.Scan(&c.id, &startText, &endText, &c.size); err != nil {
			return 0, 0, 0, 0, err
		}
		var ok1, ok2 bool
		c.start, ok1 = parseStoredTime(startText)
		c.end, ok2 = parseStoredTime(endText)
		if !ok1 || !ok2 || filter(c) != "in" {
			continue
		}
		if protections.protects(c) {
			protected++
			protectedBytes += c.size
			continue
		}
		count++
		bytes += c.size
	}
	return count, bytes, protected, protectedBytes, rows.Err()
}

func (h *TelegramCommands) confirmOp(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	nothing := i18n.T(h.Language, "Nothing to confirm.")
	op, err := loadOp(ctx, tx, update.Argument)
	if errors.Is(err, sql.ErrNoRows) {
		return nothing, nil
	}
	if err != nil {
		return "", err
	}
	actor := strconv.FormatInt(update.UserID, 10)
	now := h.now()
	if op.Status != "awaiting_confirmation" || op.ActorKind != "telegram" || op.Actor != actor || op.ChatID != update.ChatID ||
		op.ExpiresAt <= stamp(now) {
		return nothing, nil
	}
	refuse := func(message string) (string, error) {
		_, err := tx.ExecContext(ctx, `UPDATE go_manage_ops SET status='cancelled',error=?,updated_at=? WHERE id=?`, message, stamp(now), op.ID)
		return i18n.T(h.Language, message), err
	}
	// The state is checked again: it may have changed since the request.
	switch op.Kind {
	case "clip-delete":
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM export_jobs WHERE id=?`, op.Target).Scan(&status); err != nil {
			return refuse("Clip not found.")
		}
		if message := clipDeleteBlockedSQL(ctx, tx, op.Target, status); message != "" {
			return refuse(message)
		}
		if claimed, err := claimClipDelete(ctx, tx, op.Target); err != nil {
			return "", err
		} else if !claimed {
			return refuse("The clip is being made; try again when it has finished")
		}
	case "day-delete":
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_days WHERE station_id=? AND day=?`, op.StationID, op.Target).Scan(&status); err != nil {
			return refuse("Day not found")
		}
		if busy, err := dayDeleteBusy(ctx, tx, op.StationID, op.Target, status); err != nil {
			return "", err
		} else if busy {
			return refuse("The day cannot be deleted while it is being archived or uploaded")
		}
		_, _ = tx.ExecContext(ctx, `DELETE FROM go_daily_share_tokens WHERE daily_file_id IN
			(SELECT id FROM go_daily_archive_files WHERE station_id=? AND day=?)`, op.StationID, op.Target)
	}
	result, err := tx.ExecContext(ctx, `UPDATE go_manage_ops SET status='pending',updated_at=? WHERE id=? AND status='awaiting_confirmation'
		AND actor=? AND chat_id=? AND expires_at>?`, stamp(now), op.ID, actor, update.ChatID, stamp(now))
	if err != nil {
		return "", err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return nothing, err
	}
	action := opActions[op.Kind]
	if err := writeAudit(ctx, tx, now, auditEntry{ActorKind: "telegram", Actor: actor, Action: action[0], ObjectKind: action[1],
		ObjectID: opObject(op), OpID: op.ID, Outcome: "confirmed"}); err != nil {
		return "", err
	}
	return i18n.T(h.Language, "Confirmed; the operation is queued."), nil
}

func (h *TelegramCommands) cancelOp(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	op, err := loadOp(ctx, tx, update.Argument)
	actor := strconv.FormatInt(update.UserID, 10)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (op.ActorKind != "telegram" || op.Actor != actor || op.ChatID != update.ChatID ||
		op.Phase != "" || (op.Status != "awaiting_confirmation" && op.Status != "pending")) {
		return i18n.T(h.Language, "Nothing to cancel."), nil
	}
	if err != nil {
		return "", err
	}
	now := h.now()
	result, err := tx.ExecContext(ctx, `UPDATE go_manage_ops SET status='cancelled',error='Cancelled in Telegram',updated_at=? WHERE id=?
		AND status IN ('awaiting_confirmation','pending') AND phase=''`, stamp(now), op.ID)
	if err != nil {
		return "", err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return i18n.T(h.Language, "Nothing to cancel."), nil
	}
	if op.Kind == "clip-delete" && op.Status == "pending" {
		var p clipParams
		_ = json.Unmarshal(op.Params, &p)
		if p.Previous == "" {
			p.Previous = "completed"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE export_jobs SET status=? WHERE id=? AND status='deleting'`, p.Previous, op.Target); err != nil {
			return "", err
		}
	}
	action := opActions[op.Kind]
	if err := writeAudit(ctx, tx, now, auditEntry{ActorKind: "telegram", Actor: actor, Action: action[0], ObjectKind: action[1],
		ObjectID: opObject(op), OpID: op.ID, Outcome: "cancelled"}); err != nil {
		return "", err
	}
	return i18n.T(h.Language, "Cancelled."), nil
}

func (h *TelegramCommands) listOps(ctx context.Context, tx *sql.Tx) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,status,phase FROM go_manage_ops ORDER BY created_at DESC,id DESC LIMIT 10`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, kind, status, phase string
		if err := rows.Scan(&id, &kind, &status, &phase); err != nil {
			return "", err
		}
		lines = append(lines, strings.TrimSpace(fmt.Sprintf("%s %s %s %s", id, kind, status, phase)))
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return i18n.T(h.Language, "No archive management jobs."), nil
	}
	return strings.Join(lines, "\n"), nil
}
