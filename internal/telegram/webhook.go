// Package telegram contains the experimental durable Telegram webhook inbox.
// It does not record, export, publish or send messages from the request path.
package telegram

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var webhookSecretPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,256}$`)

type actor struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}

type chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type message struct {
	MessageID  int64  `json:"message_id"`
	From       *actor `json:"from"`
	SenderChat *chat  `json:"sender_chat"`
	Chat       chat   `json:"chat"`
	Text       string `json:"text"`
}

type update struct {
	ID       int64    `json:"update_id"`
	Message  *message `json:"message"`
	Callback *struct {
		ID      string   `json:"id"`
		From    *actor   `json:"from"`
		Message *message `json:"message"`
		Data    string   `json:"data"`
	} `json:"callback_query"`
}

// Inbox stores accepted updates in the always-on worker's database.
type Inbox struct {
	DB           *sql.DB
	Secret       string
	BotName      string
	AllowedUsers map[int64]bool
	AllowedChats map[int64]bool
	Admins       map[int64]bool
	// Polling means updates are fetched with getUpdates; no webhook secret
	// is needed then.
	Polling bool
	// Downloads is who may get clip and daily archive files: "off",
	// "admins" or "users"; empty means "admins".
	Downloads string
	// LLMUsers lets every allowed user use /summary, /translate and /ask;
	// otherwise they are admin-only.
	LLMUsers bool
	// AdminOnly are more commands that only admins may use, besides the
	// built-in ones (OASA_TELEGRAM_ADMIN_ONLY).
	AdminOnly map[string]bool

	refusalsMu sync.Mutex
	refusals   map[string]time.Time // when logRefusal last logged each text
}

func (i *Inbox) Init(ctx context.Context) error {
	if i.DB == nil || !i.Polling && !webhookSecretPattern.MatchString(i.Secret) || len(i.AllowedUsers) == 0 || len(i.AllowedChats) == 0 {
		return errors.New("invalid Telegram webhook configuration")
	}
	_, err := i.DB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS go_telegram_inbox (
		update_id INTEGER PRIMARY KEY, actor_id INTEGER NOT NULL, chat_id INTEGER NOT NULL,
		command TEXT NOT NULL, argument TEXT NOT NULL, callback_id TEXT NOT NULL,
		status TEXT NOT NULL, reply TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL
	)`)
	if err != nil {
		return err
	}
	return migrateInbox(ctx, i.DB)
}

