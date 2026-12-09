package telegram

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

type textSender interface {
	SendMessage(context.Context, int64, string) error
}

// Alerter sends operator alerts only to explicitly configured chats. A failed
// or uncertain delivery is reported to the caller and not repeated.
type Alerter struct {
	Sender textSender
	Chats  []int64
}

// NewAlerter requires every alert chat to be an allowed chat as well.
func NewAlerter(sender textSender, chats, allowed map[int64]bool) (*Alerter, error) {
	if sender == nil || len(chats) == 0 {
		return nil, errors.New("Telegram alerts need a sender and at least one chat")
	}
	alerter := &Alerter{Sender: sender}
	for chat := range chats {
		if chat == 0 || !allowed[chat] {
			return nil, errors.New("Telegram alert chats must also be allowed chats")
		}
		alerter.Chats = append(alerter.Chats, chat)
	}
	sort.Slice(alerter.Chats, func(i, j int) bool { return alerter.Chats[i] < alerter.Chats[j] })
	return alerter, nil
}

func (a *Alerter) Notify(ctx context.Context, text string) error {
	if a == nil || a.Sender == nil || len(a.Chats) == 0 {
		return errors.New("Telegram alerts are not configured")
	}
	var result error
	for _, chat := range a.Chats {
		if err := a.Sender.SendMessage(ctx, chat, text); err != nil {
			result = errors.Join(result, fmt.Errorf("alert chat %d: %w", chat, err))
		}
	}
	return result
}
