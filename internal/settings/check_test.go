package settings

import (
	"encoding/json"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/i18n"
)

func find(t *testing.T, key string) Definition {
	t.Helper()
	d, ok := Find(key)
	if !ok {
		t.Fatalf("%s is not defined", key)
	}
	return d
}

func TestCheck(t *testing.T) {
	for _, c := range []struct {
		key  string
		good []string
		bad  map[string]string
	}{
		{"OASA_EPG_DAYS_AHEAD", []string{"0", " 14 "}, map[string]string{
			"15": "OASA_EPG_DAYS_AHEAD must be a whole number from 0 to 14", "-1": "", "1.5": "", "1e1": "", "NaN": "", "x": ""}},
		{"OASA_MAX_RECORDER_CPU", []string{"0", "62.5", "100"}, map[string]string{
			"NaN": "OASA_MAX_RECORDER_CPU must be a number from 0 to 100", "nan": "", "Inf": "", "-Inf": "", "100.1": "", "-1": ""}},
		{"OASA_SPEECH_SILENCE_DB", []string{"-90", "-40.5", "-10"}, map[string]string{"-90.1": "", "-9": "", "NaN": ""}},
		{"OASA_EPG_REFRESH", []string{"15m", "1h30m", "168h"}, map[string]string{
			"14m": "OASA_EPG_REFRESH must be a duration between 15m and 168h, e.g. 6h", "169h": "", "6": "", "1d": ""}},
		{"OASA_OFFLOAD_CACHE", []string{"64MiB", "1.5GiB", "1TB", "67108864"}, map[string]string{
			"63MiB": "OASA_OFFLOAD_CACHE must be a size of at least 64MiB, e.g. 1GiB", "0": "", "NaNGiB": "", "1gib": "", "InfB": ""}},
		{"OASA_STORAGE_CAP", []string{"0", "1MiB", "50 GiB"}, map[string]string{
			"1KiB": "OASA_STORAGE_CAP must be at least 1MiB", "lots": "OASA_STORAGE_CAP must be a size such as 9GB, or empty", "-1GB": "", "NaN": ""}},
		{"OASA_AUTOSTART", []string{"true", "0", "TRUE"}, map[string]string{"sometimes": "OASA_AUTOSTART must be true or false"}},
		{"OASA_TELEGRAM_MODE", []string{"polling", "Webhook"}, map[string]string{"pigeon": "OASA_TELEGRAM_MODE must be one of: polling, webhook"}},
		{"OASA_BACKUP_DESTINATION", []string{"s3"}, map[string]string{"nas": "OASA_BACKUP_DESTINATION must be one of: s3, ftp"}},
		{"OASA_ENCODER_EFFORT", []string{"auto", "0", "10"}, map[string]string{"11": "", "fast": ""}},
		{"OASA_STREAM_DIRECTORIES", []string{"rcast", "onlinestream, RCAST", "none"}, map[string]string{
			"yellow": "OASA_STREAM_DIRECTORIES accepts radio-browser, rcast, onlinestream or none", "rcast,none": "", "rcast,rcast": "", "rcast,": ""}},
		{"OASA_TRANSCRIBE_ENGINES", []string{"openai-api,whisper-local"}, map[string]string{
			"none": "OASA_TRANSCRIBE_ENGINES must list whisper-local, workers-ai or openai-api, separated by commas"}},
		{"OASA_LLM_PROVIDERS", []string{"local"}, map[string]string{"local,local": ""}},
		{"OASA_TELEGRAM_USERS", []string{"1, 2"}, map[string]string{
			"-1": "OASA_TELEGRAM_USERS must list at least one numeric user ID", "me": "", "1,": "", "0": ""}},
		{"OASA_TELEGRAM_CHATS", []string{"-1001,5"}, map[string]string{"@channel": ""}},
		{"OASA_TRUSTED_PROXIES", []string{"127.0.0.1", "10.0.0.0/8, ::1,2001:db8::/32", strings.Repeat("10.0.0.1,", 15) + "10.0.0.2"}, map[string]string{
			"proxy.example": "OASA_TRUSTED_PROXIES must list at most 16 IP addresses or CIDR ranges, none of them /0",
			"0.0.0.0/0":     "", "127.0.0.1,::/0": "", "10.0.0.0/33": "", "10.0.0.1;10.0.0.2": "", "10.0.0.1:80": "", "10.0.0": "", "*": "",
			strings.Repeat("10.0.0.1,", 16) + "10.0.0.2": ""}},
		{"OASA_SESSION_HOURS", []string{"1", "720"}, map[string]string{"0": "OASA_SESSION_HOURS must be a whole number from 1 to 720", "721": "", "-12": "", "1.5": "", "12h": ""}},
		{"OASA_SHARE_LINK_HOURS", []string{"1", "168"}, map[string]string{"0": "", "169": "OASA_SHARE_LINK_HOURS must be a whole number from 1 to 168"}},
		{"OASA_TELEGRAM_ALERTS", []string{"caps,recording"}, map[string]string{"none": "", "caps,caps": "", "caps,": "",
			"email": "OASA_TELEGRAM_ALERTS must be one of: recording, titles, storage, backup, offload, caps"}},
		{"OASA_TELEGRAM_ADMIN_ONLY", []string{"stream, Search"}, map[string]string{"/stream": "", "help": "", "clip": ""}},
		{"OASA_ARCHIVE_SUBJECTS", []string{"radio", "rádió, Budapest", strings.Repeat("a", 200), "1,2,3,4,5,6,7,8,9"}, map[string]string{
			"a;b": "OASA_ARCHIVE_SUBJECTS must list 1 to 9 different keywords of at most 200 bytes each, without semicolons",
			",":   "", "a,,b": "", "a,a": "", "a,b,": "", "a\tb": "", "a\nb": "", "\xff": "", strings.Repeat("a", 201): "", "1,2,3,4,5,6,7,8,9,10": ""}},
		{"OASA_ARCHIVE_EXTRA_METADATA", []string{"creator=My Radio Archive, language=hun", "licenseurl=https://example.org/?a=b", "a-b=1,b=2,c=3,d=4",
			strings.Repeat("a", 64) + "=" + strings.Repeat("b", 1024)}, map[string]string{
			"title=x": "OASA_ARCHIVE_EXTRA_METADATA must list at most 4 different fields such as language=hun; a name has lowercase letters, digits and " +
				"single hyphens and is not one that OASA sets itself",
			"a=1,b=2,c=3,d=4,e=5": "", "creator": "", "creator=": "", "=x": "", "a=1,a=2": "", "a=1, a =1": "", "Creator=x": "", "a--b=x": "", "-a=x": "", "a b=x": "",
			"description=x": "", "date=x": "", "subject=x": "", "mediatype=x": "", "collection=x": "", "oasa-md5=x": "", "station-name=x": "", "a=1;b\n=2": "",
			"a=1\n2": "", strings.Repeat("a", 65) + "=x": "", "a=" + strings.Repeat("b", 1025): ""}},
		{"OASA_TRANSCRIBE_LANGUAGES", []string{"hu", "HU, en ,yue"}, map[string]string{
			"auto":  "OASA_TRANSCRIBE_LANGUAGES must list 1 to 30 different language codes of two or three letters, such as hu,en,de",
			"hu,hu": "", "hu,HU": "", "h": "", "hu en": "", "hu,": "", "h1": "", "aa,ab,ac,ad,ae,af,ag,ah,ai,aj,ak,al,am,an,ao,ap,aq,ar,as,at,au,av,aw,ax,ay,az,ba,bb,bc,bd,be": ""}},
		{"OASA_CLIP_FORMAT", []string{"copy", "FLAC"}, map[string]string{"wav": "OASA_CLIP_FORMAT must be one of: mp3, opus, flac, copy"}},
		{"OASA_PUBLIC_URL", []string{"anything"}, nil},
	} {
		d := find(t, c.key)
		for _, value := range append(c.good, "", "  ") {
			if err := Check(d, value); err != nil {
				t.Errorf("%s=%q: %v", c.key, value, err)
			}
		}
		for value, want := range c.bad {
			if err := Check(d, value); err == nil || want != "" && err.Error() != want {
				t.Errorf("%s=%q: %v, want %q", c.key, value, err, want)
			}
		}
	}
	// A List with Choices is a selection too.
	list := Definition{Key: "OASA_X", Kind: List, Choices: []string{"a", "b"}}
	if err := Check(list, "b, a"); err != nil {
		t.Error(err)
	}
	if err := Check(list, "c"); err == nil || err.Error() != "OASA_X must be one of: a, b" {
		t.Error(err)
	}
}

