package streamfind

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

// AVERAGE-BANDWIDTH must not be read as BANDWIDTH: a live test showed
// 65945 and 64190 concatenated into 6594564190 bit/s.
func TestHLSMasterAttributes(t *testing.T) {
	master := []byte("#EXTM3U\n#EXT-X-VERSION:3\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=65945,AVERAGE-BANDWIDTH=64190,CODECS=\"mp4a.40.5\"\n64/playlist.m3u8\n" +
		"#EXT-X-STREAM-INF:AVERAGE-BANDWIDTH=112000,BANDWIDTH=113945,CODECS=\"mp4a.40.2\",NAME=\"Main channel\"\n112/playlist.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=99999999999,CODECS=\"mp4a.40.29,mp4a.40.5\"\n32/playlist.m3u8\n")
	playlist := parseHLS(mustURL(t, "https://hls.example/record/playlist.m3u8"), master)
	if len(playlist.Variants) != 3 {
		t.Fatalf("variants: %+v", playlist.Variants)
	}
	best := playlist.Variants[0]
	if best.BitRate != 113945 || best.AverageBitRate != 112000 || best.Codecs != "mp4a.40.2" ||
		best.URL != "https://hls.example/record/112/playlist.m3u8" || playlist.Name != "Main channel" {
		t.Errorf("best variant: %+v %q", best, playlist.Name)
	}
	if v := playlist.Variants[1]; v.BitRate != 65945 || v.AverageBitRate != 64190 {
		t.Errorf("second variant: %+v", v)
	}
	// An absurd value is unknown, not a huge rate; quoted commas stay in.
	if v := playlist.Variants[2]; v.BitRate != 0 || v.Codecs != "mp4a.40.29,mp4a.40.5" {
		t.Errorf("third variant: %+v", v)
	}
	if rate, codec := hlsInfo(master); rate != 113945 || codec != "mp4a.40.2" {
		t.Errorf("hlsInfo: %d %q", rate, codec)
	}
	media := parseHLS(mustURL(t, "https://hls.example/a/"), []byte("#EXTM3U\n#EXT-X-TARGETDURATION:6\n"+
		"#EXT-X-DATERANGE:ID=\"1\",CLASS=\"ru.hostingradio.meta\",START-DATE=\"2026-01-01T00:00:00Z\",X-ARTIST=\"A\",X-TITLE=\"B\"\n#EXTINF:6,\nseg1.aac\n"))
	if !media.Titles || len(media.Segments) != 1 || media.Segments[0] != "https://hls.example/a/seg1.aac" {
		t.Errorf("media playlist: %+v", media)
	}
	tag := append([]byte("ID3\x04\x00\x00\x00\x00\x00\x20"), []byte("PRIV\x00\x00\x00\x10\x00\x00com.apple.streaming")...)
	if id3HasTitle(tag) || !id3HasTitle(append([]byte("ID3\x04\x00\x00\x00\x00\x00\x20"), []byte("TIT2\x00\x00\x00\x05\x00\x00\x03Song")...)) {
		t.Error("ID3 title detection")
	}
}

