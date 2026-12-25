package destination

import (
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// S3Config configures an S3-compatible bucket.
type S3Config struct {
	Endpoint, Region, Bucket, Prefix, AccessKey, SecretKey string
	// Addressing is auto, path or virtual.
	Addressing   string
	StorageClass string
	// Verify is head or download.
	Verify             string
	RateBytesPerSecond int64
	// HTTPClient replaces the default client in tests.
	HTTPClient *http.Client
}

var (
	bucketPattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	storageClassPattern = regexp.MustCompile(`^[A-Z_]{1,32}$`)
	awsRegionHost       = regexp.MustCompile(`^s3[.-]([a-z0-9-]+)\.amazonaws\.com$`)
	b2RegionHost        = regexp.MustCompile(`^s3\.([a-z0-9-]+)\.backblazeb2\.com$`)
	spacesRegionHost    = regexp.MustCompile(`^([a-z0-9-]+)\.digitaloceanspaces\.com$`)
)

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// localHost reports whether host is localhost or a loopback or private IP
// literal, where plain http is accepted (a local MinIO).
func localHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}

// ParseS3Config normalizes and validates c.
func ParseS3Config(c S3Config) (S3Config, error) {
	c.Endpoint = strings.TrimRight(strings.TrimSpace(c.Endpoint), "/")
	c.Bucket = strings.TrimSpace(c.Bucket)
	c.Region = strings.TrimSpace(c.Region)
	c.Prefix = strings.Trim(strings.TrimSpace(c.Prefix), "/")
	c.StorageClass = strings.TrimSpace(c.StorageClass)
	c.Addressing = strings.ToLower(strings.TrimSpace(c.Addressing))
	c.Verify = strings.ToLower(strings.TrimSpace(c.Verify))
	if c.Addressing == "" {
		c.Addressing = "auto"
	}
	// Every object name has a prefix, so copies never mix with other
	// objects at the bucket's top level.
	if c.Prefix == "" {
		c.Prefix = "oasa"
	}
	if c.Verify == "" {
		c.Verify = "head"
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return c, errors.New("OASA_S3_ENDPOINT must be an address like https://s3.eu-central-1.amazonaws.com, without a path")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !localHost(u.Hostname()) {
			return c, errors.New("OASA_S3_ENDPOINT must use https; plain http is accepted only for local addresses")
		}
	default:
		return c, errors.New("OASA_S3_ENDPOINT must use https")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return c, errors.New("OASA_S3_ENDPOINT has an invalid port")
		}
	}
	if !bucketPattern.MatchString(c.Bucket) || strings.Contains(c.Bucket, "..") {
		return c, errors.New("OASA_S3_BUCKET must be 3 to 63 lower-case letters, digits, dots or hyphens")
	}
	if c.Prefix != "" && !ValidKey(c.Prefix) {
		return c, errors.New("OASA_S3_PREFIX may contain only letters, digits, '.', '_', '-' and '/'")
	}
	if c.StorageClass != "" && !storageClassPattern.MatchString(c.StorageClass) {
		return c, errors.New("OASA_S3_STORAGE_CLASS must be a storage class name like STANDARD_IA")
	}
	if c.Addressing != "auto" && c.Addressing != "path" && c.Addressing != "virtual" {
		return c, errors.New("OASA_S3_ADDRESSING must be auto, path or virtual")
	}
	if c.Verify != "head" && c.Verify != "download" {
		return c, errors.New("OASA_S3_VERIFY must be head or download")
	}
	if c.Verify == "download" && (c.StorageClass == "GLACIER" || c.StorageClass == "DEEP_ARCHIVE") {
		return c, errors.New("download verification cannot be used with the GLACIER or DEEP_ARCHIVE storage class")
	}
	if c.AccessKey == "" || c.SecretKey == "" || hasControl(c.AccessKey) || hasControl(c.SecretKey) || len(c.AccessKey) > 256 || len(c.SecretKey) > 256 {
		return c, errors.New("the S3 access and secret keys must be set and contain no control characters")
	}
	if c.Region == "" {
		c.Region = deriveRegion(u.Hostname())
	} else if hasControl(c.Region) || strings.ContainsAny(c.Region, " /") || len(c.Region) > 64 {
		return c, errors.New("OASA_S3_REGION is invalid")
	}
	return c, nil
}

