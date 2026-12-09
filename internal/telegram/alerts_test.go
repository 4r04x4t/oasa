package telegram

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type alertSender struct {
	chats []int64
	fail  map[int64]bool
}

func (s *alertSender) SendMessage(_ context.Context, chat int64, _ string) error {
	s.chats = append(s.chats, chat)
	if s.fail[chat] {
		return errors.New("rejected")
	}
	return nil
}

func TestAlerterOnlyUsesAllowedChats(t *testing.T) {
	sender := &alertSender{}
	allowed := map[int64]bool{5: true, -100: true}
	if _, err := NewAlerter(sender, map[int64]bool{5: true, 6: true}, allowed); err == nil {
		t.Fatal("alert chat outside the allowed chats accepted")
	}
	if _, err := NewAlerter(sender, map[int64]bool{}, allowed); err == nil {
		t.Fatal("empty alert chat list accepted")
	}
	if _, err := NewAlerter(nil, map[int64]bool{5: true}, allowed); err == nil {
		t.Fatal("missing sender accepted")
	}
	alerter, err := NewAlerter(sender, map[int64]bool{5: true, -100: true}, allowed)
	if err != nil {
		t.Fatal(err)
	}
	if len(alerter.Chats) != 2 || alerter.Chats[0] != -100 || alerter.Chats[1] != 5 {
		t.Fatalf("chats: %v", alerter.Chats)
	}
}

func TestAlerterSendsToEveryChatOnceAndReportsFailures(t *testing.T) {
	sender := &alertSender{fail: map[int64]bool{-100: true}}
	alerter, err := NewAlerter(sender, map[int64]bool{5: true, -100: true}, map[int64]bool{5: true, -100: true})
	if err != nil {
		t.Fatal(err)
	}
	err = alerter.Notify(context.Background(), "test")
	if err == nil || !strings.Contains(err.Error(), "-100") {
		t.Fatalf("failure not reported: %v", err)
	}
	if len(sender.chats) != 2 {
		t.Fatalf("delivery attempts: %v", sender.chats)
	}
	var unconfigured *Alerter
	if unconfigured.Notify(context.Background(), "test") == nil {
		t.Fatal("unconfigured alerter reported success")
	}
}
