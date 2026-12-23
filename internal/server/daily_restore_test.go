package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination/destinationtest"
)

// restoreBeforeReindex offloads the segments of the daily fixture, loses the
// disk and restores a backup that knows only the segments before known. The
// others are at the offload destination and wait for the re-index.
func restoreBeforeReindex(t *testing.T, rule string, known time.Duration) (*Server, *destinationtest.FakeS3, time.Time) {
	t.Helper()
	ctx := context.Background()
	s, day := dailyFixture(t)
	s3, _ := fakeDestinations(t, s, "download")
	s.Offload = &OffloadConfig{Store: s.Destinations["s3"], Destination: "s3", LocalKeep: time.Hour, CacheBytes: 1 << 30, Backfill: true}
	if _, err := s.DB.Exec(rule); err != nil {
		t.Fatal(err)
	}
	rows, err := s.DB.Query(`SELECT id,filepath FROM segments`)
	if err != nil {
		t.Fatal(err)
	}
	paths := map[int64]string{}
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			t.Fatal(err)
		}
		paths[id] = path
	}
	rows.Close()
	for id, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`INSERT INTO go_finalized_segments(segment_id,size_bytes,mtime_ns) VALUES(?,?,?)`, id, info.Size(), info.ModTime().UnixNano()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`UPDATE segments SET size_bytes=? WHERE id=?`, info.Size(), id); err != nil {
			t.Fatal(err)
		}
	}
	passOffload(t, s)
	restored := t.TempDir()
	if err := SnapshotDatabase(ctx, s.DB, filepath.Join(restored, "data.db")); err != nil {
		t.Fatal(err)
	}
	if err := RestoreFixup(ctx, restored, restored, "s3", "backups/oasa-20260301T000000Z.sqlite.gz.enc"); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, restored)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	later := day.Add(known).Format(time.RFC3339Nano)
	for _, query := range []string{`DELETE FROM go_segment_offloads WHERE segment_id IN (SELECT id FROM segments WHERE start_time>=?)`,
		`DELETE FROM go_finalized_segments WHERE segment_id IN (SELECT id FROM segments WHERE start_time>=?)`,
		`DELETE FROM segments WHERE start_time>=?`} {
		if _, err := db.Exec(query, later); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{s.Recordings, s.Exports} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	n := New(db, s.Recordings, s.Exports, false)
	n.Destinations, n.Offload = s.Destinations, s.Offload
	return n, s3, day
}

// runRestoredWorkers runs the workers of a restored server for six minutes:
// the daily archive starts first, the offload worker last.
func runRestoredWorkers(t *testing.T, s *Server, start time.Time) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 12; i++ {
		at := start.Add(time.Duration(i) * 30 * time.Second)
		s.Now = func() time.Time { return at }
		if err := s.dailyPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.destinationPass(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.OffloadPass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var segments int
	if err := s.DB.QueryRow(`SELECT count(*) FROM segments`).Scan(&segments); err != nil || segments != 5 {
		t.Fatalf("%d segments after the re-index: %v", segments, err)
	}
}

// A day that is due right after a restore must wait for the re-index of the
// segments recorded after the backup: they are at the offload destination.
func TestDailyArchiveWaitsForReindexAfterRestore(t *testing.T) {
	for name, known := range map[string]time.Duration{"backup knows a part of the day": 4 * time.Second, "backup knows nothing of the day": 0} {
		t.Run(name, func(t *testing.T) {
			s, s3, day := restoreBeforeReindex(t, `INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,destinations,updated_at)
				VALUES(1,1,0,'original','2026-03-01','s3','x')`, known)
			runRestoredWorkers(t, s, day.Add(26*time.Hour+time.Minute))
			var recorded float64
			if err := s.DB.QueryRow(`SELECT recorded_seconds FROM go_daily_archive_days WHERE day='2026-03-01'`).Scan(&recorded); err != nil {
				t.Fatal(err)
			}
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || recorded < 9.5 {
				t.Errorf("the day is %s (%s) with %.0f s, although all 5 segments (10 s) are known; private copy: %d bytes",
					status, message, recorded, len(s3.Objects()["oasa/daily/test/2026/test-20260301.mp3"]))
			}
		})
	}
}

// The same for hourly uploads: an hour recorded after the backup must not be
// written off as empty before the re-index has found its segments.
func TestHourlyArchiveWaitsForReindexAfterRestore(t *testing.T) {
	s, _, day := restoreBeforeReindex(t, `INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,period,updated_at)
		VALUES(1,1,1,'testradio','original','2026-03-01','x','hour','x')`, 0)
	s.Archive = newUpdatingArchive()
	runRestoredWorkers(t, s, day.Add(time.Hour+16*time.Minute))
	var status string
	if err := s.DB.QueryRow(`SELECT status FROM go_daily_archive_parts WHERE day='2026-03-01' AND part='h00'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "rendered" && status != "verified" {
		t.Errorf("hour 00 is %q, although all 5 segments of it (10 s) are known", status)
	}
}

// The wait ends after a day: one object that can never be read back keeps
// the re-index open. Without offload no re-index ever runs, and one that an
// admin asked for long after a restore holds nothing.
func TestDailyArchiveWaitForReindexIsBounded(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name    string
		offload *OffloadConfig
		age     time.Duration
		days    int
	}{
		{"just restored", &OffloadConfig{Destination: "s3"}, 23 * time.Hour, 0},
		{"restored a day ago", &OffloadConfig{Destination: "s3"}, 24 * time.Hour, 1},
		{"offload is off", nil, time.Minute, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, _ := dailyFixture(t)
			s.Offload = test.offload
			if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,updated_at)
				VALUES(1,1,0,'original','2026-03-01','x')`); err != nil {
				t.Fatal(err)
			}
			for key, value := range map[string]string{"reindex_pending": "1", "restored_at": stamp(s.Now().Add(-test.age))} {
				if err := setMeta(ctx, s.DB, key, value, s.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.dailyPass(ctx); err != nil {
				t.Fatal(err)
			}
			var days int
			if err := s.DB.QueryRow(`SELECT count(*) FROM go_daily_archive_days WHERE status='local'`).Scan(&days); err != nil || days != test.days {
				t.Fatalf("%d days archived, want %d: %v", days, test.days, err)
			}
		})
	}
}

