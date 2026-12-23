package metadata

import (
	"bytes"
	"encoding/binary"
	"testing"
	"unicode/utf16"
)

func synchsafeBytes(n int) []byte {
	return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
}

type id3Frame struct {
	id   string
	data []byte
}

// buildID3 makes a tag of the given version; extended adds an extended
// header and footer adds a v2.4 footer.
func buildID3(version byte, extended, footer bool, frames ...id3Frame) []byte {
	var body bytes.Buffer
	if extended {
		if version == 4 {
			body.Write(synchsafeBytes(6))
			body.Write([]byte{1, 0})
		} else {
			body.Write([]byte{0, 0, 0, 6})
			body.Write(make([]byte, 6))
		}
	}
	for _, f := range frames {
		body.WriteString(f.id)
		if version == 4 {
			body.Write(synchsafeBytes(len(f.data)))
		} else {
			var size [4]byte
			binary.BigEndian.PutUint32(size[:], uint32(len(f.data)))
			body.Write(size[:])
		}
		body.Write([]byte{0, 0})
		body.Write(f.data)
	}
	body.Write(make([]byte, 4)) // padding
	flags := byte(0)
	if extended {
		flags |= 0x40
	}
	if footer {
		flags |= 0x10
	}
	tag := append([]byte{'I', 'D', '3', version, 0, flags}, synchsafeBytes(body.Len())...)
	tag = append(tag, body.Bytes()...)
	if footer {
		tag = append(tag, append([]byte{'3', 'D', 'I', version, 0, flags}, synchsafeBytes(body.Len())...)...)
	}
	return tag
}

func latin1Text(s string) []byte { return append([]byte{0}, []byte(s)...) }

func utf8Text(s string) []byte { return append([]byte{3}, []byte(s)...) }

