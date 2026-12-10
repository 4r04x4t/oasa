// Package destination copies archive files to private storage: an
// S3-compatible bucket or an FTP/FTPS server. Nothing is ever made public:
// no ACL is sent, and object names are built by OASA, never typed by users.
// It uses the standard library only.
package destination

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Names of the two fixed destinations.
const (
	NameS3  = "s3"
	NameFTP = "ftp"
)

// Verification grades, from weakest to strongest.
const (
	GradeSize     = "size"
	GradeChecksum = "checksum"
	GradeDownload = "download"
)

// Object is a stored copy.
type Object struct {
	Key  string
	Size int64
	ETag string
	// SHA256 is the x-amz-meta-oasa-sha256 metadata (S3 only).
	SHA256   string
	Modified time.Time
}

// Fingerprint is what a local file must look like at the destination.
type Fingerprint struct {
	Size        int64
	MD5, SHA256 string
}

// Receipt is what Put learned about the stored copy.
type Receipt struct {
	ExpectedETag string
	MultipartID  string
}

// MultipartState is reported before any part is sent, so the caller can
// save the upload ID (or the FTP temporary name) and abort it after a crash.
type MultipartState struct {
	UploadID string
}

// Info describes a destination without secrets.
type Info struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Label string `json:"label"`
	// Encrypted is false for plain FTP and for http S3 endpoints.
	Encrypted bool `json:"encrypted"`
	// VerifyMode is head, download or size.
	VerifyMode string `json:"verify"`
	// Grade is the verification grade a successful check gives.
	Grade   string `json:"grade"`
	Warning string `json:"warning"`
}

// Store is a private destination.
type Store interface {
	Info() Info
	// Put stores the file at path under key; the file must match want.
	Put(ctx context.Context, key, path string, want Fingerprint, onPart func(MultipartState) error) (Receipt, error)
	// Stat returns ErrNotFound when the object is missing.
	Stat(ctx context.Context, key string) (Object, error)
	Get(ctx context.Context, key string, w io.Writer) (int64, error)
	// Delete treats a missing object as deleted.
	Delete(ctx context.Context, key string) error
	List(ctx context.Context, prefix, after string, limit int) ([]Object, string, error)
	// Abort removes an unfinished upload reported through MultipartState.
	Abort(ctx context.Context, key, multipartID string) error
}

// ErrNotFound is returned when an object does not exist.
var ErrNotFound = errors.New("not found")

// Error is an operator-safe destination error. Message is English text
// without secrets, translated in the interface.
type Error struct {
	Permanent bool
	Message   string
	Err       error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return e.Message + ": " + e.Err.Error()
	}
	return e.Message
}

func (e *Error) Unwrap() error { return e.Err }

// Message returns the operator-safe text of err.
func Message(err error) string {
	var de *Error
	if errors.As(err, &de) {
		return de.Message
	}
	if errors.Is(err, ErrNotFound) {
		return "The copy was not found"
	}
	return "The copy failed; details are in the server log"
}