// The page shows the reason of a refusal in the language of the reader.
func TestCheckMessagesAreTranslated(t *testing.T) {
	for _, d := range Definitions {
		for _, value := range []string{"definitely wrong", "0.0000001", "-1", "1KiB"} {
			if err := Check(d, value); err != nil && i18n.Message(i18n.Hungarian, err.Error()) == err.Error() {
				t.Errorf("no Hungarian translation for %q", err)
			}
		}
	}
}

func TestDefinitionsAreCompleteForThePage(t *testing.T) {
	groups, last := map[string]bool{}, ""
	for _, d := range Definitions {
		if d.Group != last && groups[d.Group] {
			t.Errorf("%s: the group %q is in two places", d.Key, d.Group)
		}
		groups[d.Group], last = true, d.Group
		if d.Kind == Number || d.Kind == Duration || d.Kind == Size {
			if d.Min == "" || d.Max == "" {
				t.Errorf("%s: no range", d.Key)
			}
			if d.Default == "" && d.Example == "" {
				t.Errorf("%s: neither a default nor an example", d.Key)
			}
		} else if d.Min != "" || d.Max != "" || d.Step != "" {
			t.Errorf("%s: a range for the kind %s", d.Key, d.Kind)
		}
		if d.Kind == Order && len(d.Choices) == 0 {
			t.Errorf("%s: order without choices", d.Key)
		}
		if d.Bootstrap && d.Advanced {
			t.Errorf("%s: a bootstrap setting is folded away", d.Key)
		}
		if d.Kind == Secret && d.Example != "" {
			t.Errorf("%s: an example of a secret", d.Key)
		}
		for name, value := range map[string]string{"default": d.Default, "example": d.Example, "minimum": d.Min, "maximum": d.Max} {
			if err := Check(d, value); err != nil {
				t.Errorf("the %s is refused: %v", name, err)
			}
			if d.Shown(value) != value && value != "" {
				t.Errorf("%s: the %s %q is shown as %q", d.Key, name, value, d.Shown(value))
			}
		}
	}
	// The browser checks and most installations need these at first sight;
	// webhook mode, the default, cannot be saved without its secret.
	for _, key := range []string{"OASA_MAX_RECORDERS", "OASA_PUBLIC_URL", "OASA_TELEGRAM_TOKEN", "OASA_TELEGRAM_SECRET", "OASA_STORAGE_CAP"} {
		if find(t, key).Advanced {
			t.Errorf("%s is folded away", key)
		}
	}
	for _, key := range []string{"OASA_ARCHIVE_VERIFY_DEADLINE", "OASA_EPG_RETRY_MAX", "OASA_LLM_LOCAL_CONTEXT", "OASA_LLM_LOCAL_TIMEOUT"} {
		if !find(t, key).Advanced {
			t.Errorf("%s is not folded away", key)
		}
	}
	if !find(t, "OASA_SCRAPE_RATE").Advanced || !find(t, "OASA_TRACK_STATS").Live || !find(t, "OASA_STATIONS").Multiline ||
		!find(t, "OASA_SERVERS").Multiline || find(t, "OASA_SERVERS").Group != "Observed servers" {
		t.Error("advanced, live, multiline or the group of OASA_SERVERS")
	}
}