func utf16BOMText(s string) []byte {
	out := []byte{1, 0xff, 0xfe}
	for _, u := range utf16.Encode([]rune(s)) {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

func TestParseID3(t *testing.T) {
	frames, size, err := ParseID3(buildID3(3, false, false, id3Frame{"TIT2", latin1Text("Caf\xe9 song")}))
	if err != nil || frames["TIT2"] != "Café song" || size == 0 {
		t.Fatalf("v2.3 latin-1: %v %v", frames, err)
	}
	tag := buildID3(4, true, true,
		id3Frame{"TIT2", utf8Text("Árvíztűrő")},
		id3Frame{"TPE1", utf16BOMText("Előadó")},
		id3Frame{"TXXX", append(utf8Text("programme\x00"), []byte("Morning show")...)},
		id3Frame{"PRIV", []byte("com.apple.streaming.transportStreamTimestamp\x00\x00\x00\x00\x00\x00\x00\x00\x01")})
	frames, size, err = ParseID3(tag)
	if err != nil || size != len(tag) || frames["TIT2"] != "Árvíztűrő" || frames["TPE1"] != "Előadó" || frames["TXXX:programme"] != "Morning show" {
		t.Fatalf("v2.4: %v %d/%d %v", frames, size, len(tag), err)
	}
	frames, _, err = ParseID3(buildID3(3, true, false, id3Frame{"TIT2", latin1Text("x")}))
	if err != nil || frames["TIT2"] != "x" {
		t.Fatalf("v2.3 extended header: %v %v", frames, err)
	}
	// A truncated buffer reports the full size.
	if _, size, err := ParseID3(tag[:20]); err != ErrID3Short || size != len(tag) {
		t.Fatalf("short: %d %v", size, err)
	}
	// Broken length fields return errors without panicking.
	broken := append([]byte(nil), tag...)
	broken[20] = 0x7f // the first frame size, beyond the tag
	if _, _, err := ParseID3(broken); err == nil {
		t.Fatal("oversized frame accepted")
	}
	for _, bad := range [][]byte{nil, []byte("ID3"), {'I', 'D', '3', 4, 0, 0, 0x80, 0, 0, 0}, {'I', 'D', '3', 2, 0, 0, 0, 0, 0, 0}} {
		if _, _, err := ParseID3(bad); err == nil {
			t.Errorf("accepted %x", bad)
		}
	}
	if _, _, err := ParseID3(append([]byte{'I', 'D', '3', 4, 0, 0x80}, synchsafeBytes(10)...)); err == nil {
		t.Error("unsynchronisation accepted")
	}
}

func FuzzParseID3(f *testing.F) {
	f.Add(buildID3(3, false, false, id3Frame{"TIT2", latin1Text("a")}))
	f.Add(buildID3(4, true, true, id3Frame{"TXXX", utf16BOMText("d\x00v")}, id3Frame{"TPE1", utf16BOMText("x")}))
	f.Add([]byte("ID3\x04\x00\x40\x00\x00\x00\x10\x00\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		frames, _, _ := ParseID3(data)
		if len(frames) > maxID3Frames {
			t.Fatalf("%d frames", len(frames))
		}
		_ = TSID3(data)
	})
}

// tsPacket builds one 188-byte packet.
func tsPacket(pid int, unitStart bool, payload []byte) []byte {
	p := make([]byte, 188)
	p[0] = 0x47
	p[1] = byte(pid >> 8 & 0x1f)
	if unitStart {
		p[1] |= 0x40
	}
	p[2] = byte(pid)
	if len(payload) >= 184 {
		p[3] = 0x10
		copy(p[4:], payload[:184])
		return p
	}
	// Adaptation field stuffing so the payload ends the packet.
	stuffing := 184 - len(payload)
	p[3] = 0x30
	p[4] = byte(stuffing - 1)
	if stuffing > 1 {
		p[5] = 0
		for i := 6; i < 4+stuffing; i++ {
			p[i] = 0xff
		}
	}
	copy(p[4+stuffing:], payload)
	return p
}

func psi(tableID byte, body []byte) []byte {
	length := len(body) + 5 + 4
	section := []byte{tableID, byte(0xb0 | length>>8), byte(length), 0, 1, 0xc1, 0, 0}
	section = append(section, body...)
	section = append(section, 0, 0, 0, 0) // CRC (not checked)
	return append([]byte{0}, section...)
}

func TestTSID3(t *testing.T) {
	tag := buildID3(4, false, false, id3Frame{"TXXX", append(utf8Text("programme\x00"), []byte("News")...)},
		id3Frame{"TIT2", utf8Text(string(bytes.Repeat([]byte("t"), 250)))})
	pes := append([]byte{0, 0, 1, 0xbd, byte((len(tag) + 3) >> 8), byte(len(tag) + 3), 0x84, 0x80, 0}, tag...)
	pat := psi(0, []byte{0, 1, 0xe1, 0x00})                                                          // program 1 → PMT PID 0x100
	pmt := psi(2, []byte{0xe1, 0x01, 0xf0, 0, 0x0f, 0xe1, 0x01, 0xf0, 0, 0x15, 0xe1, 0x02, 0xf0, 0}) // AAC on 0x101, ID3 on 0x102
	var ts []byte
	ts = append(ts, tsPacket(0, true, pat)...)
	ts = append(ts, tsPacket(0x100, true, pmt)...)
	ts = append(ts, tsPacket(0x101, true, bytes.Repeat([]byte{0xaa}, 184))...)
	ts = append(ts, tsPacket(0x102, true, pes[:184])...)
	ts = append(ts, tsPacket(0x102, false, pes[184:])...)
	tags := TSID3(ts)
	if len(tags) != 1 {
		t.Fatalf("got %d tags", len(tags))
	}
	frames, _, err := ParseID3(tags[0])
	if err != nil || frames["TXXX:programme"] != "News" {
		t.Fatalf("frames %v %v", frames, err)
	}
	// Without a metadata stream in the PMT there are no tags.
	noMeta := psi(2, []byte{0xe1, 0x01, 0xf0, 0, 0x0f, 0xe1, 0x01, 0xf0, 0})
	plain := append(append(tsPacket(0, true, pat), tsPacket(0x100, true, noMeta)...), tsPacket(0x102, true, pes[:184])...)
	if tags := TSID3(plain); len(tags) != 0 {
		t.Fatalf("tags without a metadata PID: %d", len(tags))
	}
}

// ID3 text follows the documented rule of every other source: UTF-8 when it
// is valid, else Windows-1252, whatever single-byte encoding the tag claims.
func TestID3TextUsesTheTitleDecodingRules(t *testing.T) {
	for _, test := range []struct{ name, text, want string }{
		{"Windows-1252 punctuation in a Latin-1 frame", "\x00Don\x92t Stop \x96 Live", "Don’t Stop – Live"},
		{"UTF-8 in a Latin-1 frame", "\x00Kárpátia", "Kárpátia"},
		{"Latin-1 in a UTF-8 frame", "\x03K\xe1rp\xe1tia", "Kárpátia"},
		{"Latin-1 in a Latin-1 frame", "\x00K\xe1rp\xe1tia", "Kárpátia"},
		{"UTF-8 in a UTF-8 frame", "\x03Kárpátia", "Kárpátia"},
	} {
		frames, _, err := ParseID3(buildID3(4, false, false, id3Frame{"TIT2", []byte(test.text)}))
		if err != nil {
			t.Fatal(err)
		}
		if frames["TIT2"] != test.want {
			t.Errorf("%s: %q, want %q", test.name, frames["TIT2"], test.want)
		}
	}
}

// A frame that declares UTF-8 loses only the character that was cut, also
// when it is the only accented one or more text follows it.
func TestID3TextCutInsideACharacterStaysUTF8(t *testing.T) {
	for _, test := range []struct{ name, text, want string }{
		{"the only accented letter", "\x03Omega - Gy\xc3", "Omega - Gy"},
		{"the only accented letter, padded", "\x03Omega - Gy\xc3  ", "Omega - Gy"},
		{"two bytes of an apostrophe", "\x03Don\xe2\x80", "Don"},
		{"padded with a space", "\x03Gyöngyhaj\xc3 ", "Gyöngyhaj"},
		{"followed by a title", "\x03Magyar Rádi\xc3 - Tűz", "Magyar Rádi - Tűz"},
		{"at the end", "\x03Gyöngyhaj\xc3", "Gyöngyhaj"},
		// Latin-1 under the wrong label still keeps its last letter.
		{"Latin-1 with one accented letter", "\x03Beyonc\xe9", "Beyoncé"},
		{"Latin-1 with one accented capital", "\x03BEYONC\xc9", "BEYONCÉ"},
	} {
		frames, _, err := ParseID3(buildID3(4, false, false, id3Frame{"TIT2", []byte(test.text)}))
		if err != nil {
			t.Fatal(err)
		}
		if frames["TIT2"] != test.want {
			t.Errorf("%s: %q, want %q", test.name, frames["TIT2"], test.want)
		}
	}
}