// deriveRegion guesses the signing region from the endpoint host.
func deriveRegion(host string) string {
	host = strings.ToLower(host)
	switch {
	case awsRegionHost.MatchString(host):
		return awsRegionHost.FindStringSubmatch(host)[1]
	case strings.HasSuffix(host, ".r2.cloudflarestorage.com"), host == "storage.googleapis.com":
		return "auto"
	case b2RegionHost.MatchString(host):
		return b2RegionHost.FindStringSubmatch(host)[1]
	case spacesRegionHost.MatchString(host):
		return spacesRegionHost.FindStringSubmatch(host)[1]
	}
	return "us-east-1"
}

// S3 is a private S3-compatible bucket.
type S3 struct {
	cfg     S3Config
	client  *http.Client
	signer  Signer
	scheme  string
	host    string
	virtual bool
	// Overridable in tests.
	now          func() time.Time
	singleLimit  int64
	minPart      int64
	retryBase    time.Duration
	abortTimeout time.Duration
	// idle ends a request on which one wait for the network takes this long.
	idle time.Duration
	// shared is the OASA_UPLOAD_KBPS limit shared by all uploads.
	shared UploadLimit
	// meter counts requests against the usage caps; nil counts nothing.
	meter Meter
}

// NewS3 returns a client for a validated configuration.
func NewS3(c S3Config) (*S3, error) {
	c, err := ParseS3Config(c)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(c.Endpoint)
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: 60 * time.Second,
			ExpectContinueTimeout: 2 * time.Second, TLSHandshakeTimeout: 15 * time.Second, IdleConnTimeout: 90 * time.Second}}
	} else {
		copied := *client
		client = &copied
	}
	// Redirects are never followed.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	virtual := c.Addressing == "virtual" ||
		c.Addressing == "auto" && strings.HasSuffix(strings.ToLower(u.Hostname()), ".amazonaws.com") && !strings.Contains(c.Bucket, ".")
	return &S3{cfg: c, client: client, scheme: u.Scheme, host: u.Host, virtual: virtual,
		signer:       Signer{AccessKey: c.AccessKey, SecretKey: c.SecretKey, Region: c.Region, Service: "s3", ContentSHA256Header: true},
		now:          time.Now,
		singleLimit:  128 << 20,
		minPart:      64 << 20,
		retryBase:    time.Second,
		abortTimeout: 30 * time.Second,
		idle:         s3IdleTimeout}, nil
}

// Info describes the bucket without secrets.
func (c *S3) Info() Info {
	info := Info{Name: NameS3, Kind: NameS3, Label: "S3: " + c.cfg.Bucket + " at " + c.host, Encrypted: c.scheme == "https",
		VerifyMode: c.cfg.Verify, Grade: GradeChecksum}
	if c.cfg.Verify == "download" {
		info.Grade = GradeDownload
	}
	if !info.Encrypted {
		info.Warning = "The storage service is reached without encryption (http)"
	}
	return info
}

// fullKey adds the configured prefix to a relative key.
func (c *S3) fullKey(key string) (string, error) {
	if !ValidKey(key) {
		return "", &Error{Permanent: true, Message: "Invalid object name"}
	}
	full, err := JoinKey(c.cfg.Prefix, key)
	if err != nil {
		return "", &Error{Permanent: true, Message: "Invalid object name"}
	}
	return full, nil
}

