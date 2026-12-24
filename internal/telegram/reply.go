package telegram

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"regexp"
	"time"
	"unicode"
	"unicode/utf8"
)

// MaxFileBytes is the largest file the bot sends as a document. Telegram's
// limit for bots is 50 MB; 50,000,000 bytes is the conservative reading.
const MaxFileBytes = 50_000_000

// MaxWaitingDocuments is how many documents may wait to be sent across all
// chats.
const MaxWaitingDocuments = 20

// Document is a local file sent after a reply's text.
type Document struct {
	// Path is the absolute path of the file.
	Path string
	// Name is the file name shown in Telegram.
	Name    string
	Caption string
	Size    int64
	// SHA256 is the lowercase hex digest of the content, or empty; it lets a
	// file sent before be re-sent by its Telegram file ID.
	SHA256 string
}

// Reply is a command's answer: a text with optional buttons, then up to 3
// documents.
type Reply struct {
	Text      string
	Buttons   [][]InlineButton
	Documents []Document
}

// ReplyHandler is an optional CommandHandler extension that can attach
// buttons and documents. Like Handle, it must limit its work to tx.
type ReplyHandler interface {
	HandleReply(context.Context, *sql.Tx, AcceptedUpdate) (Reply, error)
}

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// validFileName accepts a Telegram document name: at most 255 bytes of valid
// UTF-8, without path separators or control characters.
func validFileName(name string) bool {
	if name == "" || len(name) > 255 || !utf8.ValidString(name) || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func (d Document) validate(limit int64) error {
	if !filepath.IsAbs(d.Path) || !validFileName(d.Name) || Length(d.Caption) > maxCaptionLength || !utf8.ValidString(d.Caption) ||
		d.Size < 1 || d.Size > limit || d.SHA256 != "" && !sha256Pattern.MatchString(d.SHA256) {
		return errors.New("invalid Telegram document")
	}
	return nil
}

func (r Reply) validate(limit int64) error {
	if r.Text == "" || Length(r.Text) > maxTextLength || len(r.Documents) > 3 {
		return errors.New("invalid Telegram reply")
	}
	if len(r.Buttons) != 0 {
		if err := validateButtons(r.Buttons); err != nil {
			return err
		}
	}
	for _, d := range r.Documents {
		if err := d.validate(limit); err != nil {
			return err
		}
	}
	return nil
}

// validateButtons checks an inline keyboard: 1 to 10 rows of 1 to 4 buttons,
// labels of 1 to 128 characters, and callback data the inbox accepts.
func validateButtons(buttons [][]InlineButton) error {
	if len(buttons) == 0 || len(buttons) > 10 {
		return errors.New("invalid Telegram buttons")
	}
	for _, row := range buttons {
		if len(row) == 0 || len(row) > 4 {
			return errors.New("invalid Telegram buttons")
		}
		for _, button := range row {
			if button.Text == "" || Length(button.Text) > 128 {
				return errors.New("invalid Telegram button label")
			}
			if _, _, ok := parseCallback(button.Data); !ok {
				return errors.New("invalid Telegram callback data")
			}
		}
	}
	return nil
}

// UploadedBytesSince sums the documents queued or uploaded since the given
// time. Failed sends and sends by a cached file ID do not count.
func UploadedBytesSince(ctx context.Context, tx *sql.Tx, since time.Time) (int64, error) {
	var total int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(sum(size_bytes),0) FROM go_telegram_documents
		WHERE created_at>=? AND status!='failed' AND NOT (status='sent' AND uploaded=0)`,
		since.UTC().Format(time.RFC3339Nano)).Scan(&total)
	return total, err
}

// KnownFile reports whether Telegram already has this file from an earlier
// upload (by any bot), so re-sending it needs no upload.
func KnownFile(ctx context.Context, tx *sql.Tx, sha256 string, size int64) (bool, error) {
	if !sha256Pattern.MatchString(sha256) {
		return false, nil
	}
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM go_telegram_files WHERE sha256=? AND size_bytes=? LIMIT 1`, sha256, size).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// WaitingDocuments counts the documents not yet sent across all chats.
func WaitingDocuments(ctx context.Context, tx *sql.Tx) (int, error) {
	var count int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM go_telegram_documents WHERE status IN ('ready','sending')`).Scan(&count)
	return count, err
}
