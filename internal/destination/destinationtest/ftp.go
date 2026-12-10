package destinationtest

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"fmt"
	"io"
	"math/big"
	"net"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// FTPOptions configures FakeFTP.
type FTPOptions struct {
	User, Password string
	// TLS offers AUTH TLS with a self-signed certificate.
	TLS bool
	// RequireTLS refuses USER before AUTH TLS.
	RequireTLS bool
	// RequireSessionReuse refuses data connections that do not resume the
	// control connection's TLS session (like vsftpd require_ssl_reuse).
	RequireSessionReuse bool
	// NoEPSV answers EPSV with 502, so PASV is used.
	NoEPSV bool
	// PASVAddress is the (bogus) IP sent in PASV replies.
	PASVAddress string
	// NoSIZE answers SIZE with 502.
	NoSIZE bool
	// NoAUTH answers AUTH with 502.
	NoAUTH bool
}

// FakeFTP is an in-process FTP/FTPS server with an in-memory file system.
type FakeFTP struct {
	Addr     string
	opts     FTPOptions
	t        testing.TB
	listener net.Listener
	cert     tls.Certificate
	pool     *x509.CertPool
	certSum  string
	// serverTLS is shared by every connection, so data connections can
	// resume the control connection's session.
	serverTLS *tls.Config

	mu       sync.Mutex
	files    map[string][]byte
	dirs     map[string]bool
	commands []string
	failNext map[string]int
	cutStor  int64
	resumed  []bool
}

// NewFTP starts a fake server; it stops when the test ends.
func NewFTP(t testing.TB, opts FTPOptions) *FakeFTP {
	if opts.User == "" {
		opts.User = "oasa"
	}
	if opts.Password == "" {
		opts.Password = "test-password"
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &FakeFTP{Addr: listener.Addr().String(), opts: opts, t: t, listener: listener,
		files: map[string][]byte{}, dirs: map[string]bool{}, failNext: map[string]int{}}
	if opts.TLS {
		f.makeCertificate()
	}
	t.Cleanup(func() { listener.Close() })
	go f.accept()
	return f
}

func (f *FakeFTP) makeCertificate() {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		f.t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake ftp"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		f.t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		f.t.Fatal(err)
	}
	f.cert = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}
	f.pool = x509.NewCertPool()
	f.pool.AddCert(cert)
	sum := sha256.Sum256(der)
	f.certSum = hex.EncodeToString(sum[:])
	f.serverTLS = &tls.Config{Certificates: []tls.Certificate{f.cert}, MinVersion: tls.VersionTLS12}
}

// Options returns the options with defaults filled in.
func (f *FakeFTP) Options() FTPOptions { return f.opts }

// CertPool trusts the fake's certificate.
func (f *FakeFTP) CertPool() *x509.CertPool { return f.pool }

// CertSHA256 is the fingerprint of the fake's certificate.
func (f *FakeFTP) CertSHA256() string { return f.certSum }

// Files returns a copy of the stored files by path.
func (f *FakeFTP) Files() map[string][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string][]byte, len(f.files))
	for k, v := range f.files {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

// PutFile stores a file directly.
func (f *FakeFTP) PutFile(name string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[name] = data
}

// Commands is the log of received commands (PASS arguments are hidden).
func (f *FakeFTP) Commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...)
}

// Resumed reports, per TLS data connection, whether it resumed a session.
func (f *FakeFTP) Resumed() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.resumed...)
}

// FailNext answers the next cmd with code.
func (f *FakeFTP) FailNext(cmd string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failNext[strings.ToUpper(cmd)] = code
}

// CutStorAfter closes the next STOR data connection after n bytes.
func (f *FakeFTP) CutStorAfter(n int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cutStor = n
}

func (f *FakeFTP) accept() {
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}
		go f.session(conn)
	}
}

type ftpConn struct {
	f        *FakeFTP
	conn     net.Conn
	r        *bufio.Reader
	w        *bufio.Writer
	secure   *tls.Conn
	loggedIn bool
	user     string
	prot     bool
	passive  net.Listener
	rename   string
}

func (c *ftpConn) reply(code int, text string) {
	fmt.Fprintf(c.w, "%d %s\r\n", code, text)
	c.w.Flush()
}

