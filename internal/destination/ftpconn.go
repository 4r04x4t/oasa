package destination

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

const (
	ftpDialTimeout  = 15 * time.Second
	ftpReplyTimeout = 60 * time.Second
	ftpIdleTimeout  = 5 * time.Minute
)

// errPinMismatch is returned when the server's certificate is not the one
// named by OASA_FTP_CERT_SHA256.
var errPinMismatch = errors.New("the server certificate does not match the configured fingerprint")

// ftpSession is one control connection: dial, log in, act, QUIT.
type ftpSession struct {
	ctrl    *textproto.Conn
	raw     net.Conn
	conn    net.Conn
	host    string
	tlsConf *tls.Config
	dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	stop    func() bool
	closed  bool
}

func (f *FTP) dialer() func(ctx context.Context, network, addr string) (net.Conn, error) {
	if f.cfg.Dial != nil {
		return f.cfg.Dial
	}
	d := &net.Dialer{Timeout: ftpDialTimeout}
	return d.DialContext
}

// tlsConfig never skips verification: without a pin the chain and host
// name are verified; with a pin the certificate must match it.
func (f *FTP) tlsConfig() *tls.Config {
	conf := &tls.Config{ServerName: f.hostname, MinVersion: tls.VersionTLS12, ClientSessionCache: f.sessions, RootCAs: f.cfg.RootCAs}
	if f.cfg.CertSHA256 != "" {
		pin := strings.ToLower(f.cfg.CertSHA256)
		conf.InsecureSkipVerify = true
		conf.VerifyConnection = func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errPinMismatch
			}
			sum := sha256.Sum256(state.PeerCertificates[0].Raw)
			if hex.EncodeToString(sum[:]) != pin {
				return errPinMismatch
			}
			return nil
		}
	}
	return conf
}

// open dials, secures and logs in.
func (f *FTP) open(ctx context.Context) (*ftpSession, error) {
	dialCtx, cancel := context.WithTimeout(ctx, ftpDialTimeout)
	defer cancel()
	raw, err := f.dialer()(dialCtx, "tcp", f.addr)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &Error{Message: "The FTP server cannot be reached; retrying", Err: err}
	}
	s := &ftpSession{raw: raw, conn: raw, ctrl: textproto.NewConn(raw), host: f.hostname, dial: f.dialer()}
	s.stop = context.AfterFunc(ctx, func() { raw.Close() })
	fail := func(err error) (*ftpSession, error) {
		s.close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if _, _, err := s.read(220); err != nil {
		return fail(&Error{Message: "The FTP server did not greet; retrying", Err: err})
	}
	if f.cfg.TLS == "explicit" {
		code, _, err := s.cmd(0, "AUTH TLS")
		if err != nil {
			return fail(&Error{Message: "The FTP server cannot be reached; retrying", Err: err})
		}
		if code != 234 {
			// Never fall back to plain FTP.
			return fail(&Error{Permanent: true, Message: "The FTP server does not offer TLS (AUTH TLS refused)", Err: fmt.Errorf("reply %d", code)})
		}
		s.tlsConf = f.tlsConfig()
		secure := tls.Client(raw, s.tlsConf)
		_ = raw.SetDeadline(time.Now().Add(ftpReplyTimeout))
		if err := secure.HandshakeContext(ctx); err != nil {
			var untrusted *tls.CertificateVerificationError
			if !errors.As(err, &untrusted) && !errors.Is(err, errPinMismatch) {
				// The connection failed before the certificate was judged.
				return fail(&Error{Message: "The FTP server cannot be reached; retrying", Err: err})
			}
			return fail(&Error{Permanent: true, Message: "The FTP server's certificate cannot be verified", Err: err})
		}
		s.conn = secure
		s.ctrl = textproto.NewConn(secure)
	}
	code, _, err := s.cmd(0, "USER %s", f.cfg.User)
	if err != nil {
		return fail(&Error{Message: "The FTP server cannot be reached; retrying", Err: err})
	}
	if code == 331 || code == 332 {
		code, _, err = s.cmd(0, "PASS %s", f.cfg.Password)
		if err != nil {
			return fail(&Error{Message: "The FTP server cannot be reached; retrying", Err: errors.New("login interrupted")})
		}
	}
	if code != 230 && code != 202 {
		if code == 530 {
			return fail(&Error{Permanent: true, Message: "The FTP server rejected the login"})
		}
		return fail(&Error{Message: "The FTP login failed; retrying", Err: fmt.Errorf("reply %d", code)})
	}
	if s.tlsConf != nil {
		if _, _, err := s.cmd(200, "PBSZ 0"); err != nil {
			return fail(&Error{Message: "The FTP server refused TLS protection", Err: err})
		}
		if _, _, err := s.cmd(200, "PROT P"); err != nil {
			return fail(&Error{Permanent: true, Message: "The FTP server refused encrypted transfers (PROT P)", Err: err})
		}
	}
	if _, _, err := s.cmd(200, "TYPE I"); err != nil {
		return fail(&Error{Message: "The FTP server refused binary mode", Err: err})
	}
	return s, nil
}

