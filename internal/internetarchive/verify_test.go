package internetarchive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestVerifyRequiresMatchingIngestedFile(t *testing.T) {
	const checksum = "d41d8cd98f00b204e9800998ecf8427e"
	var response = `{"files":[]}`
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("metadata request contained credentials")
		}
		_, _ = w.Write([]byte(response))
	}))
	defer server.Close()
	client, err := New("test-access", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	client.metadataEndpoint = server.URL
	client.http = server.Client()
	client.trusted = func(u *url.URL) bool {
		return u.Scheme == "https" && u.Host == strings.TrimPrefix(server.URL, "https://")
	}
	ok, err := client.Verify(context.Background(), "item", "clip.mp3", checksum, 4)
	if err != nil || ok {
		t.Fatalf("unlisted file: verified=%v err=%v", ok, err)
	}
	response = `{"files":[{"name":"clip.mp3","md5":"` + checksum + `","size":"4"}]}`
	ok, err = client.Verify(context.Background(), "item", "clip.mp3", checksum, 4)
	if err != nil || !ok {
		t.Fatalf("matching file: verified=%v err=%v", ok, err)
	}
	response = `{"files":[{"name":"clip.mp3","md5":"` + checksum + `","size":"5"}]}`
	if _, err := client.Verify(context.Background(), "item", "clip.mp3", checksum, 4); err == nil {
		t.Fatal("mismatched file accepted")
	}
}
