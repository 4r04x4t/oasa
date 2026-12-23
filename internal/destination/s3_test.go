package destination_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/destination/destinationtest"
)

func writeFile(t *testing.T, data []byte) (string, destination.Fingerprint) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audio.mp3")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path, fingerprint(data)
}

func fingerprint(data []byte) destination.Fingerprint {
	m := md5.Sum(data)
	s := sha256.Sum256(data)
	return destination.Fingerprint{Size: int64(len(data)), MD5: hex.EncodeToString(m[:]), SHA256: hex.EncodeToString(s[:])}
}

func newS3(t *testing.T, fake *destinationtest.FakeS3, mutate func(*destination.S3Config)) *destination.S3 {
	t.Helper()
	o := fake.Options()
	c := destination.S3Config{Endpoint: fake.URL, Bucket: o.Bucket, AccessKey: o.AccessKey, SecretKey: o.SecretKey, Region: o.Region,
		Prefix: "oasa", HTTPClient: fake.Client(), Addressing: "path"}
	if o.VirtualHost {
		c.Addressing = "virtual"
	}
	if mutate != nil {
		mutate(&c)
	}
	s, err := destination.NewS3(c)
	if err != nil {
		t.Fatal(err)
	}
	destination.SetS3TestLimits(s, 0, 0, time.Millisecond)
	return s
}

