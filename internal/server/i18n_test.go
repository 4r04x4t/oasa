package server

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/recorder"
	"onlineaudiostreamarchiver/internal/telegram"
	"onlineaudiostreamarchiver/internal/usage"
)

var (
	htmlText      = regexp.MustCompile(`>([^<>]+)<`)
	htmlAttribute = regexp.MustCompile(`\b(?:placeholder|aria-label|title)="([^"]+)"`)
	jsCall        = regexp.MustCompile(`\bt\("((?:[^"\\]|\\.)*)"`)
	jsMap         = regexp.MustCompile(`\{ audio: "([^"]+)", hls: "HLS", playlist: "([^"]+)", page: "([^"]+)" \}`)
)

// Every English text of the web interface must have a Hungarian translation,
// so switching languages never leaves stray English behind.
func TestWebInterfaceIsFullyTranslated(t *testing.T) {
	hungarian := i18n.Dictionary(i18n.Hungarian)
	page, err := webFiles.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	// Every embedded script is scanned; time.js has no t() calls by design.
	scripts, err := fs.Glob(webFiles, "web/*.js")
	if err != nil || len(scripts) < 2 {
		t.Fatalf("embedded scripts: %v %v", scripts, err)
	}
	var script []byte
	for _, name := range scripts {
		content, err := webFiles.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		script = append(append(script, content...), '\n')
	}
	var texts []string
	body := string(page)
	// The language list has every language with its own name.
	list := regexp.MustCompile(`(?s)<select id="language".*?</select>`).FindString(body)
	var want strings.Builder
	for _, language := range i18n.Languages {
		fmt.Fprintf(&want, `<option value="%[1]s" lang="%[1]s">%[2]s</option>`, language.Code, language.Name)
	}
	if list != `<select id="language" translate="no">`+want.String()+`</select>` {
		t.Errorf("language list: %s", list)
	}
	body = regexp.MustCompile(`(?s)<select id="language".*?</select>|<code>.*?</code>`).ReplaceAllString(body, "<x>")
	for _, match := range htmlText.FindAllStringSubmatch(body, -1) {
		texts = append(texts, match[1])
	}
	for _, match := range htmlAttribute.FindAllStringSubmatch(body, -1) {
		texts = append(texts, match[1])
	}
	for _, match := range jsCall.FindAllStringSubmatch(string(script), -1) {
		texts = append(texts, strings.ReplaceAll(match[1], `\"`, `"`))
	}
	for _, match := range jsMap.FindAllStringSubmatch(string(script), -1) {
		texts = append(texts, match[1:]...)
	}
	checked := 0
	for _, text := range texts {
		text = strings.TrimSpace(text)
		if text == "" || !regexp.MustCompile(`[A-Za-z]{2}`).MatchString(text) || text == "OASA" ||
			regexp.MustCompile(`^(MP3|Opus|AAC|AAC 128k|Archive\.org|HLS|mono)$`).MatchString(text) {
			continue
		}
		checked++
		if _, ok := hungarian[text]; !ok {
			t.Errorf("no Hungarian translation for %q", text)
		}
	}
	if checked < 180 {
		t.Fatalf("only %d texts checked; the extraction is broken", checked)
	}
}

func TestLanguageDefaultAndDictionaryAreServed(t *testing.T) {
	s := New(nil, "", "", false)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://example.test"+path, nil))
		return w
	}
	if body := get("/").Body.String(); !strings.Contains(body, `<html lang="en">`) {
		t.Fatal("English is not the default")
	}
	for _, language := range i18n.Languages[1:] {
		s.Language = language.Code
		if body := get("/").Body.String(); !strings.Contains(body, `<html lang="`+language.Code+`">`) {
			t.Errorf("configured default %s not applied", language.Code)
		}
		w := get("/assets/i18n/" + language.Code + ".json")
		var dictionary map[string]string
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &dictionary) != nil ||
			dictionary["Save station"] != i18n.T(language.Code, "Save station") || dictionary["Save station"] == "" {
			t.Errorf("%s dictionary: %d %.200s", language.Code, w.Code, w.Body)
		}
	}
	for _, name := range []string{"xx.json", "en.json", "de", "../de.json"} {
		if code := get("/assets/i18n/" + name).Code; code != http.StatusUnauthorized {
			t.Errorf("%s: %d; it should fall through to the authenticated API", name, code)
		}
	}
}

func TestTelegramRepliesFollowConfiguredLanguage(t *testing.T) {
	for language, want := range map[string]string{"": "/help - help", "en": "/clip ID START END", "hu": "/clip ID KEZDET VÉG - részlet, legfeljebb 12 óra"} {
		h := &TelegramCommands{Language: language}
		reply, err := h.Handle(t.Context(), nil, telegram.AcceptedUpdate{Command: "help"})
		if err != nil || !strings.Contains(reply, want) {
			t.Errorf("language %q: %v %q", language, err, reply)
		}
	}
	if reply, err := (&TelegramCommands{Language: "hu"}).Handle(t.Context(), nil, telegram.AcceptedUpdate{Command: "help"}); err != nil ||
		!strings.Contains(reply, "/days ID [OLDAL] - napi archívum") || !strings.Contains(reply, "Fájlletöltés: csak adminoknak.") {
		t.Errorf("Hungarian download help: %v %q", err, reply)
	}
	if got := telegramText("hu", "Állomások", nil); !strings.HasSuffix(got, "Nincs megjeleníthető adat.") {
		t.Errorf("empty list: %q", got)
	}
}

