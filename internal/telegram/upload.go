package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync/atomic"
)

// Upload is a document to send. When FileID is set, Telegram re-sends a file
// it already has and Open is not used.
type Upload struct {
	Name, Caption string
	Size          int64
	// Open returns the file's content; it is called again for a retry.
	Open   func() (io.ReadCloser, error)
	FileID string
}

// SentFile identifies a file stored by Telegram.
type SentFile struct {
	FileID, FileUniqueID string
}

// RejectedError means Telegram answered and refused the request, so the
// document was definitely not delivered. It never holds the token or URL.
type RejectedError struct {
	Method      string
	Status      int
	Description string
}

func (e *RejectedError) Error() string {
	return fmt.Sprintf("Telegram rejected %s (HTTP %d): %s", e.Method, e.Status, limitText(e.Description, 200))
}

// ErrFileChanged means the file did not have the expected size while it
// was read for sending; Telegram cannot have accepted it.
var ErrFileChanged = errors.New("the file changed while it was sent")

var errUploadUnknown = errors.New("Telegram upload failed; delivery may be unknown")

var quoteEscaper = strings.NewReplacer("\\", "\\\\", `"`, "\\\"")

// SendDocument sends a file as a document. The file is streamed with an
// exact Content-Length, never buffered whole. A *RejectedError means it was
// not delivered; ErrFileChanged means the file changed while it was read;
// any other error means delivery is unknown.
func (c *Client) SendDocument(ctx context.Context, chatID int64, u Upload) (SentFile, error) {
	if chatID == 0 || !validFileName(u.Name) || Length(u.Caption) > maxCaptionLength {
		return SentFile{}, errors.New("invalid Telegram document")
	}
	if err := c.pace(ctx, chatID); err != nil {
		return SentFile{}, err
	}
	if u.FileID != "" {
		payload := map[string]any{"chat_id": chatID, "document": u.FileID}
		if u.Caption != "" {
			payload["caption"] = u.Caption
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return SentFile{}, errors.New("invalid Telegram request")
		}
		return c.sendFile(ctx, c.http, func() (io.ReadCloser, int64, string, *exactReader, error) {
			return io.NopCloser(bytes.NewReader(body)), int64(len(body)), "application/json", nil, nil
		})
	}
	if u.Size < 1 || u.Size > MaxFileBytes || u.Open == nil {
		return SentFile{}, errors.New("invalid Telegram document")
	}
	var head bytes.Buffer
	form := multipart.NewWriter(&head)
	_ = form.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if u.Caption != "" {
		_ = form.WriteField("caption", u.Caption)
	}
	_ = form.WriteField("disable_content_type_detection", "true")
	part := textproto.MIMEHeader{}
	part.Set("Content-Disposition", `form-data; name="document"; filename="`+quoteEscaper.Replace(u.Name)+`"`)
	part.Set("Content-Type", "application/octet-stream")
	if _, err := form.CreatePart(part); err != nil {
		return SentFile{}, errors.New("invalid Telegram request")
	}
	headLength := head.Len()
	if err := form.Close(); err != nil {
		return SentFile{}, errors.New("invalid Telegram request")
	}
	all := head.Bytes()
	prefix, tail := append([]byte(nil), all[:headLength]...), append([]byte(nil), all[headLength:]...)
	// The part header is followed directly by the content; the closing
	// boundary starts with CRLF.
	contentType := form.FormDataContentType()
	sent, err := c.sendFile(ctx, c.upload, func() (io.ReadCloser, int64, string, *exactReader, error) {
		file, err := u.Open()
		if err != nil {
			return nil, 0, "", nil, ErrFileChanged
		}
		exact := &exactReader{r: file, remaining: u.Size}
		body := io.MultiReader(bytes.NewReader(prefix), exact, bytes.NewReader(tail))
		return readCloser{Reader: body, Closer: file}, int64(len(prefix)) + u.Size + int64(len(tail)), contentType, exact, nil
	})
	if c.OnUpload != nil && !errors.Is(err, ErrFileChanged) {
		// The bytes were sent, even when Telegram then refused them.
		c.OnUpload(u.Size)
	}
	return sent, err
}

type readCloser struct {
	io.Reader
	io.Closer
}