func TestLabelsAndGroups(t *testing.T) {
	for raw, want := range map[string]string{
		"https://hls.example/record-phonk/playlist.m3u8": "record-phonk",
		"https://stream.example/europa2-hi.mp3":          "europa2-hi",
		"https://tavr.example/KissFM_HD":                 "KissFM_HD",
		"https://stream.rcast.example/247887":            "",
		"https://radio.example:8000/;stream.mp3":         "",
		"https://radiorecord.example/rr_main96.aacp?x=1": "rr_main96",
	} {
		if got := pathLabel(raw); got != want {
			t.Errorf("pathLabel(%s) = %q, want %q", raw, got, want)
		}
	}
	same := [][]string{
		{"Kiss FM", "KissFM_HD", "KissFM"},
		{"Danubius Rádió HQ", "Danubius Rádió Hi-Fi", "Danubius Radio LQ", "danubius rádió 320k"},
		{"phonk96", "phonk64", "Phonk"},
		{"Record Phonk", "record-phonk"},
		{"europa2-hi", "europa2-lo", "Europa2"},
		{"Радио Рекорд 128", "Радио Рекорд"},
	}
	for _, names := range same {
		for _, name := range names[1:] {
			if groupKey(name) != groupKey(names[0]) {
				t.Errorf("%q and %q should be one channel: %q vs %q", names[0], name, groupKey(names[0]), groupKey(name))
			}
		}
	}
	for _, pair := range [][2]string{{"Record Phonk", "Record Chill-Out"}, {"Hot 96", "Hot 101"}, {"Europa 2", "Europa 1"}} {
		if groupKey(pair[0]) == groupKey(pair[1]) {
			t.Errorf("%q and %q merged", pair[0], pair[1])
		}
	}
	for in, want := range map[string]string{"Danubius Rádió HQ": "Danubius Rádió", "Danubius Rádió Hi-Fi": "Danubius Rádió",
		"europa2-hi": "europa2", "KissFM_HD": "KissFM", "rr_main96": "rr_main", "Record Phonk": "Record Phonk", "Hot 96": "Hot 96", "HQ": "HQ"} {
		if got := displayGroup(in); got != want {
			t.Errorf("displayGroup(%q) = %q, want %q", in, got, want)
		}
	}
	list := []Candidate{
		{URL: "https://r.example/phonk96.aacp", Kind: "audio", Name: "Record Phonk"},
		{URL: "https://hls.example/record-phonk/playlist.m3u8", Kind: "hls"},
		{URL: "https://r.example/chil96.aacp", Kind: "audio", Name: "Record Chillout"},
		{URL: "https://r.example/api/now", Kind: "metadata"},
		{URL: "https://d.example/x", Kind: "audio", Name: "Other", Group: "Directory channel"},
	}
	assignGroups(list)
	if list[0].Group != "Record Phonk" || list[1].Group != "Record Phonk" || list[1].Label != "record-phonk" ||
		list[2].Group != "Record Chillout" || list[3].Group != "" || list[4].Group != "Directory channel" {
		t.Errorf("groups: %+v", list)
	}
}

func TestFoldDuplicates(t *testing.T) {
	list := []Candidate{
		{URL: "http://s.example/danubius_192k", Kind: "audio", Verified: true, Codec: "mp3", BitRate: 192000, SampleRate: 44100, Channels: 2},
		{URL: "https://s.example/danubius_192k", Kind: "audio", Verified: true, Codec: "mp3", BitRate: 192000, SampleRate: 44100, Channels: 2, Country: "Hungary"},
		{URL: "http://s.example:8091/danubius_HiFi", Kind: "audio", Verified: true, Codec: "flac", SampleRate: 44100, Channels: 2},
		{URL: "https://s.example/danubius_HiFi", Kind: "audio", Verified: true, Codec: "flac", SampleRate: 44100, Channels: 2},
		// Different stations on different ports of one Shoutcast host.
		{URL: "http://sc.example:8000/", Kind: "audio", Verified: true, Codec: "mp3", BitRate: 128000},
		{URL: "http://sc.example:8010/", Kind: "audio", Verified: true, Codec: "aac", BitRate: 64000},
		{URL: "http://sc.example:8020/", Kind: "unknown", Problem: "Timed out"},
	}
	got := foldDuplicates(list)
	if len(got) != 5 {
		t.Fatalf("folded: %+v", got)
	}
	if got[0].URL != "https://s.example/danubius_192k" || strings.Join(got[0].Alternates, " ") != "http://s.example/danubius_192k" || got[0].Country != "Hungary" {
		t.Errorf("http/https: %+v", got[0])
	}
	if got[1].URL != "https://s.example/danubius_HiFi" || len(got[1].Alternates) != 1 {
		t.Errorf("port variant: %+v", got[1])
	}
}