// webTranslate mirrors t() in app.js: an exact dictionary entry, otherwise
// the first "{0}" template (in the served JSON's sorted key order) whose
// pattern matches, with every captured part translated in turn.
func webTranslate(dictionary map[string]string, text string) string {
	if out, ok := dictionary[text]; ok {
		return out
	}
	keys := make([]string, 0, len(dictionary))
	for key := range dictionary {
		if regexp.MustCompile(`\{\d+\}`).MatchString(key) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		parts := regexp.MustCompile(`\{\d+\}`).Split(key, -1)
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		match := regexp.MustCompile(`(?s)^` + strings.Join(parts, "(.*?)") + `$`).FindStringSubmatch(text)
		if match == nil {
			continue
		}
		return regexp.MustCompile(`\{(\d+)\}`).ReplaceAllStringFunc(dictionary[key], func(ref string) string {
			index, _ := strconv.Atoi(ref[1 : len(ref)-1])
			return webTranslate(dictionary, match[index+1])
		})
	}
	return text
}

// The recorder's encoding decisions are shown in the station list and the
// capacity panel; in no other language may their English wording remain.
func TestRecorderDecisionsAreTranslated(t *testing.T) {
	sources := []recorder.SourceInfo{
		{Codec: "mp3", BitRate: 128000, Channels: 2, SampleRate: 44100},
		{Codec: "mp3", BitRate: 32000, Channels: 1, SampleRate: 22050},
		{Codec: "flac", Channels: 2, SampleRate: 44100},
		{Codec: "aac", BitRate: 64000, Channels: 2, SampleRate: 44100},
		{Codec: "ac3", BitRate: 448000, Channels: 6, SampleRate: 48000},
		{Codec: "pcm_s16le", BitRate: 1411200, Channels: 2, SampleRate: 44100},
		{Codec: "opus", BitRate: 256000, Channels: 2, SampleRate: 48000},
	}
	profiles := []recorder.Profile{recorder.Copy, recorder.Efficient, recorder.Lossless, recorder.Auto, recorder.AutoCompact,
		recorder.Music64, recorder.Music96, recorder.Music128, recorder.Speech24, recorder.Speech32}
	decisions := map[string]bool{"legacy mp3 128k": true}
	for _, profile := range profiles {
		for _, source := range sources {
			plan, err := profile.PlanWith(source, recorder.DefaultEffort())
			if err != nil || plan.Decision == "copy" {
				continue
			}
			decisions[plan.Decision] = true
			decisions[plan.Decision+", level 8"] = true
		}
	}
	if !decisions["flac (lossless re-encode of flac for continuous timestamps), level 8"] {
		t.Fatalf("FLAC re-encode decision missing: %v", decisions)
	}
	english := regexp.MustCompile(`\b(re-encode|lossless|cannot|copied|capped|compacted|source|level|legacy)\b`)
	for _, language := range i18n.Languages[1:] {
		dictionary := i18n.Dictionary(language.Code)
		for decision := range decisions {
			got := webTranslate(dictionary, decision)
			// The French word for a source is the same.
			if english.MatchString(got) && !(language.Code == "fr" && english.FindString(strings.ReplaceAll(got, "source", "")) == "") {
				t.Errorf("%q is shown in %s as %q", decision, language.Code, got)
			}
		}
	}
	if got := webTranslate(i18n.Dictionary(i18n.Hungarian), "opus 48k (efficient re-encode of mp3 128k), level 10"); got != "opus 48k (mp3 128k hatékony újrakódolása), 10. szint" {
		t.Errorf("template translation: %q", got)
	}
}

// Every validation error of the "Data and storage caps" form (usage.Parse,
// reported as the API detail) must have a Hungarian translation, either by
// its exact text or, where the text starts with the setting's name, by the
// "{0} ..." template the interface's t() resolves.
func TestUsageCapValidationErrorsAreTranslated(t *testing.T) {
	hungarian := i18n.Dictionary(i18n.Hungarian)
	invalid := []map[string]string{
		{"OASA_STORAGE_CAP": "lots"}, {"OASA_STORAGE_CAP": "1KiB"}, {"OASA_STORAGE_CAP_ACTION": "shred"},
		{"OASA_DATA_CAP_IN": "much"}, {"OASA_DATA_CAP_OUT": "much"}, {"OASA_DATA_CAP_RESET_DAY": "31"},
		{"OASA_DATA_CAP_ENFORCE": "maybe"}, {"OASA_S3_CAP_PRESET": "r2-free", "OASA_S3_STORAGE_CLASS": "INFREQUENT_ACCESS"},
		{"OASA_S3_CAP_PRESET": "gold"}, {"OASA_S3_MAX_STORED_BYTES": "x"}, {"OASA_S3_MAX_CLASS_A_PER_MONTH": "1.5"},
		{"OASA_FTP_MAX_UPLOAD_BYTES_PER_MONTH": "x"}, {"OASA_S3_RECONCILE": "sometimes"},
	}
	for _, settings := range invalid {
		_, err := usage.Parse(func(key string) string { return settings[key] })
		if err == nil {
			t.Fatalf("%v: accepted", settings)
		}
		text := err.Error()
		if _, ok := hungarian[text]; ok {
			continue
		}
		if key, rest, found := strings.Cut(text, " "); found && strings.HasPrefix(key, "OASA_") {
			if _, ok := hungarian["{0} "+rest]; ok {
				continue
			}
		}
		t.Errorf("no Hungarian translation for %q", text)
	}
}
