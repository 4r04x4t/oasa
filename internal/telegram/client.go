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
	"time"
)

var tokenPattern = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]{20,}$`)

// Client sends requests to Telegram. Never log the token or request URL.
type Client struct {
	token   string
	baseURL string
	http    *http.Client
}

type InlineButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

func NewClient(token string) (*Client, error) {
	if !tokenPattern.MatchString(token) || len(token) > 256 {
		return nil, errors.New("invalid Telegram bot token")
	}
	return &Client{
		token:   token,
		baseURL: "https://api.telegram.org",
		http: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("Telegram redirects are not accepted")
		}},
	}, nil
}

func (c *Client) SendMessage(ctx context.Context, chatID int64, text string) error {
	if chatID == 0 || text == "" || len(text) > 4096 {
		return errors.New("invalid Telegram message")
	}
	return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text})
}

func (c *Client) SendMessageWithButtons(ctx context.Context, chatID int64, text string, buttons [][]InlineButton) error {
	if chatID == 0 || text == "" || len(text) > 4096 || len(buttons) == 0 || len(buttons) > 4 {
		return errors.New("invalid Telegram message")
	}
	for _, row := range buttons {
		if len(row) == 0 || len(row) > 4 {
			return errors.New("invalid Telegram buttons")
		}
		for _, button := range row {
			if button.Text == "" || len(button.Text) > 128 {
				return errors.New("invalid Telegram button label")
			}
			if _, _, ok := parseCallback(button.Data); !ok {
				return errors.New("invalid Telegram callback data")
			}
		}
	}
	return c.call(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text,
		"reply_markup": map[string]any{"inline_keyboard": buttons}})
}

func (c *Client) AnswerCallback(ctx context.Context, callbackID string) error {
	if callbackID == "" || len(callbackID) > 256 {
		return errors.New("invalid Telegram callback ID")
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
			OK         bool `json:"ok"`
			ErrorCode  int  `json:"error_code"`
			Parameters struct {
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
			result.Parameters.RetryAfter < 1 || result.Parameters.RetryAfter > 60 || attempt == 2 {
			return fmt.Errorf("Telegram request rejected (HTTP %d)", resp.StatusCode)
		}
		timer := time.NewTimer(time.Duration(result.Parameters.RetryAfter) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return errors.New("Telegram retry limit reached")
}