// The names are the contract with the page.
func TestDefinitionFieldNames(t *testing.T) {
	raw, err := json.Marshal(Definition{Min: "1", Max: "2", Step: "any", Example: "x", Advanced: true, Multiline: true, Live: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"min":"1"`, `"max":"2"`, `"step":"any"`, `"example":"x"`, `"advanced":true`, `"multiline":true`, `"live":true`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s is missing in %s", want, raw)
		}
	}
}

func TestShownAndSame(t *testing.T) {
	for _, c := range [][3]string{
		{"OASA_AUTOSTART", "", "true"}, {"OASA_AUTOSTART", "0", "false"}, {"OASA_SECURE_COOKIES", "", "false"},
		{"OASA_TELEGRAM_MODE", " Polling", "polling"}, {"OASA_TELEGRAM_MODE", "pigeon", "pigeon"}, {"OASA_BACKUP_DESTINATION", "", ""},
		{"OASA_LLM_PROVIDERS", "Local, workers-ai", "local,workers-ai"}, {"OASA_LLM_PROVIDERS", "", "workers-ai,local"},
		{"OASA_TELEGRAM_ALERTS", "caps, Recording", "recording,caps"}, {"OASA_TELEGRAM_ADMIN_ONLY", "", ""},
		{"OASA_STREAM_DIRECTORIES", "None", "none"}, {"OASA_MAX_RECORDER_CPU", "", ""}, {"OASA_PUBLIC_URL", "https://A.example", "https://A.example"},
	} {
		if got := find(t, c[0]).Shown(c[1]); got != c[2] {
			t.Errorf("%s=%q is shown as %q, want %q", c[0], c[1], got, c[2])
		}
	}
	for _, c := range []struct {
		key, a, b string
		same      bool
	}{{"OASA_TELEGRAM_ALERTS", "", "caps,offload,backup,storage,titles,recording", true}, {"OASA_TELEGRAM_ALERTS", "caps", "backup", false},
		{"OASA_LLM_PROVIDERS", "local,workers-ai", "workers-ai,local", false}, {"OASA_AUTOSTART", "", "yes", true}, {"OASA_MAX_RECORDER_CPU", "", "80", true}, {"OASA_MAX_RECORDER_CPU", "0", "80", false},
		{"OASA_LANGUAGE", "HU", "hu", true}, {"OASA_PUBLIC_URL", "https://a", "https://A", false}, {"OASA_TELEGRAM_TOKEN", "", "x", false}} {
		if got := find(t, c.key).Same(c.a, c.b); got != c.same {
			t.Errorf("%s: %q and %q: %v", c.key, c.a, c.b, got)
		}
	}
}

// Settings that weaken a protection need the password.
func TestLoginLinkAndProxySettingsAreSensitive(t *testing.T) {
	for _, key := range []string{"OASA_SESSION_HOURS", "OASA_SHARE_LINK_HOURS", "OASA_TRUSTED_PROXIES"} {
		if d := find(t, key); !d.Sensitive || d.Group != "Security" {
			t.Errorf("%s: sensitive %v, group %s", key, d.Sensitive, d.Group)
		}
	}
}

func TestSelected(t *testing.T) {
	alerts, commands := find(t, "OASA_TELEGRAM_ALERTS"), find(t, "OASA_TELEGRAM_ADMIN_ONLY")
	if got, err := Selected(alerts, " "); err != nil || strings.Join(got, ",") != alerts.Default || len(got) != len(alerts.Choices) {
		t.Errorf("no value: %v %v", got, err)
	}
	if got, err := Selected(commands, ""); err != nil || len(got) != 0 {
		t.Errorf("no commands: %v %v", got, err)
	}
	if got, err := Selected(commands, "search,now"); err != nil || strings.Join(got, ",") != "now,search" {
		t.Errorf("commands: %v %v", got, err)
	}
	if _, err := Selected(commands, "now,confirm"); err == nil {
		t.Error("a built-in admin command was accepted")
	}
}

// Who may do what in the bot is changed only with the password.
func TestTelegramAccessSettingsNeedThePassword(t *testing.T) {
	for _, key := range []string{"OASA_TELEGRAM_USERS", "OASA_TELEGRAM_CHATS", "OASA_TELEGRAM_ADMINS", "OASA_TELEGRAM_DOWNLOADS", "OASA_TELEGRAM_ADMIN_ONLY"} {
		if d, found := Find(key); !found || !d.Sensitive {
			t.Errorf("%s does not need the password", key)
		}
	}
}
