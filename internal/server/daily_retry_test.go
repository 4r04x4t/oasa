package server

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// The Archive.org files of a day are deleted. Its files here stay and can then
// be its only complete copy, because recordings are deleted or their volume is
// not mounted: Retry uploads them again instead of rendering the day anew.
func TestRetryKeepsTheOnlyCopyOfADeletedDay(t *testing.T) {
	const item = "testradio-20260301"
	keep := func(*Server) error { return nil }
	for _, test := range []struct {
		name   string
		change func(s *Server) error
		// rendered is set when Retry renders the day again.
		rendered bool
	}{
		{"part of the recordings deleted", func(s *Server) error {
			_, err := s.DB.Exec(`DELETE FROM segments WHERE id>2`)
			return err
		}, false},
		{"recordings volume not mounted", func(s *Server) error {
			return os.Rename(filepath.Join(s.Recordings, "test"), filepath.Join(s.Recordings, "detached"))
		}, false},
		{"notes lost", func(s *Server) error {
			return os.Remove(filepath.Join(s.Exports, "daily", "test", item+"-notes.r2.txt"))
		}, false},
		{"day file lost", func(s *Server) error {
			return os.Remove(filepath.Join(s.Exports, "daily", "test", item+".mp3"))
		}, true},
		{"nothing lost", keep, false},
		{"another item prefix", func(s *Server) error {
			_, err := s.DB.Exec(`UPDATE go_daily_archive_rules SET item_prefix='otherradio'`)
			return err
		}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, day := dailyFixture(t)
			if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at,late_transcripts)
				VALUES(1,1,1,'testradio','original','2026-03-01','x','x',1)`); err != nil {
				t.Fatal(err)
			}
			s.ArchiveUpdates = ArchiveUpdatePolicy{Days: 14, MetadataPerDay: 50}
			withAdmin(t, s)
			ctx := context.Background()
			archive := &takedownArchive{updatingArchive: newUpdatingArchive()}
			s.Archive, s.ArchiveIndexes, s.ArchiveRemoteDelete = archive, true, true
			now := day.Add(27 * time.Hour)
			s.Now = func() time.Time { return now }
			settle := func() string {
				t.Helper()
				for i := 0; i < 3; i++ {
					now = now.Add(11 * time.Minute)
					if err := s.dailyPass(ctx); err != nil {
						t.Fatal(err)
					}
					uploadAll(t, s)
				}
				status, message := dayStatus(t, s, "2026-03-01")
				return strings.TrimSpace(status + " " + message)
			}
			settle()
			llmDayFixture(t, s, day) // a transcript gives the notes a second revision
			before := settle()
			files := archive.files(item)
			sort.Strings(files)
			if before != "verified" || len(files) < 2 {
				t.Fatalf("before the deletion: %s, item %v", before, files)
			}
			if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete",
				`{"password":"`+adminPassword+`","local":false,"remote":true,"confirm_remote":true}`); code != http.StatusAccepted {
				t.Fatalf("delete: %d %v", code, out)
			}
			for i := 0; i < 2*len(files); i++ {
				s.DB.Exec(`UPDATE go_manage_ops SET not_before=''`)
				if err := s.managementPass(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if status := settle(); status != "deleted" || len(archive.files(item)) != 0 {
				t.Fatalf("after the deletion: %s, item %v", status, archive.files(item))
			}
			path := filepath.Join(s.Exports, "daily", "test", item+".mp3")
			had, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var audio string
			if err := s.DB.QueryRow(`SELECT id FROM go_daily_archive_files WHERE kind='audio'`).Scan(&audio); err != nil {
				t.Fatal(err)
			}
			if err := test.change(s); err != nil {
				t.Fatal(err)
			}
			if code, body := adminPost(t, s, "/api/daily-archive/days/1/2026-03-01/retry", `{}`); code != http.StatusAccepted {
				t.Fatalf("retry: %d %s", code, body)
			}
			if status := settle(); status != "verified" {
				t.Errorf("after the retry the day is %s, files %s", status, fileStates(t, s))
			}
			if has, err := os.ReadFile(path); err != nil || len(has) < len(had) {
				t.Errorf("the day file has %d of %d bytes left (%v)", len(has), len(had), err)
			}
			if n := count(t, s, `SELECT count(*) FROM go_daily_archive_files WHERE id=?`, audio); (n == 0) != test.rendered {
				t.Errorf("rendered again: %v, want %v", n == 0, test.rendered)
			}
			if test.name == "another item prefix" {
				if len(archive.files(item)) != 0 || len(archive.files("otherradio-20260301")) < 2 {
					t.Errorf("published in %v and %v", archive.files(item), archive.files("otherradio-20260301"))
				}
				return
			}
			again := archive.files(item)
			sort.Strings(again)
			if !slices.Equal(again, files) {
				t.Errorf("item %v, want %v", again, files)
			}
		})
	}
}

// A rendering that fails leaves the files of the earlier one in place.
func TestFailedRenderingKeepsTheEarlierDayFiles(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
		VALUES(1,1,0,'original','2026-03-01','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.Exports, "daily", "test")
	content := func() map[string]string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		for _, entry := range entries {
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			files[entry.Name()] = string(data)
		}
		return files
	}
	before := content()
	if len(before) != 2 {
		t.Fatalf("day files %d", len(before))
	}
	if err := os.Rename(filepath.Join(s.Recordings, "test"), filepath.Join(s.Recordings, "detached")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`UPDATE go_daily_archive_days SET status='pending'`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "failed" {
		t.Fatalf("the day is %s", status)
	}
	after := content()
	if len(after) != len(before) {
		t.Errorf("%d files, want %d", len(after), len(before))
	}
	for name, data := range before {
		if after[name] != data {
			t.Errorf("%s was changed or removed", name)
		}
	}
}

// Retry of one failed upload holds the write lock. It must not wait for a
// second connection to make a lost text file again: when writers that wait for
// the lock hold the others, nothing moves until they give up. One connection
// makes that certain.
func TestRetryOfAnUploadNeedsNoSecondConnection(t *testing.T) {
	for _, bot := range []bool{false, true} {
		s, content := lostTextsDay(t)
		s.DB.SetMaxOpenConns(1)
		var id string
		if err := s.DB.QueryRow(`SELECT id FROM go_daily_archive_files WHERE kind='notes' AND status='failed'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if bot {
			if reply := dispatchTelegram(t, s.DB, &TelegramCommands{App: s, Language: "en"}, "/ia_retry "+id); reply != "Queued again." {
				t.Fatalf("reply to /ia_retry: %q", reply)
			}
		} else {
			answered := make(chan string, 1)
			go func() {
				code, body := adminPost(t, s, "/api/uploads/jobs/"+id+"/retry", `{}`)
				answered <- http.StatusText(code) + " " + strings.TrimSpace(body)
			}()
			select {
			case answer := <-answered:
				if answer != `Accepted {"status":"pending"}` {
					t.Fatalf("retry: %s", answer)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("Retry waits for a second connection")
			}
		}
		for name, want := range content {
			if data, err := os.ReadFile(filepath.Join(s.Exports, "daily", "test", name)); err != nil || string(data) != want {
				t.Errorf("bot %v: %s was not rebuilt: %v", bot, name, err)
			}
		}
		if states := fileStates(t, s); states != "audio:verified,meta:pending,meta:pending,notes:pending" {
			t.Errorf("bot %v: files %s", bot, states)
		}
	}
}

// The checksums of a day's files are taken before the write transaction of a
// Retry; inside it, only their size and modification time are looked at.
func TestRetryReadsDayFilesBeforeTheTransaction(t *testing.T) {
	for _, changed := range []bool{false, true} {
		s, _ := dailyFixture(t)
		ctx := context.Background()
		s.Archive = newUpdatingArchive()
		if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,updated_at)
			VALUES(1,1,1,'testradio','original','2026-03-01','x','x')`); err != nil {
			t.Fatal(err)
		}
		if err := s.dailyPass(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET status=CASE kind WHEN 'audio' THEN 'failed' ELSE 'verified' END;
			UPDATE go_daily_archive_days SET status='failed'`); err != nil {
			t.Fatal(err)
		}
		var id, path string
		if err := s.DB.QueryRow(`SELECT id,path FROM go_daily_archive_files WHERE kind='audio'`).Scan(&id, &path); err != nil {
			t.Fatal(err)
		}
		if err := s.prepareUploadRetry(ctx, id); err != nil {
			t.Fatal(err)
		}
		// Other content with the same size: only the modification time tells.
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, make([]byte, info.Size()), 0600); err != nil {
			t.Fatal(err)
		}
		at := info.ModTime()
		if changed {
			at = at.Add(time.Second)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		status, err := s.uploadJobAction(ctx, tx, id, "retry")
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if changed && err != errUploadState || !changed && (err != nil || status != "pending") {
			t.Errorf("changed %v: %q, %v", changed, status, err)
		}
	}
}
