package metadata

import (
	"bytes"
	"context"
	"encoding/binary"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// icyServer serves one ICY block: audio bytes, then a metadata block.
func icyServer(t *testing.T, bitrate string, audio int, meta string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("icy-metaint", strconv.Itoa(audio))
		if bitrate != "" {
			w.Header().Set("icy-br", bitrate)
		}
		_, _ = w.Write(icyBlock(string(make([]byte, audio)), meta))
	}))
	t.Cleanup(server.Close)
	return server
}

func syncsafe(n int) []byte {
	return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
}

// id3Tag builds an ID3v2.4 tag with UTF-8 text frames.
func id3Tag(frames map[string]string) []byte {
	var body []byte
	for _, id := range []string{"TPE1", "TIT2", "TALB"} {
		value, ok := frames[id]
		if !ok {
			continue
		}
		data := append([]byte{3}, value...)
		body = append(body, id...)
		body = append(body, syncsafe(len(data))...)
		body = append(body, 0, 0)
		body = append(body, data...)
	}
	if url, ok := frames["WXXX"]; ok {
		data := append([]byte{3, 0}, url...)
		body = append(body, "WXXX"...)
		body = append(body, syncsafe(len(data))...)
		body = append(body, 0, 0)
		body = append(body, data...)
	}
	tag := append([]byte{'I', 'D', '3', 4, 0, 0}, syncsafe(len(body))...)
	return append(tag, body...)
}

// mpegNoise is MP3-like filler: frame sync bytes and random data that
// never contains "ID3".
func mpegNoise(r *rand.Rand, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(r.Intn(256))
		if i >= 2 && out[i-2] == 'I' && out[i-1] == 'D' && out[i] == '3' {
			out[i] = '4'
		}
	}
	if n >= 2 {
		out[0], out[1] = 0xff, 0xfb
	}
	return out
}

func TestID3ScannerFindsTagsAcrossChunks(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	var stream []byte
	stream = append(stream, mpegNoise(r, 5000)...)
	stream = append(stream, id3Tag(map[string]string{"TPE1": "Ákos", "TIT2": "Ilyenek voltunk", "WXXX": "http://x.example/i"})...)
	stream = append(stream, mpegNoise(r, 7000)...)
	stream = append(stream, []byte("ID3\x04\x00\x00\x7f\x7f\x7f\x7f")...) // claims 256 MiB: rejected
	stream = append(stream, mpegNoise(r, 3000)...)
	stream = append(stream, id3Tag(map[string]string{"TPE1": "Second", "TIT2": "Tag"})...)
	for _, chunk := range []int{1, 7, 13, 4096, len(stream)} {
		var s ID3Scanner
		var got []map[string]string
		for i := 0; i < len(stream); i += chunk {
			end := min(i+chunk, len(stream))
			s.Feed(stream[i:end], func(f map[string]string) { got = append(got, f) })
			if s.Buffered() > MaxID3Size+64 {
				t.Fatalf("buffered %d", s.Buffered())
			}
		}
		if len(got) != 2 || got[0]["TPE1"] != "Ákos" || got[0]["TIT2"] != "Ilyenek voltunk" || got[0]["WXXX"] != "http://x.example/i" ||
			got[1]["TIT2"] != "Tag" {
			t.Fatalf("chunk %d: %v", chunk, got)
		}
	}
}

func FuzzID3Scanner(f *testing.F) {
	f.Add([]byte("ID3\x04\x00\x00\x00\x00\x00\x10TIT2\x00\x00\x00\x02\x00\x00\x03A"), 3)
	f.Add(append([]byte{0xff, 0xfb, 0x90, 0}, id3Tag(map[string]string{"TIT2": "x"})...), 1)
	f.Add([]byte("ID3\x03\x00\x00\x00\x00\x7f\x7fTIT2"), 2)
	f.Add([]byte("IDID3ID3\x04\x00\x40\x00\x00\x00\x0a"), 5)
	f.Fuzz(func(t *testing.T, data []byte, chunk int) {
		if chunk < 1 {
			chunk = 1
		}
		var s ID3Scanner
		for i := 0; i < len(data); i += chunk {
			s.Feed(data[i:min(i+chunk, len(data))], func(map[string]string) {})
			if s.Buffered() > MaxID3Size+64 {
				t.Fatalf("buffered %d", s.Buffered())
			}
		}
	})
}

