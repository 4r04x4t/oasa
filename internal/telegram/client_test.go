package telegram

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestClientRespectsRateLimitAndRedactsToken(t *testing.T) {
	const token = "12345:abcdefghijklmnopqrstuvwxyz"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+token+"/sendMessage" {
			t.Errorf("unexpected method")
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"ok":true,"result":{}}`)
	}))
	client, err := NewClient(token)
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	if err := client.SendMessage(context.Background(), 20, "hello"); err != nil || calls.Load() != 2 {
		t.Fatalf("send: calls=%d err=%v", calls.Load(), err)
	}
	server.Close()
	err = client.SendMessage(context.Background(), 20, "hello")
	if err == nil || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), server.URL) {
		t.Fatalf("network error leaked request details: %v", err)
	}
}

func TestClientDoesNotFollowRedirectOrRetryAmbiguousFailure(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "http://example.invalid/", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	client, err := NewClient("12345:abcdefghijklmnopqrstuvwxyz")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	if err := client.SendMessage(context.Background(), 20, "hello"); err == nil || calls.Load() != 1 {
		t.Fatalf("redirect followed or retried: calls=%d err=%v", calls.Load(), err)
	}
}
