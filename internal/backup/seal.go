// Package backup makes encrypted online snapshots of the OASA database and
// restores them. It uses the standard library only.
package backup

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// MinKeyLength is the shortest accepted backup passphrase.
const MinKeyLength = 32

// ErrWrongKey is returned when a backup cannot be authenticated: the key is
// wrong, or the backup is damaged, truncated or tampered with.
var ErrWrongKey = errors.New("the backup key is wrong or the backup is damaged")

const (
	magic         = "OASABK01"
	saltSize      = 16
	prefixSize    = 8
	headerSize    = len(magic) + saltSize + 4 + prefixSize
	iterations    = 600000
	maxIterations = 10_000_000
	chunkSize     = 1 << 20
	maxCipherLen  = chunkSize + 16
)

func deriveAEAD(passphrase string, salt []byte, iter int) (cipher.AEAD, error) {
	key, err := pbkdf2.Key(sha256.New, passphrase, salt, iter, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func nonce(prefix []byte, counter uint32) []byte {
	n := make([]byte, 12)
	copy(n, prefix)
	binary.BigEndian.PutUint32(n[8:], counter)
	return n
}

func aad(header []byte, final bool) []byte {
	a := make([]byte, len(header)+1)
	copy(a, header)
	if final {
		a[len(header)] = 1
	}
	return a
}

// chunkWriter encrypts what is written to it in chunks of at most 1 MiB.
type chunkWriter struct {
	dst     io.Writer
	aead    cipher.AEAD
	header  []byte
	prefix  []byte
	counter uint32
	buf     []byte
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		// A full chunk is only sealed once more data follows, so the last
		// chunk always carries the final flag.
		if len(c.buf) == chunkSize {
			if err := c.flush(false); err != nil {
				return written, err
			}
		}
		n := min(chunkSize-len(c.buf), len(p))
		c.buf = append(c.buf, p[:n]...)
		p = p[n:]
		written += n
	}
	return written, nil
}

func (c *chunkWriter) flush(final bool) error {
	if c.counter == ^uint32(0) {
		return errors.New("backup too large")
	}
	sealed := c.aead.Seal(nil, nonce(c.prefix, c.counter), c.buf, aad(c.header, final))
	c.counter++
	c.buf = c.buf[:0]
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(sealed)))
	if _, err := c.dst.Write(length[:]); err != nil {
		return err
	}
	_, err := c.dst.Write(sealed)
	return err
}

// Seal writes src gzip-compressed and encrypted with a key derived from
// passphrase.
func Seal(dst io.Writer, src io.Reader, passphrase string) error {
	if len(passphrase) < MinKeyLength {
		return fmt.Errorf("the backup key must have at least %d characters", MinKeyLength)
	}
	header := make([]byte, headerSize)
	copy(header, magic)
	if _, err := rand.Read(header[len(magic) : len(magic)+saltSize]); err != nil {
		return err
	}
	binary.BigEndian.PutUint32(header[len(magic)+saltSize:], iterations)
	if _, err := rand.Read(header[len(magic)+saltSize+4:]); err != nil {
		return err
	}
	aead, err := deriveAEAD(passphrase, header[len(magic):len(magic)+saltSize], iterations)
	if err != nil {
		return err
	}
	if _, err := dst.Write(header); err != nil {
		return err
	}
	cw := &chunkWriter{dst: dst, aead: aead, header: header, prefix: header[len(magic)+saltSize+4:], buf: make([]byte, 0, chunkSize)}
	zw, err := gzip.NewWriterLevel(cw, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if _, err := io.Copy(zw, src); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return cw.flush(true)
}

// chunkReader decrypts chunks and checks that the stream ends with the
// final chunk.
type chunkReader struct {
	src     io.Reader
	aead    cipher.AEAD
	header  []byte
	prefix  []byte
	counter uint32
	plain   []byte
	done    bool
	next    []byte
}

func (c *chunkReader) readChunk() ([]byte, error) {
	var length [4]byte
	if _, err := io.ReadFull(c.src, length[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, ErrWrongKey
	}
	n := binary.BigEndian.Uint32(length[:])
	if n < 16 || n > maxCipherLen {
		return nil, ErrWrongKey
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(c.src, data); err != nil {
		return nil, ErrWrongKey
	}
	return data, nil
}

func (c *chunkReader) Read(p []byte) (int, error) {
	for len(c.plain) == 0 {
		if c.done {
			return 0, io.EOF
		}
		current := c.next
		if current == nil {
			var err error
			if current, err = c.readChunk(); err != nil {
				// A stream without a final chunk is truncated.
				return 0, ErrWrongKey
			}
		}
		following, err := c.readChunk()
		final := errors.Is(err, io.EOF)
		if err != nil && !final {
			return 0, err
		}
		plain, err := c.aead.Open(nil, nonce(c.prefix, c.counter), current, aad(c.header, final))
		if err != nil {
			return 0, ErrWrongKey
		}
		c.counter++
		c.plain, c.next, c.done = plain, following, final
	}
	n := copy(p, c.plain)
	c.plain = c.plain[n:]
	return n, nil
}

// Unseal decrypts and decompresses a sealed backup into dst.
func Unseal(dst io.Writer, src io.Reader, passphrase string) error {
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(src, header); err != nil || !bytes.Equal(header[:len(magic)], []byte(magic)) {
		return ErrWrongKey
	}
	iter := binary.BigEndian.Uint32(header[len(magic)+saltSize:])
	if iter < 1000 || iter > maxIterations {
		return ErrWrongKey
	}
	aead, err := deriveAEAD(passphrase, header[len(magic):len(magic)+saltSize], int(iter))
	if err != nil {
		return err
	}
	cr := &chunkReader{src: src, aead: aead, header: header, prefix: header[len(magic)+saltSize+4:]}
	zr, err := gzip.NewReader(cr)
	if err != nil {
		if errors.Is(err, ErrWrongKey) {
			return ErrWrongKey
		}
		return fmt.Errorf("the backup is damaged: %w", err)
	}
	if _, err := io.Copy(dst, zr); err != nil {
		if errors.Is(err, ErrWrongKey) {
			return ErrWrongKey
		}
		return fmt.Errorf("the backup is damaged: %w", err)
	}
	if err := zr.Close(); err != nil {
		return fmt.Errorf("the backup is damaged: %w", err)
	}
	// Everything after the final chunk must be absent.
	if _, err := io.ReadFull(cr, make([]byte, 1)); !errors.Is(err, io.EOF) {
		return ErrWrongKey
	}
	return nil
}
