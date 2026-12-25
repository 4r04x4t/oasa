package destination

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// FTPConfig configures an FTP or FTPS server.
type FTPConfig struct {
	// URL is ftp://host[:port]/base/path, without user name or password.
	URL, User, Password string
	// TLS is explicit (AUTH TLS) or none.
	TLS string
	// CertSHA256 pins a self-signed certificate (64 hex digits).
	CertSHA256 string
	// Verify is size or download.
	Verify             string
	RateBytesPerSecond int64
	// Dial and RootCAs replace the defaults in tests.
	Dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	RootCAs *x509.CertPool
}

var (
	ftpPathPart = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	pinPattern  = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// ParseFTPConfig normalizes and validates c.
func ParseFTPConfig(c FTPConfig) (FTPConfig, error) {
	c.URL = strings.TrimSpace(c.URL)
	c.TLS = strings.ToLower(strings.TrimSpace(c.TLS))
	c.Verify = strings.ToLower(strings.TrimSpace(c.Verify))
	c.CertSHA256 = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(c.CertSHA256), ":", ""))
	if c.TLS == "" {
		c.TLS = "explicit"
	}
	if c.Verify == "" {
		c.Verify = "size"
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" {
		return c, errors.New("OASA_FTP_URL must look like ftp://host[:port]/folder")
	}
	if u.Scheme == "ftps" {
		return c, errors.New("OASA_FTP_URL: implicit TLS (ftps://) is not supported; use ftp:// with OASA_FTP_TLS=explicit")
	}
	if u.Scheme != "ftp" {
		return c, errors.New("OASA_FTP_URL must start with ftp://")
	}
	if u.User != nil {
		return c, errors.New("OASA_FTP_URL must not contain a user name or password; use OASA_FTP_USER and OASA_FTP_PASSWORD")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return c, errors.New("OASA_FTP_URL must not contain a query")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return c, errors.New("OASA_FTP_URL has an invalid port")
		}
	}
	for _, part := range strings.Split(strings.Trim(u.Path, "/"), "/") {
		if part != "" && (!ftpPathPart.MatchString(part) || part == "." || part == "..") {
			return c, errors.New("OASA_FTP_URL folder names may contain only letters, digits, '.', '_' and '-'")
		}
	}
	if c.User == "" || strings.ContainsAny(c.User, "\r\n\x00") || len(c.User) > 256 {
		return c, errors.New("OASA_FTP_USER must be set and contain no line breaks")
	}
	if strings.ContainsAny(c.Password, "\r\n\x00") || len(c.Password) > 1024 {
		return c, errors.New("OASA_FTP_PASSWORD must not contain line breaks")
	}
	if c.TLS != "explicit" && c.TLS != "none" {
		return c, errors.New("OASA_FTP_TLS must be explicit or none")
	}
	if c.CertSHA256 != "" && !pinPattern.MatchString(c.CertSHA256) {
		return c, errors.New("OASA_FTP_CERT_SHA256 must be 64 hexadecimal digits")
	}
	if c.Verify != "size" && c.Verify != "download" {
		return c, errors.New("OASA_FTP_VERIFY must be size or download")
	}
	return c, nil
}

// FTP is a private FTP or FTPS server. Every operation uses its own control
// connection; there is no pool.
type FTP struct {
	cfg      FTPConfig
	addr     string
	hostname string
	base     string
	sessions tls.ClientSessionCache
	// shared is the OASA_UPLOAD_KBPS limit shared by all uploads.
	shared UploadLimit
	// meter counts uploaded and downloaded bytes against the usage caps.
	meter Meter
}

// NewFTP returns a client for a validated configuration.
func NewFTP(c FTPConfig) (*FTP, error) {
	c, err := ParseFTPConfig(c)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(c.URL)
	port := u.Port()
	if port == "" {
		port = "21"
	}
	return &FTP{cfg: c, addr: net.JoinHostPort(u.Hostname(), port), hostname: u.Hostname(),
		base: strings.Trim(u.Path, "/"), sessions: tls.NewLRUClientSessionCache(16)}, nil
}

// Info describes the server without secrets.
func (f *FTP) Info() Info {
	label := "FTP: " + f.hostname
	if f.base != "" {
		label += "/" + f.base
	}
	info := Info{Name: NameFTP, Kind: NameFTP, Label: label, Encrypted: f.cfg.TLS == "explicit", VerifyMode: f.cfg.Verify, Grade: GradeSize}
	if f.cfg.Verify == "download" {
		info.Grade = GradeDownload
	}
	if !info.Encrypted {
		info.Warning = "Plain FTP sends the password and the audio unencrypted"
	}
	return info
}

func (f *FTP) fullPath(key string) (string, error) {
	if !ValidKey(key) {
		return "", &Error{Permanent: true, Message: "Invalid object name"}
	}
	if f.base == "" {
		return key, nil
	}
	return f.base + "/" + key, nil
}

func ftpError(err error, message string) error {
	var de *Error
	if errors.As(err, &de) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if code := replyCode(err); code == 530 || code == 553 {
		return &Error{Permanent: true, Message: "The FTP server refused the file name or permissions", Err: err}
	}
	return &Error{Message: message, Err: err}
}

