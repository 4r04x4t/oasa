package server

import (
	"context"
	"log"
	"net/http"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
)

// TelegramControl lets the settings page check the bot, register its
// webhook and send a test message.
type TelegramControl struct {
	Client     *telegram.Client
	Mode       string
	WebhookURL string
	Secret     string
	Alerts     LivenessNotifier
}

func (s *Server) telegramStatus(w http.ResponseWriter, r *http.Request, user User) {
	if user.Role != "admin" {
		failure(w, http.StatusForbidden, "Administrator rights required")
		return
	}
	t := s.Telegram
	if t == nil || t.Client == nil {
		jsonResponse(w, http.StatusOK, map[string]any{"configured": false})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	status := map[string]any{"configured": true, "mode": t.Mode, "webhook_url": t.WebhookURL, "alerts": t.Alerts != nil}
	if name, err := t.Client.BotName(ctx); err != nil {
		status["bot_error"] = err.Error()
	} else {
		status["bot"] = name
	}
	if info, err := t.Client.WebhookInfo(ctx); err != nil {
		status["webhook_error"] = err.Error()
	} else {
		status["webhook"] = info
	}
	jsonResponse(w, http.StatusOK, status)
}

func (s *Server) registerTelegramWebhook(w http.ResponseWriter, r *http.Request) {
	t := s.Telegram
	if t == nil || t.Client == nil {
		failure(w, http.StatusServiceUnavailable, "The Telegram bot is not configured")
		return
	}
	if t.Mode != "webhook" {
		failure(w, http.StatusConflict, "The bot uses polling; switch to webhook mode first")
		return
	}
	if t.WebhookURL == "" {
		failure(w, http.StatusBadRequest, "Set the public HTTPS address or the webhook address first")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := t.Client.SetWebhook(ctx, t.WebhookURL, t.Secret); err != nil {
		log.Printf("Telegram webhook registration: %v", err)
		failure(w, http.StatusBadGateway, err.Error())
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{"status": "registered", "webhook_url": t.WebhookURL})
}

func (s *Server) sendTelegramTest(w http.ResponseWriter, r *http.Request) {
	t := s.Telegram
	if t == nil || t.Alerts == nil {
		failure(w, http.StatusServiceUnavailable, "No Telegram alert chats are configured")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := t.Alerts.Notify(ctx, i18n.T(s.Language, "OASA test message: alerts reach this chat.")); err != nil {
		log.Printf("Telegram test message: %v", err)
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "can't initiate conversation") ||
			strings.Contains(lower, "chat not found") ||
			strings.Contains(lower, "bot was blocked") {
			failure(w, http.StatusBadGateway, "The test message could not be delivered: send /start to the bot from each alert chat first")
			return
		}
		failure(w, http.StatusBadGateway, "The test message could not be delivered")
		return
	}
	jsonResponse(w, http.StatusOK, map[string]string{"status": "sent"})
}
