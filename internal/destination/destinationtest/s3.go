// Package destinationtest has in-process fakes of an S3-compatible service
// and an FTP/FTPS server for tests. They never contact real services.
package destinationtest

import (
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
)

// S3Options configures FakeS3.
type S3Options struct {
	AccessKey, SecretKey, Region, Bucket string
	// VirtualHost expects bucket.host addressing instead of /bucket/key.
	VirtualHost bool
	// ETagMode is md5 (default) or opaque.
	ETagMode string
	// PublicRead answers unsigned GETs.
	PublicRead bool
}

type fakeObject struct {
	data     []byte
	etag     string
	sha      string
	class    string
	modified time.Time
}

type fakeUpload struct {
	key   string
	sha   string
	parts map[int][]byte
}

type fault struct {
	method string
	status int
	code   string
}

// FakeS3 is an in-process S3-compatible service that checks SigV4
// signatures with its own canonicalization.
type FakeS3 struct {
	URL    string
	opts   S3Options
	t      testing.TB
	server *httptest.Server

	mu       sync.Mutex
	objects  map[string]*fakeObject
	uploads  map[string]*fakeUpload
	requests []string
	faults   []fault
	cutAfter int64
	cutTimes int
	skew     time.Duration
	nextID   int
}

// NewS3 starts a fake service; it stops when the test ends.
func NewS3(t testing.TB, opts S3Options) *FakeS3 {
	if opts.AccessKey == "" {
		opts.AccessKey = "AKIDTEST"
	}
	if opts.SecretKey == "" {
		opts.SecretKey = "test-secret-key"
	}
	if opts.Region == "" {
		opts.Region = "us-east-1"
	}
	if opts.Bucket == "" {
		opts.Bucket = "test-bucket"
	}
	f := &FakeS3{opts: opts, t: t, objects: map[string]*fakeObject{}, uploads: map[string]*fakeUpload{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	f.URL = f.server.URL
	return f
}

// Options returns the options with defaults filled in.
func (f *FakeS3) Options() S3Options { return f.opts }

// Client sends every host name, including virtual bucket hosts, to the
// fake's listener.
func (f *FakeS3) Client() *http.Client {
	addr := f.server.Listener.Addr().String()
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}}}
}

// Objects returns a copy of the stored objects by full key.
func (f *FakeS3) Objects() map[string][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string][]byte, len(f.objects))
	for k, o := range f.objects {
		out[k] = append([]byte(nil), o.data...)
	}
	return out
}

// Put stores an object directly, as if uploaded earlier.
func (f *FakeS3) Put(key string, data []byte, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = &fakeObject{data: data, etag: f.etagFor(data), sha: sha, modified: time.Now()}
}

// StorageClass returns the storage class an object was stored with.
func (f *FakeS3) StorageClass(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if o := f.objects[key]; o != nil {
		return o.class
	}
	return ""
}

