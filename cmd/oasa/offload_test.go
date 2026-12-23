package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
	"onlineaudiostreamarchiver/internal/destination/destinationtest"
	"onlineaudiostreamarchiver/internal/server"
)

// Recordings stored only at S3 are still downloaded for playback, clips and
// day files after segment offload was turned off, because the destination is
// still configured. The downloaded copies must still be removed after an hour.
func TestDownloadedSegmentsAreEvictedWithOffloadOff(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	for _, offload := range []string{"s3", ""} {
		t.Run("offload="+offload, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			storage := t.TempDir()
			fake := destinationtest.NewS3(t, destinationtest.S3Options{})
			o := fake.Options()
			store, err := destination.NewS3(destination.S3Config{Endpoint: fake.URL, Bucket: o.Bucket, AccessKey: o.AccessKey, SecretKey: o.SecretKey,
				Region: o.Region, Prefix: "oasa", Addressing: "path", HTTPClient: fake.Client()})
			if err != nil {
				t.Fatal(err)
			}
			// A downloaded copy of a segment that is stored at S3.
			dir := filepath.Join(storage, "recordings", "a", "run-1")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			data, path := bytes.Repeat([]byte("audio "), 500), filepath.Join(dir, "segment-000000001.mp3")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			sum, sum5 := sha256.Sum256(data), md5.Sum(data)
			sha := hex.EncodeToString(sum[:])
			start := time.Now().UTC().AddDate(0, 0, -40).Truncate(time.Second)
			key := "segments/a/" + start.Format("2006/01/02") + "/" + start.Format("20060102T150405.000000000Z") + "_300000_f_" + sha + ".mp3"
			if _, err := store.Put(ctx, key, path, destination.Fingerprint{Size: int64(len(data)), MD5: hex.EncodeToString(sum5[:]), SHA256: sha},
				func(destination.MultipartState) error { return nil }); err != nil {
				t.Fatal(err)
			}
			db, err := server.OpenDatabase(ctx, storage)
			if err != nil {
				t.Fatal(err)
			}
			insert := func(query string, args ...any) {
				t.Helper()
				if _, err := db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			insert(`INSERT INTO stations(id,name,slug,stream_url,mode,segment_minutes,auto_start,retention_days,is_recording,created_at)
				VALUES(1,'a','a','http://127.0.0.1:9/','bypass',5,0,30,0,'2026-01-01T00:00:00Z')`)
			insert(`INSERT INTO segments(id,station_id,filename,filepath,start_time,end_time,duration_sec,size_bytes,codec,status,created_at)
				VALUES(1,1,'segment-000000001.mp3',?,?,?,300,?,'mp3','completed','x')`, path, start.Format(time.RFC3339Nano),
				start.Add(5*time.Minute).Format(time.RFC3339Nano), len(data))
			insert(`INSERT INTO go_segment_offloads(segment_id,destination,object_key,size_bytes,sha256,status,verify_grade,local_state,local_changed_at,created_at)
				VALUES(1,'s3',?,?,?,'verified','checksum','hydrated',?,'x')`, key, len(data), sha,
				time.Now().UTC().Add(-3*time.Hour).Format(time.RFC3339Nano))
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			cfg := config{storage: storage, ffmpeg: "ffmpeg", ffprobe: "ffprobe", adminID: "TEST-IDENTITY-01", adminPassword: "test-passphrase-long",
				destinations: map[string]destination.Store{"s3": store}, offloadDestination: offload, offloadLocalKeep: time.Hour, offloadCache: 1 << 30}
			done := make(chan error, 1)
			go func() { done <- run(ctx, cfg, listener, runHooks{}) }()
			defer func() { cancel(); <-done }()
			client := &http.Client{Timeout: time.Minute}
			resp, err := client.Get("http://" + listener.Addr().String() + "/api/health")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
				if _, err := os.Stat(path); os.IsNotExist(err) {
					return
				}
			}
			t.Error("a copy downloaded 3 hours ago is still on the disk, and nothing is going to remove it")
		})
	}
}