// After a crash, or a restore onto the same disk, the recorder's recovery adds
// recordings to the timeline while the daily archive already runs. A day or an
// hour of such a station waits; those of other stations do not.
func TestDailyArchiveWaitsForRecorderRecovery(t *testing.T) {
	ctx := context.Background()
	for _, period := range []string{"day", "hour"} {
		t.Run(period, func(t *testing.T) {
			s, _ := dailyFixture(t)
			s.Archive = newUpdatingArchive()
			recorders := stateRecorder{1: "recovering", 2: "recording"}
			s.Recorders = recorders
			if _, err := s.DB.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(2,'Other','other','https://radio.example/other','x');
				INSERT INTO segments(station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
					SELECT 2,filename,filepath||'.other',start_time,end_time,duration_sec,size_bytes,codec,status,created_at FROM segments;
				INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,period,updated_at)
					SELECT id,1,1,'radio'||id,'original','2026-03-01','x',?,'x' FROM stations`, period); err != nil {
				t.Fatal(err)
			}
			// The first segment is found only by the recovery.
			var path string
			if err := s.DB.QueryRow(`SELECT filepath FROM segments WHERE station_id=1 ORDER BY id LIMIT 1`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			if err := os.CopyFS(filepath.Join(s.Recordings, "other"), os.DirFS(filepath.Join(s.Recordings, "test"))); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.Exec(`UPDATE segments SET filepath=replace(replace(filepath,'.other',''),'/test/','/other/') WHERE station_id=2;
				UPDATE segments SET status='found' WHERE filepath=?`, path); err != nil {
				t.Fatal(err)
			}
			recorded := func(station int64) float64 {
				t.Helper()
				var seconds float64
				parts, err := loadParts(ctx, s.DB, station, "2026-03-01")
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range parts {
					seconds += p.Layout.recorded().Seconds()
				}
				return seconds
			}
			if err := s.dailyPass(ctx); err != nil {
				t.Fatal(err)
			}
			if one, two := recorded(1), recorded(2); one != 0 || two != 10 {
				t.Fatalf("while station 1 is recovering: %.0f s archived of it and %.0f s of station 2, want 0 and 10", one, two)
			}
			// The recovery is over, also when it ended with an error.
			if _, err := s.DB.Exec(`UPDATE segments SET status='completed'`); err != nil {
				t.Fatal(err)
			}
			recorders[1] = "connecting"
			if err := s.dailyPass(ctx); err != nil {
				t.Fatal(err)
			}
			if one := recorded(1); one != 10 {
				t.Errorf("after the recovery %.0f s of station 1 are archived, want 10", one)
			}
		})
	}
}

// Recordings made after the backup can still be on the disk. The recorder's
// recovery adds them under their own path, so the re-index waits for it and
// then knows them by their start.
func TestReindexWaitsForRecorderRecovery(t *testing.T) {
	ctx := context.Background()
	s, _, day := restoreBeforeReindex(t, `SELECT 1`, 4*time.Second)
	recorders := stateRecorder{1: "recovering"}
	s.Recorders = recorders
	at := day.Add(26 * time.Hour)
	s.Now = func() time.Time { return at }
	for i := 0; i < 2; i++ {
		at = at.Add(30 * time.Second)
		if err := s.OffloadPass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, s, `SELECT count(*) FROM segments`); n != 2 {
		t.Fatalf("%d segments while the recorder is recovering, want the 2 of the backup", n)
	}
	recorders[1] = "recording"
	if err := s.OffloadPass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM segments`); n != 5 {
		t.Errorf("%d segments after the re-index, want 5", n)
	}
}
