package server

import (
	"context"
	"strings"
	"testing"
	"time"
)

func coverageRule(t *testing.T, s *Server) {
	t.Helper()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,destinations,updated_at)
		VALUES(1,1,0,'original','2026-03-01','s3','x')
		ON CONFLICT(station_id) DO UPDATE SET enabled=1,upload=0,destinations='s3'`); err != nil {
		t.Fatal(err)
	}
}

func addCoverageDay(t *testing.T, s *Server, day time.Time, candidate retentionCandidate) {
	t.Helper()
	addCoveragePart(t, s, day, "day", timeRange{day, day.AddDate(0, 0, 1)}, candidate)
}

func addCoveragePart(t *testing.T, s *Server, day time.Time, part string, window timeRange, candidate retentionCandidate) {
	t.Helper()
	ctx := context.Background()
	key := day.Format(dayLayout)
	fileID, name := "audio-"+key+"-"+part, "audio-"+key+"-"+part+".mp3"
	sha := strings.Repeat("a", 64)
	start, end := maxTime(window.start, candidate.start), minTime(window.end, candidate.end)
	layout := partLayout{V: 1, Window: [2]time.Time{window.start, window.end}, File: name,
		Spans: []layoutSpan{{Segment: candidate.id, Start: start, End: end}}}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO go_daily_archive_days(station_id,day,status,created_at,updated_at)
		VALUES(1,?,'verified','x','x') ON CONFLICT(station_id,day) DO NOTHING`, key); err != nil {
		t.Fatal(err)
	}
	evidence := renderedLayoutEvidence{fileID: fileID, sha256: sha, size: 10}
	if err := saveProvenRenderedPart(ctx, tx, 1, key, part, layout, day, evidence); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at,part)
		VALUES(?,1,?,'audio',?,'fixture',?,10,'local','x','x',?);
		INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,day,remote_key,path,sha256,size_bytes,status,verify_grade,created_at,updated_at)
		VALUES(?,'s3','daily',?,1,?,?,'fixture',?,10,'verified','checksum','x','x');
		UPDATE go_daily_archive_parts SET status='verified' WHERE station_id=1 AND day=? AND part=?`,
		fileID, key, name, sha, part, "copy-"+key+"-"+part, fileID, key, "daily/"+name, sha, key, part); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestDailyCoverageAcrossParts(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	coverageRule(t, f.s)
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	start := day.Add(11*time.Hour + 58*time.Minute)
	candidate := retentionCandidate{id: 7, start: start, end: start.Add(5 * time.Minute)}
	addCoveragePart(t, f.s, day, "h11", timeRange{day.Add(11 * time.Hour), day.Add(12 * time.Hour)}, candidate)
	addCoveragePart(t, f.s, day, "h12", timeRange{day.Add(12 * time.Hour), day.Add(13 * time.Hour)}, candidate)
	checker, err := newDailyCoverageChecker(ctx, f.s.DB, 1)
	if err != nil {
		t.Fatal(err)
	}
	if covered, err := checker.covers(ctx, candidate); err != nil || !covered {
		t.Fatalf("contiguous parts covered=%t: %v", covered, err)
	}
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_parts SET layout_proof_v1='' WHERE part='h12'`); err != nil {
		t.Fatal(err)
	}
	checker, err = newDailyCoverageChecker(ctx, f.s.DB, 1)
	if err != nil {
		t.Fatal(err)
	}
	if covered, err := checker.covers(ctx, candidate); err != nil || covered {
		t.Fatalf("missing second part covered=%t: %v", covered, err)
	}
}

func TestDailyCoverageRejectsGapBetweenParts(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	coverageRule(t, f.s)
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	start := day.Add(11*time.Hour + 58*time.Minute)
	candidate := retentionCandidate{id: 7, start: start, end: start.Add(5 * time.Minute)}
	addCoveragePart(t, f.s, day, "h11", timeRange{day.Add(11 * time.Hour), day.Add(12 * time.Hour)}, candidate)
	tail := candidate
	tail.start = day.Add(12*time.Hour + time.Minute)
	addCoveragePart(t, f.s, day, "h12", timeRange{day.Add(12 * time.Hour), day.Add(13 * time.Hour)}, tail)
	checker, err := newDailyCoverageChecker(ctx, f.s.DB, 1)
	if err != nil {
		t.Fatal(err)
	}
	if covered, err := checker.covers(ctx, candidate); err != nil || covered {
		t.Fatalf("gapped parts covered=%t: %v", covered, err)
	}
}