func TestS3RoundTrip(t *testing.T) {
	for _, virtual := range []bool{false, true} {
		fake := destinationtest.NewS3(t, destinationtest.S3Options{VirtualHost: virtual})
		s3 := newS3(t, fake, nil)
		ctx := context.Background()
		data := bytes.Repeat([]byte("audio "), 1000)
		path, want := writeFile(t, data)
		receipt, err := s3.Put(ctx, "daily/test/2026/test-20260301.mp3", path, want, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := fake.Objects()["oasa/daily/test/2026/test-20260301.mp3"]; !bytes.Equal(got, data) {
			t.Fatalf("virtual=%v: stored %d bytes", virtual, len(got))
		}
		if receipt.ExpectedETag != want.MD5 {
			t.Fatalf("receipt %+v", receipt)
		}
		object, err := s3.Stat(ctx, "daily/test/2026/test-20260301.mp3")
		if err != nil || object.Size != want.Size || object.ETag != want.MD5 || object.SHA256 != want.SHA256 {
			t.Fatalf("stat %+v %v", object, err)
		}
		var back bytes.Buffer
		if n, err := s3.Get(ctx, "daily/test/2026/test-20260301.mp3", &back); err != nil || n != want.Size || !bytes.Equal(back.Bytes(), data) {
			t.Fatalf("get %d %v", n, err)
		}
		objects, next, err := s3.List(ctx, "daily/", "", 10)
		if err != nil || next != "" || len(objects) != 1 || objects[0].Key != "daily/test/2026/test-20260301.mp3" {
			t.Fatalf("list %+v %q %v", objects, next, err)
		}
		if grade, ok, err := destination.Verify(ctx, s3, "daily/test/2026/test-20260301.mp3", want, receipt.ExpectedETag); err != nil || !ok || grade != "checksum" {
			t.Fatalf("verify %s %v %v", grade, ok, err)
		}
		if err := s3.Delete(ctx, "daily/test/2026/test-20260301.mp3"); err != nil {
			t.Fatal(err)
		}
		if err := s3.Delete(ctx, "daily/test/2026/test-20260301.mp3"); err != nil {
			t.Fatalf("deleting a missing object: %v", err)
		}
		if _, err := s3.Stat(ctx, "daily/test/2026/test-20260301.mp3"); !errors.Is(err, destination.ErrNotFound) {
			t.Fatalf("stat after delete: %v", err)
		}
		if _, ok, err := destination.Verify(ctx, s3, "daily/test/2026/test-20260301.mp3", want, ""); ok || err != nil {
			t.Fatalf("missing object verified: %v %v", ok, err)
		}
		var sawMD5, sawMeta bool
		for _, r := range fake.Requests() {
			if strings.HasPrefix(r, "PUT ") {
				sawMD5, sawMeta = true, true
			}
		}
		if !sawMD5 || !sawMeta {
			t.Fatal("no PUT")
		}
	}
}

func TestS3HeadersAndErrors(t *testing.T) {
	fake := destinationtest.NewS3(t, destinationtest.S3Options{ETagMode: "opaque"})
	ctx := context.Background()
	data := []byte("some audio bytes")
	path, want := writeFile(t, data)
	plain := newS3(t, fake, nil)
	if _, err := plain.Put(ctx, "a.mp3", path, want, nil); err != nil {
		t.Fatal(err)
	}
	if fake.StorageClass("oasa/a.mp3") != "" {
		t.Fatal("storage class sent although not set")
	}
	classed := newS3(t, fake, func(c *destination.S3Config) { c.StorageClass = "STANDARD_IA" })
	if _, err := classed.Put(ctx, "b.mp3", path, want, nil); err != nil {
		t.Fatal(err)
	}
	if fake.StorageClass("oasa/b.mp3") != "STANDARD_IA" {
		t.Fatal("storage class not sent")
	}
	// An opaque ETag is verified through the sha256 metadata.
	if grade, ok, err := destination.Verify(ctx, plain, "a.mp3", want, ""); !ok || err != nil || grade != "checksum" {
		t.Fatalf("opaque verify %s %v %v", grade, ok, err)
	}
	other := want
	other.Size++
	if _, ok, _ := destination.Verify(ctx, plain, "a.mp3", other, ""); ok {
		t.Fatal("size mismatch verified")
	}
	download := newS3(t, fake, func(c *destination.S3Config) { c.Verify = "download" })
	if grade, ok, err := destination.Verify(ctx, download, "a.mp3", want, ""); !ok || err != nil || grade != "download" {
		t.Fatalf("download verify %s %v %v", grade, ok, err)
	}
	fake.FailNext("PUT", 307, "")
	if _, err := plain.Put(ctx, "c.mp3", path, want, nil); err == nil || !destination.Permanent(err) {
		t.Fatalf("redirect followed or not permanent: %v", err)
	}
	fake.FailNext("PUT", 403, "SignatureDoesNotMatch")
	if _, err := plain.Put(ctx, "c.mp3", path, want, nil); !destination.Permanent(err) || destination.Message(err) != "The storage service rejected the credentials" {
		t.Fatalf("signature error: %v", err)
	}
	fake.FailNext("PUT", 503, "SlowDown")
	if _, err := plain.Put(ctx, "c.mp3", path, want, nil); err != nil {
		t.Fatalf("SlowDown not retried: %v", err)
	}
	fake.Skew(time.Hour)
	if _, err := plain.Put(ctx, "d.mp3", path, want, nil); destination.Message(err) != "The server clock differs from the storage service's clock" {
		t.Fatalf("skew: %v", err)
	}
	fake.Skew(0)
	wrong := newS3(t, fake, func(c *destination.S3Config) { c.SecretKey = "wrong" })
	if _, err := wrong.Stat(ctx, "a.mp3"); err == nil || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("wrong secret: %v", err)
	}
	for _, r := range fake.Requests() {
		if strings.Contains(r, "acl") {
			t.Fatalf("ACL request %s", r)
		}
	}
}

