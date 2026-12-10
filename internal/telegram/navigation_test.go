package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPaginationCallbacksAreBoundedAndSentAsButtons(t *testing.T) {
	command, argument, ok := parseCommand("/history 42 2", "")
	if !ok || command != "history" || argument != "42:2" {
		t.Fatalf("command=%q argument=%q ok=%v", command, argument, ok)
	}
	for _, invalid := range []string{"history:42:0", "history:42:1001", "history:42:01", "history:42:2:3", "history:-1:2"} {
		if _, _, ok := parseCallback(invalid); ok {
			t.Fatalf("accepted invalid callback %q", invalid)
		}
	}
	buttons := navigationButtons("en", AcceptedUpdate{Command: command, Argument: argument})
	if len(buttons) != 2 || len(buttons[1]) != 2 || buttons[1][0].Data != "history:42:1" || buttons[1][1].Data != "history:42:3" {
		t.Fatalf("bad navigation: %+v", buttons)
	}
	received := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Markup struct {
				Buttons [][]InlineButton `json:"inline_keyboard"`
			} `json:"reply_markup"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Markup.Buttons) != 2 {
			t.Errorf("buttons missing: %+v %v", payload, err)
		}
		received = true
		_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
	}))
	defer server.Close()
	client, err := NewClient("12345:abcdefghijklmnopqrstuvwxyz")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	if err := client.SendMessageWithButtons(context.Background(), 20, "test", buttons); err != nil || !received {
		t.Fatalf("send buttons: %v", err)
	}
	buttons[0][0].Data = strings.Repeat("x", 65)
	if err := client.SendMessageWithButtons(context.Background(), 20, "test", buttons); err == nil {
		t.Fatal("invalid callback accepted")
	}
}
