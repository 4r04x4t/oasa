package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/limits"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/transcribe"
)

// TelegramCommands only performs reads and durable intent writes inside tx.
type TelegramCommands struct {
	Recorders RecorderManager
	PublicURL string
	Exports   string
	// Language is the reply language ("en" or "hu").
	Language string
	// Transcribers enables /transcribe; the bot only queues local jobs.
	Transcribers map[string]transcribe.Engine
	// Now overrides the wall clock in tests.
	Now func() time.Time
	// FileLimit is the largest file sent as a document, in bytes; 0 means
	// telegram.MaxFileBytes.
	FileLimit int64
	// DailyBudget caps document uploads per 24 hours, in bytes; 0 means no
	// limit.
	DailyBudget int64
	// Downloads is who may get files: "off", "admins" (also when empty) or
	// "users".
	Downloads string
	// Limits answers /limits; nil reports the defaults with no activity.
	Limits *limits.Registry
	// LLM enables /summary, /translate and /ask; nil means off.
	LLM *LLMConfig
	// Destinations are the configured private destinations for /send.
	Destinations map[string]bool
	// Backups and Offload report whether database backups and segment
	// offload are configured (/backup, /backups).
	Backups func() bool
	Offload func() bool
	// Manage allows /delete_clip, /delete_day and /delete_range with
	// /confirm (OASA_TELEGRAM_MANAGE); ArchiveRemoteDelete allows
	// /delete_day … remote (OASA_ARCHIVE_REMOTE_DELETE).
	Manage              bool
	ArchiveRemoteDelete bool
	// App is the running server, for the upload overview and the
	// Archive.org queue (/uploads, /ia…, /apply); nil turns them off.
	App *Server
	// AllowSecrets lets admins save the Archive.org keys with /ia_keys in
	// a private chat (OASA_TELEGRAM_ALLOW_SECRETS).
	AllowSecrets bool
	// ShareLinkLength is how long a share link works; 0 means 24 hours.
	ShareLinkLength time.Duration
	// ClipFormat is the format of clips whose command names none; empty means
	// MP3. ClipPadding is added before and after a programme clip.
	ClipFormat  string
	ClipPadding time.Duration
	// ApplyDelay is the wait before /apply restarts; 0 means 3 seconds.
	ApplyDelay time.Duration
}

// helpLines are the /help lines, each translated on its own so features can
// add or change their own line.
var helpLines = []string{
	"/help - help",
	"/stations - stations",
	"/now ID - current title",
	"/history ID [PAGE] - track history",
	"/archives ID [PAGE] - archive",
	"/timeline ID [DAY] - recording coverage of a day (UTC)",
	"/jobs - jobs",
	"/clips [PAGE] - finished clips",
	"/get JOB - get a clip file",
	"/days ID [PAGE] - daily archive",
	"/day ID DATE - a day's notes and audio (DATE: 2026-12-31)",
	"/metalog ID DATE [tracklist|timestamps] - a day's titles as a TXT file (DATE: 2026-12-31)",
	"/clip ID START END - clip, at most 12 hours (admin); times in station time like 2026-03-01T14:00 or RFC3339 with offset; /clip_mp3 always makes MP3",
	"/clip_opus, /clip_flac, /clip_copy ID START END - Opus, FLAC or original-format clip (admin)",
	"/share JOB - download link (admin, private chat)",
	"/start_recording ID and /stop_recording ID - recording (admin)",
	"/transcribe ID START END - local transcript, at most 4 hours (admin)",
	"/transcript JOB - transcript",
	"/search TEXT [ID] - search transcripts, titles and programmes",
	"/programmes ID [DATE] [PAGE] - programme guide (UTC)",
	"/programme_clip PROGRAMME - clip of a programme (admin)",
	"/top ID [24h|7d|30d] - most played tracks",
	"/plays ID TEXT - when a track was played (last 10 in the past year)",
	"/limits - work pools and rate limits (admin)",
	"/usage - data and storage use and caps (destinations for admins)",
	"/send JOB s3|ftp - private copy of a clip (admin)",
	"/refresh ID DATE - update the day on Archive.org (admin)",
	"/backups - backups and offload (admin)",
	"/backup - back up the database now (admin)",
	"/config - configuration export without passwords and keys (admin, private chat)",
	"/ops - archive management jobs (admin)",
	"/delete_clip JOB, /delete_day ID DAY [remote], /delete_range ID START END - delete after /confirm (admin, when enabled)",
	"/confirm, /cancel_op - confirm or withdraw the pending deletion (admin)",
	"/uploads - where and how often each station uploads",
	"/stream ID - the station's stream URL",
	"/ia, /ia_station ID - Archive.org account and queue, a station's upload rule (admin)",
	"/ia_set ID KEY VALUE - change an upload rule: upload, period, format, prefix, destinations, indexes, clips (admin)",
	"/ia_confirm_rights ID - confirm the right to publish before uploads start (admin)",
	"/ia_pause, /ia_resume, /ia_retry JOB, /ia_skip JOB - Archive.org queue (admin)",
	"/ia_keys ACCESS SECRET - save Archive.org keys (admin, private chat, when allowed); /apply - apply saved settings (admin)",
}