func (f *FakeFTP) session(conn net.Conn) {
	c := &ftpConn{f: f, conn: conn, r: bufio.NewReader(conn), w: bufio.NewWriter(conn)}
	defer func() {
		if c.passive != nil {
			c.passive.Close()
		}
		conn.Close()
	}()
	c.reply(220, "fake FTP ready")
	for {
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
		line, err := c.r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		cmd, arg, _ := strings.Cut(line, " ")
		cmd = strings.ToUpper(cmd)
		logged := line
		if cmd == "PASS" {
			logged = "PASS ****"
		}
		f.mu.Lock()
		f.commands = append(f.commands, logged)
		code, fail := f.failNext[cmd]
		delete(f.failNext, cmd)
		f.mu.Unlock()
		if fail {
			c.reply(code, "injected failure")
			continue
		}
		if !c.handle(cmd, arg) {
			return
		}
	}
}

func (c *ftpConn) handle(cmd, arg string) bool {
	f := c.f
	if !c.loggedIn && cmd != "USER" && cmd != "PASS" && cmd != "AUTH" && cmd != "QUIT" && cmd != "FEAT" && cmd != "SYST" {
		c.reply(530, "Please log in")
		return true
	}
	switch cmd {
	case "AUTH":
		if !f.opts.TLS || f.opts.NoAUTH {
			c.reply(502, "AUTH not supported")
			return true
		}
		c.reply(234, "Proceed with negotiation")
		secure := tls.Server(c.conn, f.serverTLS)
		if err := secure.Handshake(); err != nil {
			return false
		}
		c.secure = secure
		c.r = bufio.NewReader(secure)
		c.w = bufio.NewWriter(secure)
	case "USER":
		if f.opts.RequireTLS && c.secure == nil {
			c.reply(530, "TLS required")
			return true
		}
		c.user = arg
		c.reply(331, "Password required")
	case "PASS":
		if c.user == f.opts.User && arg == f.opts.Password {
			c.loggedIn = true
			c.reply(230, "Logged in")
		} else {
			c.reply(530, "Login incorrect")
		}
	case "PBSZ":
		c.reply(200, "PBSZ=0")
	case "PROT":
		c.prot = strings.EqualFold(arg, "P") && c.secure != nil
		c.reply(200, "Protection set")
	case "TYPE", "MODE", "STRU":
		c.reply(200, "OK")
	case "FEAT":
		c.reply(211, "End")
	case "SYST":
		c.reply(215, "UNIX Type: L8")
	case "EPSV", "PASV":
		if cmd == "EPSV" && f.opts.NoEPSV {
			c.reply(502, "EPSV not supported")
			return true
		}
		if c.passive != nil {
			c.passive.Close()
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			c.reply(425, "Cannot open passive connection")
			return true
		}
		c.passive = l
		port := l.Addr().(*net.TCPAddr).Port
		if cmd == "EPSV" {
			c.reply(229, fmt.Sprintf("Entering Extended Passive Mode (|||%d|)", port))
		} else {
			ip := f.opts.PASVAddress
			if ip == "" {
				ip = "127.0.0.1"
			}
			c.reply(227, fmt.Sprintf("Entering Passive Mode (%s,%d,%d)", strings.ReplaceAll(ip, ".", ","), port/256, port%256))
		}
	case "MKD":
		name := path.Clean(arg)
		f.mu.Lock()
		exists := f.dirs[name]
		f.dirs[name] = true
		f.mu.Unlock()
		if exists {
			c.reply(550, "Exists")
		} else {
			c.reply(257, `"`+name+`" created`)
		}
	case "CWD":
		c.reply(250, "OK")
	case "SIZE":
		if f.opts.NoSIZE {
			c.reply(502, "SIZE not supported")
			return true
		}
		f.mu.Lock()
		data, ok := f.files[path.Clean(arg)]
		f.mu.Unlock()
		if !ok {
			c.reply(550, "No such file")
		} else {
			c.reply(213, strconv.Itoa(len(data)))
		}
	case "DELE":
		f.mu.Lock()
		_, ok := f.files[path.Clean(arg)]
		delete(f.files, path.Clean(arg))
		f.mu.Unlock()
		if ok {
			c.reply(250, "Deleted")
		} else {
			c.reply(550, "No such file")
		}
	case "RNFR":
		f.mu.Lock()
		_, ok := f.files[path.Clean(arg)]
		f.mu.Unlock()
		if !ok {
			c.reply(550, "No such file")
			return true
		}
		c.rename = path.Clean(arg)
		c.reply(350, "Ready for RNTO")
	case "RNTO":
		f.mu.Lock()
		data, ok := f.files[c.rename]
		if ok {
			delete(f.files, c.rename)
			f.files[path.Clean(arg)] = data
		}
		f.mu.Unlock()
		c.rename = ""
		if ok {
			c.reply(250, "Renamed")
		} else {
			c.reply(503, "RNFR first")
		}
	case "STOR":
		c.stor(path.Clean(arg))
	case "RETR":
		f.mu.Lock()
		data, ok := f.files[path.Clean(arg)]
		f.mu.Unlock()
		if !ok {
			c.closePassive()
			c.reply(550, "No such file")
			return true
		}
		c.dataTransfer(func(conn net.Conn) error {
			_, err := conn.Write(data)
			return err
		})
	case "MLSD", "NLST":
		dir := path.Clean(arg)
		f.mu.Lock()
		var names []string
		for name, data := range f.files {
			if path.Dir(name) == dir {
				if cmd == "MLSD" {
					names = append(names, fmt.Sprintf("type=file;size=%d;modify=20260301120000; %s", len(data), path.Base(name)))
				} else {
					names = append(names, name)
				}
			}
		}
		f.mu.Unlock()
		sort.Strings(names)
		c.dataTransfer(func(conn net.Conn) error {
			for _, n := range names {
				if _, err := io.WriteString(conn, n+"\r\n"); err != nil {
					return err
				}
			}
			return nil
		})
	case "QUIT":
		c.reply(221, "Bye")
		return false
	default:
		c.reply(502, "Not implemented")
	}
	return true
}