func (f *FTP) withSession(ctx context.Context, fn func(*ftpSession) error) error {
	s, err := f.open(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	err = fn(s)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// mkdirAll creates every directory of dir; existing ones are fine.
func (s *ftpSession) mkdirAll(dir string) error {
	if dir == "" || dir == "." {
		return nil
	}
	parts := strings.Split(dir, "/")
	for i := range parts {
		code, _, err := s.cmd(0, "MKD %s", strings.Join(parts[:i+1], "/"))
		if err != nil {
			return err
		}
		if code != 257 && code != 550 && code != 521 && code != 250 {
			return &ftpReplyError{code: code}
		}
	}
	return nil
}

func (s *ftpSession) size(name string) (int64, error) {
	code, message, err := s.cmd(0, "SIZE %s", name)
	if err != nil {
		return 0, err
	}
	switch {
	case code == 213:
		n, err := strconv.ParseInt(strings.TrimSpace(message), 10, 64)
		if err != nil {
			return 0, errors.New("invalid SIZE reply")
		}
		return n, nil
	case code == 550:
		return 0, ErrNotFound
	case code == 500 || code == 502 || code == 504:
		return 0, &Error{Permanent: true, Message: "The FTP server does not report file sizes; use download verification"}
	}
	return 0, &ftpReplyError{code: code}
}

func randomName() (string, error) {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// Put stores the file under a temporary .part name, checks its size and
// renames it to the final name, so a partial file never has that name.
// The temporary name is reported through onPart, so Abort can remove it.
func (f *FTP) Put(ctx context.Context, key, localPath string, want Fingerprint, onPart func(MultipartState) error) (Receipt, error) {
	full, err := f.fullPath(key)
	if err != nil {
		return Receipt{}, err
	}
	file, info, err := openChecked(localPath, want)
	if err != nil {
		return Receipt{}, err
	}
	defer file.Close()
	if f.meter != nil {
		if err := f.meter.Allow(NameFTP, ClassFree, info.Size()); err != nil {
			return Receipt{}, capError(err)
		}
		defer f.meter.Record(NameFTP, ClassFree, info.Size(), 0)
	}
	random, err := randomName()
	if err != nil {
		return Receipt{}, err
	}
	dir := path.Dir(full)
	if dir == "." {
		dir = ""
	}
	partName := ".oasa-" + random + ".part"
	part := partName
	if dir != "" {
		part = dir + "/" + partName
	}
	if onPart != nil {
		if err := onPart(MultipartState{UploadID: partName}); err != nil {
			return Receipt{}, err
		}
	}
	err = f.withSession(ctx, func(s *ftpSession) error {
		if err := s.mkdirAll(dir); err != nil {
			return ftpError(err, "The FTP server refused to create the folder; retrying")
		}
		stored := false
		defer func() {
			if !stored {
				_, _, _ = s.cmd(0, "DELE %s", part)
			}
		}()
		err := s.transfer(ctx, "STOR", part, func(conn net.Conn) error {
			n, err := io.Copy(conn, limitUpload(ctx, io.LimitReader(file, info.Size()), f.cfg.RateBytesPerSecond, f.shared))
			if err == nil && n != info.Size() {
				err = errors.New("short read")
			}
			return err
		})
		if err != nil {
			return ftpError(err, "The upload to the FTP server failed; retrying")
		}
		if err := unchanged(localPath, info); err != nil {
			return err
		}
		size, err := s.size(part)
		if err != nil {
			return ftpError(err, "The FTP server cannot report the uploaded size; retrying")
		}
		if size != want.Size {
			return &Error{Message: "The FTP server stored a different size; retrying"}
		}
		if existing, err := s.size(full); err == nil && existing != want.Size {
			if code, _, err := s.cmd(0, "DELE %s", full); err != nil || code != 250 {
				return ftpError(errors.Join(err, &ftpReplyError{code: code}), "The old copy cannot be replaced; retrying")
			}
		}
		if _, _, err := s.cmd(350, "RNFR %s", part); err != nil {
			return ftpError(err, "The FTP server cannot rename the upload; retrying")
		}
		if _, _, err := s.cmd(250, "RNTO %s", full); err != nil {
			return ftpError(err, "The FTP server cannot rename the upload; retrying")
		}
		stored = true
		return nil
	})
	if err != nil {
		return Receipt{}, err
	}
	return Receipt{}, nil
}

// Stat uses SIZE; only the size is known.
func (f *FTP) Stat(ctx context.Context, key string) (Object, error) {
	full, err := f.fullPath(key)
	if err != nil {
		return Object{}, err
	}
	var size int64
	err = f.withSession(ctx, func(s *ftpSession) error {
		var err error
		size, err = s.size(full)
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return Object{}, ErrNotFound
	}
	if err != nil {
		return Object{}, ftpError(err, "The FTP server cannot report the size; retrying")
	}
	return Object{Key: key, Size: size}, nil
}

// Get reads the file with RETR.
func (f *FTP) Get(ctx context.Context, key string, w io.Writer) (int64, error) {
	full, err := f.fullPath(key)
	if err != nil {
		return 0, err
	}
	var n int64
	err = f.withSession(ctx, func(s *ftpSession) error {
		err := s.transfer(ctx, "RETR", full, func(conn net.Conn) error {
			var err error
			n, err = io.Copy(w, conn)
			return err
		})
		if code := replyCode(err); code == 550 {
			return ErrNotFound
		}
		return err
	})
	if f.meter != nil && n > 0 {
		f.meter.Record(NameFTP, ClassFree, 0, n)
	}
	if errors.Is(err, ErrNotFound) {
		return 0, ErrNotFound
	}
	if err != nil {
		return n, ftpError(err, "Reading the copy back failed; retrying")
	}
	return n, nil
}

// Delete removes the file; a file that is already gone counts as deleted.
func (f *FTP) Delete(ctx context.Context, key string) error {
	full, err := f.fullPath(key)
	if err != nil {
		return err
	}
	err = f.withSession(ctx, func(s *ftpSession) error {
		code, _, err := s.cmd(0, "DELE %s", full)
		if err != nil {
			return err
		}
		if code == 250 {
			return nil
		}
		if code == 550 {
			if _, err := s.size(full); errors.Is(err, ErrNotFound) {
				return nil
			}
		}
		return &ftpReplyError{code: code}
	})
	if err != nil {
		return ftpError(err, "The FTP server did not delete the copy; retrying")
	}
	return nil
}

// Abort removes the temporary file of an interrupted upload.
func (f *FTP) Abort(ctx context.Context, key, partName string) error {
	if partName == "" {
		return nil
	}
	full, err := f.fullPath(key)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(partName, ".oasa-") || !strings.HasSuffix(partName, ".part") || !ftpPathPart.MatchString(partName) {
		return &Error{Permanent: true, Message: "Invalid object name"}
	}
	part := partName
	if dir := path.Dir(full); dir != "." {
		part = dir + "/" + partName
	}
	return f.withSession(ctx, func(s *ftpSession) error {
		code, _, err := s.cmd(0, "DELE %s", part)
		if err != nil {
			return ftpError(err, "The FTP server cannot be reached; retrying")
		}
		if code != 250 && code != 550 {
			return &Error{Permanent: code >= 500, Message: "The FTP server did not remove the partial upload", Err: &ftpReplyError{code: code}}
		}
		return nil
	})
}

// List returns the files of the folder prefix (relative to the base path),
// sorted by name, limit at a time; next is the last name of a full page.
func (f *FTP) List(ctx context.Context, prefix, after string, limit int) ([]Object, string, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	prefix = strings.Trim(prefix, "/")
	dir := f.base
	if prefix != "" {
		full, err := f.fullPath(prefix)
		if err != nil {
			return nil, "", err
		}
		dir = full
	}
	var objects []Object
	err := f.withSession(ctx, func(s *ftpSession) error {
		var lines []string
		read := func(conn net.Conn) error {
			scanner := bufio.NewScanner(io.LimitReader(conn, 32<<20))
			scanner.Buffer(make([]byte, 64*1024), 64*1024)
			for scanner.Scan() {
				lines = append(lines, strings.TrimRight(scanner.Text(), "\r"))
			}
			return scanner.Err()
		}
		err := s.transfer(ctx, "MLSD", dir, read)
		if code := replyCode(err); code == 500 || code == 502 || code == 504 {
			lines = nil
			if err := s.transfer(ctx, "NLST", dir, read); err != nil {
				return err
			}
			for _, line := range lines {
				name := path.Base(strings.TrimSpace(line))
				if ftpPathPart.MatchString(name) {
					objects = append(objects, Object{Key: name})
				}
			}
			return nil
		}
		if code := replyCode(err); code == 550 {
			return nil
		}
		if err != nil {
			return err
		}
		for _, line := range lines {
			facts, name, ok := strings.Cut(line, " ")
			if !ok || !ftpPathPart.MatchString(name) {
				continue
			}
			object := Object{Key: name}
			isFile := false
			for _, fact := range strings.Split(facts, ";") {
				k, v, _ := strings.Cut(fact, "=")
				switch strings.ToLower(k) {
				case "type":
					isFile = strings.EqualFold(v, "file")
				case "size":
					object.Size, _ = strconv.ParseInt(v, 10, 64)
				case "modify":
					object.Modified, _ = time.Parse("20060102150405", v[:min(len(v), 14)])
				}
			}
			if isFile {
				objects = append(objects, object)
			}
		}
		return nil
	})
	if err != nil {
		return nil, "", ftpError(err, "The FTP server cannot list the folder; retrying")
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].Key < objects[j].Key })
	var page []Object
	for _, o := range objects {
		if after != "" && o.Key <= after {
			continue
		}
		if prefix != "" {
			o.Key = prefix + "/" + o.Key
		}
		page = append(page, o)
	}
	next := ""
	if len(page) > limit {
		page = page[:limit]
		next = path.Base(page[limit-1].Key)
	}
	return page, next, nil
}
