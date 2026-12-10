package telegram

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/limits"
)

// Pacer spaces Bot API sends to stay within Telegram's limits;
// limits.TelegramPacer implements it. chat 0 means no particular chat.
type Pacer interface {
	Wait(ctx context.Context, chat int64) error
}

// SetPacer installs the send pacing; nil sends without waiting. Telegram's
// own 429 answers are still honoured: the client waits retry_after.
func (c *Client) SetPacer(p Pacer) { c.pacer = p }

func (c *Client) pace(ctx context.Context, chat int64) error {
	if c.pacer == nil {
		return nil
	}
	return c.pacer.Wait(ctx, chat)
}

// msgTooManyCommands is the one answer to a user over OASA_TELEGRAM_RATE.
const msgTooManyCommands = "Too many requests; wait %d s."

// rateVerdict is the OASA_TELEGRAM_RATE decision for one update.
type rateVerdict struct {
	limited, first bool
	// charged reports that a token was taken for this update; dispatch gives
	// it back when the update stays pending and will be dispatched again.
	charged    bool
	retryAfter time.Duration
}

// checkRate applies OASA_TELEGRAM_RATE to an accepted update. It runs
// before the update is prepared or its transaction begins, so a refused
// command costs no work. Taps on inline buttons page through an earlier
// answer and are always answered, so the Telegram client never waits on a
// spinner; they do not count as commands.
func (d *Dispatcher) checkRate(update AcceptedUpdate) rateVerdict {
	if d.RateLimit == nil || update.CallbackID != "" {
		return rateVerdict{}
	}
	decision := d.RateLimit.Allow(limitKey(update.UserID))
	if decision.OK {
		return rateVerdict{charged: true}
	}
	return rateVerdict{limited: true, first: decision.First, retryAfter: decision.RetryAfter}
}

// storeRateLimited records a refused update inside tx: the first refused
// command gets one answer with the waiting time; further commands are
// dropped silently until the limit allows them again.
func (d *Dispatcher) storeRateLimited(ctx context.Context, tx *sql.Tx, update AcceptedUpdate, verdict rateVerdict) error {
	if verdict.first {
		text := i18n.Tf(d.Language, msgTooManyCommands, limits.RetryAfterSeconds(verdict.retryAfter))
		_, err := tx.ExecContext(ctx, "UPDATE go_telegram_inbox SET status='ready',reply=?,buttons='' WHERE update_id=? AND status='pending'",
			text, update.ID)
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE go_telegram_inbox SET status='failed',error=? WHERE update_id=? AND status='pending'",
		"Ignored: too many requests", update.ID)
	return err
}

func limitKey(user int64) string { return "user:" + strconv.FormatInt(user, 10) }

// maxRetryAfter is the longest retry_after OASA waits for (an hour);
// a longer one is treated as a rejection.
const maxRetryAfter = 3600

func validRetryAfter(seconds int) bool { return seconds >= 1 && seconds <= maxRetryAfter }

// sendHolder is implemented by limits.TelegramPacer: a retry_after from
// Telegram holds every send, not only the one that was refused.
type sendHolder interface {
	Hold(time.Duration)
}

// holdSends tells the pacer about a retry_after.
func (c *Client) holdSends(seconds int) {
	if h, ok := c.pacer.(sendHolder); ok {
		h.Hold(time.Duration(seconds) * time.Second)
	}
}

// waitRetryAfter sleeps for a retry_after. It reports false at once when
// ctx ends first or its deadline comes before the wait is over.
func waitRetryAfter(ctx context.Context, seconds int) bool {
	d := time.Duration(seconds) * time.Second
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < d {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