func (h *TelegramCommands) help() string {
	lines := make([]string, len(helpLines))
	for i, line := range helpLines {
		lines[i] = i18n.T(h.Language, line)
	}
	policy := map[string]string{"off": "File downloads are turned off.", "admins": "File downloads: admins only.",
		"users": "File downloads: all allowed users."}[telegram.NormalizeDownloads(h.Downloads)]
	return strings.Join(append(lines, i18n.T(h.Language, policy)), "\n")
}

// mistypedReply answers a command that could not be read with its /help line.
func (h *TelegramCommands) mistypedReply(name string) string {
	switch name {
	case "start":
		return h.help()
	case "clip_mp3":
		name = "clip" // the same command, and the one /help lists
	}
	for _, line := range helpLines {
		for _, part := range strings.Split(line, "; ") {
			commands, _, _ := strings.Cut(part, " - ")
			if slices.Contains(strings.Fields(strings.ReplaceAll(commands, ",", " ")), "/"+name) {
				return i18n.T(h.Language, "This command could not be read. Usage:") + "\n" + i18n.T(h.Language, line)
			}
		}
	}
	return i18n.T(h.Language, "Unknown command; /help lists the commands.")
}

// HandleReply answers a command with text, and for downloads with buttons
// and files.
func (h *TelegramCommands) HandleReply(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (telegram.Reply, error) {
	switch update.Command {
	case "clips":
		return h.listClips(ctx, tx, update)
	case "get":
		return h.getClip(ctx, tx, update)
	case "days":
		return h.listDays(ctx, tx, update)
	case "day":
		return h.getDay(ctx, tx, update)
	case "metalog":
		return h.metalog(ctx, tx, update)
	case "search":
		return h.searchReply(ctx, tx, update.Argument)
	case "summary", "translate", "ask":
		return h.llmReply(ctx, tx, update)
	case "config":
		return h.configExport(ctx, tx, update)
	case "uploads", "stream", "ia", "ia_station", "ia_set", "ia_confirm_rights", "ia_rights", "ia_pause", "ia_resume",
		"ia_retry", "ia_skip", "ia_keys", "apply":
		return h.uploadsCommand(ctx, tx, update)
	}
	text, err := h.handleText(ctx, tx, update)
	return telegram.Reply{Text: text}, err
}

// Handle returns only the text of HandleReply.
func (h *TelegramCommands) Handle(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	reply, err := h.HandleReply(ctx, tx, update)
	return reply.Text, err
}

func (h *TelegramCommands) handleText(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	switch update.Command {
	case "help":
		return h.help(), nil
	case "mistyped":
		return h.mistypedReply(update.Argument), nil
	case "clip":
		return h.queueClip(ctx, tx, update.Argument)
	case "share":
		return h.shareClip(ctx, tx, update)
	case "transcribe":
		return h.queueTranscript(ctx, tx, update.Argument)
	case "transcript":
		return h.showTranscript(ctx, tx, update.Argument)
	case "splay":
		return h.searchMoment(ctx, tx, update.Argument)
	case "sclip":
		return h.searchClip(ctx, tx, update.Argument)
	case "timeline":
		return h.timelineReport(ctx, tx, update.Argument)
	case "programmes":
		return h.listProgrammes(ctx, tx, update.Argument)
	case "programme_clip":
		return h.queueProgrammeClip(ctx, tx, update.Argument)
	case "servers", "server", "mount", "observe", "unobserve":
		return h.observerCommand(ctx, tx, update)
	case "top", "plays":
		return h.trackStatsCommand(ctx, tx, update.Command, update.Argument)
	case "limits":
		return h.limitsReport(), nil
	case "usage":
		return h.usageReport(ctx, update.Admin)
	case "send":
		return h.queueSend(ctx, tx, update.Argument)
	case "refresh":
		return h.refreshDay(ctx, tx, update.Argument)
	case "backup":
		return h.queueBackup(ctx, tx, update)
	case "backups":
		return h.backupsReport(ctx, tx, update)
	case "ops", "confirm", "cancel_op", "delete_clip", "delete_day", "delete_range":
		return h.manage(ctx, tx, update)
	case "stations":
		rows, err := tx.QueryContext(ctx, `SELECT s.id,s.name,COALESCE(o.location,''),COALESCE(o.country,'') FROM stations s
			LEFT JOIN go_station_options o ON o.station_id=s.id ORDER BY s.name,s.id LIMIT 50`)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id int64
			var name, place, country string
			if err := rows.Scan(&id, &name, &place, &country); err != nil {
				return "", err
			}
			state, recovery := "unavailable", ""
			if h.Recorders != nil {
				state, _, recovery = h.Recorders.Snapshot(id)
			}
			if where := (stationLocation{Name: place, Country: country}).coverage(); where != "" {
				name += " – " + where
			}
			line := fmt.Sprintf("%d: %s (%s)", id, name, state)
			if recovery != "" {
				line += " – " + i18n.T(h.Language, recovery)
			}
			lines = append(lines, line)
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
		return telegramText(h.Language, i18n.T(h.Language, "Stations"), lines), nil
	case "jobs":
		rows, err := tx.QueryContext(ctx, `SELECT id,status FROM export_jobs WHERE status!='deleted' ORDER BY created_at DESC LIMIT 10`)
		if err != nil {
			return "", err
		}
		var lines []string
		for rows.Next() {
			var id, status string
			if err := rows.Scan(&id, &status); err != nil {
				rows.Close()
				return "", err
			}
			lines = append(lines, fmt.Sprintf("%s: %s", id, status))
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", err
		}
		if err := rows.Close(); err != nil {
			return "", err
		}
		rows, err = tx.QueryContext(ctx, `SELECT item_id,status FROM (
			SELECT item_id,status,created_at FROM go_archive_jobs UNION ALL
			SELECT item_id,status,created_at FROM go_archive_segment_jobs
			) ORDER BY created_at DESC LIMIT 10`)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		for rows.Next() {
			var item, status string
			if err := rows.Scan(&item, &status); err != nil {
				return "", err
			}
			lines = append(lines, fmt.Sprintf("Archive.org %s: %s", item, status))
		}
		if err := rows.Err(); err != nil {
			return "", err
		}
		copies, err := tx.QueryContext(ctx, `SELECT destination,remote_key,status FROM go_destination_uploads
			ORDER BY created_at DESC,id LIMIT 10`)
		if err != nil {
			return "", err
		}
		defer copies.Close()
		for copies.Next() {
			var dest, key, status string
			if err := copies.Scan(&dest, &key, &status); err != nil {
				return "", err
			}
			lines = append(lines, i18n.Tf(h.Language, "%s copy %s: %s", destinationLabel(dest), key, i18n.T(h.Language, status)))
		}
		if err := copies.Err(); err != nil {
			return "", err
		}
		return telegramText(h.Language, i18n.T(h.Language, "Jobs"), lines), nil
	case "now", "history", "archives", "start", "stop":
		id, page, ok := telegram.ParseStationPage(update.Argument)
		if !ok || ((update.Command == "now" || update.Command == "start" || update.Command == "stop") && strings.Contains(update.Argument, ":")) {
			return i18n.T(h.Language, "Invalid station ID."), nil
		}
		var name string
		if err := tx.QueryRowContext(ctx, "SELECT name FROM stations WHERE id=?", id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
			return i18n.T(h.Language, "Station not found."), nil
		} else if err != nil {
			return "", err
		}
		_, loc, err := loadStationZone(ctx, tx, id)
		if err != nil {
			return "", err
		}
		switch update.Command {
		case "start", "stop":
			if h.Recorders == nil {
				return i18n.T(h.Language, "The recorder is not available."), nil
			}
			if err := recordIntents(ctx, tx, id, update.Command == "start"); err != nil {
				return "", err
			}
			return i18n.T(h.Language, "The recording request has been queued durably."), nil
		case "now":
			programmeLine, err := h.currentProgrammeLine(ctx, tx, id)
			if err != nil {
				return "", err
			}
			withProgramme := func(text string) string {
				if programmeLine == "" {
					return text
				}
				return text + "\n" + programmeLine
			}
			if h.Recorders == nil {
				return withProgramme(i18n.Tf(h.Language, "%s: the current programme is not available.", name)), nil
			}
			state, track, _ := h.Recorders.CurrentTrack(id)
			if state != "connected" || track == nil || track.Raw == "" {
				return withProgramme(i18n.Tf(h.Language, "%s: the current programme is unknown.", name)), nil
			}
			lines := []string{track.Raw}
			var epoch float64
			var latest string
			err = tx.QueryRowContext(ctx, `SELECT timestamp_epoch,raw_text FROM metadata_logs WHERE station_id=?
				ORDER BY timestamp_epoch DESC,id DESC LIMIT 1`, id).Scan(&epoch, &latest)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			if err == nil && latest == track.Raw {
				lines = append(lines, i18n.Tf(h.Language, "Since %s", stationStamp(epochTime(epoch), loc, false)))
			}
			if programmeLine != "" {
				lines = append(lines, programmeLine)
			}
			return telegramText(h.Language, name, lines), nil
		case "history":
			// "No title" entries, ignored titles and flapping are hidden;
			// each title shows how long it played when that is known.
			rows, err := tx.QueryContext(ctx, `SELECT `+trackColumns+` FROM metadata_logs WHERE station_id=?
				AND no_title=0 AND ignored=0 AND flap=0 AND raw_text<>''
				ORDER BY timestamp_epoch DESC,id DESC LIMIT 10 OFFSET ?`, id, (page-1)*10)
			if err != nil {
				return "", err
			}
			var found []trackRow
			for rows.Next() {
				row, err := scanTrack(rows)
				if err != nil {
					rows.Close()
					return "", err
				}
				found = append(found, row)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return "", err
			}
			var lines []string
			for _, row := range found {
				one := []trackRow{row}
				if err := fillTrackEnds(ctx, tx, id, one, time.Now()); err != nil {
					return "", err
				}
				line := stationStamp(epochTime(row.Epoch), loc, true) + " " + row.Raw
				if one[0].End > row.Epoch {
					line += " (" + formatPlayLength(one[0].End-row.Epoch) + ")"
				}
				lines = append(lines, line)
			}
			return telegramText(h.Language, i18n.Tf(h.Language, "%s - track changes (page %d)", name, page), lines), nil
		case "archives":
			rows, err := tx.QueryContext(ctx, `SELECT start_time,end_time FROM segments WHERE station_id=? AND status='completed'
				ORDER BY id DESC LIMIT 10 OFFSET ?`, id, (page-1)*10)
			if err != nil {
				return "", err
			}
			defer rows.Close()
			var lines []string
			for rows.Next() {
				var start, end string
				if err := rows.Scan(&start, &end); err != nil {
					return "", err
				}
				from, fromErr := time.Parse(time.RFC3339Nano, start)
				to, toErr := time.Parse(time.RFC3339Nano, end)
				if fromErr != nil || toErr != nil {
					lines = append(lines, start+" – "+end)
					continue
				}
				lines = append(lines, stationRange(from, to, loc, true))
			}
			if err := rows.Err(); err != nil {
				return "", err
			}
			if h.PublicURL != "" {
				lines = append(lines, h.PublicURL+"/?station="+strconv.FormatInt(id, 10))
			}
			return telegramText(h.Language, i18n.Tf(h.Language, "%s - archive (page %d)", name, page), lines), nil
		}
	}
	return i18n.T(h.Language, "This action is not supported."), nil
}

func telegramText(lang, heading string, lines []string) string {
	text := strings.ToValidUTF8(heading, "�")
	for _, line := range lines {
		line = strings.ToValidUTF8(line, "�")
		if telegram.Length(text)+telegram.Length(line)+1 > 3900 {
			break
		}
		text += "\n" + line
	}
	if len(lines) == 0 {
		text += "\n" + i18n.T(lang, "No data to show.")
	}
	return telegram.Cut(text, 4000)
}

// formatPlayLength shows how long a title played, as M:SS or H:MM:SS.
func formatPlayLength(seconds float64) string {
	total := int64(seconds + 0.5)
	if total >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", total/3600, total%3600/60, total%60)
	}
	return fmt.Sprintf("%d:%02d", total/60, total%60)
}

