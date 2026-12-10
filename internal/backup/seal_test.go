package backup

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"testing"
)

const testKey = "0123456789abcdef0123456789abcdef-test"

func sealBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := Seal(&out, bytes.NewReader(data), testKey); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

func TestSealRoundTrip(t *testing.T) {
	for _, size := range []int{0, 1, 1 << 20, 3<<20 + 1<<19} {
		data := randomBytes(size)
		var out bytes.Buffer
		if err := Unseal(&out, bytes.NewReader(sealBytes(t, data)), testKey); err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if !bytes.Equal(out.Bytes(), data) {
			t.Fatalf("size %d: round trip differs", size)
		}
	}
}

func TestSealRejectsShortKey(t *testing.T) {
	if err := Seal(&bytes.Buffer{}, bytes.NewReader(nil), "short"); err == nil {
		t.Fatal("short key accepted")
	}
}

// chunks splits a sealed stream into its header and chunk records.
func chunks(sealed []byte) ([]byte, [][]byte) {
	header := sealed[:headerSize]
	var records [][]byte
	for rest := sealed[headerSize:]; len(rest) > 0; {
		n := binary.BigEndian.Uint32(rest[:4])
		records = append(records, rest[:4+n])
		rest = rest[4+n:]
	}
	return header, records
}

func TestUnsealDetectsDamage(t *testing.T) {
	// Random data does not compress, so it spans several chunks.
	sealed := sealBytes(t, randomBytes(3<<20))
	header, records := chunks(sealed)
	if len(records) < 3 {
		t.Fatalf("expected several chunks, got %d", len(records))
	}
	cases := map[string][]byte{
		"truncated": bytes.Join(append([][]byte{header}, records[:len(records)-1]...), nil),
		"swapped":   bytes.Join(append([][]byte{header, records[1], records[0]}, records[2:]...), nil),
		"flipped salt": func() []byte {
			c := append([]byte(nil), sealed...)
			c[len(magic)+2] ^= 1
			return c
		}(),
		"trailing": append(append([]byte(nil), sealed...), records[0]...),
	}
	for name, damaged := range cases {
		if err := Unseal(&bytes.Buffer{}, bytes.NewReader(damaged), testKey); err == nil {
			t.Errorf("%s: damage not detected", name)
		}
	}
	if err := Unseal(&bytes.Buffer{}, bytes.NewReader(sealed), testKey+"x"); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("wrong key: %v", err)
	}
}

func TestUnsealRejectsHostileLengths(t *testing.T) {
	sealed := sealBytes(t, []byte("hello"))
	iter := append([]byte(nil), sealed...)
	binary.BigEndian.PutUint32(iter[len(magic)+saltSize:], 4_000_000_000)
	if err := Unseal(&bytes.Buffer{}, bytes.NewReader(iter), testKey); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("huge iterations: %v", err)
	}
	long := append([]byte(nil), sealed[:headerSize]...)
	long = binary.BigEndian.AppendUint32(long, 0xFFFFFFF0)
	if err := Unseal(&bytes.Buffer{}, bytes.NewReader(long), testKey); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("huge chunk: %v", err)
	}
}

func TestSealIsFreshEachTime(t *testing.T) {
	a, b := sealBytes(t, []byte("same")), sealBytes(t, []byte("same"))
	if bytes.Equal(a[:headerSize], b[:headerSize]) || bytes.Equal(a, b) {
		t.Fatal("two seals share salt or nonce prefix")
	}
}
