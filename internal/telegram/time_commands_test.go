package telegram

import (
	"strings"
	"testing"
	"time"
)

func TestParseTimeArgument(t *testing.T) {
	for _, test := range []struct {
		value string
		want  time.Time
		local bool
	}{
		{"2026-03-01T14:00", time.Date(2026, 3, 1, 14, 0, 0, 0, time.UTC), true},
		{"2026-03-01T14:00:05", time.Date(2026, 3, 1, 14, 0, 5, 0, time.UTC), true},
		{"2026-03-01T14:00:05.25", time.Date(2026, 3, 1, 14, 0, 5, 250_000_000, time.UTC), true},
		{"2026-03-01T13:00:00Z", time.Date(2026, 3, 1, 13, 0, 0, 0, time.UTC), false},
		{"2026-03-01T15:00:00+02:00", time.Date(2026, 3, 1, 13, 0, 0, 0, time.UTC), false},
	} {
		got, local, ok := ParseTimeArgument(test.value)
		if !ok || local != test.local || !got.Equal(test.want) {
			t.Errorf("%q => %v %v %v", test.value, got, local, ok)
		}
	}
	for _, value := range []string{"", "2026-03-01T14", "2026-03-01", "14:00", "2026-03-01 14:00", "2026-02-30T10:00",
		"2026-03-01T14:00:00.000000000000000000000000000Z"} {
		if _, _, ok := ParseTimeArgument(value); ok {
			t.Errorf("accepted %q", value)
		}
	}
	if len("2026-03-01T14:00:00.000000000000000000000000000Z") <= 40 {
		t.Fatal("the long value must exceed 40 bytes")
	}
}

func TestClipAndTranscribeAcceptStationTime(t *testing.T) {
	for _, text := range []string{
		"/clip 1 2026-03-01T14:00 2026-03-01T14:10",
		"/clip 1 2026-03-01T14:00:00.5 2026-03-01T15:00",
		"/clip 1 2026-03-01T14:00:00Z 2026-03-01T15:10:00+01:00",
		"/clip 1 2026-03-29T00:00 2026-03-29T13:59", // wall 13h59 ≤ 12h+2h; the worker checks exactly
		"/transcribe 2 2026-03-29T01:00 2026-03-29T05:30",
		"/transcribe 2 2026-01-01T12:00:00Z 2026-01-01T13:00:00Z",
	} {
		command, argument, ok := parseCommand(text, "")
		if !ok || argument != strings.Join(strings.Fields(text)[1:], " ") || command != strings.TrimPrefix(strings.Fields(text)[0], "/") {
			t.Errorf("%q => %q %q %v", text, command, argument, ok)
		}
	}
	for _, text := range []string{
		"/clip 1 2026-03-01T14:00 2026-03-01T13:10:00Z", // mixed forms
		"/clip 1 2026-03-01T14 2026-03-01T15",
		"/clip 1 2026-03-01 2026-03-02",
		"/clip 1 2026-03-01T14:00 2026-03-01T13:00", // local end before start
		"/clip 1 2026-03-01T14:00 2026-03-01T14:00", // empty
		"/clip 1 2026-03-01T00:00 2026-03-01T14:01", // wall 14h01 > 12h+2h
		"/clip 1 2026-03-01T00:00:00Z 2026-03-01T12:00:01Z",
		"/transcribe 2 2026-03-01T00:00 2026-03-01T06:01",
		"/clip 1 2026-03-01T14:00:00.00000000000000000000000 2026-03-01T14:10", // over 40 bytes
	} {
		if _, _, ok := parseCommand(text, ""); ok {
			t.Errorf("accepted %q", text)
		}
	}
}

func TestValidTimeRange(t *testing.T) {
	if !ValidTimeRange("2026-03-01T14:00", "2026-03-02T02:00", 12*time.Hour) ||
		!ValidTimeRange("2026-03-01T14:00", "2026-03-02T04:00", 12*time.Hour) ||
		ValidTimeRange("2026-03-01T14:00", "2026-03-02T04:01", 12*time.Hour) ||
		!ValidTimeRange("2026-03-01T14:00:00Z", "2026-03-02T02:00:00Z", 12*time.Hour) ||
		ValidTimeRange("2026-03-01T14:00:00Z", "2026-03-02T02:00:01Z", 12*time.Hour) {
		t.Fatal("range limits")
	}
}
