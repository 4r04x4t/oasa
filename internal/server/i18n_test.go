package server

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/telegram"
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
		if text == "" || !regexp.MustCompile(`[A-Za-z]{2}`).MatchString(text) || text == "OASA" || text == "Language / Nyelv" ||
			regexp.MustCompile(`^(MP3|Opus|AAC|AAC 128k|Stream URL|Archive\.org|HLS|mono)$`).MatchString(text) {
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
	s.Language = i18n.Hungarian
	if body := get("/").Body.String(); !strings.Contains(body, `<html lang="hu">`) {
		t.Fatal("configured Hungarian default not applied")
	}
	w := get("/assets/i18n/hu.json")
	var dictionary map[string]string
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &dictionary) != nil || dictionary["Save station"] != "Állomás mentése" {
		t.Fatalf("dictionary: %d %.200s", w.Code, w.Body)
	}
	if get("/assets/i18n/de.json").Code != http.StatusUnauthorized {
		t.Fatal("unknown language file should fall through to the authenticated API")
	}
}

func TestTelegramRepliesFollowConfiguredLanguage(t *testing.T) {
	for language, want := range map[string]string{"": "/help - help", "en": "/clip ID START END", "hu": "/clip ID KEZDET VÉG - MP3 részlet"} {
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
