package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/destination/destinationtest"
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

func TestDailyArchiveDeletesDayFilesButKeepsSources(t *testing.T) {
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
	if segments != 5 || tombstones != 0 {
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

// archiveRenderedDay runs the workers until the day is archived or fails.
func archiveRenderedDay(t *testing.T, s *Server) {
	t.Helper()
	ctx := context.Background()
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	uploadAll(t, s)
	runCopies(t, s, 10)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
}

// restoreOverArchivedDay archives a whole day with rule, then puts back a
// database from before the archiving, and lets the workers archive the day
// again. With lost, the restored database knows only the first two of the
// five segments. The hooks run on Archive.org after the restore.
func restoreOverArchivedDay(t *testing.T, lost bool, columns, values string, hooks ...func(*updatingArchive)) (n *Server, s3 *destinationtest.FakeS3, fake *updatingArchive, before map[string][]byte) {
	t.Helper()
	ctx := context.Background()
	s, day := dailyFixture(t)
	fake = newUpdatingArchive()
	s.Archive = fake
	s.ArchiveUpdates = ArchiveUpdatePolicy{Days: 14, MetadataPerDay: 50}
	s3, _ = fakeDestinations(t, s, "download")
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,format,first_day,updated_at,` + columns + `)
		VALUES(1,1,'original','2026-03-01','x',` + values + `)`); err != nil {
		t.Fatal(err)
	}
	// The backup is made before the day is archived.
	restored := t.TempDir()
	if err := SnapshotDatabase(ctx, s.DB, filepath.Join(restored, "data.db")); err != nil {
		t.Fatal(err)
	}
	archiveRenderedDay(t, s)
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("the day was not archived: %s %s", status, message)
	}
	before = map[string][]byte{}
	for key, data := range s3.Objects() {
		before[key] = append([]byte(nil), data...)
	}
	// Restore onto an empty disk.
	if err := RestoreFixup(ctx, restored, restored, "s3", "backups/oasa-20260301T200000Z.sqlite.gz.enc"); err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, restored)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if lost {
		if _, err := db.Exec(`DELETE FROM segments WHERE start_time>=?`, day.Add(4*time.Second).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(s.Exports); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.Exports, 0700); err != nil {
		t.Fatal(err)
	}
	n = New(db, s.Recordings, s.Exports, false)
	n.Now, n.Archive, n.ArchiveUpdates, n.Destinations = s.Now, fake, s.ArchiveUpdates, s.Destinations
	for _, hook := range hooks {
		hook(fake)
	}
	archiveRenderedDay(t, n)
	return n, s3, fake, before
}

// A day file that is already at the destination is never overwritten by a
// different version, also when the restored database does not know it.
func TestRestoredServerDoesNotOverwritePrivateDayCopy(t *testing.T) {
	n, s3, _, before := restoreOverArchivedDay(t, true, "upload,destinations", "0,'s3'")
	after := s3.Objects()
	if len(before) != 2 {
		t.Fatalf("%d private copies", len(before))
	}
	for key, data := range before {
		if !bytes.Equal(after[key], data) {
			t.Errorf("%s was overwritten: %d bytes before the restore, %d bytes after it", key, len(data), len(after[key]))
		}
		if len(after[revisionKey(key, 2)]) == 0 {
			t.Errorf("the new version was not stored as %s", revisionKey(key, 2))
		}
	}
	if status, message := dayStatus(t, n, "2026-03-01"); status != "verified" {
		t.Errorf("day %s %s", status, message)
	}
}

// The same content is taken over as the day's verified copy.
func TestRestoredServerAdoptsUnchangedPrivateDayCopy(t *testing.T) {
	n, s3, _, before := restoreOverArchivedDay(t, false, "upload,destinations", "0,'s3'")
	if after := s3.Objects(); len(before) != 2 || len(after) != len(before) {
		t.Errorf("%d private copies before the restore, %d after it", len(before), len(after))
	}
	puts := 0
	for _, request := range s3.Requests() {
		if strings.HasPrefix(request, http.MethodPut) {
			puts++
		}
	}
	if puts != len(before) {
		t.Errorf("%d uploads of %d files", puts, len(before))
	}
	if verified := dailyCopies(t, n, "verified"); verified != len(before) {
		t.Errorf("%d verified copies", verified)
	}
	if status, message := dayStatus(t, n, "2026-03-01"); status != "verified" {
		t.Errorf("day %s %s", status, message)
	}
}

// When the day on Archive.org is a different, more complete version (the new
// files are in conflict), its public description must stay as it is, also
// after the new files were skipped.
func TestRestoredServerKeepsDescriptionOfConflictingDay(t *testing.T) {
	n, _, fake, _ := restoreOverArchivedDay(t, true, "upload,item_prefix,rights_confirmed_at,update_metadata", "1,'testradio','x',1")
	ctx := context.Background()
	if status, message := dayStatus(t, n, "2026-03-01"); status != "failed" {
		t.Fatalf("day %s %s", status, message)
	}
	good := fake.items["testradio-20260301"].Metadata.Description
	at := n.Now()
	for _, state := range []string{"conflict", "skipped"} {
		if state == "skipped" {
			var id string
			if err := n.DB.QueryRow(`SELECT id FROM go_daily_archive_files WHERE kind='audio' AND status='conflict'`).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if code, body := adminPost(t, n, "/api/daily-archive/files/"+id+"/resolve", `{"action":"skip"}`); code != http.StatusAccepted {
				t.Fatalf("skip: %d %s", code, body)
			}
		}
		for i := 0; i < 20; i++ {
			at = at.Add(5 * time.Minute)
			now := at
			n.Now = func() time.Time { return now }
			if err := n.processArchiveMetadata(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if got := fake.items["testradio-20260301"].Metadata.Description; got != good {
			t.Fatalf("%s: the description of the complete day was replaced by that of the partial one:\n%s\n=>\n%s", state, good, got)
		}
		if status, message := metadataState(t, n); status != "pending" || message != foreignAudioMessage {
			t.Errorf("%s: the description update is %s %q", state, status, message)
		}
	}
}

// statHookStore runs hook at the first look for an earlier copy.
type statHookStore struct {
	Destination
	once sync.Once
	hook func()
}

func (d *statHookStore) Stat(ctx context.Context, key string) (destination.Object, error) {
	d.once.Do(d.hook)
	return d.Destination.Stat(ctx, key)
}

// A day file whose private copy is being prepared while the station gets a
// new identifier is not sent from a folder that is going away: it is copied
// from the new one afterwards.
func TestPrivateCopyPreparedDuringStationRenameIsSent(t *testing.T) {
	for _, finished := range []bool{false, true} {
		t.Run(fmt.Sprintf("finished=%v", finished), func(t *testing.T) {
			ctx := context.Background()
			s, _ := dailyFixture(t)
			withAdmin(t, s)
			s3, _ := fakeDestinations(t, s, "download")
			if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,format,first_day,updated_at,upload,destinations)
				VALUES(1,1,'original','2026-03-01','x',0,'s3')`); err != nil {
				t.Fatal(err)
			}
			if err := s.dailyPass(ctx); err != nil {
				t.Fatal(err)
			}
			s.Destinations["s3"] = &statHookStore{Destination: s.Destinations["s3"], hook: func() {
				if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/stations/1/rename", `{"slug":"renamed"}`); code != http.StatusAccepted {
					t.Errorf("rename: %d %v", code, out)
				}
				if finished {
					drainOps(t, s)
				} else if err := s.enterMaintenance(ctx, 1, "op-test"); err != nil {
					t.Error(err)
				}
			}}
			runCopies(t, s, 1)
			if stored, waiting := len(s3.Objects()), dailyCopies(t, s, "pending"); stored != 0 || waiting != 2 {
				t.Errorf("%d copies were sent and %d wait while the station is renamed", stored, waiting)
			}
			if err := leaveMaintenance(ctx, s.DB, 1); err != nil {
				t.Fatal(err)
			}
			drainOps(t, s)
			runCopies(t, s, 5)
			if err := s.dailyPass(ctx); err != nil {
				t.Fatal(err)
			}
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" || len(s3.Objects()) != 2 {
				t.Errorf("day %s %q with %d copies", status, message, len(s3.Objects()))
			}
		})
	}
}