func TestDailyCoverageRequiresProvenPartsAndCurrentCopies(t *testing.T) {
	mutations := []struct {
		name, query string
	}{
		{"legacy layout", `UPDATE go_daily_archive_parts SET layout_proof_v1=''`},
		{"changed layout", `UPDATE go_daily_archive_parts SET layout=layout||' '`},
		{"unverified part", `UPDATE go_daily_archive_parts SET status='rendered'`},
		{"changed audio", `UPDATE go_daily_archive_files SET sha256='different'`},
		{"missing copy", `DELETE FROM go_destination_uploads`},
		{"weak copy", `UPDATE go_destination_uploads SET verify_grade='size'`},
		{"failed copy", `UPDATE go_destination_uploads SET status='failed'`},
		{"different copy", `UPDATE go_destination_uploads SET sha256='different'`},
		{"new destination", `UPDATE go_daily_archive_rules SET destinations='s3,ftp'`},
		{"unknown destination", `UPDATE go_daily_archive_rules SET destinations='s3,unknown'`},
		{"no destinations", `UPDATE go_daily_archive_rules SET destinations=''`},
		{"public destination added", `UPDATE go_daily_archive_rules SET upload=1,item_prefix='test'`},
		{"unverified day", `UPDATE go_daily_archive_days SET status='uploading'`},
		{"newer pending revision", `INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at,part,revision)
			SELECT 'new',station_id,day,kind,filename,path,sha256,size_bytes,'pending','x','x',part,revision+1 FROM go_daily_archive_files`},
		{"other pending file", `INSERT INTO go_daily_archive_files(id,station_id,day,kind,filename,path,sha256,size_bytes,status,created_at,updated_at)
			VALUES('notes',1,'2026-03-01','notes','notes.txt','fixture','x',10,'pending','x','x')`},
	}
	for _, tt := range mutations {
		t.Run(tt.name, func(t *testing.T) {
			f := newRetentionFixture(t)
			coverageRule(t, f.s)
			start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
			candidate := retentionCandidate{id: 7, start: start, end: start.Add(5 * time.Minute)}
			addCoverageDay(t, f.s, start.Truncate(24*time.Hour), candidate)
			if _, err := f.s.DB.Exec(tt.query); err != nil {
				t.Fatal(err)
			}
			checker, err := newDailyCoverageChecker(context.Background(), f.s.DB, 1)
			if err != nil {
				t.Fatal(err)
			}
			covered, err := checker.covers(context.Background(), candidate)
			if err != nil || covered {
				t.Fatalf("covered=%t err=%v", covered, err)
			}
		})
	}
}

func TestDailyCoverageAcrossMidnight(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	start := time.Date(2026, 3, 1, 23, 58, 0, 0, time.UTC)
	candidate := retentionCandidate{id: 7, start: start, end: start.Add(5 * time.Minute)}
	check := func(candidate retentionCandidate, want bool) {
		t.Helper()
		checker, err := newDailyCoverageChecker(ctx, f.s.DB, 1)
		if err != nil {
			t.Fatal(err)
		}
		got, err := checker.covers(ctx, candidate)
		if err != nil || got != want {
			t.Fatalf("coverage for %s to %s: got %t, want %t: %v", candidate.start, candidate.end, got, want, err)
		}
	}
	check(candidate, true)
	coverageRule(t, f.s)
	addCoverageDay(t, f.s, start.Truncate(24*time.Hour), candidate)
	midnight := candidate
	midnight.end = start.Truncate(24*time.Hour).AddDate(0, 0, 1)
	check(midnight, true)
	check(candidate, false)
	addCoverageDay(t, f.s, start.Truncate(24*time.Hour).AddDate(0, 0, 1), candidate)
	check(candidate, true)
	other := candidate
	other.id++
	check(other, false)
	short := candidate
	short.end = short.end.Add(time.Second)
	check(short, false)
	invalid := candidate
	invalid.end = invalid.start
	check(invalid, false)
}

func TestDailyCoveragePublicDestination(t *testing.T) {
	f := newRetentionFixture(t)
	ctx := context.Background()
	coverageRule(t, f.s)
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	candidate := retentionCandidate{id: 7, start: start, end: start.Add(5 * time.Minute)}
	addCoverageDay(t, f.s, start.Truncate(24*time.Hour), candidate)
	check := func(want bool) {
		t.Helper()
		checker, err := newDailyCoverageChecker(ctx, f.s.DB, 1)
		if err != nil {
			t.Fatal(err)
		}

		got, err := checker.covers(ctx, candidate)
		if err != nil || got != want {
			t.Fatalf("got %t, want %t: %v", got, want, err)
		}
	}
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET upload=1,item_prefix='test';
		UPDATE go_daily_archive_files SET item_id='test-20260301',status='verified',md5=?`, strings.Repeat("b", 32)); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_files SET status='skipped_duplicate',duplicate_of='other',duplicate_md5=0`); err != nil {
		t.Fatal(err)
	}
	check(false)
	if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_files SET duplicate_md5=1`); err != nil {
		t.Fatal(err)
	}
	check(true)
	for _, update := range []string{
		`UPDATE go_daily_archive_rules SET item_prefix='different'`,
		`UPDATE go_daily_archive_files SET status='removed'`,
	} {
		if _, err := f.s.DB.Exec(`UPDATE go_daily_archive_rules SET item_prefix='test';
			UPDATE go_daily_archive_files SET status='verified'`); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.DB.Exec(update); err != nil {
			t.Fatal(err)
		}
		check(false)
	}
}

func TestDailyCoverageFromRenderedArchives(t *testing.T) {
	for _, mode := range []string{"public", "private"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			var s *Server
			if mode == "public" {
				s, _, _ = uploadingFixture(t, "")
			} else {
				s, _ = dailyFixture(t)
				fakeDestinations(t, s, "download")
				if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,destinations,delete_after_verify,updated_at)
					VALUES(1,1,0,'original','2026-03-01','s3',1,'x')`); err != nil {
					t.Fatal(err)
				}
				if err := s.dailyPass(ctx); err != nil {
					t.Fatal(err)
				}
				runCopies(t, s, 2)
				if err := s.dailyPass(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var candidate retentionCandidate
			var start, end string
			if err := s.DB.QueryRow(`SELECT id,start_time,end_time FROM segments ORDER BY start_time LIMIT 1`).
				Scan(&candidate.id, &start, &end); err != nil {
				t.Fatal(err)
			}
			var ok bool
			if candidate.start, ok = parseStoredTime(start); !ok {
				t.Fatalf("invalid start %q", start)
			}
			if candidate.end, ok = parseStoredTime(end); !ok {
				t.Fatalf("invalid end %q", end)
			}
			checker, err := newDailyCoverageChecker(ctx, s.DB, 1)
			if err != nil {
				t.Fatal(err)
			}
			if covered, err := checker.covers(ctx, candidate); err != nil || !covered {
				t.Fatalf("%s archive coverage=%t: %v", mode, covered, err)
			}
		})
	}
}
