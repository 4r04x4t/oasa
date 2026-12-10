package server

import "testing"

// A segment marked as an overlapping duplicate is hidden from the archive
// but its file is still removed by retention when it expires.
func TestRetentionDeletesExpiredDuplicates(t *testing.T) {
	f := newRetentionFixture(t)
	f.enable(t)
	f.s.RetentionDelete = true
	id, path := f.segment(t, "segment-000000001.mp3", 31)
	if _, err := f.s.DB.Exec(`UPDATE segments SET status='duplicate' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if pass := f.pass(t); pass.Deleted != 1 || exists(path) {
		t.Fatalf("expired duplicate kept: %+v", pass)
	}
}