// migrateInbox adds the reply buttons column and the document tables. It is
// idempotent; rows written by older versions are kept unchanged.
func migrateInbox(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info(go_telegram_inbox)")
	if err != nil {
		return err
	}
	hasButtons, hasDelete := false, false
	for rows.Next() {
		var cid, notNull, pk int
		var name, kind string
		var def sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notNull, &def, &pk); err != nil {
			rows.Close()
			return err
		}
		hasButtons = hasButtons || name == "buttons"
		hasDelete = hasDelete || name == "delete_message_id"
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	statements := []string{
		`CREATE TABLE IF NOT EXISTS go_telegram_documents (
			update_id INTEGER NOT NULL REFERENCES go_telegram_inbox(update_id) ON DELETE CASCADE,
			seq INTEGER NOT NULL CHECK(seq BETWEEN 1 AND 3), path TEXT NOT NULL, name TEXT NOT NULL,
			caption TEXT NOT NULL DEFAULT '', size_bytes INTEGER NOT NULL CHECK(size_bytes > 0),
			sha256 TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL CHECK(status IN ('ready','sending','sent','delivery_uncertain','failed')),
			uploaded INTEGER NOT NULL DEFAULT 0 CHECK(uploaded IN (0,1)), attempts INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
			PRIMARY KEY(update_id,seq))`,
		`CREATE INDEX IF NOT EXISTS idx_go_telegram_documents_status ON go_telegram_documents(status,update_id,seq)`,
		`CREATE INDEX IF NOT EXISTS idx_go_telegram_documents_created ON go_telegram_documents(created_at)`,
		`CREATE TABLE IF NOT EXISTS go_telegram_files (
			bot_id INTEGER NOT NULL, sha256 TEXT NOT NULL, size_bytes INTEGER NOT NULL, file_id TEXT NOT NULL,
			file_unique_id TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL, PRIMARY KEY(bot_id,sha256,size_bytes))`,
	}
	if !hasButtons {
		statements = append([]string{`ALTER TABLE go_telegram_inbox ADD COLUMN buttons TEXT NOT NULL DEFAULT ''`}, statements...)
	}
	// delete_message_id is the user's message the bot deletes before the
	// command runs (/ia_keys, which carries secrets); 0 means none.
	if !hasDelete {
		statements = append([]string{`ALTER TABLE go_telegram_inbox ADD COLUMN delete_message_id INTEGER NOT NULL DEFAULT 0`}, statements...)
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (i *Inbox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	secret := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
	if len(i.Secret) < 16 || subtle.ConstantTimeCompare([]byte(secret), []byte(i.Secret)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64*1024))
	if tooLarge(err) {
		i.logRefusal("an update over 64 KiB")
		acknowledge(w)
		return
	}
	if err != nil {
		http.Error(w, "invalid update", http.StatusBadRequest)
		return
	}
	switch status, message := i.Accept(r.Context(), body); status {
	case http.StatusOK, http.StatusBadRequest, http.StatusForbidden:
		acknowledge(w)
	default:
		http.Error(w, message, status)
	}
}

// acknowledge tells Telegram, or the relay in between, that an update was
// queued or refused for good. Telegram repeats an update for up to a day on
// any answer but 2xx, and holds back the later messages of its chat.
func acknowledge(w http.ResponseWriter) {
	w.Header().Set("X-Oasa-Telegram-Accepted", "1")
	w.WriteHeader(http.StatusOK)
}

// refusalLogInterval is the least time between two equal lines of logRefusal.
const refusalLogInterval = time.Hour

// logRefusal names a refused update in the server log. Its sender gets no
// answer and Telegram reports no error, so a wrong ID in the settings shows
// only here. The same text is logged once an hour, because anyone can write
// to a bot; what must not hold anything the sender wrote.
func (i *Inbox) logRefusal(what string) {
	i.refusalsMu.Lock()
	defer i.refusalsMu.Unlock()
	if last, ok := i.refusals[what]; ok && time.Since(last) < refusalLogInterval {
		return
	}
	if i.refusals == nil || len(i.refusals) >= 1000 {
		i.refusals = map[string]time.Time{}
	}
	i.refusals[what] = time.Now()
	log.Printf("Telegram: refused %s", what)
}

// tooLarge reports whether reading an update failed because of its size.
func tooLarge(err error) bool {
	var limit *http.MaxBytesError
	return errors.As(err, &limit)
}

// Accept checks one update (as JSON) and queues it durably. It returns an
// HTTP status: 200 when queued or already queued, 400 for invalid or
// unsupported updates, 403 for senders or chats that are not allowed, 503
// when the inbox cannot take it now (the caller should retry).
func (i *Inbox) Accept(ctx context.Context, body []byte) (int, string) {
	if i.DB == nil {
		return http.StatusServiceUnavailable, "inbox unavailable"
	}
	if len(body) > 64*1024 {
		return http.StatusBadRequest, "invalid update"
	}
	var u update
	d := json.NewDecoder(bytes.NewReader(body))
	if err := d.Decode(&u); err != nil {
		return http.StatusBadRequest, "invalid update"
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		return http.StatusBadRequest, "invalid update"
	}
	if u.ID <= 0 || (u.Message == nil) == (u.Callback == nil) {
		return http.StatusBadRequest, "unsupported update"
	}
	var sender *actor
	var source *message
	var command, argument, callbackID string
	var ok bool
	var deleteID int64
	if u.Message != nil {
		source, sender = u.Message, u.Message.From
		command, argument, ok = parseCommand(source.Text, i.BotName)
		if ok && command == "ia_keys" && source.MessageID > 0 {
			deleteID = source.MessageID
		}
	} else {
		source, sender, callbackID = u.Callback.Message, u.Callback.From, u.Callback.ID
		command, argument, ok = parseCallback(u.Callback.Data)
		if callbackID == "" || len(callbackID) > 256 {
			ok = false
		}
	}
	if source == nil || sender == nil || sender.IsBot || sender.ID <= 0 || source.SenderChat != nil ||
		!i.AllowedUsers[sender.ID] || !i.AllowedChats[source.Chat.ID] ||
		(source.Chat.Type != "private" && source.Chat.Type != "group" && source.Chat.Type != "supergroup") {
		// Ordinary talk in a group expects no answer and is not logged.
		if source != nil && sender != nil && (u.Callback != nil || strings.HasPrefix(source.Text, "/")) {
			reason := "the user must be in OASA_TELEGRAM_USERS and the chat in OASA_TELEGRAM_CHATS"
			if sender.IsBot || source.SenderChat != nil {
				reason = "bots and anonymous senders are not accepted"
			}
			i.logRefusal(fmt.Sprintf("a command from user %d in chat %d: %s", sender.ID, source.Chat.ID, reason))
		}
		return http.StatusForbidden, "forbidden"
	}
	if !ok && u.Message != nil {
		command, argument, ok = mistypedCommand(source.Text, i.BotName, source.Chat.Type == "private")
	}
	if !ok {
		return http.StatusBadRequest, "unsupported command"
	}
	if i.adminOnly(command) && !i.Admins[sender.ID] {
		i.logRefusal(fmt.Sprintf("an admin command from user %d in chat %d: the user is not in OASA_TELEGRAM_ADMINS", sender.ID, source.Chat.ID))
		return http.StatusForbidden, "forbidden"
	}
	if err := i.acceptDeleting(ctx, u.ID, sender.ID, source.Chat.ID, command, argument, callbackID, deleteID); err != nil {
		return http.StatusServiceUnavailable, "inbox unavailable"
	}
	return http.StatusOK, ""
}

func parseCommand(text, botName string) (string, string, bool) {
	if name, argument, ok, handled := parseSearchCommand(text, botName); handled {
		return name, argument, ok
	}
	if name, argument, ok, handled := parseLLMCommand(text, botName); handled {
		return name, argument, ok
	}
	fields := strings.Fields(text)
	if len(fields) > 0 {
		// The message with the keys is deleted even when it is malformed, so
		// /ia_keys is accepted whatever its length; the handler validates it.
		// The argument is cleared once the command ran.
		name, target, hasTarget := strings.Cut(fields[0], "@")
		if strings.EqualFold(name, "/ia_keys") && (!hasTarget || botName != "" && strings.EqualFold(target, botName)) {
			if len(fields) == 3 && len(text) <= 4096 {
				return "ia_keys", fields[1] + " " + fields[2], true
			}
			return "ia_keys", "", true
		}
	}
	if len(fields) == 0 || (len(fields) > 4 && !freeTextCommand(fields[0], len(fields))) || len(text) > 4096 || !strings.HasPrefix(fields[0], "/") {
		return "", "", false
	}
	name, target, hasTarget := strings.Cut(strings.TrimPrefix(fields[0], "/"), "@")
	if hasTarget && (botName == "" || !strings.EqualFold(target, botName)) {
		return "", "", false
	}
	argument := ""
	if len(fields) == 2 {
		argument = fields[1]
	}
	switch name {
	case "start":
		return "help", "", len(fields) == 1
	case "help", "stations", "jobs", "limits", "usage", "backup", "backups", "config", "ops", "uploads", "ia", "ia_pause", "ia_resume", "apply":
		return name, "", len(fields) == 1
	case "ia_station", "ia_confirm_rights", "stream":
		if len(fields) != 2 {
			return "", "", false
		}
		id, err := strconv.ParseInt(argument, 10, 64)
		return name, argument, err == nil && id > 0 && strconv.FormatInt(id, 10) == argument
	case "ia_set":
		// /ia_set ID KEY VALUE; the handler checks the key and value.
		if len(fields) != 4 {
			return "", "", false
		}
		id, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != fields[1] || !iaKeyPattern.MatchString(fields[2]) ||
			!iaValuePattern.MatchString(fields[3]) {
			return "", "", false
		}
		return name, strings.Join(fields[1:], " "), true
	case "ia_retry", "ia_skip":
		return name, argument, len(fields) == 2 && safeExportIDPattern.MatchString(argument)
	case "delete_clip":
		return name, argument, len(fields) == 2 && shareIDPattern.MatchString(argument)
	case "delete_day":
		// /delete_day ID YYYY-MM-DD [remote]; the argument is
		// "ID:YYYY-MM-DD[:remote]".
		if len(fields) != 3 && len(fields) != 4 || len(fields) == 4 && fields[3] != "remote" {
			return "", "", false
		}
		_, day, ok := ParseStationDay(fields[1] + ":" + fields[2])
		return name, strings.Join(fields[1:], ":"), ok && day != ""
	case "delete_range":
		// /delete_range ID START END, at most 7 days.
		if len(fields) != 4 {
			return "", "", false
		}
		id, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != fields[1] || !ValidTimeRange(fields[2], fields[3], 7*24*time.Hour) {
			return "", "", false
		}
		return name, strings.Join(fields[1:], " "), true
	case "confirm", "cancel_op":
		return name, argument, len(fields) == 2 && OpIDPattern.MatchString(argument)
	case "clip", "clip_mp3", "clip_opus", "clip_flac", "clip_copy":
		// The format is part of the command name because a command has at
		// most 4 fields; /clip_FORMAT becomes "clip" with the format as the
		// fourth argument field.
		if len(fields) != 4 {
			return "", "", false
		}
		id, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != fields[1] || !ValidTimeRange(fields[2], fields[3], 12*time.Hour) {
			return "", "", false
		}
		argument = strings.Join(fields[1:], " ")
		if name != "clip" {
			argument += " " + strings.TrimPrefix(name, "clip_")
		}
		return "clip", argument, true
	case "share":
		return name, argument, len(fields) == 2 && shareIDPattern.MatchString(argument)
	case "send":
		// /send JOB s3|ftp; destination names are lower case only.
		if len(fields) != 3 || !shareIDPattern.MatchString(fields[1]) || fields[2] != "s3" && fields[2] != "ftp" {
			return "", "", false
		}
		return name, fields[1] + " " + fields[2], true
	case "transcribe":
		if len(fields) != 4 {
			return "", "", false
		}
		id, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != fields[1] || !ValidTimeRange(fields[2], fields[3], 4*time.Hour) {
			return "", "", false
		}
		return name, strings.Join(fields[1:], " "), true
	case "transcript":
		return name, argument, len(fields) == 2 && transcriptIDPattern.MatchString(argument)
	case "clips":
		// /clips [PAGE]; the argument is the page.
		switch len(fields) {
		case 1:
			return name, "1", true
		case 2:
			return name, argument, validPage(argument)
		}
		return "", "", false
	case "get":
		return name, argument, len(fields) == 2 && safeExportIDPattern.MatchString(argument)
	case "day":
		// /day ID YYYY-MM-DD; the argument is "ID:YYYY-MM-DD".
		if len(fields) != 3 {
			return "", "", false
		}
		argument = fields[1] + ":" + fields[2]
		_, day, ok := ParseStationDay(argument)
		return name, argument, ok && day != ""
	case "refresh":
		// /refresh ID YYYY-MM-DD; the argument is "ID:YYYY-MM-DD".
		if len(fields) != 3 {
			return "", "", false
		}
		argument = fields[1] + ":" + fields[2]
		_, day, ok := ParseStationDay(argument)
		return name, argument, ok && day != ""
	case "metalog":
		// /metalog ID YYYY-MM-DD [tracklist|timestamps]; the argument is
		// "ID:YYYY-MM-DD[:FORMAT]".
		if len(fields) != 3 && len(fields) != 4 {
			return "", "", false
		}
		argument = strings.Join(fields[1:], ":")
		_, _, _, ok := ParseMetalog(argument)
		return name, argument, ok
	case "top", "plays":
		return parseTrackStatsCommand(name, fields)
	case "history", "archives", "days":
		if len(fields) != 2 && len(fields) != 3 {
			return "", "", false
		}
		argument = fields[1]
		if len(fields) == 3 {
			argument += ":" + fields[2]
		}
		_, _, ok := ParseStationPage(argument)
		return name, argument, ok
	case "timeline":
		// /timeline ID [YYYY-MM-DD]; the argument is colon-joined like
		// /history's page.
		if len(fields) != 2 && len(fields) != 3 {
			return "", "", false
		}
		argument = fields[1]
		if len(fields) == 3 {
			argument += ":" + fields[2]
		}
		_, _, ok := ParseStationDay(argument)
		return name, argument, ok
	case "programmes":
		// /programmes ID [YYYY-MM-DD] [PAGE]; the argument is
		// "ID[:DATE[:PAGE]]".
		if len(fields) < 2 {
			return "", "", false
		}
		argument = strings.Join(fields[1:], ":")
		_, _, _, ok := ParseProgrammeArgs(argument)
		return name, argument, ok
	case "programme_clip":
		if len(fields) != 2 {
			return "", "", false
		}
		id, err := strconv.ParseInt(argument, 10, 64)
		return name, argument, err == nil && id > 0 && strconv.FormatInt(id, 10) == argument
	case "now", "start_recording", "stop_recording":
		if len(fields) != 2 {
			return "", "", false
		}
		id, err := strconv.ParseInt(argument, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != argument {
			return "", "", false
		}
		if name == "start_recording" {
			name = "start"
		} else if name == "stop_recording" {
			name = "stop"
		}
		return name, argument, true
	case "servers", "server", "mount", "observe", "unobserve":
		return parseObserverCommand(name, fields)
	default:
		return "", "", false
	}
}

var commandNamePattern = regexp.MustCompile(`^[a-z0-9_]{1,32}$`)

// mistypedCommand reads a command for this bot that parseCommand refused, so
// that its sender gets an answer: "mistyped" with the command's name, which
// is answered with the usage. The other words are not kept, because they can
// hold a secret. In a group only a command that names the bot counts; others
// may be meant for another bot.
func mistypedCommand(text, botName string, private bool) (string, string, bool) {
	fields := strings.Fields(text)
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return "", "", false
	}
	name, target, hasTarget := strings.Cut(strings.ToLower(fields[0][1:]), "@")
	if hasTarget && (botName == "" || !strings.EqualFold(target, botName)) || !hasTarget && !private || !commandNamePattern.MatchString(name) {
		return "", "", false
	}
	if name == "timeline" && len(fields) == 3 && len(text) <= 100 {
		// Its answer says whether the station or the day is wrong.
		return name, fields[1] + ":" + fields[2], true
	}
	return "mistyped", name, true
}

// localTimeLayouts are the offset-less station-time forms accepted by
// /clip and /transcribe. time.Parse reads them as UTC wall clocks; the
// worker resolves them in the station's time zone.
var localTimeLayouts = []string{"2006-01-02T15:04", "2006-01-02T15:04:05", "2006-01-02T15:04:05.999999999"}

// ParseTimeArgument reads a command time. An RFC3339 value with Z or an
// offset is absolute (local=false). An offset-less 2006-01-02T15:04[:05[.f]]
// value is a station-local wall time, returned as that wall clock in UTC
// (local=true). Values longer than 40 bytes are rejected.
func ParseTimeArgument(value string) (t time.Time, local bool, ok bool) {
	if len(value) == 0 || len(value) > 40 {
		return time.Time{}, false, false
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, false, true
	}
	for _, layout := range localTimeLayouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, true, true
		}
	}
	return time.Time{}, false, false
}