// lookStore answers the look for an earlier copy with look.
type lookStore struct {
	Destination
	look func(key string) (destination.Object, error)
}

func (d *lookStore) Stat(_ context.Context, key string) (destination.Object, error) {
	return d.look(key)
}

// Nothing is sent before the look at the destination was answered, nor over
// another version when the next name cannot be looked at. Without the right
// to look, the upload goes on as before.
func TestPrivateDayCopyWaitsForTheLookAtTheDestination(t *testing.T) {
	s, _ := dailyFixture(t)
	s3, _ := fakeDestinations(t, s, "download")
	plain := s.Destinations["s3"]
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,format,first_day,updated_at,upload,destinations)
		VALUES(1,1,'original','2026-03-01','x',0,'s3')`); err != nil {
		t.Fatal(err)
	}
	if err := s.dailyPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	refused := &destination.Error{Permanent: true, Message: "refused"}
	for _, c := range []struct {
		name    string
		look    func(key string) (destination.Object, error)
		status  string
		objects int
	}{
		{"no answer", func(string) (destination.Object, error) {
			return destination.Object{}, &destination.Error{Message: "no answer"}
		}, "pending", 0},
		{"next name refused", func(key string) (destination.Object, error) {
			if strings.Contains(key, ".r2.") {
				return destination.Object{}, refused
			}
			return destination.Object{Key: key, Size: 1}, nil
		}, "failed", 0},
		{"refused", func(string) (destination.Object, error) { return destination.Object{}, refused }, "uncertain", 2},
	} {
		if _, err := s.DB.Exec(`UPDATE go_destination_uploads SET status='pending',error='',next_attempt_at=''`); err != nil {
			t.Fatal(err)
		}
		s.Destinations["s3"] = &lookStore{Destination: plain, look: c.look}
		runCopies(t, s, 2)
		if n := dailyCopies(t, s, c.status); n != 2 || len(s3.Objects()) != c.objects {
			t.Errorf("%s: %d copies are %s, %d objects", c.name, n, c.status, len(s3.Objects()))
		}
	}
}

func TestLaterRevisionKey(t *testing.T) {
	for _, c := range []struct {
		key  string
		n    int
		want string
	}{{"daily/a/2026/a.mp3", 1, "daily/a/2026/a.r2.mp3"}, {"daily/a/2026/a.r2.txt", 1, "daily/a/2026/a.r3.txt"},
		{"daily/a/2026/a.r4.txt", 3, "daily/a/2026/a.r7.txt"}, {"daily/a.radio/2026/a.radio.mp3", 2, "daily/a.radio/2026/a.radio.r3.mp3"}} {
		if got := laterRevisionKey(c.key, c.n); got != c.want {
			t.Errorf("%s + %d = %s, want %s", c.key, c.n, got, c.want)
		}
	}
}

// describeFor runs the description worker every five minutes for some time,
// with the other archive workers in each round when all is set.
func describeFor(t *testing.T, s *Server, span time.Duration, all bool) {
	t.Helper()
	ctx := context.Background()
	steps := []func(context.Context) error{s.processArchiveMetadata}
	if all {
		steps = []func(context.Context) error{s.dailyPass, s.processArchiveUpload, s.processArchiveMetadata}
	}
	for end := s.clock().Add(span); s.clock().Before(end); {
		now := s.clock().Add(5 * time.Minute)
		s.Now = func() time.Time { return now }
		for _, step := range steps {
			if err := step(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// As long as the restored server's audio waits in the upload queue, nobody
// has compared it with the item, so the item's description is left alone.
func TestRestoredServerKeepsDescriptionWhileTheAudioWaits(t *testing.T) {
	n, _, fake, _ := restoreOverArchivedDay(t, true, "upload,item_prefix,rights_confirmed_at,update_metadata", "1,'testradio','x',1",
		func(fake *updatingArchive) { fake.over = true })
	good := fake.items["testradio-20260301"].Metadata.Description
	describeFor(t, n, 2*time.Hour, true)
	if got := fileStates(t, n); got != "audio:pending,notes:pending" {
		t.Fatalf("fixture: %s", got)
	}
	if got := fake.items["testradio-20260301"].Metadata.Description; got != good {
		t.Fatalf("the description was replaced before the audio was compared:\n%s\n=>\n%s", good, got)
	}
	if status, message := metadataState(t, n); status != "pending" || message != "" {
		t.Errorf("the description update is %s %q", status, message)
	}
	// The queue goes on and finds the other audio.
	fake.over = false
	if _, err := n.DB.Exec(`UPDATE go_daily_archive_files SET next_attempt_at=''`); err != nil {
		t.Fatal(err)
	}
	describeFor(t, n, 2*time.Hour, true)
	if got := fileStates(t, n); got != "audio:conflict,notes:conflict" {
		t.Fatalf("after the wait: %s", got)
	}
	if got := fake.items["testradio-20260301"].Metadata.Description; got != good {
		t.Fatalf("the description of the complete day was replaced:\n%s\n=>\n%s", good, got)
	}
}

// Deleting the local files of a conflicting day does not make the other audio
// on Archive.org this server's own.
func TestDeletedLocalFilesKeepDescriptionOfConflictingDay(t *testing.T) {
	n, s3, fake, _ := restoreOverArchivedDay(t, true, "upload,item_prefix,rights_confirmed_at,update_metadata,destinations", "1,'testradio','x',1,'s3'")
	withAdmin(t, n)
	if got := fileStates(t, n); got != "audio:conflict,notes:conflict" {
		t.Fatalf("fixture: %s", got)
	}
	good, stored := fake.items["testradio-20260301"].Metadata.Description, len(s3.Objects())
	if code, out := epgCall(t, n, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-03-01/delete",
		`{"password":"`+adminPassword+`","local":true}`); code != http.StatusOK {
		t.Fatalf("delete: %d %v", code, out)
	}
	drainOps(t, n)
	if got := fileStates(t, n); got != "audio:removed,notes:removed" || len(s3.Objects()) != stored {
		t.Fatalf("after the deletion: %s, %d of %d private copies", got, len(s3.Objects()), stored)
	}
	describeFor(t, n, 2*time.Hour, false)
	if got := fake.items["testradio-20260301"].Metadata.Description; got != good {
		t.Fatalf("the description of the complete day was replaced:\n%s\n=>\n%s", good, got)
	}
	if status, message := metadataState(t, n); status != "pending" || message != foreignAudioMessage {
		t.Errorf("the description update is %s %q", status, message)
	}
	// Nor may a later deletion on Archive.org take the other files.
	files, err := n.dayFiles(context.Background(), 1, "2026-03-01")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.onArchiveOrg() {
			t.Errorf("%s counts as uploaded by this server", f.filename)
		}
	}
}

// Without Archive.org keys a waiting upload can be skipped, also one that was
// already sent. After the day's local files are deleted only the sent one
// still counts as uploaded, so it can be deleted on Archive.org later.
func TestSkippedUploadThatWasSentStillCountsAsUploaded(t *testing.T) {
	ctx := context.Background()
	s := manageServer(t)
	for _, statement := range []string{
		`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,rights_confirmed_at,format,first_day,updated_at) VALUES(1,0,1,'radio-x','x','flac','2026-12-01','x')`,
		`INSERT INTO go_daily_archive_days(station_id,day,status,item_id,created_at,updated_at) VALUES(1,'2026-12-01','uploading','radio-x-20261201','x','x')`,
		`INSERT INTO go_daily_archive_files(id,station_id,day,kind,item_id,filename,path,sha256,size_bytes,status,md5,staged_at,created_at,updated_at)
			VALUES('day-sent',1,'2026-12-01','audio','radio-x-20261201','a.flac','a.flac','s',1,'staged','m','2026-12-02T00:00:00.000Z','x','x'),
			('day-waiting',1,'2026-12-01','notes','radio-x-20261201','a.txt','a.txt','s',1,'pending','m','','x','x')`,
		`INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,day,remote_key,path,sha256,size_bytes,status,verify_grade,created_at,updated_at)
			VALUES('copy-1','s3','daily','day-sent',1,'2026-12-01','a.flac','a.flac','s',1,'verified','checksum','x','x')`,
	} {
		if _, err := s.DB.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	for _, name := range []string{"a.flac", "a.txt"} {
		if _, err := s.DB.Exec(`UPDATE go_daily_archive_files SET path=? WHERE path=?`, filepath.Join(s.Exports, "daily", "radio", name), name); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"day-sent", "day-waiting"} {
		if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/uploads/jobs/"+id+"/skip", `{}`); code != http.StatusAccepted {
			t.Fatalf("skip of %s: %d %v", id, code, out)
		}
	}
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if code, out := epgCall(t, s, "admin", http.MethodPost, "/api/daily-archive/days/1/2026-12-01/delete",
		`{"password":"`+adminPassword+`","local":true}`); code/100 != 2 {
		t.Fatalf("delete: %d %v", code, out)
	}
	drainOps(t, s)
	files, err := s.dayFiles(ctx, 1, "2026-12-01")
	if err != nil || len(files) != 2 {
		t.Fatalf("files after the deletion: %v %v", files, err)
	}
	for _, f := range files {
		if f.status != "removed" || f.onArchiveOrg() != (f.id == "day-sent") {
			t.Errorf("%s is %s and counts as uploaded: %t", f.id, f.status, f.onArchiveOrg())
		}
	}
}

// Every Retry of a conflicting day finds the private copy that was stored
// next to the unknown one; it does not store the same file again.
func TestRetryOfConflictingDayStoresPrivateCopiesOnce(t *testing.T) {
	n, s3, _, before := restoreOverArchivedDay(t, true, "upload,item_prefix,rights_confirmed_at,destinations", "1,'testradio','x','s3'")
	restored := s3.Objects()
	if len(before) != 2 || len(restored) != 4 {
		t.Fatalf("fixture: %d copies before the restore, %d after it", len(before), len(restored))
	}
	for i := 0; i < 2; i++ {
		if code, body := adminPost(t, n, "/api/daily-archive/days/1/2026-03-01/retry", `{}`); code != http.StatusAccepted {
			t.Fatalf("retry: %d %s", code, body)
		}
		archiveRenderedDay(t, n)
		if status, message := dayStatus(t, n, "2026-03-01"); status != "failed" {
			t.Fatalf("day %s %q", status, message)
		}
		if after := s3.Objects(); len(after) != len(restored) {
			t.Fatalf("retry %d: %d private copies, %d before it", i+1, len(after), len(restored))
		}
		if verified := count(t, n, `SELECT count(*) FROM go_destination_uploads u JOIN go_daily_archive_files f ON f.id=u.source_id AND f.path=u.path
			WHERE u.source_kind='daily' AND u.status='verified'`); verified != 2 || dailyCopies(t, n, "verified") != 2 {
			t.Fatalf("retry %d: %d of %d verified copies belong to the day's files", i+1, verified, dailyCopies(t, n, "verified"))
		}
	}
	for key, data := range before {
		if !bytes.Equal(s3.Objects()[key], data) {
			t.Errorf("%s was overwritten", key)
		}
	}
}

// fillCopyQueue adds as many waiting copies of one kind as may be active.
func fillCopyQueue(t *testing.T, s *Server, kind string) {
	t.Helper()
	if _, err := s.DB.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?1)
		INSERT INTO go_destination_uploads(id,destination,source_kind,source_id,station_id,day,remote_key,path,status,next_attempt_at,created_at,updated_at)
		SELECT 'du-'||?2||'-'||i,'s3',?2,?2||'-'||i,1,'2026-02-01','old/'||?2||'-'||i||'.mp3','x','pending','9999-01-01T00:00:00.000000000Z','x','x' FROM n`,
		maxActiveCopies, kind); err != nil {
		t.Fatal(err)
	}
}

