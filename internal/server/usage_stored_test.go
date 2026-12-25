package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/usage"
)

// partwiseStore sends a copy in parts and asks the meter before each part,
// as (*destination.S3).do does for a multipart upload. check runs after the
// first part and after the last one, before the copy is verified.
type partwiseStore struct {
	Destination
	meter   *UsageMeter
	part    int64
	check   func()
	uploads int
}

func (p *partwiseStore) Put(ctx context.Context, key, path string, want destination.Fingerprint, onPart func(destination.MultipartState) error) (destination.Receipt, error) {
	p.uploads++
	for off := int64(0); off < want.Size; off += p.part {
		n := min(p.part, want.Size-off)
		if err := p.meter.Allow(destination.NameS3, destination.ClassA, n); err != nil {
			return destination.Receipt{}, err
		}
		p.meter.Record(destination.NameS3, destination.ClassA, n, 0)
		if off == 0 {
			p.check()
		}
	}
	receipt, err := p.Destination.Put(ctx, key, path, want, onPart)
	p.check()
	return receipt, err
}

// storedMeter is the stored-bytes meter of S3, without a new check.
func storedMeter(t *testing.T, s *Server) int64 {
	t.Helper()
	for _, c := range s.capMeters() {
		if c.Kind == "dest_stored" && c.Destination == destination.NameS3 {
			return c.Used
		}
	}
	t.Fatal("no stored-bytes meter")
	return 0
}

// The usage check runs every minute, so it also runs during a long upload.
// It must not count the bytes of that upload twice (as stored and as
// reserved): a copy that fits the stored-bytes cap has to complete. Nor may
// it lose them when it runs just before the copy is verified.
func TestUsageCheckDuringAnUploadCountsItOnce(t *testing.T) {
	f := destServer(t)
	ctx := context.Background()
	// The clip has 4000 bytes and nothing is stored: it fits 6000 bytes once,
	// not twice.
	f.s.Usage = usageMeterAt(f.s.DB, usage.Config{ResetDay: 1,
		Destinations: map[string]usage.DestinationCaps{"s3": {MaxStoredBytes: 6000}}}, f.now)
	store := &partwiseStore{Destination: f.s.Destinations["s3"], meter: f.s.Usage, part: 1000, check: func() {
		if err := f.s.UsagePass(ctx, nil); err != nil {
			t.Error(err)
		}
	}}
	f.s.Destinations["s3"] = store
	id := addClipCopy(t, f, "go-clip8")
	f.pass(t)
	if status, _, _, message := copyState(t, f.s.DB, id); status != "verified" {
		t.Errorf("a 4000-byte copy with nothing stored and a cap of 6000 bytes is %s (%q), %d bytes sent",
			status, message, f.s.Usage.Get("destination", "s3").Out)
	}
	if n := storedMeter(t, f.s); n != 4000 {
		t.Errorf("%d bytes are counted as stored right after the upload, want 4000", n)
	}
	store.check()
	if n := storedMeter(t, f.s); n != 4000 {
		t.Errorf("%d bytes are counted as stored after the next check, want 4000", n)
	}
}

// The stored bytes are read from the records once a minute. An upload that
// finished since then counts too: the uploads of one minute together may not
// pass the stored-bytes cap.
func TestStoredBytesCapCountsUploadsSinceTheLastCheck(t *testing.T) {
	caps := func(n int64) usage.Config {
		return usage.Config{ResetDay: 1, Destinations: map[string]usage.DestinationCaps{"s3": {MaxStoredBytes: n}}}
	}
	t.Run("offloaded segments", func(t *testing.T) {
		f := offloadServer(t, "s3")
		f.s.Usage = usageMeterAt(f.s.DB, caps(1200), f.now)
		base := time.Date(2026, 3, 1, 6, 0, 0, 0, time.UTC)
		for i := 0; i < 6; i++ {
			addOffloadSegment(t, f.s, base.Add(time.Duration(i)*5*time.Minute), []byte(strings.Repeat(string(rune('a'+i)), 500)), false)
		}
		if err := f.s.UsagePass(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		passOffload(t, f.s)
		var stored, held int64
		if err := f.s.DB.QueryRow(`SELECT COALESCE(sum(size_bytes) FILTER (WHERE status='verified'),0),count(*) FILTER (WHERE status='pending' AND error=?)
			FROM go_segment_offloads`, msgCapHeld).Scan(&stored, &held); err != nil {
			t.Fatal(err)
		}
		if stored != 1000 || held != 4 {
			t.Errorf("%d bytes were stored with a cap of 1200, %d uploads are held", stored, held)
		}
	})
	t.Run("private copies", func(t *testing.T) {
		f := destServer(t)
		f.s.Usage = usageMeterAt(f.s.DB, caps(6000), f.now)
		for _, id := range []string{"go-clip7", "go-clip8", "go-clip9"} {
			addClipCopy(t, f, id)
		}
		if err := f.s.UsagePass(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			f.pass(t)
		}
		var stored int64
		if err := f.s.DB.QueryRow(`SELECT COALESCE(sum(size_bytes),0) FROM go_destination_uploads WHERE status='verified'`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != 4000 {
			t.Errorf("%d bytes were stored with a cap of 6000", stored)
		}
	})
}
