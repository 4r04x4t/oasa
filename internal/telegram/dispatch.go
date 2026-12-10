package telegram

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"
)

type AcceptedUpdate struct {
	ID, UserID, ChatID            int64
	Command, Argument, CallbackID string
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

type Dispatcher struct {
	Inbox   *Inbox
	Handler CommandHandler
	Sender  Messenger
	// Language is used for button labels ("en" or "hu").
	Language string
}

func (d *Dispatcher) Run(ctx context.Context) error {
	if d.Inbox == nil || d.Inbox.DB == nil || d.Handler == nil || d.Sender == nil {
		return errors.New("invalid Telegram dispatcher configuration")
	}
	if _, err := d.Inbox.DB.ExecContext(ctx, `UPDATE go_telegram_inbox
		SET status='delivery_uncertain',reply='',error='Delivery interrupted; not automatically repeated' WHERE status='sending'`); err != nil {
		return err
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := d.process(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Telegram dispatcher: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (d *Dispatcher) authorized(update AcceptedUpdate) bool {
	return d.Inbox.AllowedUsers[update.UserID] && d.Inbox.AllowedChats[update.ChatID] &&
		(!adminCommand(update.Command) || d.Inbox.Admins[update.UserID])
}

func (d *Dispatcher) process(ctx context.Context) error {
	tx, err := d.Inbox.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	var update AcceptedUpdate
	err = tx.QueryRowContext(ctx, `SELECT update_id,actor_id,chat_id,command,argument,callback_id
		FROM go_telegram_inbox WHERE status='pending' ORDER BY update_id LIMIT 1`).
		Scan(&update.ID, &update.UserID, &update.ChatID, &update.Command, &update.Argument, &update.CallbackID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		tx.Rollback()
		return err
	}
	if err == nil {
		if !d.authorized(update) {
			_, err = tx.ExecContext(ctx, "UPDATE go_telegram_inbox SET status='failed',error=? WHERE update_id=? AND status='pending'",
				"Authorization was revoked", update.ID)
		} else {
			var reply string
			reply, err = d.Handler.Handle(ctx, tx, update)
			if err == nil && (reply == "" || len(reply) > 4096) {
				err = errors.New("invalid Telegram reply")
			}
			if err == nil {
				_, err = tx.ExecContext(ctx, "UPDATE go_telegram_inbox SET status='ready',reply=? WHERE update_id=? AND status='pending'", reply, update.ID)
			}
		}
		if err != nil {
			tx.Rollback()
			return fmt.Errorf("dispatch Telegram update: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	var reply string
	err = d.Inbox.DB.QueryRowContext(ctx, `SELECT update_id,actor_id,chat_id,command,argument,callback_id,reply FROM go_telegram_inbox
		WHERE status='ready' ORDER BY update_id LIMIT 1`).Scan(&update.ID, &update.UserID, &update.ChatID, &update.Command, &update.Argument, &update.CallbackID, &reply)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !d.authorized(update) {
		_, err := d.Inbox.DB.ExecContext(ctx, `UPDATE go_telegram_inbox SET status='failed',reply='',error='Authorization was revoked'
			WHERE update_id=? AND status='ready'`, update.ID)
		return err
	}
	result, err := d.Inbox.DB.ExecContext(ctx, "UPDATE go_telegram_inbox SET status='sending' WHERE update_id=? AND status='ready'", update.ID)
	if err != nil {
		return err
	}

	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return err
	}
	buttons := navigationButtons(d.Language, update)
	if sender, ok := d.Sender.(buttonMessenger); ok && len(buttons) != 0 {
		err = sender.SendMessageWithButtons(ctx, update.ChatID, reply, buttons)
	} else {
		err = d.Sender.SendMessage(ctx, update.ChatID, reply)
	}
	if err == nil && update.CallbackID != "" {
		err = d.Sender.AnswerCallback(ctx, update.CallbackID)
	}

	if err != nil {
		_, updateErr := d.Inbox.DB.ExecContext(context.Background(), `UPDATE go_telegram_inbox
			SET status='delivery_uncertain',reply='',error='Delivery failed or is unknown' WHERE update_id=?`, update.ID)
		return errors.Join(errors.New("Telegram reply delivery failed or is unknown"), updateErr)
	}
	_, err = d.Inbox.DB.ExecContext(ctx, "UPDATE go_telegram_inbox SET status='completed',reply='',error='' WHERE update_id=?", update.ID)
	return err
}
