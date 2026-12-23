// Package i18n holds the user-facing translations. English is the source
// and default language; every other language maps English text to its own.
// Keys are the exact English strings (or fmt formats), so untranslated text
// falls back to English instead of disappearing.
package i18n

import (
	"cmp"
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

var dictionaries = map[string]map[string]string{Hungarian: hungarian}

// Parse validates a language setting; empty means English.
func Parse(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", English:
		return English, nil
	case Hungarian:
		return Hungarian, nil
	}
	return "", errors.New("language must be en or hu")
}

// T returns text in lang, or the English text when there is no translation.
func T(lang, text string) string {
	if translated, ok := dictionaries[lang][text]; ok {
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

// templates are the templates of every language, the longest first.
var templates = sync.OnceValue(func() map[string][]template {
	out := map[string][]template{}
	for lang, dictionary := range dictionaries {
		var keys []string
		for key := range dictionary {
			if placeholders.MatchString(key) {
				keys = append(keys, key)
			}
		}
		slices.SortFunc(keys, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
		for _, key := range keys {
			parts := placeholders.Split(key, -1)
			for i := range parts {
				parts[i] = regexp.QuoteMeta(parts[i])
			}
			out[lang] = append(out[lang], template{regexp.MustCompile("(?s)^" + strings.Join(parts, "(.*?)") + "$"), dictionary[key]})
		}
	}
	return out
})

// Message is T for a stored message, which can embed values: like the web
// interface it also looks for a key with {0}, {1}… in their place.
func Message(lang, text string) string {
	if translated := T(lang, text); translated != text {
		return translated
	}
	for _, t := range templates()[lang] {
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
	source := dictionaries[lang]
	if source == nil {
		return nil
	}
	out := make(map[string]string, len(source))
	for key, value := range source {
		out[key] = value
	}
	return out
}
