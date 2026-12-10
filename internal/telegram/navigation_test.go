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
	// Row 1: now, history, archives; row 2: daily archive and programmes;
	// row 3: pages.
	if len(buttons) != 3 || len(buttons[0]) != 3 || len(buttons[1]) != 2 || buttons[1][0].Data != "days:42" ||
		buttons[1][1].Data != "programmes:42" ||
		len(buttons[2]) != 2 || buttons[2][0].Data != "history:42:1" || buttons[2][1].Data != "history:42:3" {
		t.Fatalf("bad navigation: %+v", buttons)
	}
	received := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Markup struct {
				Buttons [][]InlineButton `json:"inline_keyboard"`
			} `json:"reply_markup"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Markup.Buttons) != 3 {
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

func TestButtonAndReplyLimits(t *testing.T) {
	row := []InlineButton{{Text: "1", Data: "clips:1"}, {Text: "2", Data: "clips:2"}, {Text: "3", Data: "clips:3"}, {Text: "4", Data: "clips:4"}}
	var ten [][]InlineButton
	for i := 0; i < 10; i++ {
		ten = append(ten, row)
	}
	if err := validateButtons(ten); err != nil {
		t.Fatalf("10 rows rejected: %v", err)
	}
	if err := validateButtons(append(ten, row)); err == nil {
		t.Fatal("11 rows accepted")
	}
	if err := validateButtons([][]InlineButton{append(row, InlineButton{Text: "5", Data: "clips:5"})}); err == nil {
		t.Fatal("5 buttons in a row accepted")
	}
	doc := Document{Path: "/tmp/a.mp3", Name: "a.mp3", Size: 10}
	if err := (Reply{Text: "x", Documents: []Document{doc, doc, doc}}).validate(MaxFileBytes); err != nil {
		t.Fatalf("3 documents rejected: %v", err)
	}
	for name, reply := range map[string]Reply{
		"4 documents":    {Text: "x", Documents: []Document{doc, doc, doc, doc}},
		"long caption":   {Text: "x", Documents: []Document{{Path: doc.Path, Name: doc.Name, Size: 10, Caption: strings.Repeat("c", 1025)}}},
		"slash in name":  {Text: "x", Documents: []Document{{Path: doc.Path, Name: "a/b.mp3", Size: 10}}},
		"relative path":  {Text: "x", Documents: []Document{{Path: "a.mp3", Name: doc.Name, Size: 10}}},
		"over the limit": {Text: "x", Documents: []Document{{Path: doc.Path, Name: doc.Name, Size: 11}}},
		"bad digest":     {Text: "x", Documents: []Document{{Path: doc.Path, Name: doc.Name, Size: 10, SHA256: "ABC"}}},
		"empty text":     {Documents: []Document{doc}},
	} {
		if err := reply.validate(10); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	days := navigationButtons("en", AcceptedUpdate{Command: "days", Argument: "3:2"})
	if len(days) != 1 || days[0][0].Data != "days:3:1" || days[0][1].Data != "days:3:3" {
		t.Fatalf("days navigation: %+v", days)
	}
}