// oggPage builds one Ogg page holding whole packets.
func oggPage(serial uint32, flags byte, packets ...[]byte) []byte {
	var laces, body []byte
	for _, p := range packets {
		n := len(p)
		for n >= 255 {
			laces = append(laces, 255)
			n -= 255
		}
		laces = append(laces, byte(n))
		body = append(body, p...)
	}
	page := []byte("OggS")
	page = append(page, 0, flags)
	page = append(page, make([]byte, 8)...)
	page = binary.LittleEndian.AppendUint32(page, serial)
	page = append(page, make([]byte, 8)...) // sequence and (unchecked) CRC
	page = append(page, byte(len(laces)))
	page = append(page, laces...)
	return append(page, body...)
}

func vorbisComments(fields ...string) []byte {
	out := binary.LittleEndian.AppendUint32(nil, 4)
	out = append(out, "oasa"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(fields)))
	for _, f := range fields {
		out = binary.LittleEndian.AppendUint32(out, uint32(len(f)))
		out = append(out, f...)
	}
	return out
}

func chainedOgg() []byte {
	var stream []byte
	for i, title := range []string{"First", "Második"} {
		serial := uint32(100 + i)
		stream = append(stream, oggPage(serial, 0x02, []byte("\x01vorbis....identification"))...)
		comment := append([]byte("\x03vorbis"), vorbisComments("ARTIST=Artist", "TITLE="+title)...)
		stream = append(stream, oggPage(serial, 0, comment, []byte("\x05vorbis setup"))...)
		stream = append(stream, oggPage(serial, 0, bytes.Repeat([]byte{0x55}, 3000))...)
		stream = append(stream, oggPage(serial, 0x04, bytes.Repeat([]byte{0x66}, 100))...)
	}
	// An Ogg FLAC chain: mapping header, then a VORBIS_COMMENT block.
	stream = append(stream, oggPage(7, 0x02, []byte("\x7fFLAC\x01\x00\x00\x01fLaC\x00\x00\x00\x22"))...)
	block := vorbisComments("title=Hi-Fi", "artist=Danubius")
	header := []byte{0x84, byte(len(block) >> 16), byte(len(block) >> 8), byte(len(block))}
	stream = append(stream, oggPage(7, 0, append(header, block...))...)
	return stream
}

func TestReadOggChainedComments(t *testing.T) {
	var got []OggComments
	err := ReadOgg(bytes.NewReader(chainedOgg()), func(c OggComments) error { got = append(got, c); return nil })
	if err == nil || len(got) != 3 || got[0].Title != "First" || got[1].Title != "Második" || got[2] != (OggComments{Artist: "Danubius", Title: "Hi-Fi"}) {
		t.Fatalf("comments %+v, err %v", got, err)
	}
}

// A real Ogg FLAC file made by FFmpeg carries its title in a
// VORBIS_COMMENT block.
func TestReadOggFFmpegFLAC(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-c:a", "flac", "-metadata", "title=Szép napot", "-metadata", "artist=Teszt", "-f", "ogg", "pipe:1").Output()
	if err != nil {
		t.Skipf("ffmpeg cannot write Ogg FLAC: %v", err)
	}
	var got []OggComments
	_ = ReadOgg(bytes.NewReader(out), func(c OggComments) error { got = append(got, c); return nil })
	if len(got) != 1 || got[0].Title != "Szép napot" || got[0].Artist != "Teszt" {
		t.Fatalf("comments %+v", got)
	}
}

func trackerRows(t *testing.T, server *httptest.Server) ([]storedRow, []string) {
	t.Helper()
	db := dynamicsDB(t)
	tracker, err := NewTracker(db, 1, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	tracker.AllowPrivate = true // the test server is on loopback
	var sources []string
	tracker.OnSource = func(s string) { sources = append(sources, s) }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = tracker.readOnce(ctx)
	return storedRows(t, db), sources
}

func TestTrackerReadsInBandID3WithoutICY(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	var stream []byte
	stream = append(stream, mpegNoise(r, 20000)...)
	stream = append(stream, id3Tag(map[string]string{"TPE1": "Triton", "TIT2": "In-band"})...)
	stream = append(stream, mpegNoise(r, 20000)...)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(stream)
	}))
	defer server.Close()
	rows, sources := trackerRows(t, server)
	if len(rows) != 1 || rows[0].raw != "Triton - In-band" || len(sources) != 1 || sources[0] != SourceID3 {
		t.Fatalf("rows %+v sources %v", rows, sources)
	}
}

func TestTrackerReadsOggCommentsWithoutICY(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/ogg")
		_, _ = w.Write(chainedOgg())
	}))
	defer server.Close()
	rows, sources := trackerRows(t, server)
	if len(rows) != 3 || rows[0].raw != "Artist - First" || rows[2].raw != "Danubius - Hi-Fi" || sources[0] != SourceOgg {
		t.Fatalf("rows %+v sources %v", rows, sources)
	}
}

