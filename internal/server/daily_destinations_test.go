package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func dailyCopies(t *testing.T, s *Server, statuses string) int {
	t.Helper()
	var n int
	if err := s.DB.QueryRow(`SELECT count(*) FROM go_destination_uploads WHERE source_kind='daily' AND instr(?,status)>0`, statuses).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func runCopies(t *testing.T, s *Server, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := s.destinationPass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDailyArchiveToDestinationsDeletesAfterVerification(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	fakeS3, fakeFTP := fakeDestinations(t, s, "download")
	s.RetentionDelete = true
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,delete_after_verify,
		delete_recordings,destinations,updated_at) VALUES(1,1,0,'original','2026-03-01',1,1,'s3,ftp','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "uploading" {
		t.Fatalf("day %s: %s", status, message)
	}
	if n := dailyCopies(t, s, "pending"); n != 4 {
		t.Fatalf("%d pending copies", n)
	}
	files := map[string]string{}
	rows, err := s.DB.Query(`SELECT filename,sha256 FROM go_daily_archive_files`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name, sum string
		rows.Scan(&name, &sum)
		files[name] = sum
	}
	rows.Close()
	runCopies(t, s, 4)
	if n := dailyCopies(t, s, "verified"); n != 4 {
		t.Fatalf("%d verified copies", n)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || message != "" {
		t.Fatalf("day %s: %s", status, message)
	}
	if left, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "test", "*")); len(left) != 0 {
		t.Fatalf("day files kept: %v", left)
	}
	var segments, tombstones int
	s.DB.QueryRow(`SELECT count(*) FROM segments`).Scan(&segments)
	s.DB.QueryRow(`SELECT count(*) FROM go_retention_deletions`).Scan(&tombstones)
	if segments != 0 || tombstones != 5 {
		t.Fatalf("recordings: %d segments, %d tombstones", segments, tombstones)
	}
	objects, ftpFiles := fakeS3.Objects(), fakeFTP.Files()
	for name, sum := range files {
		key := "daily/test/2026/" + name
		for where, data := range map[string][]byte{"s3": objects["oasa/"+key], "ftp": ftpFiles["oasa/"+key]} {
			got := sha256.Sum256(data)
			if hex.EncodeToString(got[:]) != sum {
				t.Fatalf("%s copy of %s differs", where, name)
			}
		}
	}
}

func TestDailyArchiveNeedsArchiveOrgAndDestination(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	fakeDestinations(t, s, "download")
	s.Archive = &recordingArchive{}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,delete_after_verify,
		rights_confirmed_at,destinations,updated_at) VALUES(1,1,1,'testradio','original','2026-03-01',1,'x','s3','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	runCopies(t, s, 2)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, _ := dayStatus(t, s, "2026-03-01"); status != "uploading" {
		t.Fatalf("day verified before Archive.org: %s", status)
	}
	for i := 0; i < 2; i++ {
		if err := s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
	}
	s.DB.Exec(`UPDATE go_daily_archive_files SET updated_at='2000-01-01T00:00:00Z'`)
	for i := 0; i < 2; i++ {
		if err := s.processArchiveUpload(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || message != "" {
		t.Fatalf("day %s: %s", status, message)
	}
}

func TestDailyCopyFailureAndRetry(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	fakeS3, _ := fakeDestinations(t, s, "download")
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,destinations,updated_at)
		VALUES(1,1,0,'original','2026-03-01','s3,ftp','x')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	// The first copy picked is the S3 audio file; it fails permanently.
	fakeS3.FailNext("PUT", http.StatusForbidden, "InvalidAccessKeyId")
	runCopies(t, s, 4)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "failed" || message != "The storage service rejected the credentials" {
		t.Fatalf("day %s: %s", status, message)
	}
	var verifiedFTP string
	s.DB.QueryRow(`SELECT id FROM go_destination_uploads WHERE destination='ftp' AND status='verified' ORDER BY id LIMIT 1`).Scan(&verifiedFTP)
	// A retry is refused while a copy of the day is uploading.
	s.DB.Exec(`UPDATE go_destination_uploads SET status='uploading' WHERE id=?`, verifiedFTP)
	if code, _ := roleCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/retry", ""); code != http.StatusConflict {
		t.Fatalf("retry while uploading: %d", code)
	}
	s.DB.Exec(`UPDATE go_destination_uploads SET status='verified' WHERE id=?`, verifiedFTP)
	if code, _ := roleCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/retry", ""); code != http.StatusAccepted {
		t.Fatalf("retry: %d", code)
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := dailyCopies(t, s, "superseded"); n != 1 {
		t.Fatalf("%d superseded copies", n)
	}
	var status string
	s.DB.QueryRow(`SELECT status FROM go_destination_uploads WHERE id=?`, verifiedFTP).Scan(&status)
	if status != "verified" {
		t.Fatalf("a verified copy was superseded: %s", status)
	}
	runCopies(t, s, 4)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("day after retry %s: %s", status, message)
	}
}

