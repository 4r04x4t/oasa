package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/archive"
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

// Telegram downloads: /clips and /days list finished clips and archived
// days; /get and /day send them as documents when they are small enough,
// or as a verified Archive.org link or a 24-hour share link otherwise. The
// handler only queues the documents; the dispatcher sends them.

const telegramListPage = 8

var telegramExtension = regexp.MustCompile(`^\.[a-z0-9]{1,5}$`)

func (h *TelegramCommands) clock() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

func (h *TelegramCommands) fileLimit() int64 {
	if h.FileLimit <= 0 || h.FileLimit > telegram.MaxFileBytes {
		return telegram.MaxFileBytes
	}
	return h.FileLimit
}

// mayDownload reports whether the downloads policy lets this user get files
// at all (the chat is checked separately).
func (h *TelegramCommands) mayDownload(u telegram.AcceptedUpdate) bool {
	switch telegram.NormalizeDownloads(h.Downloads) {
	case "users":
		return true
	case "admins":
		return u.Admin
	}
	return false
}

// policyText explains why a user gets no files.
func (h *TelegramCommands) policyText() string {
	if telegram.NormalizeDownloads(h.Downloads) == "off" {
		return i18n.T(h.Language, "Downloading through the bot is turned off.")
	}
	return i18n.T(h.Language, "File downloads: admins only.")
}

// pageButtons is a Previous/Next row for prefix:PAGE callbacks.
func (h *TelegramCommands) pageButtons(prefix string, page int, more bool) []telegram.InlineButton {
	var row []telegram.InlineButton
	if page > 1 {
		row = append(row, telegram.InlineButton{Text: i18n.T(h.Language, "Previous"), Data: prefix + ":" + strconv.Itoa(page-1)})
	}
	if more && page < 1000 {
		row = append(row, telegram.InlineButton{Text: i18n.T(h.Language, "Next"), Data: prefix + ":" + strconv.Itoa(page+1)})
	}
	return row
}

// numberedButtons lays out buttons 4 to a row.
func numberedButtons(buttons []telegram.InlineButton) [][]telegram.InlineButton {
	var rows [][]telegram.InlineButton
	for len(buttons) > 0 {
		n := min(4, len(buttons))
		rows = append(rows, buttons[:n])
		buttons = buttons[n:]
	}
	return rows
}

