package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/telegram"
)

func TestTelegramTimelineReport(t *testing.T) {
	ctx := context.Background()
	db, err := OpenDatabase(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return day.Add(d).Format(time.RFC3339Nano) }
	long := strings.Repeat("Ő", 3000)
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES
		(1,'Test FM','test','https://invalid.example','2026-01-01'),(2,'Gappy','gappy','https://invalid.example','2026-01-01'),
		(3,?,'long','https://invalid.example','2026-01-01')`, long); err != nil {
		t.Fatal(err)
	}
	insert := func(id, station int64, from, to time.Duration) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,status,created_at)
			VALUES(?,?,'a.mp3','/nonexistent/a.mp3',?,?,'completed','2026-01-01')`, id, station, at(from), at(to)); err != nil {
			t.Fatal(err)
		}
	}
	insert(1, 1, 0, 14*time.Hour+40*time.Minute)
	insert(2, 1, 16*time.Hour, 16*time.Hour+30*time.Minute)
	insert(3, 1, 17*time.Hour, 24*time.Hour)
	insert(4, 3, 0, 24*time.Hour)
	for k := 0; k < 12; k++ {
		insert(int64(10+k), 2, time.Duration(2*k)*time.Minute, time.Duration(2*k+1)*time.Minute)
	}
	if _, err := db.Exec(`INSERT INTO go_salvaged_segments VALUES(2,'partial segment of an interrupted run','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	reply := func(h *TelegramCommands, argument string) string {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		text, err := h.Handle(ctx, tx, telegram.AcceptedUpdate{Command: "timeline", Argument: argument})
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	later := func() time.Time { return day.Add(36 * time.Hour) }
	h := &TelegramCommands{Now: later}
	got := reply(h, "1:2026-12-09")
	want := strings.Join([]string{
		"Test FM - recordings on 2026-12-09 (UTC)",
		"00-11 ████████████",
		"12-23 ██▒·▒███████",
		"█ recorded, ▒ partly, ░ little, · nothing",
		"Recorded: 22 h 10 min (92%)",
		"Salvaged parts: 1",
		"Gaps:",
		"14:40:00 – 16:00:00",
		"16:30:00 – 17:00:00",
	}, "\n")
	if got != want {
		t.Fatalf("reply:\n%s\nwant:\n%s", got, want)
	}
	h.PublicURL = "https://oasa.example"
	if got := reply(h, "1:2026-12-09"); !strings.HasSuffix(got, "\nhttps://oasa.example/?station=1&date=2026-12-09") {
		t.Fatalf("link missing:\n%s", got)
	}
	// Today: hours after now are left out and the gap ends now.
	h = &TelegramCommands{Now: func() time.Time { return day.Add(15*time.Hour + 30*time.Minute) }}
	got = reply(h, "1")
	if !strings.Contains(got, "\n12-23 ██▒·\n") || !strings.Contains(got, "\n14:40:00 – 15:30:00") ||
		strings.Contains(got, "16:00:00") || !strings.Contains(got, "(94%)") || strings.Contains(got, "Salvaged") {
		t.Fatalf("today:\n%s", got)
	}
	h = &TelegramCommands{Now: later, Language: "hu"}
	if got := reply(h, "1:2026-12-09"); !strings.HasPrefix(got, "Test FM - felvételek, 2026-12-09 (UTC)\n") ||
		!strings.Contains(got, "Rögzítve: 22 óra 10 perc (92%)") || !strings.Contains(got, "Kimaradások:") {
		t.Fatalf("Hungarian:\n%s", got)
	}
	h = &TelegramCommands{Now: later}
	if got := reply(h, "99"); got != "Station not found." {
		t.Fatalf("unknown station: %q", got)
	}
	if got := reply(h, "1:2026-13-01"); got != "Invalid date; use YYYY-MM-DD." {
		t.Fatalf("invalid date: %q", got)
	}
	if got := reply(h, "1:yesterday"); got != "Invalid date; use YYYY-MM-DD." {
		t.Fatalf("invalid date: %q", got)
	}
	if got := reply(h, "x:2026-12-09"); got != "Invalid station ID." {
		t.Fatalf("invalid station: %q", got)
	}
	if got := reply(&TelegramCommands{Now: later, Language: "hu"}, "1:2026-13-01"); got != "Érvénytelen dátum; a forma ÉÉÉÉ-HH-NN." {
		t.Fatalf("Hungarian invalid date: %q", got)
	}
	if got := reply(h, "1:2026-12-01"); !strings.Contains(got, "\nNo recordings on this day.") {
		t.Fatalf("empty day: %q", got)
	}
	if got := reply(h, "1:2027-01-01"); !strings.Contains(got, "\nNo recordings on this day.") {
		t.Fatalf("future day: %q", got)
	}
	got = reply(h, "2:2026-12-09")
	if !strings.Contains(got, "\n00:01:00 – 00:02:00\n") || !strings.HasSuffix(got, "\n… and 2 more") ||
		strings.Count(got, " – ") != 10 {
		t.Fatalf("many gaps:\n%s", got)
	}
	if got := reply(h, "3:2026-12-09"); telegram.Length(got) > 4000 {
		t.Fatalf("long name reply has %d characters", telegram.Length(got))
	}
	help, err := (&TelegramCommands{}).Handle(ctx, nil, telegram.AcceptedUpdate{Command: "help"})
	if err != nil || !strings.Contains(help, "/timeline ID [DAY]") {
		t.Fatalf("help: %v %q", err, help)
	}
}
