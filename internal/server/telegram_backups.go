package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

// sizeText formats a byte count with binary units.
func sizeText(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	value := float64(n)
	i := 0
	for value >= 1024 && i < len(units)-1 {
		value /= 1024
		i++
	}
	if i == 0 {
		return strconv.FormatInt(n, 10) + " B"
	}
	return strconv.FormatFloat(value, 'f', 1, 64) + " " + units[i]
}

// queueBackup answers /backup: a durable request the backup worker picks up.
func (h *TelegramCommands) queueBackup(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate) (string, error) {
	if h.Backups == nil || !h.Backups() {
		return i18n.T(h.Language, "Backups are not configured."), nil
	}
	_, queued, err := queueBackup(ctx, tx, fmt.Sprintf("telegram:%d", u.UserID), h.clock())
	if err != nil {
		return "", err
	}
	if !queued {
		return i18n.T(h.Language, "A backup is already queued or running."), nil
	}
	return i18n.T(h.Language, "A backup has been queued."), nil
}

// backupsReport answers /backups with the last backup, the last failure,
// the offload queue and the restore. Like GET /api/backups it is for admins
// only: backup times, sizes and failure texts describe the operation.
func (h *TelegramCommands) backupsReport(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate) (string, error) {
	if !u.Admin {
		return i18n.T(h.Language, "Backup status is shown to admins only."), nil
	}
	var lines []string
	if h.Backups == nil || !h.Backups() {
		lines = append(lines, i18n.T(h.Language, "Backups are not configured."))
	} else {
		var created, status string
		var size int64
		err := tx.QueryRowContext(ctx, `SELECT updated_at,status,size_bytes FROM go_backups WHERE status IN ('verified','skipped')
			ORDER BY id DESC LIMIT 1`).Scan(&created, &status, &size)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			lines = append(lines, i18n.T(h.Language, "No backup has been made yet."))
		case err != nil:
			return "", err
		default:
			when := created
			if t, ok := parseStoredTime(created); ok {
				when = t.Format(time.RFC3339)
			}
			lines = append(lines, i18n.Tf(h.Language, "Last backup: %s (%s, %s)", when, i18n.T(h.Language, backupStatusText(status)), sizeText(size)))
		}
		var failedAt, message string
		err = tx.QueryRowContext(ctx, `SELECT updated_at,error FROM go_backups WHERE status='failed' ORDER BY id DESC LIMIT 1`).Scan(&failedAt, &message)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if err == nil {
			if t, ok := parseStoredTime(failedAt); ok {
				failedAt = t.Format(time.RFC3339)
			}
			lines = append(lines, i18n.Tf(h.Language, "Last failure: %s (%s)", failedAt, i18n.T(h.Language, message)))
		}
	}
	if h.Offload == nil || !h.Offload() {
		lines = append(lines, i18n.T(h.Language, "Offload is not configured."))
	} else {
		var pending, verified, failed int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(status='pending'),0),COALESCE(SUM(status='verified'),0),
			COALESCE(SUM(status='failed'),0) FROM go_segment_offloads`).Scan(&pending, &verified, &failed); err != nil {
			return "", err
		}
		lines = append(lines, i18n.Tf(h.Language, "Offload: %d uploaded, %d waiting, %d failed", verified, pending, failed))
	}
	from, err := getMeta(ctx, tx, "restored_from")
	if err != nil {
		return "", err
	}
	if from != "" {
		at, _ := getMeta(ctx, tx, "restored_at")
		if t, ok := parseStamp(at); ok {
			at = t.Format(time.RFC3339)
		}
		lines = append(lines, i18n.Tf(h.Language, "Restored from %s at %s", from, at))
	}
	return telegramText(h.Language, i18n.T(h.Language, "Backups and offload"), lines), nil
}

func backupStatusText(status string) string {
	return map[string]string{"verified": "verified", "skipped": "unchanged, not uploaded", "failed": "failed",
		"pruned": "removed by retention", "restored": "restored from this backup", "requested": "queued", "running": "running"}[status]
}

// configExport answers /config with the configuration export (without
// secrets) as a document, only to an admin in a private chat.
func (h *TelegramCommands) configExport(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate) (telegram.Reply, error) {
	if u.ChatID != u.UserID {
		return telegram.Reply{Text: i18n.T(h.Language, "The configuration is only sent in a private chat with the bot.")}, nil
	}
	doc, err := ExportConfig(ctx, tx, false, h.clock())
	if err != nil {
		return telegram.Reply{}, err
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return telegram.Reply{}, err
	}
	name := "oasa-config-" + h.clock().UTC().Format("20060102T150405Z") + ".json"
	path, sum, err := h.saveConfigExport(name, raw)
	if err != nil {
		return telegram.Reply{Text: i18n.T(h.Language, "The file is not available on this server.")}, nil
	}
	text := i18n.Tf(h.Language, "Configuration of %d stations, without the saved passwords and keys. Stream and programme source addresses and User-Agents may contain access tokens: keep the file private.", len(doc.Stations))
	return telegram.Reply{Text: text, Documents: []telegram.Document{{Path: path, Name: name, Caption: name, Size: int64(len(raw)), SHA256: sum}}}, nil
}

// saveConfigExport writes the export under <exports>/config for the
// dispatcher; files older than two days are removed.
func (h *TelegramCommands) saveConfigExport(name string, raw []byte) (string, string, error) {
	if h.Exports == "" {
		return "", "", errors.New("no exports directory")
	}
	root, err := filepath.Abs(h.Exports)
	if err != nil {
		return "", "", err
	}
	dir := filepath.Join(root, "config")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	digest := sha256.Sum256(raw)
	sum := hex.EncodeToString(digest[:])
	path := filepath.Join(dir, sum[:16]+"-"+name)
	if err := writeSynced(path+".tmp", raw); err != nil {
		return "", "", err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return "", "", err
	}
	if entries, err := os.ReadDir(dir); err == nil {
		cutoff := h.clock().Add(-48 * time.Hour)
		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && entry.Type().IsRegular() && info.ModTime().Before(cutoff) {
				_ = os.Remove(filepath.Join(dir, entry.Name()))
			}
		}
	}
	return path, sum, nil
}