func (h *TelegramCommands) listClips(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate) (telegram.Reply, error) {
	page, err := strconv.Atoi(u.Argument)
	if err != nil || page < 1 || page > 1000 {
		page = 1
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.id,s.name,e.start_time,e.end_time,COALESCE(e.file_size,0) FROM export_jobs e
		JOIN stations s ON s.id=e.station_id WHERE e.status='completed' ORDER BY e.created_at DESC,e.id LIMIT ? OFFSET ?`,
		telegramListPage, (page-1)*telegramListPage)
	if err != nil {
		return telegram.Reply{}, err
	}
	defer rows.Close()
	download := h.mayDownload(u)
	var lines []string
	var numbered []telegram.InlineButton
	for rows.Next() {
		var id, name, start, end string
		var size int64
		if err := rows.Scan(&id, &name, &start, &end, &size); err != nil {
			return telegram.Reply{}, err
		}
		n := len(lines) + 1
		line := fmt.Sprintf("%d. %s – %s, %s, %s", n, id, name, utcRange(start, end), formatMB(size))
		if download {
			if len(id) <= 56 {
				numbered = append(numbered, telegram.InlineButton{Text: strconv.Itoa(n), Data: "get:" + id})
			} else {
				line += " (/get " + id + ")"
			}
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return telegram.Reply{}, err
	}
	buttons := numberedButtons(numbered)
	if row := h.pageButtons("clips", page, len(lines) == telegramListPage); len(row) != 0 {
		buttons = append(buttons, row)
	}
	return telegram.Reply{Text: telegramText(h.Language, i18n.Tf(h.Language, "Clips (page %d)", page), lines), Buttons: buttons}, nil
}

// utcRange shows a stored RFC3339 range compactly in UTC.
func utcRange(start, end string) string {
	from, fromErr := time.Parse(time.RFC3339Nano, start)
	to, toErr := time.Parse(time.RFC3339Nano, end)
	if fromErr != nil || toErr != nil {
		return start + " – " + end
	}
	return stationRange(from, to, time.UTC, true)
}

func (h *TelegramCommands) listDays(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate) (telegram.Reply, error) {
	id, page, ok := telegram.ParseStationPage(u.Argument)
	if !ok {
		return telegram.Reply{Text: i18n.T(h.Language, "Invalid station ID.")}, nil
	}
	var name string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM stations WHERE id=?", id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return telegram.Reply{Text: i18n.T(h.Language, "Station not found.")}, nil
	} else if err != nil {
		return telegram.Reply{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT day,status,recorded_seconds,gap_count FROM go_daily_archive_days WHERE station_id=?
		ORDER BY day DESC LIMIT ? OFFSET ?`, id, telegramListPage, (page-1)*telegramListPage)
	if err != nil {
		return telegram.Reply{}, err
	}
	defer rows.Close()
	station := strconv.FormatInt(id, 10)
	var lines []string
	var numbered []telegram.InlineButton
	for rows.Next() {
		var day, status string
		var recorded float64
		var gaps int
		if err := rows.Scan(&day, &status, &recorded, &gaps); err != nil {
			return telegram.Reply{}, err
		}
		lines = append(lines, day+" – "+i18n.T(h.Language, status)+" – "+h.coverageText(recorded, gaps))
		switch status {
		case "local", "uploading", "verified", "failed":
			if len(day) == 10 {
				numbered = append(numbered, telegram.InlineButton{Text: day[5:], Data: "day:" + station + ":" + day})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return telegram.Reply{}, err
	}
	buttons := numberedButtons(numbered)
	if row := h.pageButtons("days:"+station, page, len(lines) == telegramListPage); len(row) != 0 {
		buttons = append(buttons, row)
	}
	if len(buttons) == 0 {
		// Nothing to open or page through: offer the station's other views.
		buttons = [][]telegram.InlineButton{{
			{Text: i18n.T(h.Language, "Now playing"), Data: "now:" + station},
			{Text: i18n.T(h.Language, "Track history"), Data: "history:" + station},
			{Text: i18n.T(h.Language, "Archive"), Data: "archives:" + station},
		}}
	}
	return telegram.Reply{Text: telegramText(h.Language, i18n.Tf(h.Language, "%s - daily archive (page %d)", name, page), lines),
		Buttons: buttons}, nil
}

func (h *TelegramCommands) coverageText(recorded float64, gaps int) string {
	text := clock(time.Duration(recorded * float64(time.Second)))
	if gaps > 0 {
		text = i18n.Tf(h.Language, "%s, %d gaps", text, gaps)
	}
	return text
}

func (h *TelegramCommands) getClip(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate) (telegram.Reply, error) {
	if !h.mayDownload(u) {
		return telegram.Reply{Text: h.policyText()}, nil
	}
	id := u.Argument
	if !safeJobID.MatchString(id) {
		return telegram.Reply{Text: i18n.T(h.Language, "Invalid clip ID.")}, nil
	}
	var station int64
	var name, slug, start, end, outputPath, status string
	err := tx.QueryRowContext(ctx, `SELECT e.station_id,s.name,s.slug,e.start_time,e.end_time,COALESCE(e.output_path,''),e.status
		FROM export_jobs e JOIN stations s ON s.id=e.station_id WHERE e.id=?`, id).
		Scan(&station, &name, &slug, &start, &end, &outputPath, &status)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != "completed" {
		return telegram.Reply{Text: i18n.T(h.Language, "Completed clip not found.")}, nil
	}
	if err != nil {
		return telegram.Reply{}, err
	}
	if remote, err := exportStoredRemotely(ctx, tx, id); err != nil {
		return telegram.Reply{}, err
	} else if remote {
		return telegram.Reply{Text: i18n.T(h.Language, storedRemoteDetail)}, nil
	}
	from, fromErr := time.Parse(time.RFC3339Nano, start)
	to, toErr := time.Parse(time.RFC3339Nano, end)
	if fromErr != nil || toErr != nil {
		return telegram.Reply{Text: i18n.T(h.Language, "Completed clip not found.")}, nil
	}
	_, loc, err := loadStationZone(ctx, tx, station)
	if err != nil {
		return telegram.Reply{}, err
	}
	when := stationRange(from, to, loc, true)
	f := downloadFile{ShareTable: "share_tokens", ShareTarget: id, Caption: limitCaption(name + ", " + when)}
	err = tx.QueryRowContext(ctx, `SELECT item_id,filename FROM go_archive_jobs WHERE export_id=? AND status='verified'
		ORDER BY updated_at DESC LIMIT 1`, id).Scan(&f.ArchiveItem, &f.ArchiveName)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return telegram.Reply{}, err
	}
	ext := exportExtension(outputPath)
	if !telegramExtension.MatchString(ext) {
		ext = ".bin"
	}
	f.Name = slug + "-" + from.UTC().Format("20060102T150405Z") + "-" + to.UTC().Format("20060102T150405Z") + ext
	if len(f.Name) > 255 {
		f.Name = id + ext
	}
	heading := id + " – " + name + ", " + when
	var state deliveryState
	if f.Path, f.Size, err = h.localExport(outputPath); err != nil {
		return telegram.Reply{Text: heading + "\n" + h.missingFile(f)}, nil
	}
	var sum string
	var artifactSize int64
	err = tx.QueryRowContext(ctx, `SELECT sha256,size_bytes FROM go_export_artifacts WHERE job_id=?`, id).Scan(&sum, &artifactSize)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return telegram.Reply{}, err
	}
	if err == nil && artifactSize == f.Size && sha256Hex.MatchString(sum) {
		f.SHA256 = sum
	}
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

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// localExport resolves a clip file under the exports directory.
func (h *TelegramCommands) localExport(outputPath string) (string, int64, error) {
	if h.Exports == "" || outputPath == "" {
		return "", 0, errors.New("not available")
	}
	path, err := archive.SafePath(h.Exports, outputPath)
	if err != nil {
		return "", 0, err
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return "", 0, errors.New("not available")
	}
	return path, info.Size(), nil
}

// missingFile is the line for a file that is not on this server.
func (h *TelegramCommands) missingFile(f downloadFile) string {
	if f.ArchiveItem != "" {
		return i18n.Tf(h.Language, "Archive.org copy: %s", archiveDownloadURL(f.ArchiveItem, f.ArchiveName))
	}
	return i18n.T(h.Language, "The file is not available on this server.")
}

func (h *TelegramCommands) getDay(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate) (telegram.Reply, error) {
	id, day, ok := telegram.ParseStationDay(u.Argument)
	if !ok || day == "" {
		return telegram.Reply{Text: i18n.T(h.Language, "Invalid station or day.")}, nil
	}
	var name string
	if err := tx.QueryRowContext(ctx, "SELECT name FROM stations WHERE id=?", id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return telegram.Reply{Text: i18n.T(h.Language, "Station not found.")}, nil
	} else if err != nil {
		return telegram.Reply{}, err
	}
	var status, item string
	var recorded float64
	var gaps int
	err := tx.QueryRowContext(ctx, `SELECT status,recorded_seconds,gap_count,item_id FROM go_daily_archive_days WHERE station_id=? AND day=?`,
		id, day).Scan(&status, &recorded, &gaps, &item)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != "local" && status != "uploading" && status != "verified" && status != "failed" &&
		status != "hourly" && status != "updating" {
		return telegram.Reply{Text: i18n.T(h.Language, "Day not found or not archived yet.")}, nil
	}
	if err != nil {
		return telegram.Reply{}, err
	}
	lines := []string{
		i18n.Tf(h.Language, "%s – %s (UTC): %s recorded, %d gaps", name, day, clock(time.Duration(recorded*float64(time.Second))), gaps),
		i18n.T(h.Language, "Status") + ": " + i18n.T(h.Language, status),
	}
	extra, err := dayUpdateLines(ctx, tx, h.Language, id, day, status)
	if err != nil {
		return telegram.Reply{}, err
	}
	lines = append(lines, extra...)
	if item != "" && (status == "verified" || status == "updating") {
		lines = append(lines, "https://archive.org/details/"+url.PathEscape(item))
	}
	if !h.mayDownload(u) {
		lines = append(lines, h.policyText())
		return telegram.Reply{Text: telegramText(h.Language, lines[0], lines[1:])}, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,kind,filename,path,sha256,size_bytes,status,item_id FROM go_daily_archive_files f
		WHERE station_id=? AND day=? AND status!='superseded' AND kind!='meta' AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n
		WHERE n.station_id=f.station_id AND n.day=f.day AND n.filename=f.filename AND n.revision>f.revision)
		ORDER BY CASE kind WHEN 'notes' THEN 0 WHEN 'audio' THEN 1 ELSE 2 END,kind,filename`, id, day)
	if err != nil {
		return telegram.Reply{}, err
	}
	type dayFile struct {
		id, kind, filename, path, sum, status, item string
		size                                        int64
	}
	var files []dayFile
	for rows.Next() {
		var f dayFile
		if err := rows.Scan(&f.id, &f.kind, &f.filename, &f.path, &f.sum, &f.size, &f.status, &f.item); err != nil {
			rows.Close()
			return telegram.Reply{}, err
		}
		files = append(files, f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return telegram.Reply{}, err
	}
	reply := telegram.Reply{}
	var state deliveryState
	unsent := 0
	for _, file := range files {
		label := dayFileLabel(h.Language, file.kind)
		f := downloadFile{Name: file.filename, ShareTable: "go_daily_share_tokens", ShareTarget: file.id,
			Caption: limitCaption(name + " – " + day + " (UTC)")}
		if file.item != "" && (file.status == "verified" || file.status == "removed") {
			f.ArchiveItem, f.ArchiveName = file.item, file.filename
		}
		if file.status == "removed" {
			lines = append(lines, label+": "+h.missingFile(f))
			continue
		}
		path, err := localDayFile(h.Exports, file.path)
		var info os.FileInfo
		if err == nil {
			info, err = os.Stat(path)
		}
		if err != nil || info.Size() != file.size {
			lines = append(lines, label+": "+h.missingFile(f))
			continue
		}
		if len(reply.Documents) == 3 {
			// A day in hourly parts has many files: name their Archive.org
			// copies, but make no share link for each of the others.
			if f.ArchiveItem != "" {
				lines = append(lines, label+": "+h.missingFile(f))
			} else {
				unsent++
			}
			continue
		}
		f.Path, f.Size = path, file.size
		if sha256Hex.MatchString(file.sum) {
			f.SHA256 = file.sum
		}
		line, doc, err := h.fileDelivery(ctx, tx, u, f, &state)
		if err != nil {
			return telegram.Reply{}, err
		}
		lines = append(lines, label+": "+line)
		if doc != nil {
			reply.Documents = append(reply.Documents, *doc)
		}
	}
	if unsent > 0 {
		lines = append(lines, i18n.Tf(h.Language,
			"Files not sent: %d. The bot sends at most 3 at a time; download the others in the web interface, in the Archive section.", unsent))
	}
	reply.Text = telegramText(h.Language, lines[0], lines[1:])
	return reply, nil
}

// downloadFile is a local file offered through Telegram.
type downloadFile struct {
	Path, Name, Caption, SHA256 string
	// ArchiveItem and ArchiveName name a verified Archive.org copy.
	ArchiveItem, ArchiveName string
	// ShareTable and ShareTarget say where a share link is stored.
	ShareTable, ShareTarget string
	Size                    int64
}

// deliveryState carries the upload budget and queue counts across the files
// of one reply.
type deliveryState struct {
	loaded  bool
	used    int64
	waiting int
}

// fileDelivery decides how one file reaches the user: as a document when it
// fits the size limit, the downloads policy, the chat rule and the daily
// budget; otherwise as the verified Archive.org link; otherwise, for an
// admin in a private chat, as a 24-hour share link created in tx;
// otherwise with an explanation.
func (h *TelegramCommands) fileDelivery(ctx context.Context, tx *sql.Tx, u telegram.AcceptedUpdate, f downloadFile,
	state *deliveryState) (string, *telegram.Document, error) {
	if !state.loaded {
		var err error
		if state.used, err = telegram.UploadedBytesSince(ctx, tx, h.clock().Add(-24*time.Hour)); err != nil {
			return "", nil, err
		}
		if state.waiting, err = telegram.WaitingDocuments(ctx, tx); err != nil {
			return "", nil, err
		}
		state.loaded = true
	}
	limit := h.fileLimit()
	private := u.ChatID == u.UserID
	var reason string
	switch {
	case !telegram.MayDownload(h.Downloads, u.Admin, u.UserID, u.ChatID):
		reason = i18n.T(h.Language, "Files are only sent in a private chat with the bot.")
	case f.Size > limit:
		reason = i18n.Tf(h.Language, "The file is larger than %d MB, the limit for Telegram.", limit/1_000_000)
	case state.waiting >= telegram.MaxWaitingDocuments:
		reason = i18n.T(h.Language, "Too many files are waiting to be sent; try again later.")
	default:
		known, err := telegram.KnownFile(ctx, tx, f.SHA256, f.Size)
		if err != nil {
			return "", nil, err
		}
		if !known && h.DailyBudget > 0 && state.used+f.Size > h.DailyBudget {
			reason = i18n.T(h.Language, "The Telegram file budget for the last 24 hours is used up; a link is sent instead.")
			break
		}
		if !known && h.App != nil && h.App.Usage.OutboundBlocked(f.Size) {
			reason = i18n.T(h.Language, "The monthly outgoing data cap is reached; a link is sent instead.")
			break
		}
		if !known {
			state.used += f.Size
		}
		state.waiting++
		line := i18n.Tf(h.Language, "Sending as a file (%s).", formatMB(f.Size))
		if f.ArchiveItem != "" {
			line += "\n" + i18n.Tf(h.Language, "Archive.org copy: %s", archiveDownloadURL(f.ArchiveItem, f.ArchiveName))
		}
		return line, &telegram.Document{Path: f.Path, Name: f.Name, Caption: f.Caption, Size: f.Size, SHA256: f.SHA256}, nil
	}
	switch {
	case f.ArchiveItem != "":
		return reason + "\n" + i18n.Tf(h.Language, "Archive.org copy: %s", archiveDownloadURL(f.ArchiveItem, f.ArchiveName)), nil, nil
	case f.ShareTable == "":
		// Files without share links (title logs) are offered in the web
		// interface instead.
		return reason + "\n" + i18n.T(h.Language, "Download it in the web interface, in the Archive section."), nil, nil
	case !u.Admin:
		return reason + "\n" + i18n.T(h.Language, "Ask an admin in a private chat for a download link."), nil, nil
	case !private:
		// Share links are bearer URLs: never post them in a group.
		return reason + "\n" + i18n.T(h.Language, "Download links are only sent in a private chat with the bot."), nil, nil
	case h.PublicURL == "":
		return reason + "\n" + i18n.T(h.Language, "The public HTTPS address is not configured."), nil, nil
	}
	_, token, _, err := insertShare(ctx, tx, f.ShareTable, f.ShareTarget, 24*time.Hour, h.clock())
	if err != nil {
		return "", nil, err
	}
	return reason + "\n" + i18n.T(h.Language, "Link valid for 24 hours, usable by anyone who has it:") + "\n" + h.PublicURL + "/share/" + token, nil, nil
}

// archiveDownloadURL is the public download address of a file in an
// Archive.org item.
func archiveDownloadURL(item, filename string) string {
	return "https://archive.org/download/" + url.PathEscape(item) + "/" + url.PathEscape(filename)
}

// formatMB shows a size in megabytes (10^6 bytes) with one decimal place.
func formatMB(bytes int64) string {
	return fmt.Sprintf("%.1f MB", float64(bytes)/1e6)
}

// limitCaption keeps a document caption within Telegram's 1024 bytes.
func limitCaption(text string) string {
	text = strings.ToValidUTF8(text, "�")
	for len(text) > 1024 {
		_, size := utf8.DecodeLastRuneInString(text)
		text = text[:len(text)-size]
	}
	return text
}