func TestTrackerSplitsOggFLACTitleWithoutArtist(t *testing.T) {
	stream := oggPage(7, 0x02, []byte("\x7fFLAC\x01\x00\x00\x01fLaC\x00\x00\x00\x22"))
	block := vorbisComments("TITLE=Lady Gaga - Alejandro")
	header := []byte{0x84, byte(len(block) >> 16), byte(len(block) >> 8), byte(len(block))}
	stream = append(stream, oggPage(7, 0, append(header, block...))...)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/ogg")
		_, _ = w.Write(stream)
	}))
	defer server.Close()
	rows, sources := trackerRows(t, server)
	if len(rows) != 1 || rows[0].artist != "Lady Gaga" || rows[0].title != "Alejandro" ||
		len(sources) == 0 || sources[0] != SourceOgg {
		t.Fatalf("rows %+v, sources %v", rows, sources)
	}
}

func TestTrackerReadsHLSDateRangeTitles(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:1\n" +
				`#EXT-X-DATERANGE:ID="s1",START-DATE="2026-12-10T08:00:00Z",X-ARTIST="Range",X-TITLE="Title"` + "\n" +
				"#EXTINF:6,\n" + server.URL + "/a.aac\n#EXT-X-ENDLIST\n"))
		default:
			_, _ = w.Write([]byte("not tagged audio"))
		}
	}))
	defer server.Close()
	db := dynamicsDB(t)
	tracker, err := NewTracker(db, 1, server.URL+"/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	tracker.AllowPrivate = true // the test server is on loopback
	var sources []string
	tracker.OnSource = func(s string) { sources = append(sources, s) }
	_ = tracker.readOnce(context.Background())
	rows := storedRows(t, db)
	if len(rows) != 1 || rows[0].raw != "Range - Title" || len(sources) == 0 || sources[0] != SourceHLS {
		t.Fatalf("rows %+v sources %v", rows, sources)
	}
}

// An in-stream ID3 title that arrives after the connect burst is stored at
// the time it arrived, also when the server sends icy-br: the length of the
// burst (4 s here) must not be taken off every title of the connection.
func TestInStreamID3TitleAfterTheBurstIsNotBackDated(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	var sent time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("icy-br", "128")
		_, _ = w.Write(mpegNoise(r, 64000)) // a burst of 4 s, then real time
		w.(http.Flusher).Flush()
		start := time.Now()
		for i := 1; i <= 50; i++ {
			time.Sleep(time.Until(start.Add(time.Duration(i) * 100 * time.Millisecond)))
			_, _ = w.Write(mpegNoise(r, 1600))
			w.(http.Flusher).Flush()
		}
		sent = time.Now()
		_, _ = w.Write(id3Tag(map[string]string{"TPE1": "Artist", "TIT2": "Live"}))
		_, _ = w.Write(mpegNoise(r, 1600))
	}))
	defer server.Close()
	db := dynamicsDB(t)
	tracker, err := NewTracker(db, 1, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	tracker.AllowPrivate = true // the test server is on loopback
	_ = tracker.readOnce(context.Background())
	var epoch float64
	var late bool
	if err := db.QueryRow(`SELECT timestamp_epoch,late FROM metadata_logs`).Scan(&epoch, &late); err != nil {
		t.Fatal(err)
	}
	if early := sent.Sub(epochTime(epoch)); early > time.Second || late {
		t.Errorf("a title sent 5 s after connecting is stored %v before it was sent (late=%v)", early.Round(time.Millisecond), late)
	}
}

// Ogg titles of the connect burst cannot be placed, so they are marked
// late whether or not the server sends icy-br.
func TestOggBurstTitlesAreMarkedLateWithBitrateHeader(t *testing.T) {
	for _, bitrate := range []string{"", "128"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/ogg")
			if bitrate != "" {
				w.Header().Set("icy-br", bitrate)
			}
			_, _ = w.Write(chainedOgg())
		}))
		db := dynamicsDB(t)
		tracker, err := NewTracker(db, 1, server.URL)
		if err != nil {
			t.Fatal(err)
		}
		tracker.AllowPrivate = true // the test server is on loopback
		_ = tracker.readOnce(context.Background())
		server.Close()
		// On a slow machine a title may be read after the burst window.
		var titles, wrong int
		if err := db.QueryRow(`SELECT count(*),COALESCE(sum(m.late<>(m.timestamp_epoch-c.start_epoch<?)),0)
			FROM metadata_logs m,go_metadata_coverage c`, burstWindow.Seconds()).Scan(&titles, &wrong); err != nil {
			t.Fatal(err)
		}
		if titles != 3 || wrong != 0 {
			t.Errorf("icy-br %q: %d of %d titles have the wrong late mark", bitrate, wrong, titles)
		}
	}
}