// exactReader yields exactly remaining bytes of r and fails when r has
// fewer or more.
type exactReader struct {
	r         io.Reader
	remaining int64
	// failed is read by the caller while the transport may still read.
	failed atomic.Bool
}

func (e *exactReader) Read(p []byte) (int, error) {
	if e.failed.Load() {
		return 0, ErrFileChanged
	}
	if e.remaining == 0 {
		var probe [1]byte
		if n, _ := io.ReadFull(e.r, probe[:]); n != 0 {
			e.failed.Store(true)
			return 0, ErrFileChanged
		}
		return 0, io.EOF
	}
	if int64(len(p)) > e.remaining {
		p = p[:e.remaining]
	}
	n, err := e.r.Read(p)
	e.remaining -= int64(n)
	if err == io.EOF && e.remaining > 0 || err != nil && err != io.EOF {
		e.failed.Store(true)
		return n, ErrFileChanged
	}
	if err == io.EOF {
		err = nil
	}
	return n, err
}

// sendFile posts a sendDocument request built by open, retrying after
// Telegram's rate limit at most 3 times in total.
func (c *Client) sendFile(ctx context.Context, client *http.Client,
	open func() (io.ReadCloser, int64, string, *exactReader, error)) (SentFile, error) {
	for attempt := 0; attempt < 3; attempt++ {
		body, length, contentType, exact, err := open()
		if err != nil {
			return SentFile{}, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/bot"+c.token+"/sendDocument", body)
		if err != nil {
			body.Close()
			return SentFile{}, errors.New("invalid Telegram endpoint")
		}
		req.ContentLength = length
		req.Header.Set("Content-Type", contentType)
		resp, err := client.Do(req)
		body.Close()
		if exact != nil && exact.failed.Load() {
			if resp != nil {
				resp.Body.Close()
			}
			return SentFile{}, ErrFileChanged
		}
		if err != nil {
			return SentFile{}, errUploadUnknown
		}
		var answer struct {
			OK          bool   `json:"ok"`
			ErrorCode   int    `json:"error_code"`
			Description string `json:"description"`
			Parameters  struct {
				RetryAfter int `json:"retry_after"`
			} `json:"parameters"`
			Result map[string]json.RawMessage `json:"result"`
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024+1))
		closeErr := resp.Body.Close()
		if readErr != nil || closeErr != nil || len(data) > 64*1024 || json.Unmarshal(data, &answer) != nil {
			return SentFile{}, errUploadUnknown
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 && answer.OK {
			return sentFile(answer.Result), nil
		}
		if answer.OK {
			return SentFile{}, errUploadUnknown
		}
		if resp.StatusCode != http.StatusTooManyRequests || answer.ErrorCode != http.StatusTooManyRequests ||
			!validRetryAfter(answer.Parameters.RetryAfter) {
			return SentFile{}, &RejectedError{Method: "sendDocument", Status: resp.StatusCode, Description: answer.Description}
		}
		c.holdSends(answer.Parameters.RetryAfter)
		if attempt == 2 {
			return SentFile{}, &RejectedError{Method: "sendDocument", Status: resp.StatusCode, Description: answer.Description}
		}
		if !waitRetryAfter(ctx, answer.Parameters.RetryAfter) {
			// Telegram refused the earlier attempts, so nothing was sent.
			return SentFile{}, &RejectedError{Method: "sendDocument", Status: http.StatusTooManyRequests, Description: "rate limited"}
		}
	}
	return SentFile{}, &RejectedError{Method: "sendDocument", Status: http.StatusTooManyRequests, Description: "retry limit reached"}
}

// sentFile reads the stored file's IDs from a sent message.
func sentFile(message map[string]json.RawMessage) SentFile {
	for _, kind := range []string{"document", "audio", "video", "voice"} {
		var file struct {
			FileID       string `json:"file_id"`
			FileUniqueID string `json:"file_unique_id"`
		}
		if raw, ok := message[kind]; ok && json.Unmarshal(raw, &file) == nil && file.FileID != "" &&
			len(file.FileID) <= 512 && len(file.FileUniqueID) <= 512 {
			return SentFile{FileID: file.FileID, FileUniqueID: file.FileUniqueID}
		}
	}
	return SentFile{}
}
