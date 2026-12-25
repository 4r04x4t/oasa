package server

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/internetarchive"
	"onlineaudiostreamarchiver/internal/settings"
)

// The hashes are those of the program before OASA_ARCHIVE_SUBJECTS existed.
// Another hash would rewrite every uploaded day that is kept up to date. The
// station named like a subject had it twice, so it still has.
func TestDefaultSubjectsKeepTheMetadataHash(t *testing.T) {
	d := goldenDay()
	defaults, err := settings.ParseArchiveSubjects("")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ title, station, want string }{
		{"Test <Radio> – 2026-03-01 (UTC)", d.station, "627f36a8dde7f2068971730126aa395c5b8bc536ff697ab15c53809a6f4576a5"},
		{"radio – 2026-03-01 (UTC)", "radio", "32ea55721e42b11a442c0ac0bf3623413f438170eb40da4f00017277e1f7e4ee"},
	} {
		for name, s := range map[string]*Server{"not set": {}, "the default": {ArchiveSubjects: defaults},
			"extra fields": {ArchiveExtra: map[string]string{"creator": "x"}}} {
			if got := metadataHash(s.dailyUploadMetadata(c.title, d.description(), d.day, c.station)); got != c.want {
				t.Errorf("%s, station %s: hash %s", name, c.station, got)
			}
		}
	}
	custom := &Server{ArchiveSubjects: []string{"jazz"}}
	first, second := custom.dailyUploadMetadata("a", "", d.day, "One"), custom.dailyUploadMetadata("a", "", d.day, "Two")
	if !reflect.DeepEqual(first.Subjects, []string{"jazz", "One"}) || !reflect.DeepEqual(second.Subjects, []string{"jazz", "Two"}) {
		t.Errorf("subjects %v %v", first.Subjects, second.Subjects)
	}
}

// An uploaded day is not written again when the settings are saved with their
// defaults, or when extra fields are added; new subjects are written once.
func TestArchiveSubjectsOfAnUploadedDay(t *testing.T) {
	s, fake, _ := uploadingFixture(t, "update_metadata=1")
	ctx := context.Background()
	const item = "testradio-20260301"
	if got := fake.items[item].Metadata.Subjects; !reflect.DeepEqual(got, []string{"radio", "radio recording", "Test Radio"}) {
		t.Fatalf("subjects of the new item: %q", got)
	}
	now := s.clock()
	s.Now = func() time.Time { return now }
	pass := func(want int) {
		t.Helper()
		if err := s.scanDailyUpdates(ctx, false); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			now = now.Add(2 * time.Hour)
			if err := s.processArchiveMetadata(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if status, message := metadataState(t, s); status != "current" || len(fake.writes) != want {
			t.Fatalf("%s %s, %d writes, want %d", status, message, len(fake.writes), want)
		}
	}
	pass(0)
	s.ArchiveSubjects, s.ArchiveExtra = []string{"radio", "radio recording"}, map[string]string{"creator": "Me"}
	pass(0)
	s.ArchiveSubjects = []string{"rádió", "Hungary"}
	pass(1)
	if got := fake.items[item].Metadata; !reflect.DeepEqual(got.Subjects, []string{"rádió", "Hungary", "Test Radio"}) || got.Extra["creator"] != "" {
		t.Errorf("after the change: %q %v", got.Subjects, got.Extra)
	}
	pass(1)
}

func TestArchiveExtraMetadataOfANewItem(t *testing.T) {
	const item = "testradio-20260301"
	upload := func(extra map[string]string) (*Server, map[string]string) {
		s, fake, _ := renderedDay(t, "")
		s.ArchiveExtra = extra
		if _, err := s.DB.Exec(`INSERT INTO go_station_options(station_id,location,country,latitude,longitude,updated_at) VALUES(1,'Budapest','HU',47.5,19.04,'x')`); err != nil {
			t.Fatal(err)
		}
		if err := s.processArchiveUpload(context.Background()); err != nil {
			t.Fatal(err)
		}
		if fake.uploadCount() != 1 || fake.options[0].NoMeta {
			t.Fatalf("uploads %v %+v", fake.uploads, fake.options)
		}
		return s, fake.items[item].Metadata.Extra
	}
	_, before := upload(nil)
	if before["oasa-station"] != "test" || before["coverage"] == "" || before["creator"] != "" {
		t.Fatalf("without the setting: %v", before)
	}
	// What OASA knows itself is not replaced.
	set := map[string]string{"creator": "My Radio Archive", "language": "hun", "coverage": "nowhere"}
	s, after := upload(set)
	want := map[string]string{"creator": "My Radio Archive", "language": "hun"}
	for name, value := range before {
		want[name] = value
	}
	if after["oasa-audio-md5"] = want["oasa-audio-md5"]; !reflect.DeepEqual(after, want) {
		t.Errorf("fields %v, want %v", after, want)
	}
	if len(set) != 3 || set["oasa-station"] != "" {
		t.Errorf("the setting was changed: %v", set)
	}
	// The items of clips and indexes get them too.
	for _, kind := range []string{"clip", "index"} {
		m, _, err := s.uploadMetadata(context.Background(), archiveCandidate{kind: kind, title: "x"}, "", "", uploadPlan{})
		if err != nil || m.Extra["creator"] != "My Radio Archive" {
			t.Errorf("%s: %v %v", kind, m, err)
		}
	}
}

func TestArchiveVerifyDeadline(t *testing.T) {
	for _, c := range []struct{ set, limit time.Duration }{{0, 24 * time.Hour}, {time.Hour, time.Hour}, {336 * time.Hour, 336 * time.Hour}} {
		s, fake, _ := renderedDay(t, "")
		s.ArchiveVerifyDeadline = c.set
		ctx := context.Background()
		if err := s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
		fake.items = map[string]*internetarchive.Item{} // Archive.org does not list the file
		now := s.clock()
		s.Now = func() time.Time { return now }
		staged := now
		if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET staged_at=? WHERE kind='audio'`, copyStamp(staged)); err != nil {
			t.Fatal(err)
		}
		for _, step := range []struct {
			after time.Duration
			state string
		}{{c.limit, "staged"}, {c.limit + time.Second, "failed"}} {
			now = staged.Add(step.after)
			if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET updated_at='2000-01-01T00:00:00Z',next_check_at='' WHERE kind='audio'`); err != nil {
				t.Fatal(err)
			}
			if err := s.verifyArchiveUpload(ctx, "go_daily_archive_files"); err != nil {
				t.Fatal(err)
			}
			var status, message string
			if err := s.DB.QueryRow(`SELECT status,error FROM go_daily_archive_files WHERE kind='audio'`).Scan(&status, &message); err != nil {
				t.Fatal(err)
			}
			if status != step.state || (status == "failed") != strings.HasPrefix(message, "Not verified on Archive.org in time") {
				t.Errorf("setting %s: after %s: %s %q", c.set, step.after, status, message)
			}
		}
	}
}
