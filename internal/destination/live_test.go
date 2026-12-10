package destination

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLive runs against a real S3-compatible service or FTP server only
// when the user sets OASA_TEST_S3_ENDPOINT, _BUCKET, _ACCESS and _SECRET
// (for example a local MinIO) or OASA_TEST_FTP_URL, _USER and _PASSWORD.
// It is skipped otherwise and never uses real credentials by default.
func TestLive(t *testing.T) {
	stores := map[string]Store{}
	if endpoint := os.Getenv("OASA_TEST_S3_ENDPOINT"); endpoint != "" {
		s3, err := NewS3(S3Config{Endpoint: endpoint, Bucket: os.Getenv("OASA_TEST_S3_BUCKET"), AccessKey: os.Getenv("OASA_TEST_S3_ACCESS"),
			SecretKey: os.Getenv("OASA_TEST_S3_SECRET"), Prefix: "oasa-live-test"})
		if err != nil {
			t.Fatal(err)
		}
		stores["s3"] = s3
	}
	if address := os.Getenv("OASA_TEST_FTP_URL"); address != "" {
		ftp, err := NewFTP(FTPConfig{URL: address, User: os.Getenv("OASA_TEST_FTP_USER"), Password: os.Getenv("OASA_TEST_FTP_PASSWORD"),
			TLS: os.Getenv("OASA_TEST_FTP_TLS")})
		if err != nil {
			t.Fatal(err)
		}
		stores["ftp"] = ftp
	}
	if len(stores) == 0 {
		t.Skip("no live destination configured")
	}
	data := bytes.Repeat([]byte("OASA live test\n"), 1000)
	path := filepath.Join(t.TempDir(), "live.txt")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	m, s := md5.Sum(data), sha256.Sum256(data)
	want := Fingerprint{Size: int64(len(data)), MD5: hex.EncodeToString(m[:]), SHA256: hex.EncodeToString(s[:])}
	for name, store := range stores {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		key := "live/" + time.Now().UTC().Format("20060102T150405") + ".txt"
		receipt, err := store.Put(ctx, key, path, want, nil)
		if err != nil {
			t.Fatalf("%s put: %v", name, err)
		}
		if _, ok, err := Verify(ctx, store, key, want, receipt.ExpectedETag); !ok || err != nil {
			t.Errorf("%s verify: %v %v", name, ok, err)
		}
		if err := store.Delete(ctx, key); err != nil {
			t.Errorf("%s delete: %v", name, err)
		}
		cancel()
	}
}