func TestICYTitleSample(t *testing.T) {
	block := func(text string) []byte {
		size := (len(text) + 15) / 16
		out := append([]byte{byte(size)}, text...)
		return append(out, make([]byte, size*16-len(text))...)
	}
	audio := bytes.Repeat([]byte{0xAA}, 40)
	var stream []byte
	stream = append(stream, audio[:16]...)
	stream = append(stream, block("StreamTitle='Bongor - Hol volt\xe1l?';StreamUrl='';")...)
	stream = append(stream, audio[16:32]...)
	stream = append(stream, 0)
	stream = append(stream, audio[32:]...)
	data, titles := splitICY(stream, 16)
	if !bytes.Equal(data, audio) || len(titles) != 1 || titles[0] != "Bongor - Hol voltál?" {
		t.Fatalf("split: %x %q", data, titles)
	}
	for _, tc := range []struct {
		titles  []string
		station string
		kind    string
	}{
		{[]string{"Bongor - Hol voltál?"}, "Park FM", MetadataICY},
		{[]string{"www.bauermedia.sk"}, "", MetadataICYStation},
		{[]string{"Kiss FM"}, "Kiss FM", MetadataICYStation},
		{[]string{"", ""}, "Kiss FM", MetadataICYEmpty},
		{nil, "", MetadataICYUnknown},
	} {
		if kind, _ := icyMetadata(tc.titles, tc.station); kind != tc.kind {
			t.Errorf("%q: %s, want %s", tc.titles, kind, tc.kind)
		}
	}
	if got := cleanText("Danubius R\xe1di\xf3 HQ", 100); got != "Danubius Rádió HQ" {
		t.Errorf("Latin-1 name: %q", got)
	}
}

func TestOggComment(t *testing.T) {
	field := func(text string) []byte {
		out := binary.LittleEndian.AppendUint32(nil, uint32(len(text)))
		return append(out, text...)
	}
	data := append([]byte("OggS....\x03vorbis"), field("Lavf")...)
	data = append(data, 2, 0, 0, 0)
	data = append(data, field("ARTIST=Rita Ora")...)
	data = append(data, field("title=Girls")...)
	if sample, ok := oggComment(data); !ok || sample != "Rita Ora - Girls" {
		t.Fatalf("ogg comment: %q %v", sample, ok)
	}
	if _, ok := oggComment([]byte("OggS no comments here")); ok {
		t.Fatal("title found in nothing")
	}
	// Real Ogg pages put binary bytes (serial, CRC, sample rate) before
	// the comments; offsets must stay valid in the original bytes.
	raw := append([]byte("OggS\x00\x02\x9a\xff\x81\xc3\x10\x44\xac\x80\xbb\x03vorbis"), field("Lavf")...)
	raw = append(raw, 1, 0, 0, 0)
	raw = append(raw, field("TITLE=Danubius Hi-Fi")...)
	if sample, ok := oggComment(raw); !ok || sample != "Danubius Hi-Fi" {
		t.Fatalf("ogg comment after binary bytes: %q %v", sample, ok)
	}
	// A chained stream starts a new comment late in the probe, after many
	// high bytes; a truncated field must not panic or be read.
	late := append(bytes.Repeat([]byte{0xff}, 1000), field("TITLE=Next")...)
	if sample, ok := oggComment(late); !ok || sample != "Next" {
		t.Fatalf("late ogg comment: %q %v", sample, ok)
	}
	if _, ok := oggComment(append(bytes.Repeat([]byte{0xff}, 1000), "\x40\x00\x00\x00TITLE=cut"...)); ok {
		t.Fatal("truncated comment read")
	}
	for i := range 64 {
		oggComment(append(bytes.Repeat([]byte{0xc3}, i), "TITLE=x"...))
	}
}

