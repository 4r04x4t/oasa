package server

import "testing"

// An expired duplicate can lose its local copy only after verified offload.
func TestRetentionDeletesExpiredDuplicates(t *testing.T) {
	f := newRetentionFixture(t)
	f.enable(t)
	f.s.RetentionDelete = true
	id, path := f.segment(t, "segment-000000001.mp3", 31)
	if _, err := f.s.DB.Exec(`UPDATE segments SET status='duplicate' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	f.verifiedOffload(t, id, path)
	if pass := f.pass(t); pass.Deleted != 1 || exists(path) {
		t.Fatalf("expired duplicate kept: %+v", pass)
	}
}
