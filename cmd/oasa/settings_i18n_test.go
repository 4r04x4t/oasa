package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/i18n"
	"onlineaudiostreamarchiver/internal/server"
	settingdefs "onlineaudiostreamarchiver/internal/settings"
)

// The error of a wrong value typed in All settings is shown through the web
// interface's t(), so the Hungarian dictionary needs its text or a "{0}"
// template for it. Choices and switches are lists there and secrets are not
// checked by format, so only typed values are tried.
func TestTypedSettingErrorsAreTranslated(t *testing.T) {
	hungarian := i18n.Dictionary(i18n.Hungarian)
	placeholder := regexp.MustCompile(`\{\d+\}`)
	var templates []*regexp.Regexp
	for key := range hungarian {
		if placeholder.MatchString(key) {
			parts := placeholder.Split(key, -1)
			for i := range parts {
				parts[i] = regexp.QuoteMeta(parts[i])
			}
			templates = append(templates, regexp.MustCompile(`(?s)^`+strings.Join(parts, `(.*?)`)+`$`))
		}
	}
	translated := func(text string) bool {
		if _, ok := hungarian[text]; ok {
			return true
		}
		for _, template := range templates {
			if template.MatchString(text) {
				return true
			}
		}
		return false
	}
	storage := t.TempDir()
	defaults := settingdefs.Lookup(map[string]string{}, func(string) string { return "" })
	rejected := 0
	check := func(values map[string]string) {
		t.Helper()
		_, err := settingsFrom(func(key string) string {
			if value, ok := values[key]; ok {
				return value
			}
			if key == "OASA_STORAGE" {
				return storage
			}
			return defaults(key)
		})
		if err == nil {
			return
		}
		rejected++
		if !translated(err.Error()) {
			t.Errorf("no Hungarian translation for %q", err)
		}
	}
	for _, d := range settingdefs.Definitions {
		if d.Bootstrap || d.Kind == settingdefs.Secret || d.Kind == settingdefs.Bool || d.Kind == settingdefs.Choice {
			continue
		}
		check(map[string]string{d.Key: "definitely wrong"})
	}
	if rejected < 40 {
		t.Fatalf("only %d settings rejected the wrong value; the check is broken", rejected)
	}
	// Settings that are checked only when the rest of their group is set.
	for _, group := range []struct{ valid, wrong map[string]string }{
		{map[string]string{"OASA_S3_ENDPOINT": "https://s3.example.test", "OASA_S3_BUCKET": "bucket", "OASA_S3_ACCESS_KEY": "access", "OASA_S3_SECRET_KEY": "secret"},
			map[string]string{"OASA_S3_ENDPOINT": "http://s3.example.test", "OASA_S3_BUCKET": "B", "OASA_S3_PREFIX": "a b", "OASA_S3_REGION": "a b", "OASA_S3_STORAGE_CLASS": "a b"}},
		{map[string]string{"OASA_FTP_URL": "ftp://ftp.example.test/oasa", "OASA_FTP_USER": "user", "OASA_FTP_PASSWORD": "secret"},
			map[string]string{"OASA_FTP_URL": "ftps://ftp.example.test/oasa", "OASA_FTP_CERT_SHA256": "x"}},
		{map[string]string{"OASA_TELEGRAM_TOKEN": "123456:" + strings.Repeat("a", 35), "OASA_TELEGRAM_USERS": "1", "OASA_TELEGRAM_CHATS": "1"},
			map[string]string{"OASA_TELEGRAM_USERS": "x", "OASA_TELEGRAM_CHATS": "x", "OASA_TELEGRAM_ADMINS": "2", "OASA_TELEGRAM_ALERT_CHATS": "2"}},
	} {
		for key, value := range group.wrong {
			values := map[string]string{}
			for k, v := range group.valid {
				values[k] = v
			}
			values[key] = value
			before := rejected
			check(values)
			if rejected == before {
				t.Errorf("%s=%q was accepted", key, value)
			}
		}
	}
}

// The button that starts a deletion or move must not carry the noun used for
// a start time.
func TestManagementSubmitButtonIsNotLabelledAsAStartTime(t *testing.T) {
	w := httptest.NewRecorder()
	server.New(nil, "", "", false).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://example.test/", nil))
	match := regexp.MustCompile(`<button id="manage-submit"[^>]*>([^<]+)</button>`).FindStringSubmatch(w.Body.String())
	if match == nil {
		t.Fatal("manage-submit button not found")
	}
	label := i18n.Dictionary(i18n.Hungarian)[match[1]]
	if label == "" || label == "Kezdet" {
		t.Errorf("the button %q is shown in Hungarian as %q", match[1], label)
	}
}
