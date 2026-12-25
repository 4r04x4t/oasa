package telegram

import (
	"strings"
	"testing"
)

// The limits count characters: a Russian message of 4,096 letters is 8,192
// bytes and still one message.
func TestLengthCountsCharactersNotBytes(t *testing.T) {
	for text, want := range map[string]int{"": 0, "abc": 3, "őű": 2, "Станция": 7, "🎵a": 3, "\xff": 1} {
		if got := Length(text); got != want {
			t.Errorf("Length(%q) = %d, want %d", text, got, want)
		}
	}
	for _, test := range []struct {
		text  string
		limit int
		want  string
	}{{"Станция", 3, "Ста"}, {"a🎵b", 2, "a"}, {"a🎵b", 3, "a🎵"}, {"abc", 5, "abc"}, {"abc", 0, ""}} {
		if got := Cut(test.text, test.limit); got != test.want {
			t.Errorf("Cut(%q, %d) = %q, want %q", test.text, test.limit, got, test.want)
		}
	}
	if err := (Reply{Text: strings.Repeat("я", 4096)}).validate(1); err != nil {
		t.Errorf("a full Russian message is refused: %v", err)
	}
	if (Reply{Text: strings.Repeat("я", 4097)}).validate(1) == nil || (Reply{Text: strings.Repeat("a", 4097)}).validate(1) == nil {
		t.Error("a message that is too long is accepted")
	}
}