// refreshDay queues an update of an uploaded day on Archive.org (a durable
// request inside the dispatcher transaction; no network here).
func (h *TelegramCommands) refreshDay(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	id, day, ok := telegram.ParseStationDay(argument)
	if !ok || day == "" {
		return i18n.T(h.Language, "Invalid station or day."), nil
	}
	queued, err := requestDayRefresh(ctx, tx, id, day, time.Now().UTC())
	if err != nil {
		return "", err
	}
	if !queued {
		return i18n.T(h.Language, "This day has not been uploaded to Archive.org."), nil
	}
	return i18n.T(h.Language, "The update of this day on Archive.org has been queued."), nil
}

// dayFileLabel is the shown name of a kind of daily archive file.
func dayFileLabel(language, kind string) string {
	labels := map[string]string{"audio": "Audio", "notes": "Notes", "transcript": "Transcript", "subtitles": "Subtitles", "summary": "Summary",
		"translation": "Translation"}
	if labels[kind] == "" {
		return kind
	}
	return i18n.T(language, labels[kind])
}

// dayUpdateLines are the /day lines about hourly progress, files by their
// latest revision and the Archive.org description.
func dayUpdateLines(ctx context.Context, tx *sql.Tx, language string, station int64, day, status string) ([]string, error) {
	var lines []string
	if status == "hourly" {
		var verified, failed, waiting int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(sum(status IN ('verified','empty')),0),COALESCE(sum(status='failed'),0),
			COALESCE(sum(status NOT IN ('verified','empty','failed')),0) FROM go_daily_archive_parts WHERE station_id=? AND day=? AND part LIKE 'h%'`,
			station, day).Scan(&verified, &failed, &waiting); err != nil {
			return nil, err
		}
		lines = append(lines, i18n.Tf(language, "Hours: %d done, %d failed, %d waiting", verified, failed, waiting))
	}
	rows, err := tx.QueryContext(ctx, `SELECT kind,part,status FROM go_daily_archive_files f WHERE station_id=? AND day=? AND status!='superseded'
		AND NOT EXISTS (SELECT 1 FROM go_daily_archive_files n WHERE n.station_id=f.station_id AND n.day=f.day AND n.filename=f.filename
		AND n.revision>f.revision) AND (kind!='audio' OR part NOT LIKE 'h%') AND kind!='meta' ORDER BY kind,part LIMIT 20`, station, day)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var kind, part, fileStatus string
		if err := rows.Scan(&kind, &part, &fileStatus); err != nil {
			rows.Close()
			return nil, err
		}
		label := dayFileLabel(language, kind)
		if strings.HasPrefix(part, "late") {
			label = i18n.Tf(language, "Later addition %s", strings.TrimLeft(strings.TrimPrefix(part, "late"), "0"))
		}
		lines = append(lines, label+": "+i18n.T(language, fileStatus))
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var metadata string
	err = tx.QueryRowContext(ctx, `SELECT status FROM go_daily_archive_metadata WHERE station_id=? AND day=?`, station, day).Scan(&metadata)
	if err == nil {
		lines = append(lines, i18n.T(language, "Archive.org description")+": "+i18n.T(language, metadataStatusLabels[metadata]))
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return lines, nil
}

// metadataStatusLabels are the shown states of a day's description.
var metadataStatusLabels = map[string]string{"init": "checking", "current": "up to date", "pending": "update waiting",
	"writing": "updating", "failed": "update failed", "held": "not updated automatically"}
