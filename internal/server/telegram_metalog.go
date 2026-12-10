package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

// metalog answers /metalog ID DATE [tracklist|timestamps]: the station's
// titles of a UTC day as a TXT document, rendered from the database in the
// chosen format (the station's choice by default), under the same policy as
// the other downloads.
func (h *TelegramCommands) metalog(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate) (telegram.Reply, error) {
	id, day, format, ok := telegram.ParseMetalog(u.Argument)
	if !ok {
		return telegram.Reply{Text: i18n.T(h.Language, "Invalid station or day.")}, nil
	}
	if !h.mayDownload(u) {
		return telegram.Reply{Text: h.policyText()}, nil
	}
	var name string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM stations WHERE id=?", id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return telegram.Reply{Text: i18n.T(h.Language, "Station not found.")}, nil
	} else if err != nil {
		return telegram.Reply{}, err
	}
	file, err := stationTitleLog(ctx, tx, id, day, format)
	switch {
	case errors.Is(err, errTitleLogTooLarge):
		return telegram.Reply{Text: i18n.T(h.Language, "The title log is too large")}, nil
	case errors.Is(err, errBadTitleLogDate), errors.Is(err, errBadTitleLogFormat):
		return telegram.Reply{Text: i18n.T(h.Language, "Invalid station or day.")}, nil
	case err != nil:
		return telegram.Reply{}, err
	}
	heading := i18n.Tf(h.Language, "%s – titles of %s (UTC)", name, day)
	path, sum, err := h.saveTitleLog(file)
	if err != nil {
		return telegram.Reply{Text: heading + "\n" + i18n.T(h.Language, "The file is not available on this server.")}, nil
	}
	f := downloadFile{Path: path, Name: file.Name, Caption: limitCaption(name + ", " + day + " (UTC)"), SHA256: sum, Size: int64(len(file.Content))}
	var state deliveryState
	line, doc, err := h.fileDelivery(ctx, tx, u, f, &state)
	if err != nil {
		return telegram.Reply{}, err
	}
	reply := telegram.Reply{Text: heading + "\n" + line}
	if doc != nil {
		reply.Documents = []telegram.Document{*doc}
	}
	return reply, nil
}

// saveTitleLog writes a rendered title log under <exports>/metalog for the
// dispatcher to send. The name includes the content hash, so a file waiting
// to be sent is never changed; files older than two days are removed.
func (h *TelegramCommands) saveTitleLog(file titleLogFile) (string, string, error) {
	if h.Exports == "" {
		return "", "", errors.New("no exports directory")
	}
	root, err := filepath.Abs(h.Exports)
	if err != nil {
		return "", "", err
	}
	dir := filepath.Join(root, "metalog")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	digest := sha256.Sum256(file.Content)
	sum := hex.EncodeToString(digest[:])
	path := filepath.Join(dir, strings.TrimSuffix(file.Name, ".txt")+"-"+sum[:16]+".txt")
	if info, err := os.Stat(path); err != nil || info.Size() != int64(len(file.Content)) {
		temp := path + ".tmp"
		if err := writeSynced(temp, file.Content); err != nil {
			return "", "", err
		}
		if err := os.Rename(temp, path); err != nil {
			return "", "", err
		}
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
