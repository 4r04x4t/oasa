package telegram

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// result calls a Bot API method and returns its "result" field.
func (c *Client) result(ctx context.Context, client *http.Client, method string, payload any) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, errors.New("invalid Telegram request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/bot"+c.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid Telegram endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("Telegram request failed")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if err != nil || len(data) > 8<<20 {
		return nil, errors.New("invalid Telegram response")
	}
	var answer struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
	}
	if json.Unmarshal(data, &answer) != nil {
		return nil, errors.New("invalid Telegram response")
	}
	if !answer.OK {
		// Telegram's descriptions never contain the token.
		return nil, fmt.Errorf("Telegram rejected %s (HTTP %d): %s", method, resp.StatusCode, limitText(answer.Description, 200))
	}
	return answer.Result, nil
}

func limitText(text string, n int) string {
	text = strings.ToValidUTF8(strings.Join(strings.Fields(text), " "), "")
	if len(text) > n {
		return text[:n]
	}
	return text
}

// GetUpdates long-polls for updates after offset, waiting up to timeout.
func (c *Client) GetUpdates(ctx context.Context, offset int64, timeout time.Duration) ([]json.RawMessage, error) {
	seconds := int(timeout / time.Second)
	poll := &http.Client{Timeout: timeout + 20*time.Second, CheckRedirect: c.http.CheckRedirect}
	data, err := c.result(ctx, poll, "getUpdates", map[string]any{"offset": offset, "timeout": seconds,
		"allowed_updates": []string{"message", "callback_query"}})
	if err != nil {
		return nil, err
	}
	var updates []json.RawMessage
	if err := json.Unmarshal(data, &updates); err != nil {
		return nil, errors.New("invalid Telegram updates")
	}
	return updates, nil
}

// SetWebhook registers address as the bot's webhook with secret.
func (c *Client) SetWebhook(ctx context.Context, address, secret string) error {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return errors.New("the webhook address must be an HTTPS URL")
	}
	if !webhookSecretPattern.MatchString(secret) {
		return errors.New("the webhook secret is not set or invalid")
	}
	_, err = c.result(ctx, c.http, "setWebhook", map[string]any{"url": u.String(), "secret_token": secret,
		"allowed_updates": []string{"message", "callback_query"}, "max_connections": 10})
	return err
}

// DeleteWebhook removes a registered webhook; pending updates are kept.
func (c *Client) DeleteWebhook(ctx context.Context) error {
	_, err := c.result(ctx, c.http, "deleteWebhook", map[string]any{"drop_pending_updates": false})
	return err
}

// WebhookInfo is Telegram's view of the webhook.
type WebhookInfo struct {
	URL                  string `json:"url"`
	PendingUpdateCount   int    `json:"pending_update_count"`
	LastErrorDate        int64  `json:"last_error_date,omitempty"`
	LastErrorMessage     string `json:"last_error_message,omitempty"`
	MaxConnections       int    `json:"max_connections,omitempty"`
	HasCustomCertificate bool   `json:"has_custom_certificate"`
}

func (c *Client) WebhookInfo(ctx context.Context) (WebhookInfo, error) {
	data, err := c.result(ctx, c.http, "getWebhookInfo", map[string]any{})
	if err != nil {
		return WebhookInfo{}, err
	}
	var info WebhookInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return WebhookInfo{}, errors.New("invalid Telegram response")
	}
	info.LastErrorMessage = limitText(info.LastErrorMessage, 300)
	return info, nil
}

// BotName returns the bot's user name, which also checks the token.
func (c *Client) BotName(ctx context.Context) (string, error) {
	data, err := c.result(ctx, c.http, "getMe", map[string]any{})
	if err != nil {
		return "", err
	}
	var me struct {
		Username string `json:"username"`
	}
	if err := json.Unmarshal(data, &me); err != nil {
		return "", errors.New("invalid Telegram response")
	}
	return me.Username, nil
}

// Poller fetches updates with getUpdates and queues them in the inbox, so
// the bot works without any public address. The next offset is kept in the
// database; an update is confirmed to Telegram only after it was queued.
type Poller struct {
	Inbox   *Inbox
	Client  *Client
	Timeout time.Duration
}

func (p *Poller) offset(ctx context.Context) (int64, error) {
	if _, err := p.Inbox.DB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS go_telegram_poll (
		id INTEGER PRIMARY KEY CHECK(id=1), next_offset INTEGER NOT NULL)`); err != nil {
		return 0, err
	}
	var offset int64
	err := p.Inbox.DB.QueryRowContext(ctx, `SELECT next_offset FROM go_telegram_poll WHERE id=1`).Scan(&offset)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return offset, nil
}

func (p *Poller) saveOffset(ctx context.Context, offset int64) error {
	_, err := p.Inbox.DB.ExecContext(ctx, `INSERT INTO go_telegram_poll(id,next_offset) VALUES(1,?)
		ON CONFLICT(id) DO UPDATE SET next_offset=excluded.next_offset`, offset)
	return err
}

// Run polls until ctx ends. A registered webhook is removed first, because
// Telegram does not deliver updates by polling while one is set.
func (p *Poller) Run(ctx context.Context) error {
	if p.Inbox == nil || p.Client == nil {
		return errors.New("invalid Telegram poller configuration")
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 50 * time.Second
	}
	offset, err := p.offset(ctx)
	if err != nil {
		return err
	}
	backoff := time.Second
	webhookRemoved := false
	for ctx.Err() == nil {
		if !webhookRemoved {
			if err := p.Client.DeleteWebhook(ctx); err != nil {
				log.Printf("Telegram polling: removing the webhook: %v", err)
			} else {
				webhookRemoved = true
			}
		}
		updates, err := p.Client.GetUpdates(ctx, offset, timeout)
		if err == nil {
			backoff = time.Second
			next, processErr := p.process(ctx, offset, updates)
			if next != offset {
				if saveErr := p.saveOffset(ctx, next); saveErr != nil && ctx.Err() == nil {
					log.Printf("Telegram polling: saving the offset: %v", saveErr)
				} else {
					offset = next
				}
			}
			err = processErr
		}
		if err == nil || ctx.Err() != nil {
			continue
		}
		log.Printf("Telegram polling: %v", err)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
	return nil
}

// process queues updates in order and returns the offset after the last one
// handled. Invalid or unauthorized updates are skipped; when the inbox cannot
// take an update, processing stops there so it is fetched again.
func (p *Poller) process(ctx context.Context, offset int64, updates []json.RawMessage) (int64, error) {
	for _, raw := range updates {
		var head struct {
			ID int64 `json:"update_id"`
		}
		if json.Unmarshal(raw, &head) != nil || head.ID <= 0 {
			continue
		}
		status, _ := p.Inbox.Accept(ctx, raw)
		if status == http.StatusServiceUnavailable {
			return offset, errors.New("the inbox cannot take updates now")
		}
		// Telegram sends an ID below the requested offset only when it did not
		// know that offset: the token belongs to another bot now, or the IDs
		// were restarted. The offset must follow, also downwards; otherwise
		// nothing is confirmed and later commands never arrive.
		offset = head.ID + 1
	}
	return offset, nil
}