func (c *ftpConn) closePassive() {
	if c.passive != nil {
		c.passive.Close()
		c.passive = nil
	}
}

// openData accepts the passive connection and secures it when PROT P is
// in effect.
func (c *ftpConn) openData() (net.Conn, bool) {
	if c.passive == nil {
		c.reply(425, "Use EPSV or PASV first")
		return nil, false
	}
	_ = c.passive.(*net.TCPListener).SetDeadline(time.Now().Add(10 * time.Second))
	conn, err := c.passive.Accept()
	c.closePassive()
	if err != nil {
		c.reply(425, "No data connection")
		return nil, false
	}
	c.reply(150, "Opening data connection")
	if c.prot {
		secure := tls.Server(conn, c.f.serverTLS)
		if err := secure.Handshake(); err != nil {
			conn.Close()
			c.reply(425, "TLS handshake failed")
			return nil, false
		}
		resumed := secure.ConnectionState().DidResume
		c.f.mu.Lock()
		c.f.resumed = append(c.f.resumed, resumed)
		c.f.mu.Unlock()
		if c.f.opts.RequireSessionReuse && !resumed {
			secure.Close()
			c.reply(522, "SSL connection failed: session reuse required")
			return nil, false
		}
		return secure, true
	}
	return conn, true
}

func (c *ftpConn) dataTransfer(fn func(net.Conn) error) {
	conn, ok := c.openData()
	if !ok {
		return
	}
	err := fn(conn)
	conn.Close()
	if err != nil {
		c.reply(426, "Transfer aborted")
		return
	}
	c.reply(226, "Transfer complete")
}

func (c *ftpConn) stor(name string) {
	c.f.mu.Lock()
	cut := c.f.cutStor
	c.f.cutStor = 0
	c.f.mu.Unlock()
	conn, ok := c.openData()
	if !ok {
		return
	}
	var data []byte
	var err error
	if cut > 0 {
		buf := make([]byte, cut)
		n, _ := io.ReadFull(conn, buf)
		data = buf[:n]
		if tcp, ok := conn.(*tls.Conn); ok {
			tcp.NetConn().Close()
		} else {
			conn.Close()
		}
		c.f.mu.Lock()
		c.f.files[name] = data
		c.f.mu.Unlock()
		c.reply(426, "Connection closed; transfer aborted")
		return
	}
	data, err = io.ReadAll(conn)
	conn.Close()
	if err != nil {
		c.reply(426, "Transfer aborted")
		return
	}
	c.f.mu.Lock()
	c.f.files[name] = data
	c.f.mu.Unlock()
	c.reply(226, "Transfer complete")
}
