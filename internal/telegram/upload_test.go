package telegram

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const uploadToken = "12345:abcdefghijklmnopqrstuvwxyz"

func uploadClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := NewClient(uploadToken)
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	return client, server
}

func contentUpload(content []byte, opens *atomic.Int32) Upload {
	return Upload{Name: "test-20260101T000001Z-20260101T000003Z.mp3", Caption: "Test, 00:00:01–00:00:03 UTC", Size: int64(len(content)),
		Open: func() (io.ReadCloser, error) {
			opens.Add(1)
			return io.NopCloser(bytes.NewReader(content)), nil
		}}
}

func TestSendDocumentStreamsMultipart(t *testing.T) {
	ctx := context.Background()
	content := bytes.Repeat([]byte("audio-bytes "), 5000)
	want := sha256.Sum256(content)
	if client, _ := NewClient(uploadToken); client.BotID() != 12345 {
		t.Fatalf("bot ID %d", client.BotID())
	}

	t.Run("multipart", func(t *testing.T) {
		var opens atomic.Int32
		client, _ := uploadClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/bot"+uploadToken+"/sendDocument" {
				t.Errorf("path %s", r.URL.Path)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil || int64(len(body)) != r.ContentLength || len(r.TransferEncoding) != 0 {
				t.Errorf("length %d of %d, encoding %v, %v", len(body), r.ContentLength, r.TransferEncoding, err)
			}
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil {
				t.Fatal(err)
			}
			reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
			fields := map[string]string{}
			for {
				part, err := reader.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				data, _ := io.ReadAll(part)
				if part.FormName() == "document" {
					if sum := sha256.Sum256(data); sum != want || part.FileName() != "test-20260101T000001Z-20260101T000003Z.mp3" {
						t.Errorf("document %q mismatched", part.FileName())
					}
					fields["document"] = "ok"
					continue
				}
				fields[part.FormName()] = string(data)
			}
			if fields["chat_id"] != "20" || fields["caption"] != "Test, 00:00:01–00:00:03 UTC" ||
				fields["disable_content_type_detection"] != "true" || fields["document"] != "ok" {
				t.Errorf("fields %v", fields)
			}
			fmt.Fprint(w, `{"ok":true,"result":{"document":{"file_id":"F1","file_unique_id":"U1"}}}`)
		})
		sent, err := client.SendDocument(ctx, 20, contentUpload(content, &opens))
		if err != nil || sent != (SentFile{FileID: "F1", FileUniqueID: "U1"}) || opens.Load() != 1 {
			t.Fatalf("sent %+v opens=%d err=%v", sent, opens.Load(), err)
		}
	})

	t.Run("rate limit reopens the file", func(t *testing.T) {
		var opens, calls atomic.Int32
		client, _ := uploadClient(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":1}}`)
				return
			}
			fmt.Fprint(w, `{"ok":true,"result":{"audio":{"file_id":"A1","file_unique_id":"U2"}}}`)
		})
		sent, err := client.SendDocument(ctx, 20, contentUpload(content, &opens))
		if err != nil || sent.FileID != "A1" || opens.Load() != 2 {
			t.Fatalf("sent %+v opens=%d err=%v", sent, opens.Load(), err)
		}
	})

	t.Run("rejection", func(t *testing.T) {
		var opens atomic.Int32
		client, _ := uploadClient(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`)
		})
		_, err := client.SendDocument(ctx, 20, contentUpload(content, &opens))
		var rejected *RejectedError
		if !errors.As(err, &rejected) || rejected.Status != 400 || strings.Contains(err.Error(), uploadToken) {
			t.Fatalf("rejection: %v", err)
		}
	})

	t.Run("connection closed mid-body", func(t *testing.T) {
		var opens atomic.Int32
		client, server := uploadClient(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.CopyN(io.Discard, r.Body, r.ContentLength/2)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
		})
		_, err := client.SendDocument(ctx, 20, contentUpload(content, &opens))
		var rejected *RejectedError
		if err == nil || errors.As(err, &rejected) || strings.Contains(err.Error(), uploadToken) || strings.Contains(err.Error(), server.URL) {
			t.Fatalf("closed connection: %v", err)
		}
	})

	t.Run("redirect is not followed", func(t *testing.T) {
		var opens, calls atomic.Int32
		client, _ := uploadClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			http.Redirect(w, r, "http://example.invalid/", http.StatusTemporaryRedirect)
		})
		if _, err := client.SendDocument(ctx, 20, contentUpload(content, &opens)); err == nil || calls.Load() != 1 {
			t.Fatalf("redirect: calls=%d err=%v", calls.Load(), err)
		}
	})

	t.Run("cached file ID", func(t *testing.T) {
		client, _ := uploadClient(t, func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]any
			if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&payload) != nil ||
				payload["document"] != "F1" || payload["chat_id"] != float64(20) {
				t.Errorf("payload %v", payload)
			}
			fmt.Fprint(w, `{"ok":true,"result":{"document":{"file_id":"F1","file_unique_id":"U1"}}}`)
		})
		upload := Upload{Name: "a.mp3", Caption: "c", FileID: "F1"}
		if sent, err := client.SendDocument(ctx, 20, upload); err != nil || sent.FileID != "F1" {
			t.Fatalf("cached: %+v %v", sent, err)
		}
	})

	t.Run("short file", func(t *testing.T) {
		var calls atomic.Int32
		client, _ := uploadClient(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, `{"ok":true,"result":{"document":{"file_id":"F1"}}}`)
		})
		upload := Upload{Name: "a.mp3", Size: int64(len(content)) + 10, Open: func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(content)), nil
		}}
		if _, err := client.SendDocument(ctx, 20, upload); !errors.Is(err, ErrFileChanged) {
			t.Fatalf("short file: %v (calls %d)", err, calls.Load())
		}
		long := Upload{Name: "a.mp3", Size: int64(len(content)) - 10, Open: upload.Open}
		if _, err := client.SendDocument(ctx, 20, long); !errors.Is(err, ErrFileChanged) {
			t.Fatalf("long file: %v", err)
		}
	})

	for name, upload := range map[string]Upload{
		"no chat":      {Name: "a.mp3", Size: 1, Open: func() (io.ReadCloser, error) { return nil, nil }},
		"bad name":     {Name: "../a.mp3", Size: 1, Open: func() (io.ReadCloser, error) { return nil, nil }},
		"too large":    {Name: "a.mp3", Size: MaxFileBytes + 1, Open: func() (io.ReadCloser, error) { return nil, nil }},
		"long caption": {Name: "a.mp3", Size: 1, Caption: strings.Repeat("x", 1025), Open: func() (io.ReadCloser, error) { return nil, nil }},
	} {
		chat := int64(20)
		if name == "no chat" {
			chat = 0
		}
		client, _ := NewClient(uploadToken)
		client.baseURL = "http://127.0.0.1:1"
		if _, err := client.SendDocument(ctx, chat, upload); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
