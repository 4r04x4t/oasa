// Package i18n holds the user-facing translations. English is the source
// and default language; every other language maps English text to its own.
// Keys are the exact English strings (or fmt formats), so untranslated text
// falls back to English instead of disappearing.
//
// Hungarian is in hungarian.go. Every other language is a JSON file named
// after its code with the same keys; it is read when it is first used, so
// languages nobody chose cost no memory. To add a language, add its file
// and its line in Languages.
package i18n

import (
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	English   = "en"
	Hungarian = "hu"
)

// Language is a language of the interface, with its name in that language.
type Language struct{ Code, Name string }

// Languages are the supported languages in the order they are offered.
var Languages = []Language{
	{English, "English"},
	{Hungarian, "Magyar"},
	{"cs", "Čeština"},
	{"de", "Deutsch"},
	{"es", "Español"},
	{"fr", "Français"},
	{"it", "Italiano"},
	{"pl", "Polski"},
	{"ro", "Română"},
	{"sk", "Slovenčina"},
	{"ru", "Русский"},
	{"uk", "Українська"},
}

//go:embed *.json
var files embed.FS

// dictionaries and templates have one loader for each language but English.
var (
	dictionaries = map[string]func() map[string]string{Hungarian: func() map[string]string { return hungarian }}
	templates    = map[string]func() []template{}
)

func init() {
	for _, language := range Languages {
		code := language.Code
		if code == English {
			continue
		}
		if code != Hungarian {
			dictionaries[code] = sync.OnceValue(func() map[string]string { return readDictionary(code) })
		}
		templates[code] = sync.OnceValue(func() []template { return templatesOf(dictionaries[code]()) })
	}
}

// readDictionary reads an embedded file. The tests read every file, so a
// broken one cannot be released; here it would only mean English text.
func readDictionary(code string) map[string]string {
	content, err := files.ReadFile(code + ".json")
	if err != nil {
		return nil
	}
	var out map[string]string
	if json.Unmarshal(content, &out) != nil {
		return nil
	}
	return out
}

func dictionary(lang string) map[string]string {
	if load, ok := dictionaries[lang]; ok {
		return load()
	}
	return nil
}

// Codes returns the codes of the supported languages.
func Codes() []string {
	out := make([]string, len(Languages))
	for i, language := range Languages {
		out[i] = language.Code
	}
	return out
}

// Parse validates a language setting; empty means English.
func Parse(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return English, nil
	}
	if slices.Contains(Codes(), value) {
		return value, nil
	}
	return "", errors.New("language must be one of: " + strings.Join(Codes(), ", "))
}

// T returns text in lang, or the English text when there is no translation.
func T(lang, text string) string {
	if translated, ok := dictionary(lang)[text]; ok {
		return translated
	}
	return text
}

// template is a key that stands for messages with values in place of {0},
// {1}…
type template struct {
	pattern     *regexp.Regexp
	translation string
}

var placeholders = regexp.MustCompile(`\{\d+\}`)

// templatesOf returns the templates of a dictionary, the longest first.
func templatesOf(dictionary map[string]string) []template {
	var keys []string
	for key := range dictionary {
		if placeholders.MatchString(key) {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	var out []template
	for _, key := range keys {
		parts := placeholders.Split(key, -1)
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		out = append(out, template{regexp.MustCompile("(?s)^" + strings.Join(parts, "(.*?)") + "$"), dictionary[key]})
	}
	return out
}

// Message is T for a stored message, which can embed values: like the web
// interface it also looks for a key with {0}, {1}… in their place.
func Message(lang, text string) string {
	if translated := T(lang, text); translated != text {
		return translated
	}
	load, ok := templates[lang]
	if !ok {
		return text
	}
	for _, t := range load() {
		if values := t.pattern.FindStringSubmatch(text); values != nil {
			return placeholders.ReplaceAllStringFunc(t.translation, func(name string) string {
				n, err := strconv.Atoi(name[1 : len(name)-1])
				if err != nil || n+1 >= len(values) {
					return name
				}
				return T(lang, values[n+1])
			})
		}
	}
	return text
}

// Tf translates an fmt format and then formats it.
func Tf(lang, format string, args ...any) string {
	return fmt.Sprintf(T(lang, format), args...)
}

// Dictionary returns a copy of the translations for lang (nil for English),
// for the web interface.
func Dictionary(lang string) map[string]string {
	source := dictionary(lang)
	if source == nil {
		return nil
	}
	out := make(map[string]string, len(source))
	for key, value := range source {
		out[key] = value
	}
	return out
}