func TestExtractPlayerAttributesAndMounts(t *testing.T) {
	page := `<html lang="hu"><body>
<video autoplay><source src="/media/equalizer.mp4" type="video/mp4"></video>
<img data-src="/images/lazy.jpg"><div id="container" data-src-normal="https://tavr.example/KissFM" data-src-hd="https://tavr.example/KissFM_HD"></div>
<button data-audio="europa2-lo.mp3">play</button>
<input type="hidden" class="stream_url" value="https://s03.example:7142/stream.mp3">
<input type="hidden" class="stream_info" value="https://s03.example:633/api/info.cgi?user=X&amp;streamid=1&amp;mount=%2Flive.mp3&amp;out=json">
<a href="https://play.tavr.example/kissfm/" target="_blank">Слухати</a>
<a href="/hallgass-minket">Élő adás hallgatása</a>
<a href="https://other.example/news">News</a>
</body></html>`
	scan := extractPage(mustURL(t, "https://www.radio.example/"), page)
	got := map[string]found{}
	for _, c := range scan.candidates {
		got[c.URL] = c
	}
	for _, want := range []string{"https://tavr.example/KissFM", "https://tavr.example/KissFM_HD", "https://www.radio.example/europa2-lo.mp3",
		"https://s03.example:7142/stream.mp3", "https://s03.example:7142/live.mp3"} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing %s; got %v", want, scan.candidates)
		}
	}
	for _, unwanted := range []string{"https://www.radio.example/media/equalizer.mp4", "https://www.radio.example/images/lazy.jpg", "https://s03.example:633/live.mp3"} {
		if _, ok := got[unwanted]; ok {
			t.Errorf("unwanted %s", unwanted)
		}
	}
	if got["https://s03.example:7142/live.mp3"].From != "mount in a status address" {
		t.Errorf("mount credit: %+v", got["https://s03.example:7142/live.mp3"])
	}
	if strings.Join(scan.players, " ") != "https://play.tavr.example/kissfm/ https://www.radio.example/hallgass-minket" {
		t.Errorf("player links: %v", scan.players)
	}
	if scan.lang != "hu" {
		t.Errorf("language: %q", scan.lang)
	}
}

func TestDirectoryRelevance(t *testing.T) {
	hint := hintFromURL(mustURL(t, "https://parkfm.hu/"), "hu")
	if hint.site != "parkfm.hu" || hint.country != "HU" {
		t.Fatalf("hint: %+v", hint)
	}
	hits := []Candidate{
		{URL: "https://pl.example/park", Name: "Radio Park FM", countryCode: "PL"},
		{URL: "https://lp.example/a", Name: "Linkin Park Radio"},
		{URL: "https://s03.diazol.example/stream.mp3", Name: "Park FM", countryCode: "HU", Homepage: "https://parkfm.hu/"},
		{URL: "https://tr.example/p", Name: "Park Fm", countryCode: "TR"},
	}
	score := func(c Candidate) int { return relevance("Park FM", hint, c) }
	if !(score(hits[2]) > score(hits[3]) && score(hits[3]) > score(hits[0]) && score(hits[0]) > score(hits[1])) {
		t.Errorf("relevance order: %d %d %d %d", score(hits[2]), score(hits[3]), score(hits[0]), score(hits[1]))
	}
	// Without a hint, the closer name still wins over a longer one.
	if relevance("Park FM", siteHint{}, hits[3]) <= relevance("Park FM", siteHint{}, hits[1]) {
		t.Error("name similarity")
	}
	if u, ok := looksLikeDomain("kissfm.ua"); !ok || nameFromDomain(u) != "kissfm" {
		t.Errorf("domain query: %v %v", u, ok)
	}
	if _, ok := looksLikeDomain("Kiss FM"); ok {
		t.Error("name taken for a domain")
	}
	if hintFromURL(mustURL(t, "https://radio.fm/"), "").country != "" || siteOf("stream.radio.co.uk") != "radio.co.uk" {
		t.Error("generic domains")
	}
	many := []Candidate{}
	for i := 0; i < 9; i++ {
		many = append(many, Candidate{Name: "Record Mix"})
	}
	many = append(many, Candidate{Name: "Recordar Musica"})
	if got := dropUnrelated(many, "Radio Record", siteHint{}); len(got) != 9 {
		t.Errorf("unrelated hits kept: %d", len(got))
	}
	if got := dropUnrelated(many[7:], "Radio Record", siteHint{}); len(got) != 3 {
		t.Errorf("few hits must all stay: %d", len(got))
	}
}
