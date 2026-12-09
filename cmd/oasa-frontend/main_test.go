package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerConfiguration(t *testing.T) {
	secret := strings.Repeat("a", 32)
	if _, err := handler("http://worker.example", secret, "", ""); err == nil {
		t.Fatal("insecure backend accepted")
	}
	if _, err := handler("https://worker.example", secret, "webhook-secret-123", ""); err == nil {
		t.Fatal("partial Telegram forwarding configuration accepted")
	}
	h, err := handler("https://worker.example", secret, "webhook-secret-123", strings.Repeat("b", 32))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/telegram/webhook", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing webhook secret: %d", rec.Code)
	}
}
