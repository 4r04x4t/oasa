package observer

import (
	"encoding/json"
	"net/url"
	"testing"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

const icecastSingle = `{"icestats":{"admin":"icemaster@localhost","host":"radio.example","location":"Earth",
"server_id":"Icecast 2.4.4","server_start":"Mon, 01 Jan 2026 00:00:00 +0000",
"source":{"audio_info":"channels=2;samplerate=44100;bitrate=128","bitrate":128,"channels":2,"genre":"Pop",
"listener_peak":42,"listeners":7,"listenurl":"http://localhost:8000/live","samplerate":44100,
"server_description":"Synthetic test radio","server_name":"Test FM 128","server_type":"audio/mpeg",
"server_url":"https://radio.example/","stream_start":"Mon, 01 Jan 2026 00:00:00 +0000",
"stream_start_iso8601":"2026-01-01T00:00:00+0000","title":"Artist One - Song One","dummy":null}}}`

const icecastArray = `{"icestats":{"server_id":"Icecast 2.4.4","source":[
{"listenurl":"http://radio.example:8000/hi.aac","server_name":"Test FM","server_type":"audio/aacp","bitrate":"96","listeners":3,"title":"A - B"},
{"listenurl":"http://radio.example:8000/lo.mp3","server_name":"Test FM","server_type":"audio/mpeg","audio_info":"bitrate=64","listeners":"2","artist":"Ogg Artist","title":"Ogg Title"}]}}`

// Icecast before 2.4.x writes nothing for empty values and does not escape
// quotes in titles.
const icecastBroken = `{"icestats":{"server_id":"Icecast 2.4.0","source":{"bitrate":,"genre":-,"listeners":5,
"listenurl":"http://radio.example:8000/old","server_name":"Old "quoted" name","server_type":"audio/mpeg","title":,
"server_description":"tab	inside",}}}`

func TestParseIcecastJSONSingleSource(t *testing.T) {
	mounts, err := Parse(KindIcecastJSON, mustURL(t, "https://radio.example/"), []byte(icecastSingle))
	if err != nil || len(mounts) != 1 {
		t.Fatalf("%v %+v", err, mounts)
	}
	m := mounts[0]
	if m.Mount != "/live" || m.ListenURL != "https://radio.example/live" || m.Name != "Test FM 128" || m.Codec != "mp3" ||
		m.Bitrate != 128 || m.SampleRate != 44100 || m.Channels != 2 || m.Listeners != 7 || m.Peak != 42 ||
		m.Title != "Artist One - Song One" || m.Genre != "Pop" || m.ServerURL != "https://radio.example/" ||
		m.StreamStart != "2026-01-01T00:00:00+0000" || m.Description != "Synthetic test radio" {
		t.Fatalf("%+v", m)
	}
}

func TestParseIcecastJSONArrayOfSources(t *testing.T) {
	mounts, err := Parse(KindIcecastJSON, mustURL(t, "http://radio.example:8000/"), []byte(icecastArray))
	if err != nil || len(mounts) != 2 {
		t.Fatalf("%v %+v", err, mounts)
	}
	if mounts[0].Mount != "/hi.aac" || mounts[0].Codec != "aac" || mounts[0].Bitrate != 96 || mounts[0].ListenURL != "http://radio.example:8000/hi.aac" {
		t.Fatalf("first: %+v", mounts[0])
	}
	if mounts[1].Bitrate != 64 || mounts[1].Listeners != 2 || mounts[1].Title != "Ogg Artist - Ogg Title" {
		t.Fatalf("second: %+v", mounts[1])
	}
}

func TestParseIcecastJSONBroken(t *testing.T) {
	if json.Valid([]byte(icecastBroken)) {
		t.Fatal("fixture should be invalid JSON")
	}
	mounts, err := Parse(KindIcecastJSON, mustURL(t, "http://radio.example:8000/"), []byte(icecastBroken))
	if err != nil || len(mounts) != 1 {
		t.Fatalf("%v %+v", err, mounts)
	}
	m := mounts[0]
	if m.Listeners != 5 || m.Bitrate != 0 || m.Title != "" || m.Genre != "" || m.Name != `Old "quoted" name` || m.Description != "tab inside" {
		t.Fatalf("%+v", m)
	}
}

func TestParseIcecastJSONWithoutSources(t *testing.T) {
	mounts, err := Parse(KindIcecastJSON, mustURL(t, "http://radio.example/"), []byte(`{"icestats":{"server_id":"Icecast 2.4.4"}}`))
	if err != nil || len(mounts) != 0 {
		t.Fatalf("%v %+v", err, mounts)
	}
	if _, err := Parse(KindIcecastJSON, mustURL(t, "http://radio.example/"), []byte(`{"something":"else"}`)); err == nil {
		t.Fatal("unrelated JSON accepted")
	}
}

func TestRepairJSONKeepsValidInput(t *testing.T) {
	valid := `{"a":"x, \"y\"","b":-1,"c":[1,2],"d":{"e":null}}`
	if got := string(RepairJSON([]byte(valid))); got != valid {
		t.Fatalf("changed valid JSON: %s", got)
	}
	if got := RepairJSON([]byte(`{"a":,"b":[1,2,],"c":"bad \q"}`)); !json.Valid(got) {
		t.Fatalf("not repaired: %s", got)
	}
}

const icecastHTML = `<html><head><title>Icecast Streaming Media Server</title></head><body>
<div class="roundbox"><div class="mounthead"><h3 class="mount">Mount Point /stream</h3></div>
<table><tbody>
<tr><td>Stream Name:</td><td class="streamstats">Synthetic &amp; Co</td></tr>
<tr><td>Stream Description:</td><td class="streamstats">Test only</td></tr>
<tr><td>Content Type:</td><td class="streamstats">audio/mpeg</td></tr>
<tr><td>Bitrate:</td><td class="streamstats">192</td></tr>
<tr><td>Current Listeners:</td><td class="streamstats">12</td></tr>
<tr><td>Peak Listeners:</td><td class="streamstats">30</td></tr>
<tr><td>Stream Genre:</td><td class="streamstats">Jazz</td></tr>
<tr><td>Currently playing:</td><td class="streamstats"><b>Someone - Something</b></td></tr>
</tbody></table></div>
<div class="roundbox"><h3>Mount Point /second.ogg</h3><table>
<tr><td>Content Type:</td><td>application/ogg</td></tr><tr><td>Current Listeners:</td><td>1</td></tr></table></div>
</body></html>`

func TestParseIcecastHTML(t *testing.T) {
	mounts, err := Parse(KindIcecastHTML, mustURL(t, "http://radio.example:8000/"), []byte(icecastHTML))
	if err != nil || len(mounts) != 2 {
		t.Fatalf("%v %+v", err, mounts)
	}
	second, first := mounts[0], mounts[1]
	if first.Mount != "/stream" || first.Name != "Synthetic & Co" || first.Bitrate != 192 || first.Listeners != 12 ||
		first.Peak != 30 || first.Title != "Someone - Something" || first.Codec != "mp3" || first.ListenURL != "http://radio.example:8000/stream" {
		t.Fatalf("first: %+v", first)
	}
	if second.Mount != "/second.ogg" || second.Codec != "ogg" || second.Listeners != 1 {
		t.Fatalf("second: %+v", second)
	}
	if _, err := Parse(KindIcecastHTML, mustURL(t, "http://x.example/"), []byte("<html><body>Hello</body></html>")); err == nil {
		t.Fatal("unrelated page accepted")
	}
}

func TestParseShoutcast2(t *testing.T) {
	statistics := `{"totalstreams":2,"activestreams":2,"currentlisteners":9,"streams":[
{"id":1,"currentlisteners":5,"peaklisteners":8,"servertitle":"Test 128","servergenre":"Rock","songtitle":"X - Y","streampath":"/stream","bitrate":"128","samplerate":"44100","content":"audio/mpeg","serverurl":"https://radio.example"},
{"id":2,"currentlisteners":4,"peaklisteners":4,"servertitle":"Test 64","songtitle":"X - Y","streampath":"","bitrate":"64","content":"audio/aacp"}]}`
	mounts, err := Parse(KindShoutcast2, mustURL(t, "http://radio.example:8000/"), []byte(statistics))
	if err != nil || len(mounts) != 2 {
		t.Fatalf("%v %+v", err, mounts)
	}
	if mounts[0].Mount != "/stream" || mounts[0].Listeners != 5 || mounts[0].Bitrate != 128 || mounts[0].Title != "X - Y" ||
		mounts[0].ListenURL != "http://radio.example:8000/stream" || mounts[1].Mount != "/stream/2/" || mounts[1].Codec != "aac" {
		t.Fatalf("%+v", mounts)
	}
	single := `{"currentlisteners":3,"peaklisteners":3,"maxlisteners":100,"servertitle":"One","songtitle":"Only - Song","bitrate":"96","content":"audio/mpeg"}`
	mounts, err = Parse(KindShoutcast2SID, mustURL(t, "http://radio.example:8000/"), []byte(single))
	if err != nil || len(mounts) != 1 || mounts[0].Title != "Only - Song" || mounts[0].Mount != "/stream/1/" {
		t.Fatalf("%v %+v", err, mounts)
	}
}

func TestParseShoutcast1(t *testing.T) {
	page := `<HTML><meta http-equiv="Pragma" content="no-cache"></head><body>17,1,40,500,15,128,Artist, with comma - Title &amp; more</body></html>`
	mounts, err := Parse(KindShoutcast1, mustURL(t, "http://radio.example:8000/"), []byte(page))
	if err != nil || len(mounts) != 1 {
		t.Fatalf("%v %+v", err, mounts)
	}
	m := mounts[0]
	if m.Listeners != 17 || m.Peak != 40 || m.Bitrate != 128 || m.Title != "Artist, with comma - Title & more" || m.ListenURL != "http://radio.example:8000/;" {
		t.Fatalf("%+v", m)
	}
	mounts, err = Parse(KindShoutcast1, mustURL(t, "http://radio.example:8000/"), []byte(`<body>0,0,0,500,0,0,</body>`))
	if err != nil || len(mounts) != 0 {
		t.Fatalf("no source: %v %+v", err, mounts)
	}
	if _, err := Parse(KindShoutcast1, mustURL(t, "http://radio.example:8000/"), []byte(`<body>not, numbers</body>`)); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestParseCentova(t *testing.T) {
	body := `{"type":"result","data":[{"title":"Centova Test","song":"C - D","bitrate":"128","listeners":4,"mountpoint":"/stream",
"tuneinurl":"http://stream.example:8010/stream","tuneinformat":"mp3","url":"https://radio.example"}]}`
	mounts, err := Parse(KindCentova, mustURL(t, "https://panel.example/rpc.php?m=streaminfo.get&username=test"), []byte(body))
	if err != nil || len(mounts) != 1 || mounts[0].Title != "C - D" || mounts[0].ListenURL != "http://stream.example:8010/stream" || mounts[0].Codec != "mp3" {
		t.Fatalf("%v %+v", err, mounts)
	}
}

func TestGroupMountsByChannel(t *testing.T) {
	mounts := []Mount{
		{Mount: "/rr_128", Name: "Record Dance 128", Bitrate: 128},
		{Mount: "/rr_320", Name: "Record Dance 320", Bitrate: 320},
		{Mount: "/chill_64.aac", Name: "Record Chill AAC 64k", Bitrate: 64},
		{Mount: "/chill_128", Name: "Record Chill", Bitrate: 128},
		{Mount: "/europa2-hi.mp3", Bitrate: 192},
		{Mount: "/europa2-lo.mp3", Bitrate: 48},
	}
	groups := GroupMounts(mounts)
	if len(groups) != 3 {
		t.Fatalf("%+v", groups)
	}
	for _, g := range groups {
		if len(g.Variants) != 2 || g.Variants[0].Bitrate < g.Variants[1].Bitrate {
			t.Fatalf("group %q: %+v", g.Channel, g.Variants)
		}
	}
	if groups[0].Channel != "europa2" || groups[1].Channel != "Record Chill" || groups[2].Channel != "Record Dance" {
		t.Fatalf("channels: %q %q %q", groups[0].Channel, groups[1].Channel, groups[2].Channel)
	}
}

func TestNormalizeBaseURL(t *testing.T) {
	for raw, want := range map[string]string{
		"http://Radio.example:8000":                   "http://radio.example:8000/",
		"http://radio.example:8000/status-json.xsl":   "http://radio.example:8000/",
		"https://radio.example/icecast/live.mp3?x=1":  "https://radio.example/",
		"https://radio.example/icecast/#frag":         "https://radio.example/icecast/",
		"http://radio.example:8000/statistics?json=1": "http://radio.example:8000/",
		// Stream addresses are reduced to the server's root.
		"http://radio.example:8000/stream/1/":         "http://radio.example:8000/",
		"http://radio.example:8000/live/stream.mp3":   "http://radio.example:8000/",
		"http://radio.example:8000/;":                 "http://radio.example:8000/",
		"https://radio.example/proxy/status-json.xsl": "https://radio.example/proxy/",
		"https://radio.example/proxy/7.html":          "https://radio.example/proxy/",
	} {
		got, kind, err := NormalizeBaseURL(raw)
		if err != nil || got != want || kind != "" {
			t.Errorf("%s: %q %q %v", raw, got, kind, err)
		}
	}
	got, kind, err := NormalizeBaseURL("https://panel.example/rpc.php?username=test&m=streaminfo.get&x=y")
	if err != nil || kind != KindCentova || got != "https://panel.example/rpc.php?m=streaminfo.get&username=test" {
		t.Errorf("centova: %q %q %v", got, kind, err)
	}
	// SHOUTcast v2's one-stream page keeps its SID.
	got, kind, err = NormalizeBaseURL("http://radio.example:8000/stats?sid=2&json=1")
	if err != nil || kind != KindShoutcast2SID || got != "http://radio.example:8000/stats?sid=2" {
		t.Errorf("sid: %q %q %v", got, kind, err)
	}
	if status, _ := StatusURL(got, KindShoutcast2SID); status != "http://radio.example:8000/stats?sid=2&json=1" {
		t.Errorf("sid status URL: %q", status)
	}
	if status, _ := StatusURL("http://radio.example:8000/", KindShoutcast2SID); status != "http://radio.example:8000/stats?sid=1&json=1" {
		t.Errorf("default sid status URL: %q", status)
	}
	for _, bad := range []string{"", "ftp://radio.example/", "http://radio.example/stats?sid=x", "http://radio.example/stats?sid=0", "http://user:pw@radio.example/", "http://radio.example/admin/stats",
		"http://radio.example/admin.cgi", "https://panel.example/rpc.php?m=server.getstatus&username=x", "javascript:alert(1)"} {
		if _, _, err := NormalizeBaseURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
