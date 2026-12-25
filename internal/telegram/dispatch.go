package telegram

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/mattn/go-sqlite3"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/limits"
)

type AcceptedUpdate struct {
	ID, UserID, ChatID            int64
	Command, Argument, CallbackID string
	// Admin is true when the sender is an admin.
	Admin bool
}

// CommandHandler must limit its work to the provided transaction. It can
// atomically queue durable jobs, but must not call a remote service or FFmpeg.
type CommandHandler interface {
	Handle(context.Context, *sql.Tx, AcceptedUpdate) (string, error)
}

type Messenger interface {
	SendMessage(context.Context, int64, string) error
	AnswerCallback(context.Context, string) error
}

type buttonMessenger interface {
	SendMessageWithButtons(context.Context, int64, string, [][]InlineButton) error
}

// documentMessenger sends files; Client implements it.
type documentMessenger interface {
	SendDocument(context.Context, int64, Upload) (SentFile, error)
}

// entityMessenger sends a message with formatted parts; Client
// implements it.
type entityMessenger interface {
	SendMessageWithEntities(context.Context, int64, string, []MessageEntity) error
}

// MessageEntity marks a formatted part of a message, in UTF-16 code units.
type MessageEntity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
}

// replyEntities formats replies whose last line is code: /stream shows the
// stream address as code text.
func replyEntities(command, text string) []MessageEntity {
	if command != "stream" {
		return nil
	}
	cut := strings.LastIndex(text, "\n")
	if cut < 0 || cut == len(text)-1 {
		return nil
	}
	offset := len(utf16.Encode([]rune(text[:cut+1])))
	length := len(utf16.Encode([]rune(text[cut+1:])))
	return []MessageEntity{{Type: "code", Offset: offset, Length: length}}
}

// messageDeleter deletes a user's message; Client implements it.
type messageDeleter interface {
	DeleteMessage(context.Context, int64, int64) error
}

// botIdentity names the bot that owns cached file IDs.
type botIdentity interface {
	BotID() int64
}

type Dispatcher struct {
	Inbox   *Inbox
	Handler CommandHandler
	Sender  Messenger
	// Language is used for button labels ("en" or "hu").
	Language string
	// FileLimit is the largest document in bytes; 0 means MaxFileBytes.
	FileLimit int64
	// RateLimit is OASA_TELEGRAM_RATE, keyed by user; nil means no limit.
	RateLimit *limits.Keyed
	// Now overrides the wall clock in tests.
	Now func() time.Time

	lastPrune time.Time
}

func (d *Dispatcher) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d *Dispatcher) fileLimit() int64 {
	if d.FileLimit <= 0 {
		return MaxFileBytes
	}
	return d.FileLimit
}

