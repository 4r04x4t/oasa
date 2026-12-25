package destination_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/destination/destinationtest"
)

func newFTP(t *testing.T, fake *destinationtest.FakeFTP, mutate func(*destination.FTPConfig)) *destination.FTP {
	t.Helper()
	o := fake.Options()
	c := destination.FTPConfig{URL: "ftp://" + fake.Addr + "/archive/oasa", User: o.User, Password: o.Password, TLS: "none"}
	if o.TLS {
		c.TLS, c.RootCAs = "explicit", fake.CertPool()
	}
	if mutate != nil {
		mutate(&c)
	}
	f, err := destination.NewFTP(c)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func commandIndex(commands []string, prefix string) int {
	for i, c := range commands {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func TestFTPExplicitTLSRoundTrip(t *testing.T) {
	fake := destinationtest.NewFTP(t, destinationtest.FTPOptions{TLS: true, RequireTLS: true, RequireSessionReuse: true})
	ftp := newFTP(t, fake, nil)
	ctx := context.Background()
	data := bytes.Repeat([]byte("flac "), 5000)
	path, want := writeFile(t, data)
	var part string
	if _, err := ftp.Put(ctx, "daily/test/2026/test-20260301.flac", path, want, func(s destination.MultipartState) error {
		part = s.UploadID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := fake.Files()["archive/oasa/daily/test/2026/test-20260301.flac"]; !bytes.Equal(got, data) {
		t.Fatalf("stored %d bytes; files %v", len(got), len(fake.Files()))
	}
	commands := fake.Commands()
	order := []string{"AUTH TLS", "USER", "PASS", "PBSZ 0", "PROT P", "TYPE I", "MKD archive", "MKD archive/oasa/daily/test/2026",
		"EPSV", "STOR archive/oasa/daily/test/2026/" + part, "SIZE archive/oasa/daily/test/2026/" + part, "RNFR", "RNTO"}
	last := -1
	for _, want := range order {
		i := commandIndex(commands[last+1:], want)
		if i < 0 {
			t.Fatalf("missing %q after position %d in %v", want, last, commands)
		}
		last += i + 1
	}
	if !strings.HasPrefix(part, ".oasa-") || !strings.HasSuffix(part, ".part") {
		t.Fatalf("temporary name %q", part)
	}
	for _, resumed := range fake.Resumed() {
		if !resumed {
			t.Fatal("a data connection did not reuse the TLS session")
		}
	}
	if grade, ok, err := destination.Verify(ctx, ftp, "daily/test/2026/test-20260301.flac", want, ""); !ok || err != nil || grade != "size" {
		t.Fatalf("size verify %s %v %v", grade, ok, err)
	}
	download := newFTP(t, fake, func(c *destination.FTPConfig) { c.Verify = "download" })
	if grade, ok, err := destination.Verify(ctx, download, "daily/test/2026/test-20260301.flac", want, ""); !ok || err != nil || grade != "download" {
		t.Fatalf("download verify %s %v %v", grade, ok, err)
	}
	objects, next, err := ftp.List(ctx, "daily/test/2026", "", 10)
	if err != nil || next != "" || len(objects) != 1 || objects[0].Key != "daily/test/2026/test-20260301.flac" || objects[0].Size != want.Size {
		t.Fatalf("list %+v %v", objects, err)
	}
	if err := ftp.Delete(ctx, "daily/test/2026/test-20260301.flac"); err != nil {
		t.Fatal(err)
	}
	if err := ftp.Delete(ctx, "daily/test/2026/test-20260301.flac"); err != nil {
		t.Fatalf("deleting a missing file: %v", err)
	}
	if _, err := ftp.Stat(ctx, "daily/test/2026/test-20260301.flac"); !errors.Is(err, destination.ErrNotFound) {
		t.Fatalf("stat after delete: %v", err)
	}
	if info := ftp.Info(); !info.Encrypted || info.Warning != "" || info.Grade != "size" {
		t.Fatalf("info %+v", info)
	}
}

func TestFTPPassiveIgnoresAddressAndPins(t *testing.T) {
	fake := destinationtest.NewFTP(t, destinationtest.FTPOptions{TLS: true, NoEPSV: true, PASVAddress: "10.9.9.9"})
	ctx := context.Background()
	data := []byte("pinned audio")
	path, want := writeFile(t, data)
	pinned := newFTP(t, fake, func(c *destination.FTPConfig) { c.RootCAs, c.CertSHA256 = nil, fake.CertSHA256() })
	if _, err := pinned.Put(ctx, "a.mp3", path, want, nil); err != nil {
		t.Fatalf("PASV with a bogus address or pin: %v", err)
	}
	if commandIndex(fake.Commands(), "PASV") < 0 {
		t.Fatal("PASV not used")
	}
	const badCertificate = "The FTP server's certificate cannot be verified"
	wrongPin := newFTP(t, fake, func(c *destination.FTPConfig) { c.RootCAs, c.CertSHA256 = nil, strings.Repeat("ab", 32) })
	if _, err := wrongPin.Stat(ctx, "a.mp3"); !destination.Permanent(err) || destination.Message(err) != badCertificate {
		t.Fatalf("a wrong pin: %v", err)
	}
	untrusted := newFTP(t, fake, func(c *destination.FTPConfig) { c.RootCAs = nil })
	if _, err := untrusted.Stat(ctx, "a.mp3"); !destination.Permanent(err) || destination.Message(err) != badCertificate {
		t.Fatalf("an untrusted certificate: %v", err)
	}
}

func TestFTPNoDowngradeAndErrors(t *testing.T) {
	ctx := context.Background()
	path, want := writeFile(t, []byte("x audio"))
	noAuth := destinationtest.NewFTP(t, destinationtest.FTPOptions{NoAUTH: true})
	client := newFTP(t, noAuth, func(c *destination.FTPConfig) { c.TLS = "explicit" })
	if _, err := client.Put(ctx, "a.mp3", path, want, nil); err == nil || !destination.Permanent(err) {
		t.Fatalf("plain fallback: %v", err)
	}
	if commandIndex(noAuth.Commands(), "USER") >= 0 {
		t.Fatal("the user name was sent without TLS")
	}
	plain := newFTP(t, noAuth, nil)
	if _, err := plain.Put(ctx, "a.mp3", path, want, nil); err != nil {
		t.Fatal(err)
	}
	if info := plain.Info(); info.Encrypted || info.Warning != "Plain FTP sends the password and the audio unencrypted" {
		t.Fatalf("plain info %+v", info)
	}
	badLogin := newFTP(t, noAuth, func(c *destination.FTPConfig) { c.Password = "wrong" })
	if _, err := badLogin.Stat(ctx, "a.mp3"); !destination.Permanent(err) || destination.Message(err) != "The FTP server rejected the login" {
		t.Fatalf("530: %v", err)
	}
	noSize := destinationtest.NewFTP(t, destinationtest.FTPOptions{NoSIZE: true})
	if _, err := newFTP(t, noSize, nil).Stat(ctx, "a.mp3"); destination.Message(err) != "The FTP server does not report file sizes; use download verification" {
		t.Fatalf("no SIZE: %v", err)
	}
	cut := destinationtest.NewFTP(t, destinationtest.FTPOptions{})
	cutClient := newFTP(t, cut, nil)
	big, bigWant := writeFile(t, bytes.Repeat([]byte("y"), 200000))
	cut.CutStorAfter(1000)
	var part string
	if _, err := cutClient.Put(ctx, "cut.mp3", big, bigWant, func(s destination.MultipartState) error { part = s.UploadID; return nil }); err == nil {
		t.Fatal("cut upload succeeded")
	}
	if err := cutClient.Abort(ctx, "cut.mp3", part); err != nil {
		t.Fatal(err)
	}
	for name := range cut.Files() {
		t.Fatalf("file left after abort: %s", name)
	}
	// The client sends QUIT without waiting for the reply, so the fake may
	// log it after Abort has returned.
	for i := 0; i < 100; i++ {
		if commands := cut.Commands(); len(commands) > 0 && commands[len(commands)-1] == "QUIT" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	before := len(cut.Commands())
	if _, err := cutClient.Stat(ctx, "bad\r\nDELE x"); err == nil {
		t.Fatal("a key with CR/LF was accepted")
	}
	if len(cut.Commands()) != before {
		t.Fatal("commands were sent for an invalid key")
	}
}

// A server that restarts between AUTH TLS and the end of the handshake has
// not shown a wrong certificate; the copy has to be tried again.
func TestFTPConnectionLostInTLSHandshakeIsNotPermanent(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				io.WriteString(conn, "220 ready\r\n")
				if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, "AUTH TLS") {
					return
				}
				io.WriteString(conn, "234 go ahead\r\n")
			}()
		}
	}()
	path, want := writeFile(t, []byte("audio"))
	for _, pin := range []string{"", strings.Repeat("ab", 32)} {
		ftp, err := destination.NewFTP(destination.FTPConfig{URL: "ftp://" + listener.Addr().String() + "/oasa", User: "u", Password: "p",
			TLS: "explicit", Verify: "size", CertSHA256: pin})
		if err != nil {
			t.Fatal(err)
		}
		_, err = ftp.Put(context.Background(), "a.mp3", path, want, nil)
		if err == nil || destination.Permanent(err) {
			t.Fatalf("a connection lost before the certificate was seen is reported as %q (permanent %v): %v", destination.Message(err), destination.Permanent(err), err)
		}
	}
}
