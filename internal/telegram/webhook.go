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
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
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
	return err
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
	if err != nil {
		http.Error(w, "invalid update", http.StatusBadRequest)
		return
	}
	switch status, message := i.Accept(r.Context(), body); status {
	case http.StatusOK:
		w.Header().Set("X-Oasa-Telegram-Accepted", "1")
		w.WriteHeader(http.StatusOK)
	default:
		http.Error(w, message, status)
	}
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
	if u.Message != nil {
		source, sender = u.Message, u.Message.From
		command, argument, ok = parseCommand(source.Text, i.BotName)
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
		return http.StatusForbidden, "forbidden"
	}
	if !ok {
		return http.StatusBadRequest, "unsupported command"
	}
	if adminCommand(command) && !i.Admins[sender.ID] {
		return http.StatusForbidden, "forbidden"
	}
	if err := i.accept(ctx, u.ID, sender.ID, source.Chat.ID, command, argument, callbackID); err != nil {
		return http.StatusServiceUnavailable, "inbox unavailable"
	}
	return http.StatusOK, ""
}

func parseCommand(text, botName string) (string, string, bool) {
	fields := strings.Fields(text)
	if len(fields) == 0 || len(fields) > 4 || len(text) > 4096 || !strings.HasPrefix(fields[0], "/") {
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
	case "help", "stations", "jobs":
		return name, "", len(fields) == 1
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
	case "history", "archives":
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
	default:
		return "", "", false
	}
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

var transcriptIDPattern = regexp.MustCompile(`^tr-[A-Za-z0-9_-]{24}$`)

func adminCommand(command string) bool {
	return command == "start" || command == "stop" || command == "clip" || command == "share" || command == "transcribe"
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

func parseCallback(data string) (string, string, bool) {
	if len(data) > 64 {
		return "", "", false
	}
	name, argument, found := strings.Cut(data, ":")
	if !found {
		return "", "", false
	}
	switch name {
	case "history", "archives":
		_, _, ok := ParseStationPage(argument)
		return name, argument, ok
	case "now", "start", "stop":
		id, err := strconv.ParseInt(argument, 10, 64)
		return name, argument, err == nil && id > 0 && strconv.FormatInt(id, 10) == argument
	default:
		return "", "", false
	}
}

func (i *Inbox) accept(ctx context.Context, updateID, actorID, chatID int64, command, argument, callbackID string) error {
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
		(update_id,actor_id,chat_id,command,argument,callback_id,status,created_at) VALUES(?,?,?,?,?,?,'pending',?)`,
		updateID, actorID, chatID, command, argument, callbackID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	return tx.Commit()
}
