// Package i18n holds the user-facing translations. English is the source
// and default language; every other language maps English text to its own.
// Keys are the exact English strings (or fmt formats), so untranslated text
// falls back to English instead of disappearing.
package i18n

import (
	"errors"
	"fmt"
	"strings"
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