func (d *Dispatcher) Run(ctx context.Context) error {
	if d.Inbox == nil || d.Inbox.DB == nil || d.Handler == nil || d.Sender == nil || d.FileLimit < 0 || d.FileLimit > MaxFileBytes {
		return errors.New("invalid Telegram dispatcher configuration")
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	// Nothing is sent before a crash's leftovers are settled.
	for err := d.recover(ctx); err != nil; err = d.recover(ctx) {
		if ctx.Err() == nil {
			log.Printf("Telegram dispatcher: %v; trying again", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	for {
		if err := d.process(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Telegram dispatcher: %v", err)
		}
		if err := d.prune(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Telegram dispatcher: pruning sent documents: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// recover settles what a crash left behind. Nothing whose delivery is
// unknown is ever sent again.
func (d *Dispatcher) recover(ctx context.Context) error {
	now := d.now().Format(time.RFC3339Nano)
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`UPDATE go_telegram_inbox SET status='delivery_uncertain',reply='',error='Delivery interrupted; not automatically repeated'
			WHERE status='sending'`, nil},
		{`UPDATE go_telegram_documents SET status='delivery_uncertain',error='Delivery interrupted; not automatically repeated',updated_at=?
			WHERE status='sending'`, []any{now}},
		{`UPDATE go_telegram_documents SET status='failed',error='Not sent: the reply before it was not confirmed',updated_at=?
			WHERE status='ready' AND update_id IN (SELECT update_id FROM go_telegram_inbox WHERE status IN ('delivery_uncertain','failed'))`, []any{now}},
		{`UPDATE go_telegram_inbox SET status='completed' WHERE status='attaching' AND NOT EXISTS
			(SELECT 1 FROM go_telegram_documents d WHERE d.update_id=go_telegram_inbox.update_id AND d.status IN ('ready','sending'))`, nil},
	} {
		if _, err := d.Inbox.DB.ExecContext(ctx, statement.query, statement.args...); err != nil {
			return err
		}
	}
	return nil
}

// prune deletes finished documents older than 30 days, at most once an hour.
func (d *Dispatcher) prune(ctx context.Context) error {
	now := d.now()
	if now.Sub(d.lastPrune) < time.Hour {
		return nil
	}
	d.lastPrune = now
	_, err := d.Inbox.DB.ExecContext(ctx, `DELETE FROM go_telegram_documents WHERE status IN ('sent','failed','delivery_uncertain')
		AND created_at<?`, now.Add(-30*24*time.Hour).Format(time.RFC3339Nano))
	return err
}

func (d *Dispatcher) authorized(update AcceptedUpdate) bool {
	return d.Inbox.AllowedUsers[update.UserID] && d.Inbox.AllowedChats[update.ChatID] &&
		(!d.Inbox.adminOnly(update.Command) || d.Inbox.Admins[update.UserID])
}

// mayReceiveFiles re-checks, when a document is sent, that the current
// access lists and downloads policy still allow it.
func (d *Dispatcher) mayReceiveFiles(update AcceptedUpdate) bool {
	return d.authorized(update) && MayDownload(d.Inbox.Downloads, d.Inbox.Admins[update.UserID], update.UserID, update.ChatID)
}

func (d *Dispatcher) handle(ctx context.Context, tx *sql.Tx, update AcceptedUpdate) (Reply, error) {
	if handler, ok := d.Handler.(ReplyHandler); ok {
		return handler.HandleReply(ctx, tx, update)
	}
	text, err := d.Handler.Handle(ctx, tx, update)
	return Reply{Text: text}, err
}

// Preparer is implemented by a handler that can answer some commands from
// committed data before the dispatcher's write transaction begins. Prepare
// reads through db outside any transaction, so a slow read (the track
// statistics) holds no lock and cannot make the reply's write fail. It
// reports ok=false for a command that must run inside the transaction.
type Preparer interface {
	Prepare(ctx context.Context, db *sql.DB, update AcceptedUpdate) (reply Reply, ok bool, err error)
}

// deleteSecretMessages deletes the users' messages that carry secrets
// (/ia_keys) before their commands run. A failed deletion is logged without
// the message and not retried.
func (d *Dispatcher) deleteSecretMessages(ctx context.Context) error {
	rows, err := d.Inbox.DB.QueryContext(ctx, `SELECT update_id,chat_id,delete_message_id FROM go_telegram_inbox
		WHERE delete_message_id!=0 ORDER BY update_id LIMIT 10`)
	if err != nil {
		return err
	}
	type pendingDelete struct{ update, chat, message int64 }
	var list []pendingDelete
	for rows.Next() {
		var p pendingDelete
		if err := rows.Scan(&p.update, &p.chat, &p.message); err != nil {
			rows.Close()
			return err
		}
		list = append(list, p)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	deleter, _ := d.Sender.(messageDeleter)
	for _, p := range list {
		if deleter != nil {
			if err := deleter.DeleteMessage(ctx, p.chat, p.message); err != nil {
				log.Printf("Telegram dispatcher: a message with secrets could not be deleted in chat %d", p.chat)
			}
		}
		if _, err := d.Inbox.DB.ExecContext(ctx, `UPDATE go_telegram_inbox SET delete_message_id=0 WHERE update_id=?`, p.update); err != nil {
			return err
		}
	}
	return nil
}

// secretCommands are commands whose argument holds secrets; it is cleared
// in the same transaction that handles the command.
var secretCommands = map[string]bool{"ia_keys": true}

func (d *Dispatcher) process(ctx context.Context) error {
	if err := d.deleteSecretMessages(ctx); err != nil {
		return err
	}
	var update AcceptedUpdate
	err := d.Inbox.DB.QueryRowContext(ctx, `SELECT update_id,actor_id,chat_id,command,argument,callback_id
		FROM go_telegram_inbox WHERE status='pending' ORDER BY update_id LIMIT 1`).
		Scan(&update.ID, &update.UserID, &update.ChatID, &update.Command, &update.Argument, &update.CallbackID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil {
		if err := d.dispatch(ctx, update); err != nil {
			return fmt.Errorf("dispatch Telegram update: %w", err)
		}
	}
	sent, err := d.sendNextReply(ctx)
	if err != nil || sent {
		return err
	}
	return d.sendNextDocument(ctx)
}

// dispatch handles one pending update. A command the handler can prepare is
// answered first, without a transaction; every other command is handled
// inside a transaction of Inbox.DB, which takes the write lock at BEGIN
// (_txlock=immediate), so its later writes wait for other writers instead
// of failing.
func (d *Dispatcher) dispatch(ctx context.Context, update AcceptedUpdate) (err error) {
	update.Admin = d.Inbox.Admins[update.UserID]
	authorized := d.authorized(update)
	var verdict rateVerdict
	if authorized {
		verdict = d.checkRate(update)
	}
	if verdict.charged {
		// A failed dispatch leaves the update pending, and the next pass
		// checks the rate again; give this token back so one command is
		// never counted twice.
		defer func() {
			if err != nil {
				d.RateLimit.Cancel(limitKey(update.UserID))
			}
		}()
	}
	var prepared Reply
	ready := false
	if preparer, ok := d.Handler.(Preparer); ok && authorized && !verdict.limited {
		var err error
		if prepared, ready, err = preparer.Prepare(ctx, d.Inbox.DB, update); err != nil {
			return err
		}
	}
	tx, err := d.Inbox.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	if err := tx.QueryRowContext(ctx, "SELECT status FROM go_telegram_inbox WHERE update_id=?", update.ID).Scan(&status); err != nil {
		return err
	}
	if status != "pending" {
		// Already handled elsewhere while it was being prepared.
		return d.commit(ctx, tx, update)
	}
	if !authorized {
		if _, err := tx.ExecContext(ctx, "UPDATE go_telegram_inbox SET status='failed',error=? WHERE update_id=? AND status='pending'",
			"Authorization was revoked", update.ID); err != nil {
			return err
		}
		return d.commit(ctx, tx, update)
	}
	if verdict.limited {
		if err := d.storeRateLimited(ctx, tx, update, verdict); err != nil {
			return err
		}
		return d.commit(ctx, tx, update)
	}
	reply := prepared
	if !ready {
		if reply, err = d.handle(ctx, tx, update); err != nil {
			return err
		}
	}
	if err := d.store(ctx, tx, update, reply); err != nil {
		return err
	}
	return d.commit(ctx, tx, update)
}

// checkReply reports why a reply cannot be sent.
func (d *Dispatcher) checkReply(reply Reply) error {
	if _, ok := d.Sender.(documentMessenger); !ok && len(reply.Documents) != 0 {
		return errors.New("files cannot be sent")
	}
	return reply.validate(d.fileLimit())
}

// store queues reply, with its documents, for sending. A reply that cannot
// be sent is replaced by an error text: an error here would leave the update
// pending, and it would be tried again before every later command.
func (d *Dispatcher) store(ctx context.Context, tx *sql.Tx, update AcceptedUpdate, reply Reply) error {
	if err := d.checkReply(reply); err != nil {
		log.Printf("Telegram dispatcher: the reply to /%s cannot be sent: %v", update.Command, err)
		reply = Reply{Text: i18n.T(d.Language, "The answer to this command cannot be sent; details are in the server log.")}
	}
	buttons := ""
	if len(reply.Buttons) != 0 {
		data, err := json.Marshal(reply.Buttons)
		if err != nil {
			return err
		}
		buttons = string(data)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE go_telegram_inbox SET status='ready',reply=?,buttons=? WHERE update_id=? AND status='pending'",
		reply.Text, buttons, update.ID); err != nil {
		return err
	}
	now := d.now().Format(time.RFC3339Nano)
	for i, doc := range reply.Documents {
		if _, err := tx.ExecContext(ctx, `INSERT INTO go_telegram_documents(update_id,seq,path,name,caption,size_bytes,sha256,status,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,'ready',?,?)`, update.ID, i+1, doc.Path, doc.Name, doc.Caption, doc.Size, doc.SHA256, now, now); err != nil {
			return err
		}
	}
	return nil
}

// finalWriteGrace is how long execFinal goes on after the dispatcher was
// stopped, so that shutdown stays bounded.
var finalWriteGrace = 10 * time.Second

// execFinal stores what became of a message or file that was sent. While
// another writer holds the database for longer than the busy timeout it is
// repeated: an update left as 'sending' is never looked at again, and its files
// would not be sent.
func (d *Dispatcher) execFinal(ctx context.Context, query string, args ...any) error {
	last, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	grace := finalWriteGrace
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancel) })
	defer stop()
	for {
		_, err := d.Inbox.DB.ExecContext(last, query, args...)
		var sqliteErr sqlite3.Error
		if !errors.As(err, &sqliteErr) || sqliteErr.Code != sqlite3.ErrBusy && sqliteErr.Code != sqlite3.ErrLocked {
			return err
		}
		select {
		case <-last.Done():
			return err
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// sendNextReply sends the oldest ready reply text. It reports whether a
// reply was found.
func (d *Dispatcher) sendNextReply(ctx context.Context) (bool, error) {
	var update AcceptedUpdate
	var reply, storedButtons string
	err := d.Inbox.DB.QueryRowContext(ctx, `SELECT update_id,actor_id,chat_id,command,argument,callback_id,reply,buttons FROM go_telegram_inbox
		WHERE status='ready' ORDER BY update_id LIMIT 1`).Scan(&update.ID, &update.UserID, &update.ChatID, &update.Command, &update.Argument,
		&update.CallbackID, &reply, &storedButtons)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !d.authorized(update) {
		_, err := d.Inbox.DB.ExecContext(ctx, `UPDATE go_telegram_inbox SET status='failed',reply='',error='Authorization was revoked'
			WHERE update_id=? AND status='ready'`, update.ID)
		return true, errors.Join(err, d.failDocuments(ctx, update.ID, "Authorization was revoked"))
	}
	result, err := d.Inbox.DB.ExecContext(ctx, "UPDATE go_telegram_inbox SET status='sending' WHERE update_id=? AND status='ready'", update.ID)
	if err != nil {
		return true, err
	}

	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return true, err
	}
	var buttons [][]InlineButton
	if storedButtons != "" {
		if json.Unmarshal([]byte(storedButtons), &buttons) != nil || validateButtons(buttons) != nil {
			buttons = nil
		}
	} else {
		buttons = navigationButtons(d.Language, update)
	}
	buttons = d.Inbox.usableButtons(buttons, update.UserID)
	entities := replyEntities(update.Command, reply)
	if sender, ok := d.Sender.(entityMessenger); ok && len(entities) != 0 && len(buttons) == 0 {
		err = sender.SendMessageWithEntities(ctx, update.ChatID, reply, entities)
	} else if sender, ok := d.Sender.(buttonMessenger); ok && len(buttons) != 0 {
		err = sender.SendMessageWithButtons(ctx, update.ChatID, reply, buttons)
	} else {
		err = d.Sender.SendMessage(ctx, update.ChatID, reply)
	}
	if err == nil && update.CallbackID != "" {
		// The reply has arrived. A tap that waited too long can no longer be
		// answered, which must not cost the user the files of the reply.
		if err := d.Sender.AnswerCallback(ctx, update.CallbackID); err != nil {
			log.Printf("Telegram dispatcher: a button tap could not be answered: %v", err)
		}
	}

	if err != nil {
		updateErr := d.execFinal(ctx, `UPDATE go_telegram_inbox
			SET status='delivery_uncertain',reply='',error='Delivery failed or is unknown' WHERE update_id=?`, update.ID)
		failErr := d.failDocuments(ctx, update.ID, "Not sent: the reply before it was not confirmed")
		return true, errors.Join(errors.New("Telegram reply delivery failed or is unknown"), updateErr, failErr)
	}
	return true, d.execFinal(ctx, `UPDATE go_telegram_inbox SET status=CASE WHEN EXISTS
		(SELECT 1 FROM go_telegram_documents d WHERE d.update_id=go_telegram_inbox.update_id AND d.status='ready')
		THEN 'attaching' ELSE 'completed' END,reply='',error='' WHERE update_id=?`, update.ID)
}

func (d *Dispatcher) failDocuments(ctx context.Context, updateID int64, reason string) error {
	return d.execFinal(ctx, `UPDATE go_telegram_documents SET status='failed',error=?,updated_at=?
		WHERE update_id=? AND status='ready'`, reason, d.now().Format(time.RFC3339Nano), updateID)
}

// sendNextDocument sends one waiting document of a reply whose text was
// delivered. Each document is sent at most once: an unknown outcome is
// recorded as delivery_uncertain and never repeated.
func (d *Dispatcher) sendNextDocument(ctx context.Context) error {
	var update AcceptedUpdate
	var seq, attempts int
	var doc Document
	err := d.Inbox.DB.QueryRowContext(ctx, `SELECT d.update_id,d.seq,d.path,d.name,d.caption,d.size_bytes,d.sha256,d.attempts,
		i.actor_id,i.chat_id,i.command,i.argument
		FROM go_telegram_documents d JOIN go_telegram_inbox i ON i.update_id=d.update_id
		WHERE d.status='ready' AND i.status='attaching' ORDER BY d.update_id,d.seq LIMIT 1`).
		Scan(&update.ID, &seq, &doc.Path, &doc.Name, &doc.Caption, &doc.Size, &doc.SHA256, &attempts,
			&update.UserID, &update.ChatID, &update.Command, &update.Argument)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	setStatus := func(status, message string, uploaded bool) error {
		return d.execFinal(ctx, `UPDATE go_telegram_documents SET status=?,error=?,uploaded=?,updated_at=?
			WHERE update_id=? AND seq=?`, status, message, uploaded, d.now().Format(time.RFC3339Nano), update.ID, seq)
	}
	finish := func(err error) error {
		finishErr := d.execFinal(ctx, `UPDATE go_telegram_inbox SET status='completed'
			WHERE update_id=? AND status='attaching' AND NOT EXISTS
			(SELECT 1 FROM go_telegram_documents d WHERE d.update_id=? AND d.status IN ('ready','sending'))`, update.ID, update.ID)
		return errors.Join(err, finishErr)
	}
	sender, ok := d.Sender.(documentMessenger)
	if !ok {
		return finish(setStatus("failed", "Files cannot be sent", false))
	}
	if !d.mayReceiveFiles(update) {
		return finish(setStatus("failed", "Authorization was revoked", false))
	}
	result, err := d.Inbox.DB.ExecContext(ctx, `UPDATE go_telegram_documents SET status='sending',attempts=attempts+1,updated_at=?
		WHERE update_id=? AND seq=? AND status='ready'`, d.now().Format(time.RFC3339Nano), update.ID, seq)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return err
	}
	attempts++
	notice := func(format string) {
		if err := d.Sender.SendMessage(context.Background(), update.ChatID, i18n.Tf(d.Language, format, doc.Name)); err != nil {
			log.Printf("Telegram dispatcher: the notice about an unsent file could not be sent: %v", err)
		}
	}
	open, err := openChecked(doc.Path, doc.Size)
	if err != nil {
		err = setStatus("failed", "The file is no longer available", false)
		notice("The file %s is no longer available.")
		return finish(err)
	}
	var botID int64
	if identity, ok := d.Sender.(botIdentity); ok {
		botID = identity.BotID()
	}
	var cached string
	if doc.SHA256 != "" && botID != 0 {
		err := d.Inbox.DB.QueryRowContext(ctx, `SELECT file_id FROM go_telegram_files WHERE bot_id=? AND sha256=? AND size_bytes=?`,
			botID, doc.SHA256, doc.Size).Scan(&cached)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return errors.Join(err, finish(setStatus("ready", "", false)))
		}
	}
	sent, err := sender.SendDocument(ctx, update.ChatID, Upload{Name: doc.Name, Caption: doc.Caption, Size: doc.Size, Open: open, FileID: cached})
	var rejected *RejectedError
	switch {
	case err == nil:
		if err := setStatus("sent", "", cached == ""); err != nil {
			return finish(err)
		}
		if cached == "" && doc.SHA256 != "" && botID != 0 && sent.FileID != "" {
			_, err := d.Inbox.DB.ExecContext(context.Background(), `INSERT INTO go_telegram_files(bot_id,sha256,size_bytes,file_id,file_unique_id,created_at)
				VALUES(?,?,?,?,?,?) ON CONFLICT(bot_id,sha256,size_bytes) DO UPDATE SET file_id=excluded.file_id,
				file_unique_id=excluded.file_unique_id,created_at=excluded.created_at`,
				botID, doc.SHA256, doc.Size, sent.FileID, sent.FileUniqueID, d.now().Format(time.RFC3339Nano))
			if err != nil {
				log.Printf("Telegram dispatcher: the file ID cannot be saved: %v", err)
			}
		}
		return finish(nil)
	case errors.As(err, &rejected) && cached != "" && attempts < 2:
		// The cached file ID is no longer valid: upload the file once more.
		_, deleteErr := d.Inbox.DB.ExecContext(context.Background(), `DELETE FROM go_telegram_files WHERE bot_id=? AND sha256=? AND size_bytes=?`,
			botID, doc.SHA256, doc.Size)
		return errors.Join(deleteErr, setStatus("ready", "", false))
	case errors.As(err, &rejected):
		err := setStatus("failed", limitText(rejected.Description, 200), false)
		notice("The file %s could not be sent through Telegram.")
		return finish(err)
	case errors.Is(err, ErrFileChanged):
		err := setStatus("failed", "The file is no longer available", false)
		notice("The file %s is no longer available.")
		return finish(err)
	default:
		updateErr := setStatus("delivery_uncertain", "Delivery failed or is unknown", false)
		return finish(errors.Join(errors.New("Telegram document delivery failed or is unknown"), updateErr))
	}
}

var errFileUnavailable = errors.New("the file is no longer available")

// openChecked checks that path is an absolute, regular file (not a symlink)
// of exactly size bytes, and returns an opener that repeats these checks on
// every call, so a retry cannot read a swapped file.
func openChecked(path string, size int64) (func() (io.ReadCloser, error), error) {
	open := func() (io.ReadCloser, error) {
		if !filepath.IsAbs(path) {
			return nil, errFileUnavailable
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != size {
			return nil, errFileUnavailable
		}
		file, err := os.Open(path)
		if err != nil {
			return nil, errFileUnavailable
		}
		opened, err := file.Stat()
		if err != nil || !os.SameFile(info, opened) || opened.Size() != size {
			file.Close()
			return nil, errFileUnavailable
		}
		return file, nil
	}
	file, err := open()
	if err != nil {
		return nil, err
	}
	file.Close()
	return open, nil
}

// commit clears the argument of a command that holds secrets (/ia_keys) in
// the transaction that handled it, then commits.
func (d *Dispatcher) commit(ctx context.Context, tx *sql.Tx, update AcceptedUpdate) error {
	if secretCommands[update.Command] {
		if _, err := tx.ExecContext(ctx, "UPDATE go_telegram_inbox SET argument='' WHERE update_id=?", update.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