// Permanent reports whether retrying err cannot help.
func Permanent(err error) bool {
	var de *Error
	return errors.As(err, &de) && de.Permanent
}

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9.][A-Za-z0-9._/-]{0,899}$`)

// ValidKey reports whether key is a safe object name: letters, digits,
// '.', '_', '-' and '/', without empty, "." or ".." components.
func ValidKey(key string) bool {
	if !keyPattern.MatchString(key) || strings.Contains(key, "..") || strings.Contains(key, "//") || strings.HasSuffix(key, "/") {
		return false
	}
	for _, part := range strings.Split(key, "/") {
		if part == "." {
			return false
		}
	}
	return true
}

// JoinKey joins non-empty parts with '/' and validates the result.
func JoinKey(prefix string, parts ...string) (string, error) {
	all := make([]string, 0, len(parts)+1)
	for _, p := range append([]string{prefix}, parts...) {
		p = strings.Trim(p, "/")
		if p != "" {
			all = append(all, p)
		}
	}
	key := strings.Join(all, "/")
	if !ValidKey(key) {
		return "", fmt.Errorf("invalid object name %q", key)
	}
	return key, nil
}

// Verify checks the stored copy of key against want. It returns ok=false
// and a nil error when the object is missing or differs.
func Verify(ctx context.Context, d Store, key string, want Fingerprint, expectedETag string) (string, bool, error) {
	info := d.Info()
	if info.VerifyMode == "download" {
		digest := sha256.New()
		n, err := d.Get(ctx, key, digest)
		if errors.Is(err, ErrNotFound) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		if n != want.Size || hex.EncodeToString(digest.Sum(nil)) != want.SHA256 {
			return "", false, nil
		}
		return GradeDownload, true, nil
	}
	object, err := d.Stat(ctx, key)
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if object.Size != want.Size {
		return "", false, nil
	}
	if info.Kind == NameFTP {
		return GradeSize, true, nil
	}
	etag := strings.ToLower(object.ETag)
	if etag != "" && (etag == strings.ToLower(want.MD5) || expectedETag != "" && etag == strings.ToLower(expectedETag)) ||
		object.SHA256 != "" && strings.EqualFold(object.SHA256, want.SHA256) {
		return GradeChecksum, true, nil
	}
	return "", false, nil
}

// openChecked opens a regular, non-empty file whose size matches want.
func openChecked(path string, want Fingerprint) (*os.File, os.FileInfo, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, &Error{Permanent: true, Message: "The local file cannot be read", Err: err}
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() != want.Size {
		file.Close()
		return nil, nil, &Error{Permanent: true, Message: "The local file has changed"}
	}
	return file, info, nil
}

// unchanged checks that path is still the file described by before.
func unchanged(path string, before os.FileInfo) error {
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return &Error{Permanent: true, Message: "The local file changed during the upload"}
	}
	return nil
}

// FromLookup builds the configured destinations from settings or the
// environment. A destination is configured when its address is set.
func FromLookup(get func(string) string) (map[string]Store, error) {
	stores := map[string]Store{}
	s3, ftp, rate, err := ConfigsFromLookup(get)
	if err != nil {
		return nil, err
	}
	if s3 != nil {
		s3.RateBytesPerSecond = rate
		store, err := NewS3(*s3)
		if err != nil {
			return nil, err
		}
		stores[NameS3] = store
	}
	if ftp != nil {
		ftp.RateBytesPerSecond = rate
		store, err := NewFTP(*ftp)
		if err != nil {
			return nil, err
		}
		stores[NameFTP] = store
	}
	return stores, nil
}

// ConfigsFromLookup reads and validates the destination settings; nil
// means not configured. rate is OASA_DESTINATION_KBPS in bytes per second.
func ConfigsFromLookup(get func(string) string) (*S3Config, *FTPConfig, int64, error) {
	var rate int64
	if value := strings.TrimSpace(get("OASA_DESTINATION_KBPS")); value != "" {
		kbps, err := strconv.ParseInt(value, 10, 64)
		if err != nil || kbps < 0 || kbps > 10_000_000 {
			return nil, nil, 0, errors.New("OASA_DESTINATION_KBPS must be a whole number from 0 (no limit) to 10000000")
		}
		rate = kbps * 1000 / 8
	}
	var s3 *S3Config
	parts := []string{get("OASA_S3_ENDPOINT"), get("OASA_S3_BUCKET"), get("OASA_S3_ACCESS_KEY"), get("OASA_S3_SECRET_KEY")}
	set := 0
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			set++
		}
	}
	switch set {
	case 0:
	case len(parts):
		c, err := ParseS3Config(S3Config{Endpoint: parts[0], Bucket: parts[1], AccessKey: parts[2], SecretKey: parts[3],
			Region: get("OASA_S3_REGION"), Prefix: get("OASA_S3_PREFIX"), Addressing: get("OASA_S3_ADDRESSING"),
			StorageClass: get("OASA_S3_STORAGE_CLASS"), Verify: get("OASA_S3_VERIFY")})
		if err != nil {
			return nil, nil, 0, err
		}
		s3 = &c
	default:
		return nil, nil, 0, errors.New("OASA_S3_ENDPOINT, OASA_S3_BUCKET, OASA_S3_ACCESS_KEY and OASA_S3_SECRET_KEY must be configured together")
	}
	var ftp *FTPConfig
	fparts := []string{get("OASA_FTP_URL"), get("OASA_FTP_USER"), get("OASA_FTP_PASSWORD")}
	set = 0
	for _, p := range fparts {
		if p != "" {
			set++
		}
	}
	switch set {
	case 0:
	case len(fparts):
		c, err := ParseFTPConfig(FTPConfig{URL: fparts[0], User: fparts[1], Password: fparts[2], TLS: get("OASA_FTP_TLS"),
			CertSHA256: get("OASA_FTP_CERT_SHA256"), Verify: get("OASA_FTP_VERIFY")})
		if err != nil {
			return nil, nil, 0, err
		}
		ftp = &c
	default:
		return nil, nil, 0, errors.New("OASA_FTP_URL, OASA_FTP_USER and OASA_FTP_PASSWORD must be configured together")
	}
	return s3, ftp, rate, nil
}