// ValidTimeRange is the syntax check shared by every command that takes a
// time range. Both times must use the same form. Absolute times must satisfy
// start < end <= start+max exactly. Local wall times only need a positive
// wall-clock difference of at most max+2h, because a clock change can make
// the real length differ from the wall-clock one; the worker re-applies the
// exact limit after resolving them in the station's zone.
func ValidTimeRange(a, b string, max time.Duration) bool {
	start, startLocal, ok1 := ParseTimeArgument(a)
	end, endLocal, ok2 := ParseTimeArgument(b)
	if !ok1 || !ok2 || startLocal != endLocal {
		return false
	}
	d := end.Sub(start)
	if startLocal {
		return d > 0 && d <= max+2*time.Hour
	}
	return end.After(start) && d <= max
}

var shareIDPattern = regexp.MustCompile(`^go-[A-Za-z0-9_-]{1,97}$`)

// OpIDPattern is an archive management job id: op-tg<update id> for jobs
// requested in Telegram, op-<24 characters> otherwise.
var OpIDPattern = regexp.MustCompile(`^op-(tg[0-9]{1,19}|[A-Za-z0-9_-]{24})$`)

var transcriptIDPattern = regexp.MustCompile(`^tr-[A-Za-z0-9_-]{24}$`)

// safeExportIDPattern is the clip ID accepted by /get.
var safeExportIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)

