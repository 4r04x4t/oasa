package server

import (
	"context"
	"strings"
	"testing"

	"onlineaudiostreamarchiver/internal/i18n"
)

// A command an allowed user got wrong is answered with its /help line, so the
// bot does not look dead.
func TestMistypedTelegramCommandsAreAnswered(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Main','main','https://a.example/','x')`); err != nil {
		t.Fatal(err)
	}
	const usage, unknown = "This command could not be read. Usage:", "Unknown command; /help lists the commands."
	for text, want := range map[string]string{
		"/timeline 1 2026-12-9":          "Invalid date; use YYYY-MM-DD.",
		"/clip 1 2026-03-01 14:00 15:00": usage + "\n/clip ID START END - ",
		"/stationz":                      unknown,
	} {
		if got := dispatchTelegram(t, db, &TelegramCommands{}, text); !strings.HasPrefix(got, want) {
			t.Errorf("%q is answered with %q, want %q", text, got, want)
		}
	}
	// Every command has a line of its own.
	for name, line := range map[string]string{
		"help": "/help - ", "stations": "/stations - ", "now": "/now ID", "history": "/history ID", "archives": "/archives ID",
		"timeline": "/timeline ID", "jobs": "/jobs - ", "clips": "/clips [", "get": "/get JOB", "days": "/days ID", "day": "/day ID",
		"metalog": "/metalog ID", "clip": "/clip ID", "clip_mp3": "/clip ID", "clip_opus": "/clip_opus,", "clip_flac": "/clip_opus,",
		"clip_copy": "/clip_opus,", "share": "/share JOB", "start_recording": "/start_recording ID", "stop_recording": "/start_recording ID",
		"transcribe": "/transcribe ID", "transcript": "/transcript JOB", "search": "/search TEXT", "programmes": "/programmes ID",
		"programme_clip": "/programme_clip PROGRAMME", "top": "/top ID", "plays": "/plays ID", "limits": "/limits - ", "usage": "/usage - ",
		"send": "/send JOB", "refresh": "/refresh ID", "backups": "/backups - ", "backup": "/backup - ", "config": "/config - ", "ops": "/ops - ",
		"delete_clip": "/delete_clip JOB", "delete_day": "/delete_clip JOB", "delete_range": "/delete_clip JOB", "confirm": "/confirm,",
		"cancel_op": "/confirm,", "uploads": "/uploads - ", "stream": "/stream ID", "ia": "/ia,", "ia_station": "/ia,", "ia_set": "/ia_set ID",
		"ia_confirm_rights": "/ia_confirm_rights ID", "ia_pause": "/ia_pause,", "ia_resume": "/ia_pause,", "ia_retry": "/ia_pause,",
		"ia_skip": "/ia_pause,", "apply": "/ia_keys ACCESS", "servers": "/servers - ", "server": "/server ID", "mount": "/mount ID",
		"observe": "/observe URL", "unobserve": "/observe URL", "summary": "/summary ID", "translate": "/translate JOB", "ask": "/ask ID",
	} {
		if got := handleReply(t, db, &TelegramCommands{}, as(viewer, "mistyped", name), nil).Text; !strings.HasPrefix(got, usage+"\n"+line) {
			t.Errorf("/%s is answered with %q", name, got)
		}
	}
	// "/start x" is not a request to record.
	if got := handleReply(t, db, &TelegramCommands{}, as(viewer, "mistyped", "start"), nil).Text; got != (&TelegramCommands{}).help() {
		t.Errorf("/start is answered with %q", got)
	}
	hungarian := i18n.Dictionary(i18n.Hungarian)
	for name, want := range map[string]string{"now": hungarian[usage] + "\n" + hungarian["/now ID - current title"], "stationz": hungarian[unknown]} {
		if got := handleReply(t, db, &TelegramCommands{Language: "hu"}, as(viewer, "mistyped", name), nil).Text; got != want || want == "" {
			t.Errorf("Hungarian /%s: %q", name, got)
		}
	}
}
