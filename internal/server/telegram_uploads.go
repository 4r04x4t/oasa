package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/settings"
	"onlineaudiostreamarchiver/internal/telegram"
)

// Uploads and Archive.org from Telegram: /uploads (allowed users), /stream
// (allowed users), and the admin commands /ia, /ia_station, /ia_set,
// /ia_confirm_rights, /ia_pause, /ia_resume, /ia_retry, /ia_skip, /ia_keys
// and /apply. Like every handler, these only read and write inside the
// transaction; /apply restarts the worker after the reply was stored.

// rightsWindow is how long the "I confirm" button of /ia_confirm_rights is
// valid.
const rightsWindow = 5 * time.Minute

// queueReasonTexts are the queue states, as in the web interface.
var queueReasonTexts = map[string]string{"min_interval": "minimum interval", "item_spacing": "spacing per item",
	"slowdown_backoff": "Archive.org asked to slow down", "over_limit": "Archive.org is busy", "daily_cap": "daily file limit reached",
	"paused_auth": "keys rejected", "paused_manual": "paused by an administrator", "rate_limited": "waiting to retry",
	"cap_reached": "data cap reached", "idle": "idle"}

func (h *TelegramCommands) uploadsCommand(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (telegram.Reply, error) {
	text := func(s string, err error) (telegram.Reply, error) { return telegram.Reply{Text: s}, err }
	if update.Command == "stream" {
		return h.streamURL(ctx, tx, update.Argument)
	}
	if h.App == nil {
		return text(i18n.T(h.Language, "Upload information is not available."), nil)
	}
	switch update.Command {
	case "uploads":
		return text(h.uploadsReport(ctx, tx))
	case "ia":
		return text(h.archiveReport(ctx, tx))
	case "ia_station":
		return text(h.stationRuleReport(ctx, tx, update.Argument))
	case "ia_set":
		return text(h.setRule(ctx, tx, update.Argument))
	case "ia_confirm_rights":
		return h.requestRights(ctx, tx, update)
	case "ia_rights":
		return text(h.confirmRights(ctx, tx, update))
	case "ia_pause":
		if err := pauseArchiveQueueWith(ctx, tx, h.now(), h.App.ArchiveKeyFingerprint); err != nil {
			return telegram.Reply{}, err
		}
		return text(i18n.T(h.Language, "Archive.org uploads are paused until /ia_resume."), nil)
	case "ia_resume":
		if err := resumeArchiveQueueWith(ctx, tx, h.now()); err != nil {
			return telegram.Reply{}, err
		}
		return text(i18n.T(h.Language, "Archive.org uploads are resumed."), nil)
	case "ia_retry", "ia_skip":
		return text(h.jobAction(ctx, tx, update))
	case "ia_keys":
		return text(h.saveArchiveKeys(ctx, tx, update))
	case "apply":
		return text(h.applySettings(), nil)
	}
	return text(i18n.T(h.Language, "Upload information is not available."), nil)
}

// streamURL answers /stream ID with the stream address; the dispatcher
// shows the last line as code.
func (h *TelegramCommands) streamURL(ctx context.Context, tx *sql.Tx, argument string) (telegram.Reply, error) {
	id, err := strconv.ParseInt(argument, 10, 64)
	if err != nil {
		return telegram.Reply{Text: i18n.T(h.Language, "Station not found.")}, nil
	}
	var name, url string
	err = tx.QueryRowContext(ctx, `SELECT name,stream_url FROM stations WHERE id=?`, id).Scan(&name, &url)
	if errors.Is(err, sql.ErrNoRows) || err == nil && url == "" {
		return telegram.Reply{Text: i18n.T(h.Language, "Station not found.")}, nil
	}
	if err != nil {
		return telegram.Reply{}, err
	}
	return telegram.Reply{Text: limitLine(name, 200) + ":\n" + limitLine(url, 2048)}, nil
}

func limitLine(text string, n int) string {
	text = strings.ToValidUTF8(strings.ReplaceAll(strings.ReplaceAll(text, "\r", " "), "\n", " "), "�")
	if len(text) > n {
		text = text[:n]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	return text
}

// whereText is "S3 + Archive.org · daily · clips" or "local only".
func (h *TelegramCommands) whereText(u stationUploads) string {
	where, frequency := u.summary()
	if where == "" {
		return i18n.T(h.Language, "local only")
	}
	text := where + " · " + i18n.T(h.Language, frequency)
	if u.Clips {
		text += " · " + i18n.T(h.Language, "clips")
	}
	if u.LateTranscripts {
		text += " · " + i18n.T(h.Language, "transcripts")
	}
	return text
}

func (h *TelegramCommands) queueLines(overview map[string]any) []string {
	queue, _ := overview["queue"].(map[string]any)
	count := func(key string) int { n, _ := queue[key].(int); return n }
	lines := []string{i18n.Tf(h.Language, "Archive.org queue: %d waiting, %d uploading, %d waiting for verification, %d unverified, %d failed.",
		count("pending"), count("uploading"), count("verifying"), count("unverified"), count("failed")+count("conflict"))}
	reason, _ := queue["reason"].(string)
	next, _ := queue["next_allowed_at"].(string)
	label := i18n.T(h.Language, queueReasonTexts[reason])
	if label == "" {
		label = reason
	}
	if next != "" {
		lines = append(lines, i18n.Tf(h.Language, "Next allowed upload: %s (%s).", next, label))
	} else {
		lines = append(lines, i18n.Tf(h.Language, "Queue: %s.", label))
	}
	if limit, _ := queue["daily_file_cap"].(int); limit > 0 {
		lines = append(lines, i18n.Tf(h.Language, "Files today: %d of %d.", count("files_today"), limit))
	}
	return lines
}

// uploadsReport answers /uploads: where and how often each station
// uploads, the queue and the next allowed upload; no account details.
func (h *TelegramCommands) uploadsReport(ctx context.Context, tx *sql.Tx) (string, error) {
	overview, err := h.App.uploadsOverview(ctx, tx, false)
	if err != nil {
		return "", err
	}
	stations, _ := overview["stations"].([]stationUploads)
	var lines []string
	for _, u := range stations {
		line := fmt.Sprintf("%d: %s – %s", u.StationID, u.Name, h.whereText(u))
		if u.NextUpload != "" {
			line += " – " + i18n.Tf(h.Language, "next %s", u.NextUpload)
		}
		if u.Failures > 0 {
			line += " – " + i18n.Tf(h.Language, "%d failed", u.Failures)
		}
		lines = append(lines, line)
	}
	if len(lines) > 40 {
		lines = append(lines[:40], "…")
	}
	return telegramText(h.Language, i18n.T(h.Language, "Uploads"), append(lines, h.queueLines(overview)...)), nil
}

// archiveReport answers /ia (admin): the account, the queue, bytes sent
// and the latest failures.
func (h *TelegramCommands) archiveReport(ctx context.Context, tx *sql.Tx) (string, error) {
	overview, err := h.App.uploadsOverview(ctx, tx, true)
	if err != nil {
		return "", err
	}
	var lines []string
	account, _ := overview["account"].(map[string]any)
	if keys, _ := account["keys_set"].(bool); keys {
		lines = append(lines, i18n.T(h.Language, "Archive.org keys are set."))
	} else {
		lines = append(lines, i18n.T(h.Language, "Archive.org keys are not set."))
	}
	if pending, _ := account["restart_pending"].(bool); pending {
		lines = append(lines, i18n.T(h.Language, "Saved settings wait to be applied (/apply)."))
	}
	if check, ok := account["last_check"].(map[string]any); ok {
		state := i18n.T(h.Language, "within the limit")
		if failed, _ := check["failed"].(bool); failed {
			state = i18n.T(h.Language, "the check failed")
		} else if over, _ := check["over_limit"].(bool); over {
			state = i18n.T(h.Language, "over the limit")
		}
		lines = append(lines, i18n.Tf(h.Language, "Last check_limit: %s, %s.", check["at"], state))
	}
	if paused, _ := overview["paused"].(bool); paused {
		lines = append(lines, i18n.T(h.Language, "The queue is paused; /ia_resume resumes it."))
	}
	var configured []string
	for _, d := range overview["destinations"].([]map[string]any) {
		if ok, _ := d["configured"].(bool); ok {
			configured = append(configured, uploadDestinationLabel(d["name"].(string)))
		}
	}
	if len(configured) > 0 {
		lines = append(lines, i18n.Tf(h.Language, "Private copies: %s.", strings.Join(configured, ", ")))
	}
	lines = append(lines, h.queueLines(overview)...)
	for _, b := range overview["bytes"].([]map[string]any) {
		lines = append(lines, i18n.Tf(h.Language, "%s: %s today, %s in 30 days.", uploadDestinationLabel(b["destination"].(string)),
			sizeText(b["today"].(int64)), sizeText(b["last_30_days"].(int64))))
	}
	failures, _ := overview["failures"].([]uploadFailure)
	var moreFailed, moreWaiting int
	for i, f := range failures {
		switch {
		case i < 5:
			actions := "/ia_skip " + f.ID
			if f.Retry {
				actions = "/ia_retry " + f.ID + " · " + actions
			}
			lines = append(lines, fmt.Sprintf("%s %s: %s – %s", f.Kind, limitLine(f.Target, 120), limitLine(i18n.T(h.Language, f.Error), 160), actions))
		case f.Retry:
			moreFailed++
		default:
			moreWaiting++
		}
	}
	if moreFailed > 0 {
		lines = append(lines, i18n.Tf(h.Language, "… and %d more failures.", moreFailed))
	}
	if moreWaiting > 0 {
		lines = append(lines, i18n.Tf(h.Language, "… and %d more waiting uploads.", moreWaiting))
	}
	return telegramText(h.Language, i18n.T(h.Language, "Archive.org"), lines), nil
}

func onOff(lang string, value bool) string {
	if value {
		return i18n.T(lang, "on")
	}
	return i18n.T(lang, "off")
}

// stationRuleReport answers /ia_station ID.
func (h *TelegramCommands) stationRuleReport(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	id, _ := strconv.ParseInt(argument, 10, 64)
	overview, err := h.App.uploadsOverview(ctx, tx, true)
	if err != nil {
		return "", err
	}
	stations, _ := overview["stations"].([]stationUploads)
	for _, u := range stations {
		if u.StationID != id {
			continue
		}
		lang := h.Language
		lines := []string{h.whereText(u)}
		if u.HasRule {
			lines = append(lines,
				i18n.Tf(lang, "Daily archive: %s; format %s; item prefix %s.", onOff(lang, u.Enabled), u.Format, valueOr(u.ItemPrefix, "—")),
				i18n.Tf(lang, "Description updates: %s; metadata and index uploads: %s.", onOff(lang, u.Metadata), onOff(lang, u.Indexes)),
				i18n.Tf(lang, "Delete day files after verification: %s; delete recordings: %s.", onOff(lang, u.DeleteFiles), onOff(lang, u.DeleteRecords)),
				i18n.Tf(lang, "Publishing rights confirmed: %s.", onOff(lang, u.Rights)))
		} else {
			lines = append(lines, i18n.T(lang, "No daily archive rule yet."))
		}
		lines = append(lines, i18n.Tf(lang, "Last upload: %s; next: %s; failures: %d.", valueOr(u.LastUpload, "—"), valueOr(u.NextUpload, "—"), u.Failures))
		return telegramText(lang, fmt.Sprintf("%d: %s", u.StationID, u.Name), lines), nil
	}
	return i18n.T(h.Language, "Station not found."), nil
}

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// loadRuleForEdit reads a station's rule, or the defaults of a new one:
// enabled, automatic format, from today, nothing uploaded.
func (h *TelegramCommands) loadRuleForEdit(ctx context.Context, tx *sql.Tx, id int64) (dailyRule, bool, error) {
	rules, err := h.App.dailyRules(ctx, tx)
	if err != nil {
		return dailyRule{}, false, err
	}
	for _, r := range rules {
		if r.StationID == id {
			return r, true, nil
		}
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM stations WHERE id=?`, id).Scan(&exists); err != nil || exists == 0 {
		return dailyRule{}, false, err
	}
	return dailyRule{StationID: id, Enabled: true, Format: "auto", FirstDay: h.now().Format(dayLayout), Period: "day",
		UploadIndexes: true, Destinations: []string{}}, true, nil
}

var deletionKeys = map[string]bool{"delete": true, "delete_after_verify": true, "delete_recordings": true, "delete_day_files": true}

// setRule answers /ia_set ID KEY VALUE. Upload needs confirmed rights;
// deletion options can only be turned on in the web interface.
func (h *TelegramCommands) setRule(ctx context.Context, tx *sql.Tx, argument string) (string, error) {
	fields := strings.Fields(argument)
	if len(fields) != 3 {
		return i18n.T(h.Language, "Usage: /ia_set ID KEY VALUE"), nil
	}
	id, _ := strconv.ParseInt(fields[0], 10, 64)
	key, value := fields[1], fields[2]
	lang := h.Language
	if deletionKeys[key] {
		return i18n.T(lang, "Deletion options can only be turned on in the web interface, where your password is required."), nil
	}
	rule, found, err := h.loadRuleForEdit(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if !found {
		return i18n.T(lang, "Station not found."), nil
	}
	boolValue := func() (bool, bool) {
		switch value {
		case "on":
			return true, true
		case "off":
			return false, true
		}
		return false, false
	}
	invalid := i18n.T(lang, "Invalid value. Keys: upload on|off, period day|hour, format auto|original|flac, prefix NAME, destinations ia,s3,ftp, indexes on|off, clips on|off.")
	before := rule
	needRights := i18n.Tf(lang, "Publishing needs your confirmation first: /ia_confirm_rights %d", id)
	switch key {
	case "upload":
		on, ok := boolValue()
		if !ok {
			return invalid, nil
		}
		if on && !rule.Upload {
			return needRights, nil
		}
		rule.Upload = on
	case "period":
		if value != "day" && value != "hour" {
			return invalid, nil
		}
		if value == "hour" && !rule.Upload {
			return i18n.T(lang, "Hourly uploads need Archive.org uploading"), nil
		}
		rule.Period = value
	case "format":
		if value != "auto" && value != "original" && value != "flac" {
			return invalid, nil
		}
		rule.Format = value
	case "prefix":
		if !itemPrefix.MatchString(value) {
			return i18n.T(lang, invalidItemPrefixMessage), nil
		}
		rule.ItemPrefix = value
	case "destinations":
		upload := false
		list := []string{}
		if value != "none" && value != "local" {
			for _, name := range strings.Split(value, ",") {
				switch {
				case name == "ia" || name == "archiveorg":
					upload = true
				case validDestinationName(name):
					if h.App.Destinations[name] == nil {
						return i18n.T(lang, "The destination is not configured"), nil
					}
					list = append(list, name)
				default:
					return invalid, nil
				}
			}
		}
		if upload && !rule.Upload {
			return needRights, nil
		}
		if (rule.DeleteAfterVerify || rule.DeleteRecordings) && hasSizeOnlyDestination(h.App, list) {
			return i18n.T(lang, "Deleting after verification needs checksum verification; set FTP verification to download"), nil
		}
		rule.Upload, rule.Destinations = upload, parseDestinationList(strings.Join(list, ","))
	case "indexes":
		on, ok := boolValue()
		if !ok {
			return invalid, nil
		}
		rule.UploadIndexes = on
	case "clips":
		on, ok := boolValue()
		if !ok {
			return invalid, nil
		}
		if on && !rule.Upload {
			return needRights, nil
		}
		rule.UploadClips = on
	default:
		return invalid, nil
	}
	if !rule.Upload {
		rule.RightsConfirmedAt = ""
		rule.Period = "day"
	}
	if !rule.Upload && len(rule.Destinations) == 0 {
		// Without copies, nothing can be verified, so nothing is deleted.
		rule.DeleteAfterVerify, rule.DeleteRecordings = false, false
	}
	// Without keys a rule that uploads to the same items can still be changed.
	missing := h.App.Archive == nil && !(before.Upload && before.ItemPrefix == rule.ItemPrefix)
	if rule.Upload && (missing || !itemPrefix.MatchString(rule.ItemPrefix)) {
		if missing {
			return i18n.T(lang, "Archive.org is not configured"), nil
		}
		return i18n.T(lang, invalidItemPrefixMessage), nil
	}
	if _, err := saveRule(ctx, tx, rule, h.now()); err != nil {
		return "", err
	}
	return i18n.Tf(lang, "Saved: %s.", h.whereText(stationUploadsOf(rule))), nil
}

// hasSizeOnlyDestination reports whether a destination verifies by size
// only, which never allows deleting local files.
func hasSizeOnlyDestination(app *Server, names []string) bool {
	for _, name := range names {
		if d := app.Destinations[name]; d != nil && d.Info().Grade == destination.GradeSize {
			return true
		}
	}
	return false
}

func stationUploadsOf(rule dailyRule) stationUploads {
	badge := uploadBadge(rule)
	u := stationUploads{Destinations: []string{}, Clips: badge["clips"].(bool)}
	if rule.Enabled {
		if rule.Upload {
			u.Destinations = append(u.Destinations, "archiveorg")
		}
		u.Destinations = append(u.Destinations, rule.Destinations...)
	}
	u.LocalOnly = len(u.Destinations) == 0
	if !u.LocalOnly {
		u.Frequency = "day"
		if rule.Upload && rule.Period == "hour" {
			u.Frequency = "hour"
		}
	}
	return u
}

// requestRights answers /ia_confirm_rights ID with the public-upload
// warning and an "I confirm" button for the same admin, valid 5 minutes.
func (h *TelegramCommands) requestRights(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (telegram.Reply, error) {
	id, _ := strconv.ParseInt(update.Argument, 10, 64)
	var name string
	err := tx.QueryRowContext(ctx, `SELECT name FROM stations WHERE id=?`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return telegram.Reply{Text: i18n.T(h.Language, "Station not found.")}, nil
	}
	if err != nil {
		return telegram.Reply{}, err
	}
	if h.App.Archive == nil {
		return telegram.Reply{Text: i18n.T(h.Language, "Archive.org is not configured")}, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO go_telegram_rights_requests(station_id,user_id,chat_id,requested_at) VALUES(?,?,?,?)
		ON CONFLICT(station_id,user_id) DO UPDATE SET chat_id=excluded.chat_id,requested_at=excluded.requested_at`,
		id, update.UserID, update.ChatID, h.now().Format(time.RFC3339Nano)); err != nil {
		return telegram.Reply{}, err
	}
	text := i18n.Tf(h.Language, "Every archived day of %s will be uploaded to Archive.org and become public, including hourly parts, later additions, transcripts and clips when they are turned on. Confirm only if you have the right to publish this station's recordings publicly. Tapping I confirm turns on Archive.org uploads for this station; the button is valid for 5 minutes.", limitLine(name, 200))
	return telegram.Reply{Text: text, Buttons: [][]telegram.InlineButton{{{Text: i18n.T(h.Language, "I confirm"),
		Data: "ia_rights:" + strconv.FormatInt(id, 10)}}}}, nil
}

// confirmRights handles the "I confirm" button: only the admin who asked,
// in the same chat, within 5 minutes. It stores the confirmation and turns
// on uploads.
func (h *TelegramCommands) confirmRights(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	id, _ := strconv.ParseInt(update.Argument, 10, 64)
	var chat int64
	var requested string
	err := tx.QueryRowContext(ctx, `SELECT chat_id,requested_at FROM go_telegram_rights_requests WHERE station_id=? AND user_id=?`,
		id, update.UserID).Scan(&chat, &requested)
	at, ok := parseStoredTime(requested)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (chat != update.ChatID || !ok || h.now().Sub(at) > rightsWindow || at.After(h.now())) {
		return i18n.Tf(h.Language, "This confirmation has expired; send /ia_confirm_rights %d again.", id), nil
	}
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM go_telegram_rights_requests WHERE station_id=? AND user_id=?`, id, update.UserID); err != nil {
		return "", err
	}
	rule, found, err := h.loadRuleForEdit(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if !found {
		return i18n.T(h.Language, "Station not found."), nil
	}
	if h.App.Archive == nil {
		return i18n.T(h.Language, "Archive.org is not configured"), nil
	}
	if !itemPrefix.MatchString(rule.ItemPrefix) {
		return i18n.Tf(h.Language, "Set an item prefix first: /ia_set %d prefix NAME", id), nil
	}
	rule.Upload = true
	rule.RightsConfirmedAt = h.now().Format(time.RFC3339Nano)
	if _, err := saveRule(ctx, tx, rule, h.now()); err != nil {
		return "", err
	}
	log.Printf("Telegram: publishing rights for station %d confirmed by user %d", id, update.UserID)
	return i18n.Tf(h.Language, "Rights confirmed; Archive.org uploads are on for station %d.", id), nil
}

func (h *TelegramCommands) jobAction(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	action := strings.TrimPrefix(update.Command, "ia_")
	status, err := h.App.uploadJobAction(ctx, tx, update.Argument, action)
	switch {
	case errors.Is(err, errUploadNotFound) || errors.Is(err, sql.ErrNoRows):
		return i18n.T(h.Language, "Upload not found"), nil
	case errors.Is(err, errUploadState):
		return i18n.T(h.Language, "The upload cannot be changed in its current state"), nil
	case err != nil:
		return "", err
	}
	if status == "skipped" {
		return i18n.T(h.Language, "Skipped; local files are kept."), nil
	}
	return i18n.T(h.Language, "Queued again."), nil
}

var archiveKeyPattern = regexp.MustCompile(`^[A-Za-z0-9]{8,128}$`)

// saveArchiveKeys answers /ia_keys ACCESS SECRET. The dispatcher has
// already deleted the message; the keys are saved like web settings, never
// echoed or logged, and used after /apply.
func (h *TelegramCommands) saveArchiveKeys(ctx context.Context, tx *sql.Tx, update telegram.AcceptedUpdate) (string, error) {
	lang := h.Language
	webHint := i18n.T(lang, "Set the Archive.org keys in the web interface: Settings, Archive.org.")
	if !h.AllowSecrets {
		return i18n.T(lang, "Your message was deleted. Saving keys from Telegram is turned off (OASA_TELEGRAM_ALLOW_SECRETS).") + " " + webHint, nil
	}
	if update.ChatID != update.UserID {
		return i18n.T(lang, "Your message was deleted. Keys are only accepted in a private chat with the bot.") + " " + webHint, nil
	}
	fields := strings.Fields(update.Argument)
	if len(fields) != 2 || !archiveKeyPattern.MatchString(fields[0]) || !archiveKeyPattern.MatchString(fields[1]) {
		return i18n.T(lang, "Your message was deleted. Usage: /ia_keys ACCESS SECRET"), nil
	}
	if h.App.Settings == nil || h.App.Settings.Validate == nil {
		return i18n.T(lang, "Settings cannot be changed in this mode"), nil
	}
	saved, err := storedSettings(ctx, tx)
	if err != nil {
		return "", err
	}
	env := h.App.Settings.env()
	values := map[string]string{"OASA_ARCHIVE_ACCESS_KEY": fields[0], "OASA_ARCHIVE_SECRET_KEY": fields[1]}
	next := make(map[string]string, len(saved)+2)
	for key, value := range saved {
		next[key] = value
	}
	for key, value := range values {
		if settings.Locked(env, key) {
			return i18n.T(lang, "The Archive.org keys are locked to the environment."), nil
		}
		cleaned, ok := settings.Clean(value)
		if !ok {
			return i18n.T(lang, "Your message was deleted. Usage: /ia_keys ACCESS SECRET"), nil
		}
		next[key] = cleaned
	}
	if err := h.App.Settings.Validate(settings.Effective(next, env)); err != nil {
		return i18n.T(lang, "The keys were not saved: the settings are not valid."), nil
	}
	stamp := h.now().Format(time.RFC3339Nano)
	for key := range values {
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_settings(key,value,updated_at) VALUES(?,?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, key, next[key], stamp); err != nil {
			return "", err
		}
	}
	h.App.settingsChanged.Store(true)
	log.Printf("settings changed by Telegram user %d: Archive.org keys saved", update.UserID)
	return i18n.T(lang, "Your message was deleted. The keys are saved; send /apply to use them."), nil
}

// applySettings answers /apply: the worker restarts shortly after, like
// the Apply button. The reply is stored first and sent by the restarted
// dispatcher if needed.
func (h *TelegramCommands) applySettings() string {
	if h.App.Settings == nil || h.App.Settings.Restart == nil {
		return i18n.T(h.Language, "Settings cannot be changed in this mode")
	}
	if !h.App.settingsChanged.Load() {
		return i18n.T(h.Language, "No saved changes wait to be applied.")
	}
	restart := h.App.Settings.Restart
	delay := h.ApplyDelay
	if delay <= 0 {
		delay = 3 * time.Second
	}
	go func() {
		time.Sleep(delay)
		log.Printf("settings applied from Telegram")
		restart()
	}()
	return i18n.T(h.Language, "Applying the settings: the worker restarts in a few seconds.")
}
