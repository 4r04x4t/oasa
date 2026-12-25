package telegram

import "unicode/utf16"

// Telegram limits messages to 4,096 and captions to 1,024 characters, not
// bytes: a Cyrillic letter is one character but two bytes.
const (
	maxTextLength    = 4096
	maxCaptionLength = 1024
)

// Length is the length of a text for Telegram's limits, in UTF-16 units
// (as Telegram counts message entities); an emoji counts as two, so it is
// never less than the number of characters.
func Length(text string) int {
	n := 0
	for _, r := range text {
		n += max(utf16.RuneLen(r), 1)
	}
	return n
}

// Cut returns the beginning of text that is at most limit long, never
// ending inside a character.
func Cut(text string, limit int) string {
	n := 0
	for i, r := range text {
		if n += max(utf16.RuneLen(r), 1); n > limit {
			return text[:i]
		}
	}
	return text
}