// A backlog of daily copies, for example during an outage, does not make
// further days fail: they wait for their copies like the others.
func TestDayIsArchivedWhileManyCopiesWait(t *testing.T) {
	s, _ := dailyFixture(t)
	fakeDestinations(t, s, "download")
	ctx := context.Background()
	if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,format,first_day,destinations,updated_at)
		VALUES(1,1,0,'original','2026-03-01','s3,ftp','x')`); err != nil {
		t.Fatal(err)
	}
	fillCopyQueue(t, s, "daily")
	fillCopyQueue(t, s, "segment")
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "uploading" {
		t.Fatalf("the day is %s: %s", status, message)
	}
	runCopies(t, s, 4)
	if err := s.dailyPass(ctx); err != nil {
		t.Fatal(err)
	}
	if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
		t.Fatalf("the day is %s: %s", status, message)
	}
}

// The limit of active copies counts every copy but those of day files.
func TestCopyQueueLimitCountsOnlyOtherCopies(t *testing.T) {
	s, _ := dailyFixture(t)
	queue := func(kind, id string) error {
		t.Helper()
		tx, err := s.DB.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, err = queueDestinationCopy(context.Background(), tx, destinationCopy{Destination: "s3", SourceKind: kind, SourceID: id,
			Path: "x", RemoteKey: "new/" + id + ".mp3", StationID: 1}, s.clock())
		return err
	}
	fillCopyQueue(t, s, "daily")
	if err := queue("export", "clip"); err != nil {
		t.Errorf("a clip is refused because of waiting day files: %v", err)
	}
	fillCopyQueue(t, s, "segment")
	if err := queue("export", "clip"); !errors.Is(err, errCopyQueueFull) {
		t.Errorf("a clip is accepted over the limit: %v", err)
	}
	if err := queue("daily", "day"); err != nil {
		t.Errorf("a day file is refused: %v", err)
	}
}

// "Delete the day files after every selected destination has verified them"
// keeps files that were sent nowhere: with "Also upload the day metadata
// files" off, the metadata files stay local.
func TestDeleteAfterVerifyKeepsUnsentMetadataFiles(t *testing.T) {
	for name, rule := range map[string]struct{ upload, destinations string }{"Archive.org": {"1", ""}, "S3": {"0", "s3"}} {
		t.Run(name, func(t *testing.T) {
			s, _ := dailyFixture(t)
			fakeDestinations(t, s, "download")
			fake := newUpdatingArchive()
			s.Archive, s.ArchiveIndexes = fake, true
			if _, err := s.DB.Exec(`INSERT INTO go_daily_archive_rules(station_id,enabled,upload,item_prefix,format,first_day,rights_confirmed_at,
				updated_at,delete_after_verify,upload_indexes,destinations) VALUES(1,1,?,'test','original','2026-03-01','x','x',1,0,?)`,
				rule.upload, rule.destinations); err != nil {
				t.Fatal(err)
			}
			if err := s.dailyPass(context.Background()); err != nil {
				t.Fatal(err)
			}
			runCopies(t, s, 2)
			uploadAll(t, s)
			if status, message := dayStatus(t, s, "2026-03-01"); status != "verified" {
				t.Fatalf("status %s: %s", status, message)
			}
			left, _ := filepath.Glob(filepath.Join(s.Exports, "daily", "test", "*"))
			for i := range left {
				left[i] = filepath.Base(left[i])
			}
			if got := strings.Join(left, " "); got != "test-20260301-tracks.json test-20260301.cue" {
				t.Errorf("files left after verification: %q (uploads %v)", got, fake.uploads)
			}
		})
	}
}