func TestDailyFTPSizeVerificationNeverDeletes(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	fakeDestinations(t, s, "size")
	if err := Bootstrap(ctx, s.DB, "abcdefghijklmnop", adminPassword); err != nil {
		t.Fatal(err)
	}
	var admin User
	s.DB.QueryRow(`SELECT id,identifier,role FROM users`).Scan(&admin.ID, &admin.Identifier, &admin.Role)
	s.sessions["admin"] = session{user: admin, expires: time.Now().Add(time.Hour)}
	rule := func(extra string) string {
		return `{"station_id":1,"enabled":true,"upload":false,"format":"original","first_day":"2026-03-01","destinations":["ftp"]` + extra + `}`
	}
	if code, out := roleCall(t, s, "admin", http.MethodPost, "/api/daily-archive/rules", rule(`,"delete_after_verify":true,"password":"`+adminPassword+`"`)); code != http.StatusBadRequest {
		t.Fatalf("size verification with deletion: %d %v", code, out)
	}
	if code, out := roleCall(t, s, "admin", http.MethodPost, "/api/daily-archive/rules", rule("")); code != http.StatusOK {
		t.Fatalf("rule: %d %v", code, out)
	}
	// Even a rule changed behind the API's back keeps the files.
	s.DB.Exec(`UPDATE go_daily_archive_rules SET delete_after_verify=1`)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	runCopies(t, s, 2)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || message != "Not deleted: a copy was verified by size only" {
		t.Fatalf("day %s: %s", status, message)
	}
	if left, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "test", "*")); len(left) != 2 {
		t.Fatalf("day files: %v", left)
	}
}

func TestDailyRuleDestinationsAndPassword(t *testing.T) {
	s, _ := dailyFixture(t)
	ctx := context.Background()
	if err := Bootstrap(ctx, s.DB, "abcdefghijklmnop", adminPassword); err != nil {
		t.Fatal(err)
	}
	var admin User
	s.DB.QueryRow(`SELECT id,identifier,role FROM users`).Scan(&admin.ID, &admin.Identifier, &admin.Role)
	s.sessions["admin"] = session{user: admin, expires: time.Now().Add(time.Hour)}
	rule := func(destinations, extra string) string {
		return `{"station_id":1,"enabled":true,"upload":false,"format":"original","first_day":"2026-03-01","destinations":` + destinations + extra + `}`
	}
	post := func(body string) int {
		code, _ := roleCall(t, s, "admin", http.MethodPost, "/api/daily-archive/rules", body)
		return code
	}
	if code := post(rule(`["s3"]`, "")); code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured destination: %d", code)
	}
	fakeDestinations(t, s, "download")
	for _, bad := range []string{`["s4"]`, `["s3","s3"]`, `["S3"]`} {
		if code := post(rule(bad, "")); code != http.StatusBadRequest {
			t.Fatalf("destinations %s: %d", bad, code)
		}
	}
	if code := post(rule(`["s3","ftp"]`, `,"delete_recordings":true`)); code != http.StatusForbidden {
		t.Fatalf("deletion without a password: %d", code)
	}
	if code := post(rule(`["s3","ftp"]`, `,"delete_recordings":true,"password":"wrong"`)); code != http.StatusForbidden {
		t.Fatalf("deletion with a wrong password: %d", code)
	}
	if code := post(rule(`["s3","ftp"]`, `,"delete_recordings":true,"password":"`+adminPassword+`"`)); code != http.StatusOK {
		t.Fatalf("deletion with the password: %d", code)
	}
	// Saving again with deletion already on needs no password.
	if code := post(rule(`["ftp","s3"]`, `,"delete_recordings":true`)); code != http.StatusOK {
		t.Fatalf("unchanged deletion: %d", code)
	}
	rules, err := s.dailyRules(ctx, s.DB)
	if err != nil || len(rules) != 1 || !rules[0].DeleteRecordings || len(rules[0].Destinations) != 2 || rules[0].Destinations[0] != "ftp" {
		t.Fatalf("rules %+v %v", rules, err)
	}
	// Without upload or destinations the delete options are cleared.
	if code := post(rule(`[]`, `,"delete_recordings":true`)); code != http.StatusOK {
		t.Fatalf("local rule: %d", code)
	}
	if rules, _ := s.dailyRules(ctx, s.DB); rules[0].DeleteRecordings || len(rules[0].Destinations) != 0 {
		t.Fatalf("local rule kept deletion: %+v", rules[0])
	}
}