func TestS3Multipart(t *testing.T) {
	fake := destinationtest.NewS3(t, destinationtest.S3Options{})
	s3 := newS3(t, fake, nil)
	destination.SetS3TestLimits(s3, 1000, 400, time.Millisecond)
	ctx := context.Background()
	data := bytes.Repeat([]byte("0123456789"), 105) // 1050 bytes: 3 parts
	path, want := writeFile(t, data)
	var reported string
	receipt, err := s3.Put(ctx, "big.flac", path, want, func(state destination.MultipartState) error {
		reported = state.UploadID
		for _, r := range fake.Requests() {
			if strings.Contains(r, "partNumber") {
				t.Error("a part was sent before the upload ID was reported")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if reported == "" || receipt.MultipartID != reported || !strings.HasSuffix(receipt.ExpectedETag, "-3") {
		t.Fatalf("receipt %+v, reported %q", receipt, reported)
	}
	object, err := s3.Stat(ctx, "big.flac")
	if err != nil || object.ETag != receipt.ExpectedETag || !bytes.Equal(fake.Objects()["oasa/big.flac"], data) {
		t.Fatalf("stored %+v %v", object, err)
	}
	if grade, ok, err := destination.Verify(ctx, s3, "big.flac", want, receipt.ExpectedETag); !ok || err != nil || grade != "checksum" {
		t.Fatalf("verify %v %v", ok, err)
	}
	// A dropped connection aborts the upload.
	fake.CutAfter(100)
	if _, err := s3.Put(ctx, "cut.flac", path, want, nil); err == nil {
		t.Fatal("cut upload succeeded")
	}
	if open := fake.OpenUploads(); len(open) != 0 {
		t.Fatalf("open uploads after failure: %v", open)
	}
	// A file changed during the upload is refused.
	changed := 0
	if _, err := s3.Put(ctx, "changed.flac", path, want, func(destination.MultipartState) error {
		changed++
		later := time.Now().Add(time.Hour)
		return os.Chtimes(path, later, later)
	}); err == nil || changed != 1 {
		t.Fatalf("changed file accepted: %v", err)
	}
	if open := fake.OpenUploads(); len(open) != 0 {
		t.Fatalf("open uploads after a changed file: %v", open)
	}
	// Cancellation returns quickly and aborts.
	cancelled, cancel := context.WithCancel(ctx)
	_, err = s3.Put(cancelled, "cancel.flac", path, fingerprintOf(t, path), func(destination.MultipartState) error { cancel(); return nil })
	if err == nil {
		t.Fatal("cancelled upload succeeded")
	}
	if open := fake.OpenUploads(); len(open) != 0 {
		t.Fatalf("open uploads after cancel: %v", open)
	}
}

func fingerprintOf(t *testing.T, path string) destination.Fingerprint {
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fingerprint(data)
}

func TestS3ListPagination(t *testing.T) {
	fake := destinationtest.NewS3(t, destinationtest.S3Options{})
	s3 := newS3(t, fake, nil)
	for i := 0; i < 5; i++ {
		fake.Put("oasa/clips/x/"+string(rune('a'+i))+".mp3", []byte("x"), "")
	}
	fake.Put("other/z.mp3", []byte("x"), "")
	var keys []string
	after := ""
	pages := 0
	for {
		objects, next, err := s3.List(context.Background(), "clips/", after, 2)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, o := range objects {
			keys = append(keys, o.Key)
		}
		if next == "" {
			break
		}
		after = next
	}
	if pages != 3 || strings.Join(keys, ",") != "clips/x/a.mp3,clips/x/b.mp3,clips/x/c.mp3,clips/x/d.mp3,clips/x/e.mp3" {
		t.Fatalf("%d pages: %v", pages, keys)
	}
}

func TestThrottle(t *testing.T) {
	data := make([]byte, 256*1024)
	start := time.Now()
	n, err := bytes.NewBuffer(nil).ReadFrom(destination.Throttle(context.Background(), bytes.NewReader(data), 128*1024))
	if err != nil || n != int64(len(data)) {
		t.Fatal(n, err)
	}
	// 256 KiB at 128 KiB/s with a 64 KiB burst takes at least 1.5 s.
	if elapsed := time.Since(start); elapsed < 1400*time.Millisecond {
		t.Fatalf("throttle too fast: %v", elapsed)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := destination.Throttle(ctx, bytes.NewReader(data), 1).Read(make([]byte, 10)); err == nil {
		t.Fatal("cancelled throttle read")
	}
}

// Amazon S3 answers 400 RequestTimeout when an upload stalled for too long:
// a network fault, not a refused request.
func TestS3RequestTimeoutIsRetried(t *testing.T) {
	fake := destinationtest.NewS3(t, destinationtest.S3Options{})
	s3 := newS3(t, fake, nil)
	ctx := context.Background()
	path, want := writeFile(t, []byte("audio"))
	fake.FailNext("PUT", 400, "RequestTimeout")
	if _, err := s3.Put(ctx, "a.mp3", path, want, nil); err != nil {
		t.Fatalf("one stalled upload is not repeated: %v", err)
	}
	for i := 0; i < 4; i++ {
		fake.FailNext("PUT", 400, "RequestTimeout")
	}
	if _, err := s3.Put(ctx, "b.mp3", path, want, nil); err == nil || destination.Permanent(err) {
		t.Fatalf("stalled uploads must fail for now, not for good: %v", err)
	}
	fake.FailNext("PUT", 400, "InvalidRequest")
	if _, err := s3.Put(ctx, "c.mp3", path, want, nil); !destination.Permanent(err) {
		t.Fatalf("a refused request is retried: %v", err)
	}
}

// lostCompleteReply passes the first CompleteMultipartUpload request on to
// the service, but loses its answer.
type lostCompleteReply struct {
	next http.RoundTripper
	// before runs before the request is passed on.
	before func()
	lost   bool
}

func (l *lostCompleteReply) RoundTrip(r *http.Request) (*http.Response, error) {
	complete := !l.lost && r.Method == http.MethodPost && r.URL.Query().Has("uploadId")
	if complete && l.before != nil {
		l.before()
	}
	resp, err := l.next.RoundTrip(r)
	if err == nil && complete {
		l.lost = true
		resp.Body.Close()
		return nil, errors.New("read: connection reset by peer")
	}
	return resp, err
}

func TestS3MultipartSucceedsWhenCompleteReplyIsLost(t *testing.T) {
	for _, mode := range []string{"md5", "opaque"} {
		t.Run(mode, func(t *testing.T) {
			fake := destinationtest.NewS3(t, destinationtest.S3Options{ETagMode: mode})
			client := fake.Client()
			client.Transport = &lostCompleteReply{next: client.Transport}
			s3 := newS3(t, fake, func(c *destination.S3Config) { c.HTTPClient = client })
			destination.SetS3TestLimits(s3, 1000, 1000, time.Millisecond)
			data := bytes.Repeat([]byte("audio "), 1000)
			path, want := writeFile(t, data)
			receipt, err := s3.Put(context.Background(), "daily/x.mp3", path, want, nil)
			if !bytes.Equal(fake.Objects()["oasa/daily/x.mp3"], data) {
				t.Fatalf("fixture: the object was not stored: %v", err)
			}
			if err != nil {
				t.Fatalf("the whole object is stored, but the upload failed (permanent %v): %v\nrequests: %q", destination.Permanent(err), err, fake.Requests())
			}
			if grade, ok, err := destination.Verify(context.Background(), s3, "daily/x.mp3", want, receipt.ExpectedETag); err != nil || !ok {
				t.Fatalf("verification: %v %v %v", grade, ok, err)
			}
		})
	}
}

// Another object under the same name is not taken for the lost upload, and
// an upload that the service no longer knows is sent again later.
func TestS3MultipartLostUploadIsNotPermanent(t *testing.T) {
	fake := destinationtest.NewS3(t, destinationtest.S3Options{})
	client := fake.Client()
	transport := &lostCompleteReply{next: client.Transport}
	client.Transport = transport
	s3 := newS3(t, fake, func(c *destination.S3Config) { c.HTTPClient = client })
	destination.SetS3TestLimits(s3, 1000, 1000, time.Millisecond)
	data := bytes.Repeat([]byte("audio "), 1000)
	path, want := writeFile(t, data)
	fake.Put("oasa/daily/x.mp3", bytes.Repeat([]byte("other "), 1000), "")
	_, err := s3.Put(context.Background(), "daily/x.mp3", path, want, func(state destination.MultipartState) error {
		transport.before = func() {
			// The upload is gone before it could be completed.
			if err := s3.Abort(context.Background(), "daily/x.mp3", state.UploadID); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	if err == nil || destination.Permanent(err) {
		t.Fatalf("an upload the service lost must be tried again: %v", err)
	}
}