func (s *ftpSession) read(expect int) (int, string, error) {
	_ = s.conn.SetDeadline(time.Now().Add(ftpReplyTimeout))
	code, message, err := s.ctrl.ReadResponse(0)
	if err != nil {
		var te *textproto.Error
		if !errors.As(err, &te) {
			return 0, "", err
		}
	}
	if expect != 0 && code != expect {
		return code, message, fmt.Errorf("unexpected FTP reply %d", code)
	}
	return code, message, nil
}

// cmd sends one command and reads its reply. Arguments containing CR, LF or
// NUL are refused before anything is sent. expect 0 accepts any reply.
func (s *ftpSession) cmd(expect int, format string, args ...any) (int, string, error) {
	for _, a := range args {
		if text, ok := a.(string); ok && strings.ContainsAny(text, "\r\n\x00") {
			return 0, "", &Error{Permanent: true, Message: "Invalid characters in an FTP command"}
		}
	}
	_ = s.conn.SetDeadline(time.Now().Add(ftpReplyTimeout))
	if _, err := s.ctrl.Cmd(format, args...); err != nil {
		return 0, "", err
	}
	return s.read(expect)
}

// dataConn opens a passive data connection: EPSV first, PASV when the
// server does not know EPSV. The address always is the control
// connection's peer; a PASV address is ignored.
func (s *ftpSession) dataConn(ctx context.Context) (net.Conn, error) {
	code, message, err := s.cmd(0, "EPSV")
	if err != nil {
		return nil, err
	}
	var port int
	switch {
	case code == 229:
		start := strings.Index(message, "(|||")
		end := strings.LastIndex(message, "|)")
		if start < 0 || end <= start+4 {
			return nil, errors.New("invalid EPSV reply")
		}
		port, err = strconv.Atoi(message[start+4 : end])
	case code >= 500:
		_, message, err = s.cmd(227, "PASV")
		if err != nil {
			return nil, err
		}
		start := strings.Index(message, "(")
		end := strings.Index(message, ")")
		if start < 0 || end <= start {
			return nil, errors.New("invalid PASV reply")
		}
		fields := strings.Split(message[start+1:end], ",")
		if len(fields) != 6 {
			return nil, errors.New("invalid PASV reply")
		}
		high, err1 := strconv.Atoi(strings.TrimSpace(fields[4]))
		low, err2 := strconv.Atoi(strings.TrimSpace(fields[5]))
		if err1 != nil || err2 != nil {
			return nil, errors.New("invalid PASV reply")
		}
		port = high*256 + low
	default:
		return nil, fmt.Errorf("unexpected FTP reply %d", code)
	}
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("invalid passive port")
	}
	host, _, err := net.SplitHostPort(s.raw.RemoteAddr().String())
	if err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, ftpDialTimeout)
	defer cancel()
	conn, err := s.dial(dialCtx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	if s.tlsConf != nil {
		// The handshake runs on first use, after the transfer command.
		conn = tls.Client(conn, s.tlsConf)
	}
	return conn, nil
}

// transfer runs a data command (STOR, RETR, MLSD, NLST) with fn on the
// data connection and waits for the final reply.
func (s *ftpSession) transfer(ctx context.Context, command string, arg string, fn func(net.Conn) error) error {
	data, err := s.dataConn(ctx)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { data.Close() })
	defer stop()
	code, _, err := s.cmd(0, command+" %s", arg)
	if err != nil {
		data.Close()
		return err
	}
	if code != 150 && code != 125 {
		data.Close()
		return &ftpReplyError{code: code}
	}
	_ = data.SetDeadline(time.Now().Add(ftpIdleTimeout))
	fnErr := fn(&idleConn{Conn: data})
	closeErr := data.Close()
	if fnErr != nil {
		// Read the transfer's final reply if one comes, then give up.
		_, _, _ = s.read(0)
		return fnErr
	}
	if closeErr != nil {
		return closeErr
	}
	code, _, err = s.read(0)
	if err != nil {
		return err
	}
	if code != 226 && code != 250 {
		return &ftpReplyError{code: code}
	}
	return nil
}

// idleConn extends the data deadline after every read or write.
type idleConn struct{ net.Conn }

func (c *idleConn) Read(p []byte) (int, error) {
	_ = c.Conn.SetDeadline(time.Now().Add(ftpIdleTimeout))
	return c.Conn.Read(p)
}

func (c *idleConn) Write(p []byte) (int, error) {
	_ = c.Conn.SetDeadline(time.Now().Add(ftpIdleTimeout))
	return c.Conn.Write(p)
}

type ftpReplyError struct{ code int }

func (e *ftpReplyError) Error() string { return "FTP reply " + strconv.Itoa(e.code) }

func replyCode(err error) int {
	var re *ftpReplyError
	if errors.As(err, &re) {
		return re.code
	}
	return 0
}

// close sends QUIT best effort and closes the connection.
func (s *ftpSession) close() {
	if s.closed {
		return
	}
	s.closed = true
	if s.stop != nil {
		s.stop()
	}
	_ = s.conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = s.ctrl.Cmd("QUIT")
	_ = s.conn.Close()
	_ = s.raw.Close()
}

var _ io.Reader = (*idleConn)(nil)