// objectURL addresses key ("" for the bucket) in path or virtual-host style.
func (c *S3) objectURL(key string, query url.Values) *url.URL {
	u := &url.URL{Scheme: c.scheme, Host: c.host, Path: "/" + c.cfg.Bucket + "/" + key}
	if c.virtual {
		u.Host = c.cfg.Bucket + "." + c.host
		u.Path = "/" + key
	}
	u.RawPath = uriEncode(u.Path, true)
	if query != nil {
		u.RawQuery = strings.ReplaceAll(query.Encode(), "+", "%20")
	}
	return u
}

// s3Request is one signed request; body is reopened for every attempt.
type s3Request struct {
	method  string
	key     string
	query   url.Values
	header  http.Header
	payload string
	length  int64
	body    func() (io.Reader, error)
}

type s3ErrorBody struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

// do sends r, retrying 500, 503, SlowDown and RequestTimeout up to 3 times.
// The returned response has a status below 300 (or 404 when allow404 is
// set); other statuses become operator-safe errors.
func (c *S3) do(ctx context.Context, r s3Request, allow404 bool) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		class, upload := s3Class(r.method, r.key), int64(0)
		if r.body != nil {
			upload = r.length
		}
		if c.meter != nil {
			if err := c.meter.Allow(NameS3, class, upload); err != nil {
				return nil, capError(err)
			}
		}
		var body io.Reader
		if r.body != nil {
			b, err := r.body()
			if err != nil {
				return nil, err
			}
			body = b
		}
		// A service that stops answering or stops taking data ends the
		// attempt; the transport has no limit for either.
		attemptCtx, cancel := context.WithCancelCause(ctx)
		stall := func() { cancel(errStalled) }
		req, err := http.NewRequestWithContext(attemptCtx, r.method, c.objectURL(r.key, r.query).String(), body)
		if err != nil {
			cancel(nil)
			return nil, &Error{Permanent: true, Message: "The storage request cannot be built", Err: err}
		}
		// Keep the encoded path exactly as signed.
		req.URL = c.objectURL(r.key, r.query)
		if body != nil {
			req.ContentLength = r.length
			if r.length > 0 {
				req.Header.Set("Expect", "100-continue")
			}
		} else {
			req.Body = http.NoBody
		}
		for k, vs := range r.header {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		if err := c.signer.Sign(req, r.payload, c.now()); err != nil {
			cancel(nil)
			return nil, &Error{Permanent: true, Message: "The storage service rejected the credentials", Err: err}
		}
		sending := newIdleTimer(c.idle, stall)
		if body != nil && r.length > 0 {
			req.Body = sentBody{req.Body, sending}
		}
		resp, err := c.client.Do(req)
		sending.stop()
		if err == nil {
			received := receivedBody{ReadCloser: resp.Body, ctx: attemptCtx, cancel: cancel, idle: newIdleTimer(c.idle, stall)}
			received.idle.local()
			resp.Body = received
		} else {
			if context.Cause(attemptCtx) == errStalled {
				err = errStalled
			}
			cancel(nil)
		}
		if c.meter != nil {
			var download int64
			if err == nil && r.method == http.MethodGet && resp.StatusCode < 300 && resp.ContentLength > 0 {
				download = resp.ContentLength
			}
			c.meter.Record(NameS3, class, upload, download)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt < 3 {
				if !c.sleep(ctx, attempt, "") {
					return nil, ctx.Err()
				}
				continue
			}
			return nil, &Error{Message: "The storage service cannot be reached; retrying", Err: sanitizeURLError(err)}
		}
		if resp.StatusCode < 300 || allow404 && resp.StatusCode == http.StatusNotFound {
			return resp, nil
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		var e s3ErrorBody
		_ = xml.Unmarshal(raw, &e)
		retryable := resp.StatusCode == http.StatusInternalServerError || resp.StatusCode == http.StatusServiceUnavailable ||
			e.Code == "SlowDown" || e.Code == "RequestTimeout"
		if retryable && attempt < 3 {
			if !c.sleep(ctx, attempt, resp.Header.Get("Retry-After")) {
				return nil, ctx.Err()
			}
			continue
		}
		return nil, s3Error(resp.StatusCode, e.Code)
	}
}

func sanitizeURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func (c *S3) sleep(ctx context.Context, attempt int, retryAfter string) bool {
	wait := c.retryBase << attempt
	if seconds, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && seconds > 0 {
		wait = time.Duration(seconds) * time.Second
		if wait > 30*time.Second {
			wait = 30 * time.Second
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// s3Error maps a failed response to an operator-safe error.
func s3Error(status int, code string) error {
	cause := fmt.Errorf("HTTP %d %s", status, code)
	switch {
	case code == "RequestTimeTooSkewed":
		return &Error{Message: "The server clock differs from the storage service's clock", Err: cause}
	case code == "RequestTimeout" || code == "NoSuchUpload":
		// The connection was idle for too long (HTTP 400), or the service
		// forgot a multipart upload (HTTP 404): sending again can help.
		return &Error{Message: "The storage service failed; retrying", Err: cause}
	case code == "InvalidAccessKeyId" || code == "SignatureDoesNotMatch" || status == http.StatusUnauthorized:
		return &Error{Permanent: true, Message: "The storage service rejected the credentials", Err: cause}
	case code == "NoSuchBucket":
		return &Error{Permanent: true, Message: "The bucket does not exist", Err: cause}
	case code == "InvalidStorageClass":
		return &Error{Permanent: true, Message: "The storage service does not accept this storage class", Err: cause}
	case code == "BadDigest" || code == "InvalidDigest" || code == "XAmzContentSHA256Mismatch":
		return &Error{Message: "The storage service received different data; retrying", Err: cause}
	case status == http.StatusForbidden:
		return &Error{Permanent: true, Message: "The storage service refused access", Err: cause}
	case status >= 300 && status < 400:
		return &Error{Permanent: true, Message: "The storage service answered with a redirect; check the address and addressing style", Err: cause}
	case status == http.StatusBadRequest || status == http.StatusNotFound:
		return &Error{Permanent: true, Message: "The storage service refused the request", Err: cause}
	}
	return &Error{Message: "The storage service failed; retrying", Err: cause}
}

func md5Base64(hexDigest string) (string, error) {
	raw, err := hex.DecodeString(hexDigest)
	if err != nil || len(raw) != md5.Size {
		return "", &Error{Permanent: true, Message: "Invalid checksum"}
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

func contentType(key string) string {
	if t := mime.TypeByExtension(strings.ToLower(path.Ext(key))); t != "" {
		return t
	}
	return "application/octet-stream"
}

// Put uploads the file at localPath. Files up to 128 MiB use one PUT,
// larger ones a multipart upload.
func (c *S3) Put(ctx context.Context, key, localPath string, want Fingerprint, onPart func(MultipartState) error) (Receipt, error) {
	full, err := c.fullKey(key)
	if err != nil {
		return Receipt{}, err
	}
	file, info, err := openChecked(localPath, want)
	if err != nil {
		return Receipt{}, err
	}
	defer file.Close()
	if info.Size() > c.singleLimit {
		return c.putMultipart(ctx, full, localPath, file, info, want, onPart)
	}
	digest, err := md5Base64(want.MD5)
	if err != nil {
		return Receipt{}, err
	}
	header := http.Header{}
	header.Set("Content-MD5", digest)
	header.Set("Content-Type", contentType(full))
	header.Set("X-Amz-Meta-Oasa-Sha256", want.SHA256)
	if c.cfg.StorageClass != "" {
		header.Set("X-Amz-Storage-Class", c.cfg.StorageClass)
	}
	resp, err := c.do(ctx, s3Request{method: http.MethodPut, key: full, header: header, payload: want.SHA256, length: info.Size(),
		body: func() (io.Reader, error) {
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return nil, err
			}
			return limitUpload(ctx, io.LimitReader(file, info.Size()), c.cfg.RateBytesPerSecond, c.shared), nil
		}}, false)
	if err != nil {
		return Receipt{}, err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if err := unchanged(localPath, info); err != nil {
		return Receipt{}, err
	}
	return Receipt{ExpectedETag: strings.ToLower(want.MD5)}, nil
}

// Stat reads the object's headers.
func (c *S3) Stat(ctx context.Context, key string) (Object, error) {
	full, err := c.fullKey(key)
	if err != nil {
		return Object{}, err
	}
	object, err := c.statFull(ctx, full)
	if err != nil {
		return Object{}, err
	}
	object.Key = key
	return object, nil
}

// statFull is Stat for an object name that has the prefix already.
func (c *S3) statFull(ctx context.Context, full string) (Object, error) {
	resp, err := c.do(ctx, s3Request{method: http.MethodHead, key: full}, true)
	if err != nil {
		return Object{}, err
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Object{}, ErrNotFound
	}
	size := resp.ContentLength
	if size < 0 {
		size, _ = strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	}
	modified, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	return Object{Key: full, Size: size, ETag: strings.Trim(resp.Header.Get("ETag"), `"`),
		SHA256: resp.Header.Get("X-Amz-Meta-Oasa-Sha256"), Modified: modified}, nil
}

// Get writes the object to w.
func (c *S3) Get(ctx context.Context, key string, w io.Writer) (int64, error) {
	full, err := c.fullKey(key)
	if err != nil {
		return 0, err
	}
	resp, err := c.do(ctx, s3Request{method: http.MethodGet, key: full}, true)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return 0, ErrNotFound
	}
	n, err := io.Copy(w, resp.Body)
	if err != nil {
		return n, &Error{Message: "Reading the copy back failed; retrying", Err: err}
	}
	return n, nil
}

// Delete removes the object; a missing object counts as deleted.
func (c *S3) Delete(ctx context.Context, key string) error {
	full, err := c.fullKey(key)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, s3Request{method: http.MethodDelete, key: full}, true)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

type listResult struct {
	Contents []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		ETag         string `xml:"ETag"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
}

// List returns objects under prefix (relative to the configured prefix),
// one page at a time; next is "" on the last page.
func (c *S3) List(ctx context.Context, prefix, after string, limit int) ([]Object, string, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	if prefix != "" && !ValidKey(strings.TrimSuffix(prefix, "/")) {
		return nil, "", &Error{Permanent: true, Message: "Invalid object name"}
	}
	base := ""
	if c.cfg.Prefix != "" {
		base = c.cfg.Prefix + "/"
	}
	query := url.Values{"list-type": {"2"}, "prefix": {base + prefix}, "max-keys": {strconv.Itoa(limit)}}
	if after != "" {
		query.Set("continuation-token", after)
	}
	resp, err := c.do(ctx, s3Request{method: http.MethodGet, key: "", query: query}, false)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	var result listResult
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&result); err != nil {
		return nil, "", &Error{Message: "The storage service sent an invalid list", Err: err}
	}
	objects := make([]Object, 0, len(result.Contents))
	for _, item := range result.Contents {
		modified, _ := time.Parse(time.RFC3339, item.LastModified)
		objects = append(objects, Object{Key: strings.TrimPrefix(item.Key, base), Size: item.Size, ETag: strings.Trim(item.ETag, `"`), Modified: modified})
	}
	next := ""
	if result.IsTruncated {
		next = result.NextContinuationToken
	}
	return objects, next, nil
}

// readAllLimited reads a small response body.
func readAllLimited(r io.Reader) []byte {
	raw, _ := io.ReadAll(io.LimitReader(r, 1<<20))
	return raw
}

// PublicReadable makes an unsigned GET of key and reports whether the
// bucket answered it, which means anyone can read the copies. Nothing is
// changed remotely.
func (c *S3) PublicReadable(ctx context.Context, key string) (bool, error) {
	full, err := c.fullKey(key)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.objectURL(full, nil).String(), nil)
	if err != nil {
		return false, err
	}
	req.URL = c.objectURL(full, nil)
	resp, err := c.client.Do(req)
	if err != nil {
		return false, sanitizeURLError(err)
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK, nil
}
