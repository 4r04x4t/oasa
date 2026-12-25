package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var tokenPattern = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]{20,}$`)

// Client sends requests to Telegram. Never log the token or request URL.
type Client struct {
	token   string
	baseURL string
	http    *http.Client
	// upload sends documents; it allows slow uplinks more time.
	upload *http.Client
	botID  int64
	// pacer spaces sends (OASA_TELEGRAM_SEND_RATE, OASA_TELEGRAM_CHAT_RATE).
	pacer Pacer
	// OnUpload, when set, counts the bytes of every document uploaded
	// (usage-caps); re-sent files (by file ID) do not count.
	OnUpload func(bytes int64)
}

type InlineButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

func NewClient(token string) (*Client, error) {
	if !tokenPattern.MatchString(token) || len(token) > 256 {
		return nil, errors.New("invalid Telegram bot token")
	}
	noRedirect := func(*http.Request, []*http.Request) error {
		return errors.New("Telegram redirects are not accepted")
	}
	botID, _ := strconv.ParseInt(token[:strings.IndexByte(token, ':')], 10, 64)
	return &Client{
		token:   token,
		baseURL: "https://api.telegram.org",
		http:    &http.Client{Timeout: 15 * time.Second, CheckRedirect: noRedirect},
		upload:  &http.Client{Timeout: 10 * time.Minute, CheckRedirect: noRedirect},
		botID:   botID,
	}, nil
}

// BotID is the bot's numeric ID, the part of the token before the colon.
func (c *Client) BotID() int64 { return c.botID }

// SetLoopbackBaseURL overrides the Telegram API endpoint for loopback test
// servers only.
func (c *Client) SetLoopbackBaseURL(baseURL string) error {
	if !strings.HasPrefix(baseURL, "http://127.0.0.1:") && !strings.HasPrefix(baseURL, "http://[::1]:") {
		return errors.New("test base URL must be loopback HTTP")
	}
	c.baseURL = baseURL
	return nil
}

func (c *Client) SendMessage(ctx context.Context, chatID int64, text string) error {
	if chatID == 0 || text == "" || Length(text) > maxTextLength {
		return errors.New("invalid Telegram message")
	}
	if err := c.pace(ctx, chatID); err != nil {
		return err
	}
	return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text})
}

func (c *Client) SendMessageWithButtons(ctx context.Context, chatID int64, text string, buttons [][]InlineButton) error {
	if chatID == 0 || text == "" || Length(text) > maxTextLength {
		return errors.New("invalid Telegram message")
	}
	if err := validateButtons(buttons); err != nil {
		return err
	}
	if err := c.pace(ctx, chatID); err != nil {
		return err
	}
	return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text,
		"reply_markup": map[string]any{"inline_keyboard": buttons}})
}

// SendMessageWithEntities sends a message with formatted parts (no parse
// mode, so the text is never interpreted as markup).
func (c *Client) SendMessageWithEntities(ctx context.Context, chatID int64, text string, entities []MessageEntity) error {
	if chatID == 0 || text == "" || Length(text) > maxTextLength || len(entities) > 10 {
		return errors.New("invalid Telegram message")
	}
	if err := c.pace(ctx, chatID); err != nil {
		return err
	}
	return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text, "entities": entities})
}

// DeleteMessage deletes a message in a chat.
func (c *Client) DeleteMessage(ctx context.Context, chatID, messageID int64) error {
	if chatID == 0 || messageID <= 0 {
		return errors.New("invalid Telegram message")
	}
	return c.call(ctx, "deleteMessage", map[string]any{"chat_id": chatID, "message_id": messageID})
}

func (c *Client) AnswerCallback(ctx context.Context, callbackID string) error {
	if callbackID == "" || len(callbackID) > 256 {
		return errors.New("invalid Telegram callback ID")
	}
	if err := c.pace(ctx, 0); err != nil {
		return err
	}
	return c.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": callbackID})
}

func (c *Client) call(ctx context.Context, method string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return errors.New("invalid Telegram request")
	}
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/bot"+c.token+"/"+method, bytes.NewReader(body))
		if err != nil {
			return errors.New("invalid Telegram endpoint")
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.http.Do(req)
		if err != nil {
			return errors.New("Telegram request failed; delivery may be unknown")
		}
		var result struct {
			OK          bool   `json:"ok"`
			ErrorCode   int    `json:"error_code"`
			Description string `json:"description"`
			Parameters  struct {
				RetryAfter int `json:"retry_after"`
			} `json:"parameters"`
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024+1))
		closeErr := resp.Body.Close()
		if readErr != nil || closeErr != nil || len(data) > 64*1024 || json.Unmarshal(data, &result) != nil {
			return errors.New("invalid Telegram response; delivery may be unknown")
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 && result.OK {
			return nil
		}
		if resp.StatusCode != http.StatusTooManyRequests || result.ErrorCode != http.StatusTooManyRequests ||
			!validRetryAfter(result.Parameters.RetryAfter) {
			if result.Description != "" {
				return fmt.Errorf("Telegram request rejected (HTTP %d): %s", resp.StatusCode, limitText(result.Description, 200))
			}
			return fmt.Errorf("Telegram request rejected (HTTP %d)", resp.StatusCode)
		}
		c.holdSends(result.Parameters.RetryAfter)
		if attempt == 2 || !waitRetryAfter(ctx, result.Parameters.RetryAfter) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("Telegram request rejected (HTTP %d)", resp.StatusCode)
		}
	}
	return errors.New("Telegram retry limit reached")
}