// callbackExportIDPattern is the clip ID that fits in a get: callback
// (Telegram allows 64 bytes of callback data).
var callbackExportIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,56}$`)

// iaKeyPattern and iaValuePattern are the syntax of /ia_set KEY VALUE.
var (
	iaKeyPattern   = regexp.MustCompile(`^[a-z_]{1,32}$`)
	iaValuePattern = regexp.MustCompile(`^[A-Za-z0-9._,-]{1,80}$`)
)

// adminCommands are the commands only admins may use.
var adminCommands = map[string]bool{"start": true, "stop": true, "clip": true, "share": true, "transcribe": true,
	"programme_clip": true, "limits": true, "sclip": true, "send": true, "refresh": true, "backup": true, "backups": true, "config": true,
	"delete_clip": true, "delete_day": true, "delete_range": true, "confirm": true, "cancel_op": true, "ops": true,
	"ia": true, "ia_station": true, "ia_set": true, "ia_confirm_rights": true, "ia_rights": true, "ia_pause": true,
	"ia_resume": true, "ia_retry": true, "ia_skip": true, "ia_keys": true, "apply": true}

// adminOnly reports whether command needs an admin. /get is admin-only
// unless the downloads policy is "users"; /day is open to every allowed
// user, because its files are attached only when the policy allows it.
func (i *Inbox) adminOnly(command string) bool {
	if i.restricted(command) {
		return true
	}
	if command == "get" {
		return i.DownloadPolicy() != "users"
	}
	if llmCommands[command] {
		return !i.LLMUsers
	}
	return adminCommands[command] || observerAdminCommand(command)
}

// restricted reports whether the settings keep command, which is otherwise
// open to every allowed user, for admins. splay is a button of /search.
func (i *Inbox) restricted(command string) bool {
	if command == "splay" {
		command = "search"
	}
	return i.AdminOnly[command]
}

// usableButtons leaves out the buttons of commands that the settings keep for
// admins, unless user is one.
func (i *Inbox) usableButtons(buttons [][]InlineButton, user int64) [][]InlineButton {
	if len(i.AdminOnly) == 0 || i.Admins[user] {
		return buttons
	}
	var usable [][]InlineButton
	for _, row := range buttons {
		var kept []InlineButton
		for _, button := range row {
			if command, _, _ := strings.Cut(button.Data, ":"); !i.restricted(command) {
				kept = append(kept, button)
			}
		}
		if len(kept) > 0 {
			usable = append(usable, kept)
		}
	}
	return usable
}

// DownloadPolicy is the effective downloads policy: "off", "admins" or
// "users". Anything else counts as "admins".
func (i *Inbox) DownloadPolicy() string {
	return NormalizeDownloads(i.Downloads)
}

// NormalizeDownloads maps a downloads policy to "off", "admins" or "users";
// an empty or unknown value is "admins".
func NormalizeDownloads(policy string) string {
	switch policy {
	case "off", "users":
		return policy
	}
	return "admins"
}

// MayDownload reports whether files may be sent to a user in a chat under
// policy: everywhere for "users", only in an admin's private chat (the
// chat ID is the user ID) for "admins", and never for "off".
func MayDownload(policy string, admin bool, userID, chatID int64) bool {
	switch NormalizeDownloads(policy) {
	case "users":
		return true
	case "admins":
		return admin && userID == chatID
	}
	return false
}

func validPage(text string) bool {
	page, err := strconv.Atoi(text)
	return err == nil && page >= 1 && page <= 1000 && strconv.Itoa(page) == text
}

// ParseStationPage accepts a canonical station ID and optional bounded page.
func ParseStationPage(value string) (int64, int, bool) {
	idText, pageText, hasPage := strings.Cut(value, ":")
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != idText {
		return 0, 0, false
	}
	page := 1
	if hasPage {
		page, err = strconv.Atoi(pageText)
		if err != nil || page < 1 || page > 1000 || strconv.Itoa(page) != pageText {
			return 0, 0, false
		}
	}
	return id, page, true
}

// ParseStationDay accepts a canonical station ID and an optional UTC day,
// "ID" or "ID:YYYY-MM-DD"; day is "" when it is not given.
func ParseStationDay(value string) (int64, string, bool) {
	idText, day, hasDay := strings.Cut(value, ":")
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != idText {
		return 0, "", false
	}
	if hasDay {
		parsed, err := time.Parse("2006-01-02", day)
		if err != nil || parsed.Format("2006-01-02") != day {
			return 0, "", false
		}
	}
	return id, day, true
}

// ParseMetalog reads "ID:YYYY-MM-DD" or "ID:YYYY-MM-DD:FORMAT" (FORMAT is
// tracklist or timestamps; "" when not given).
func ParseMetalog(value string) (station int64, day, format string, ok bool) {
	parts := strings.Split(value, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return 0, "", "", false
	}
	station, day, ok = ParseStationDay(parts[0] + ":" + parts[1])
	if !ok || day == "" {
		return 0, "", "", false
	}
	if len(parts) == 3 {
		format = strings.ToLower(parts[2])
		if format != "tracklist" && format != "timestamps" {
			return 0, "", "", false
		}
	}
	return station, day, format, true
}

// ParseProgrammeArgs reads "ID", "ID:YYYY-MM-DD" or "ID:YYYY-MM-DD:PAGE"
// (PAGE 1–100); day is "" and page 1 when they are not given.
func ParseProgrammeArgs(value string) (station int64, day string, page int, ok bool) {
	parts := strings.Split(value, ":")
	if len(parts) > 3 {
		return 0, "", 0, false
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != parts[0] {
		return 0, "", 0, false
	}
	page = 1
	if len(parts) >= 2 {
		parsed, err := time.Parse("2006-01-02", parts[1])
		if err != nil || parsed.Format("2006-01-02") != parts[1] {
			return 0, "", 0, false
		}
		day = parts[1]
	}
	if len(parts) == 3 {
		page, err = strconv.Atoi(parts[2])
		if err != nil || page < 1 || page > 100 || strconv.Itoa(page) != parts[2] {
			return 0, "", 0, false
		}
	}
	return id, day, page, true
}

func parseCallback(data string) (string, string, bool) {
	if len(data) > 64 {
		return "", "", false
	}
	name, argument, found := strings.Cut(data, ":")
	if !found {
		return "", "", false
	}
	switch name {
	case "history", "archives", "days":
		_, _, ok := ParseStationPage(argument)
		return name, argument, ok
	case "clips":
		return name, argument, validPage(argument)
	case "get":
		return name, argument, callbackExportIDPattern.MatchString(argument)
	case "day":
		_, day, ok := ParseStationDay(argument)
		return name, argument, ok && day != ""
	case "programmes":
		_, _, _, ok := ParseProgrammeArgs(argument)
		return name, argument, ok
	case "splay", "sclip":
		_, _, ok := ParseSearchCallback(name, argument)
		return name, argument, ok
	case "now", "start", "stop":
		id, err := strconv.ParseInt(argument, 10, 64)
		return name, argument, err == nil && id > 0 && strconv.FormatInt(id, 10) == argument
	case "server", "mount":
		return parseObserverCallback(name, argument)
	case "confirm", "cancel_op":
		return name, argument, OpIDPattern.MatchString(argument)
	case "ia_rights":
		id, err := strconv.ParseInt(argument, 10, 64)
		return name, argument, err == nil && id > 0 && strconv.FormatInt(id, 10) == argument
	default:
		return "", "", false
	}
}

func (i *Inbox) accept(ctx context.Context, updateID, actorID, chatID int64, command, argument, callbackID string) error {
	return i.acceptDeleting(ctx, updateID, actorID, chatID, command, argument, callbackID, 0)
}

// acceptDeleting queues an update; deleteID, when not 0, is the user's
// message the dispatcher deletes before the command runs.
func (i *Inbox) acceptDeleting(ctx context.Context, updateID, actorID, chatID int64, command, argument, callbackID string, deleteID int64) error {
	tx, err := i.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing int
	err = tx.QueryRowContext(ctx, "SELECT 1 FROM go_telegram_inbox WHERE update_id=?", updateID).Scan(&existing)
	if err == nil {
		return tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var pending int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM go_telegram_inbox WHERE status='pending'").Scan(&pending); err != nil {
		return err
	}
	if pending >= 10000 {
		return errors.New("Telegram inbox is full")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO go_telegram_inbox
		(update_id,actor_id,chat_id,command,argument,callback_id,status,created_at,delete_message_id) VALUES(?,?,?,?,?,?,'pending',?,?)`,
		updateID, actorID, chatID, command, argument, callbackID, time.Now().UTC().Format(time.RFC3339Nano), deleteID)
	if err != nil {
		return err
	}
	return tx.Commit()
}