// OpenUploads lists unfinished multipart upload IDs.
func (f *FakeS3) OpenUploads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id := range f.uploads {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Requests is the log of "METHOD path?query" lines.
func (f *FakeS3) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// FailNext answers the next request with method with status and an error
// code (a 3xx status gets a Location header).
func (f *FakeS3) FailNext(method string, status int, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faults = append(f.faults, fault{method, status, code})
}

// CutAfter drops the connection of the next four upload bodies (more than
// the client retries) after n bytes each.
func (f *FakeS3) CutAfter(n int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cutAfter, f.cutTimes = n, 4
}

// Skew moves the fake's clock; requests more than 15 minutes off get
// RequestTimeTooSkewed.
func (f *FakeS3) Skew(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.skew = d
}

func (f *FakeS3) etagFor(data []byte) string {
	if f.opts.ETagMode == "opaque" {
		f.nextID++
		return fmt.Sprintf("opaque%026d", f.nextID)
	}
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func s3Fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	if code != "" {
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>fake</Message></Error>", code)
	}
}

func (f *FakeS3) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	var injected *fault
	for i, fl := range f.faults {
		if fl.method == r.Method {
			injected = &fl
			f.faults = append(f.faults[:i], f.faults[i+1:]...)
			break
		}
	}
	skew := f.skew
	f.mu.Unlock()
	if r.Header.Get("X-Amz-Acl") != "" || r.Header.Get("X-Amz-Grant-Read") != "" {
		f.t.Errorf("fake S3: a public ACL header was sent")
		s3Fail(w, http.StatusBadRequest, "AccessControlListNotSupported")
		return
	}
	bucket, key, ok := f.route(r)
	if !ok || bucket != f.opts.Bucket {
		s3Fail(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if r.Header.Get("Authorization") == "" {
		f.mu.Lock()
		o := f.objects[key]
		f.mu.Unlock()
		if r.Method == http.MethodGet && f.opts.PublicRead && o != nil {
			w.Write(o.data)
			return
		}
		s3Fail(w, http.StatusForbidden, "AccessDenied")
		return
	}
	body, err := f.readBody(w, r)
	if err != nil {
		return
	}
	if code := f.checkSignature(r, body, skew); code != "" {
		status := http.StatusForbidden
		if code == "XAmzContentSHA256Mismatch" {
			status = http.StatusBadRequest
		}
		s3Fail(w, status, code)
		return
	}
	if injected != nil {
		if injected.status >= 300 && injected.status < 400 {
			w.Header().Set("Location", "https://elsewhere.invalid/")
		}
		s3Fail(w, injected.status, injected.code)
		return
	}
	if digest := r.Header.Get("Content-Md5"); digest != "" {
		sum := md5.Sum(body)
		if digest != base64.StdEncoding.EncodeToString(sum[:]) {
			s3Fail(w, http.StatusBadRequest, "BadDigest")
			return
		}
	}
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.mu.Lock()
		f.nextID++
		id := fmt.Sprintf("upload-%d", f.nextID)
		f.uploads[id] = &fakeUpload{key: key, sha: r.Header.Get("X-Amz-Meta-Oasa-Sha256"), parts: map[int][]byte{}}
		f.mu.Unlock()
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>", bucket, key, id)
	case r.Method == http.MethodPut && q.Has("uploadId"):
		f.mu.Lock()
		upload := f.uploads[q.Get("uploadId")]
		n, _ := strconv.Atoi(q.Get("partNumber"))
		if upload != nil {
			upload.parts[n] = body
		}
		f.mu.Unlock()
		if upload == nil {
			s3Fail(w, http.StatusNotFound, "NoSuchUpload")
			return
		}
		sum := md5.Sum(body)
		w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		f.complete(w, q.Get("uploadId"), key, body)
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		f.mu.Lock()
		_, found := f.uploads[q.Get("uploadId")]
		delete(f.uploads, q.Get("uploadId"))
		f.mu.Unlock()
		if !found {
			s3Fail(w, http.StatusNotFound, "NoSuchUpload")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut:
		f.mu.Lock()
		f.objects[key] = &fakeObject{data: body, etag: f.etagFor(body), sha: r.Header.Get("X-Amz-Meta-Oasa-Sha256"),
			class: r.Header.Get("X-Amz-Storage-Class"), modified: time.Now()}
		etag := f.objects[key].etag
		f.mu.Unlock()
		w.Header().Set("ETag", `"`+etag+`"`)
	case r.Method == http.MethodHead || r.Method == http.MethodGet && key != "":
		f.mu.Lock()
		o := f.objects[key]
		f.mu.Unlock()
		if o == nil {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			s3Fail(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", `"`+o.etag+`"`)
		w.Header().Set("Last-Modified", o.modified.UTC().Format(http.TimeFormat))
		if o.sha != "" {
			w.Header().Set("X-Amz-Meta-Oasa-Sha256", o.sha)
		}
		data := o.data
		if rng := r.Header.Get("Range"); rng != "" && r.Method == http.MethodGet {
			var from, to int
			if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &from, &to); err == nil && from <= to && from < len(data) {
				if to >= len(data) {
					to = len(data) - 1
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
				w.Header().Set("Content-Length", strconv.Itoa(to-from+1))
				w.WriteHeader(http.StatusPartialContent)
				w.Write(data[from : to+1])
				return
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		if r.Method == http.MethodGet {
			w.Write(data)
		}
	case r.Method == http.MethodDelete:
		f.mu.Lock()
		delete(f.objects, key)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && key == "" && q.Get("list-type") == "2":
		f.list(w, q)
	default:
		s3Fail(w, http.StatusBadRequest, "InvalidRequest")
	}
}

// route splits a request into bucket and key for the configured addressing.
func (f *FakeS3) route(r *http.Request) (string, string, bool) {
	path := r.URL.Path
	if f.opts.VirtualHost {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		bucket, _, ok := strings.Cut(host, ".")
		return bucket, strings.TrimPrefix(path, "/"), ok
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return bucket, key, bucket != ""
}

func (f *FakeS3) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	f.mu.Lock()
	cut := f.cutAfter
	if r.Method == http.MethodPut && cut > 0 && f.cutTimes > 0 {
		f.cutTimes--
	} else {
		cut = 0
	}
	f.mu.Unlock()
	if cut > 0 {
		buf := make([]byte, cut)
		_, _ = io.ReadFull(r.Body, buf)
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
			}
		}
		return nil, fmt.Errorf("cut")
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s3Fail(w, http.StatusBadRequest, "IncompleteBody")
	}
	return body, err
}

// checkSignature recomputes the SigV4 signature independently of the
// client's code (only the key derivation is shared) and returns an S3
// error code, or "".
func (f *FakeS3) checkSignature(r *http.Request, body []byte, skew time.Duration) string {
	auth := r.Header.Get("Authorization")
	const algorithm = "AWS4-HMAC-SHA256 "
	if !strings.HasPrefix(auth, algorithm) {
		return "AccessDenied"
	}
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(auth, algorithm), ", ") {
		k, v, _ := strings.Cut(part, "=")
		fields[k] = v
	}
	credential := strings.Split(fields["Credential"], "/")
	if len(credential) != 5 || credential[0] != f.opts.AccessKey {
		return "InvalidAccessKeyId"
	}
	stamp := r.Header.Get("X-Amz-Date")
	when, err := time.Parse("20060102T150405Z", stamp)
	if err != nil || credential[1] != stamp[:8] || credential[2] != f.opts.Region || credential[3] != "s3" || credential[4] != "aws4_request" {
		return "AuthorizationHeaderMalformed"
	}
	if d := time.Now().Add(skew).Sub(when); d > 15*time.Minute || d < -15*time.Minute {
		return "RequestTimeTooSkewed"
	}
	signed := strings.Split(fields["SignedHeaders"], ";")
	has := map[string]bool{}
	for _, h := range signed {
		has[h] = true
	}
	if !has["host"] || !has["x-amz-date"] || !has["x-amz-content-sha256"] {
		return "AccessDenied"
	}
	sum := sha256.Sum256(body)
	payload := r.Header.Get("X-Amz-Content-Sha256")
	if payload != hex.EncodeToString(sum[:]) {
		return "XAmzContentSHA256Mismatch"
	}
	var canonical strings.Builder
	canonical.WriteString(r.Method + "\n")
	canonical.WriteString(r.URL.EscapedPath() + "\n")
	values, _ := url.ParseQuery(r.URL.RawQuery)
	var pairs []string
	for k, vs := range values {
		for _, v := range vs {
			pairs = append(pairs, escape(k)+"="+escape(v))
		}
	}
	sort.Strings(pairs)
	canonical.WriteString(strings.Join(pairs, "&") + "\n")
	for _, h := range signed {
		value := r.Host
		if h != "host" {
			value = strings.Join(strings.Fields(r.Header.Get(h)), " ")
		}
		canonical.WriteString(h + ":" + value + "\n")
	}
	canonical.WriteString("\n" + strings.Join(signed, ";") + "\n" + payload)
	hash := sha256.Sum256([]byte(canonical.String()))
	scope := strings.Join(credential[1:], "/")
	toSign := "AWS4-HMAC-SHA256\n" + stamp + "\n" + scope + "\n" + hex.EncodeToString(hash[:])
	mac := hmac.New(sha256.New, destination.SigningKey(f.opts.SecretKey, credential[1], f.opts.Region, "s3"))
	mac.Write([]byte(toSign))
	if hex.EncodeToString(mac.Sum(nil)) != fields["Signature"] {
		return "SignatureDoesNotMatch"
	}
	return ""
}

// escape is RFC 3986 percent-encoding of everything but unreserved
// characters.
func escape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func (f *FakeS3) complete(w http.ResponseWriter, id, key string, body []byte) {
	var request struct {
		Parts []struct {
			PartNumber int    `xml:"PartNumber"`
			ETag       string `xml:"ETag"`
		} `xml:"Part"`
	}
	if err := xml.Unmarshal(body, &request); err != nil || len(request.Parts) == 0 {
		s3Fail(w, http.StatusBadRequest, "MalformedXML")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	upload := f.uploads[id]
	if upload == nil || upload.key != key {
		s3Fail(w, http.StatusNotFound, "NoSuchUpload")
		return
	}
	var data, digests []byte
	for i, p := range request.Parts {
		part, ok := upload.parts[p.PartNumber]
		sum := md5.Sum(part)
		if !ok || p.PartNumber != i+1 || strings.Trim(p.ETag, `"`) != hex.EncodeToString(sum[:]) {
			s3Fail(w, http.StatusBadRequest, "InvalidPart")
			return
		}
		data = append(data, part...)
		digests = append(digests, sum[:]...)
	}
	whole := md5.Sum(digests)
	etag := hex.EncodeToString(whole[:]) + "-" + strconv.Itoa(len(request.Parts))
	if f.opts.ETagMode == "opaque" {
		f.nextID++
		etag = fmt.Sprintf("opaque%026d", f.nextID)
	}
	f.objects[key] = &fakeObject{data: data, etag: etag, sha: upload.sha, modified: time.Now()}
	delete(f.uploads, id)
	fmt.Fprintf(w, "<CompleteMultipartUploadResult><Key>%s</Key><ETag>\"%s\"</ETag></CompleteMultipartUploadResult>", key, etag)
}

func (f *FakeS3) list(w http.ResponseWriter, q url.Values) {
	prefix := q.Get("prefix")
	after := q.Get("continuation-token")
	limit, err := strconv.Atoi(q.Get("max-keys"))
	if err != nil || limit <= 0 || limit > 1000 {
		limit = 1000
	}
	f.mu.Lock()
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	truncated := len(keys) > limit
	if truncated {
		keys = keys[:limit]
	}
	var b strings.Builder
	b.WriteString("<ListBucketResult>")
	for _, k := range keys {
		o := f.objects[k]
		fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>%d</Size><ETag>\"%s\"</ETag><LastModified>%s</LastModified></Contents>",
			k, len(o.data), o.etag, o.modified.UTC().Format(time.RFC3339))
	}
	f.mu.Unlock()
	fmt.Fprintf(&b, "<IsTruncated>%t</IsTruncated>", truncated)
	if truncated {
		fmt.Fprintf(&b, "<NextContinuationToken>%s</NextContinuationToken>", keys[len(keys)-1])
	}
	b.WriteString("</ListBucketResult>")
	w.Header().Set("Content-Type", "application/xml")
	io.WriteString(w, b.String())
}
