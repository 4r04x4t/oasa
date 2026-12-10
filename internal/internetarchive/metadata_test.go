package internetarchive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	c, err := New("test-access", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	c.endpoint, c.metadataEndpoint = server.URL, server.URL+"/metadata"
	c.searchEndpoint, c.advancedEndpoint = server.URL+"/scrape", server.URL+"/advancedsearch.php"
	c.http = server.Client()
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.trusted = func(u *url.URL) bool {
		return u.Scheme == "https" && u.Host == strings.TrimPrefix(server.URL, "https://")
	}
	return c, server
}

func TestUpdateMetadataSendsFormPatch(t *testing.T) {
	c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/metadata/item1" || r.Header.Get("X-Accept-Reduced-Priority") != "1" ||
			r.Header.Get("User-Agent") != UserAgent {
			t.Errorf("request: %s %s %v", r.Method, r.URL.Path, r.Header)
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		var ops []PatchOp
		if r.Form.Get("-target") != "metadata" || json.Unmarshal([]byte(r.Form.Get("-patch")), &ops) != nil ||
			r.Form.Get("access") != "test-access" || r.Form.Get("secret") != "test-secret" {
			t.Errorf("form: %v", r.Form)
		}
		var paths []string
		for _, op := range ops {
			if op.Op != "add" {
				t.Errorf("op %v", op)
			}
			paths = append(paths, op.Path)
		}
		if strings.Join(paths, ",") != "/title,/description,/date,/subject" {
			t.Errorf("paths %v", paths)
		}
		if _, ok := ops[3].Value.([]any); !ok {
			t.Errorf("subject is not an array: %#v", ops[3].Value)
		}
		_, _ = w.Write([]byte(`{"success":true,"task_id":12345,"log":"x"}`))
	})
	task, err := c.UpdateMetadata(context.Background(), "item1", Metadata{Title: "T", Description: "<p>d</p>", Date: "2026-03-01",
		Subjects: []string{"radio", "x"}})
	if err != nil || task != "12345" {
		t.Fatalf("task %q %v", task, err)
	}
}

func TestUpdateMetadataNoChangeIsSuccess(t *testing.T) {
	for _, code := range []int{http.StatusOK, http.StatusBadRequest} {
		c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"success":false,"error":"No changes made to _meta.xml"}`))
		})
		if task, err := c.UpdateMetadata(context.Background(), "item1", Metadata{Title: "T"}); err != nil || task != "" {
			t.Fatalf("HTTP %d: %q %v", code, task, err)
		}
	}
}

func TestUpdateMetadataRetryAfter(t *testing.T) {
	for _, test := range []struct {
		code   int
		header string
		want   time.Duration
		approx bool
	}{
		{http.StatusTooManyRequests, "120", 120 * time.Second, false},
		{http.StatusServiceUnavailable, "", 60 * time.Second, false},
		{http.StatusTooManyRequests, time.Now().Add(10 * time.Minute).UTC().Format(http.TimeFormat), 10 * time.Minute, true},
		{http.StatusTooManyRequests, "99999", 6 * time.Hour, false},
	} {
		c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			if test.header != "" {
				w.Header().Set("Retry-After", test.header)
			}
			w.WriteHeader(test.code)
		})
		_, err := c.UpdateMetadata(context.Background(), "item1", Metadata{Title: "T"})
		var retry *RetryError
		if !errors.As(err, &retry) {
			t.Fatalf("%d %q: %v", test.code, test.header, err)
		}
		if test.approx {
			if d := retry.After - test.want; d > 2*time.Second || d < -2*time.Second {
				t.Fatalf("after %v want ~%v", retry.After, test.want)
			}
		} else if retry.After != test.want {
			t.Fatalf("after %v want %v", retry.After, test.want)
		}
	}
}

func TestUpdateMetadataErrors(t *testing.T) {
	var calls atomic.Int32
	status := http.StatusNotFound
	c, server := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if status == http.StatusFound {
			w.Header().Set("Location", "https://evil.example/")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"success":false,"error":"secret body test-secret"}`))
	})
	if _, err := c.UpdateMetadata(context.Background(), "item1", Metadata{Title: "T"}); !errors.Is(err, ErrItemMissing) {
		t.Fatalf("404: %v", err)
	}
	status = http.StatusUnauthorized
	_, err := c.UpdateMetadata(context.Background(), "item1", Metadata{Title: "T"})
	if !errors.Is(err, ErrAuth) || err.Error() != "Archive.org rejected the keys for this item" {
		t.Fatalf("401: %v", err)
	}
	status = http.StatusForbidden
	if _, err := c.UpdateMetadata(context.Background(), "item1", Metadata{Title: "T"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("403: %v", err)
	}
	status = http.StatusFound
	if _, err := c.UpdateMetadata(context.Background(), "item1", Metadata{Title: "T"}); err == nil ||
		strings.Contains(err.Error(), "test-secret") || strings.Contains(err.Error(), "body") {
		t.Fatalf("302: %v", err)
	}
	before := calls.Load()
	if _, err := c.UpdateMetadata(context.Background(), "item1", Metadata{Title: ""}); err == nil {
		t.Fatal("invalid metadata accepted")
	}
	if _, err := c.UpdateMetadata(context.Background(), "bad item", Metadata{Title: "T"}); err == nil {
		t.Fatal("invalid identifier accepted")
	}
	c.trusted = func(*url.URL) bool { return false }
	if _, err := c.UpdateMetadata(context.Background(), "item1", Metadata{Title: "T"}); err == nil {
		t.Fatal("untrusted endpoint used")
	}
	if calls.Load() != before {
		t.Fatalf("requests were made: %d", calls.Load()-before)
	}
	_ = server
}

func TestItemMetadataSubjects(t *testing.T) {
	body := ""
	c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("extended_err") != "1" {
			t.Error("extended_err missing")
		}
		_, _ = w.Write([]byte(body))
	})
	for _, test := range []struct{ subject, want string }{{`"radio"`, "radio"}, {`"a;b"`, "a,b"}, {`["a","b"]`, "a,b"}} {
		body = `{"metadata":{"title":"T","description":"D","subject":` + test.subject + `,"oasa-source":"abc"},"files":[{"name":"f.mp3","md5":"ABC","size":"4"}]}`
		item, err := c.ItemMetadata(context.Background(), "item1")
		if err != nil || !item.Exists || strings.Join(item.Metadata.Subjects, ",") != test.want || item.Metadata.Extra["oasa-source"] != "abc" ||
			len(item.Files) != 1 || item.Files[0].MD5 != "abc" || item.Files[0].Size != 4 {
			t.Fatalf("%s: %+v %v", test.subject, item, err)
		}
	}
	body = `{}`
	if item, err := c.ItemMetadata(context.Background(), "item1"); err != nil || item.Exists {
		t.Fatalf("empty: %+v %v", item, err)
	}
	body = `{"error":"pending","errcode":101}`
	if item, err := c.ItemMetadata(context.Background(), "item1"); err != nil || !item.Exists || !item.Pending {
		t.Fatalf("pending: %+v %v", item, err)
	}
	body = `{"metadata":{"title":"T","description":{"x":1}}}`
	if item, err := c.ItemMetadata(context.Background(), "item1"); err != nil || item.Metadata.Description != "" {
		t.Fatalf("non-string description: %+v %v", item, err)
	}
}

func TestUploadWithOptionsAndTypedErrors(t *testing.T) {
	headers := make(chan http.Header, 4)
	status, body := http.StatusOK, ""
	c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		headers <- r.Header.Clone()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	path := filepath.Join(t.TempDir(), "day.mp3")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := UploadOptions{KeepOldVersion: true, SkipDerive: true, SizeHint: 1234, NoMeta: true}
	if err := c.UploadWith(context.Background(), "item1", "day.mp3", path, Metadata{Title: "t"}, opts); err != nil {
		t.Fatal(err)
	}
	h := <-headers
	if h.Get("x-archive-keep-old-version") != "1" || h.Get("x-archive-queue-derive") != "0" || h.Get("x-archive-size-hint") != "1234" ||
		h.Get("x-archive-meta-title") != "" || h.Get("User-Agent") != UserAgent || h.Get("x-archive-meta01-collection") != "" {
		t.Fatalf("headers: %v", h)
	}
	if err := c.Upload(context.Background(), "item1", "day.mp3", path, Metadata{Title: "t"}); err != nil {
		t.Fatal(err)
	}
	h = <-headers
	if h.Get("x-archive-queue-derive") != "" || h.Get("x-archive-keep-old-version") != "" || h.Get("x-archive-meta-title") == "" ||
		h.Get("x-archive-ignore-preexisting-bucket") != "" || h.Get("x-archive-meta01-collection") != DefaultCollection {
		t.Fatalf("default headers: %v", h)
	}
	// An invalid collection is refused before anything is sent.
	c.Collection = "bad collection"
	if err := c.Upload(context.Background(), "item1", "day.mp3", path, Metadata{Title: "t"}); err == nil {
		t.Fatal("invalid collection accepted")
	}
	c.Collection = DefaultCollection
	status, body = http.StatusServiceUnavailable, `<Error><Code>SlowDown</Code><Message>Please reduce your request rate.</Message></Error>`
	var retry *RetryError
	if err := c.Upload(context.Background(), "item1", "day.mp3", path, Metadata{Title: "t"}); !errors.As(err, &retry) || retry.Reason != "slowdown" {
		t.Fatalf("slowdown: %v", err)
	}
	<-headers
	body = "503 this appears to be spam"
	if err := c.Upload(context.Background(), "item1", "day.mp3", path, Metadata{Title: "t"}); !errors.Is(err, ErrSpam) {
		t.Fatalf("spam: %v", err)
	}
	<-headers
	status, body = http.StatusForbidden, ""
	if err := c.Upload(context.Background(), "item1", "day.mp3", path, Metadata{Title: "t"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("403: %v", err)
	}
	// Only a key or signature error, or a 401, means the keys were refused.
	for _, test := range []struct {
		status int
		body   string
	}{
		{http.StatusForbidden, "<Error><Code>InvalidAccessKeyId</Code></Error>"},
		{http.StatusForbidden, "<Error><Code>SignatureDoesNotMatch</Code></Error>"},
		{http.StatusUnauthorized, ""},
	} {
		status, body = test.status, test.body
		if err := c.Upload(context.Background(), "item1", "day.mp3", path, Metadata{Title: "t"}); !errors.Is(err, ErrAuth) {
			t.Fatalf("%d %s: %v", test.status, test.body, err)
		}
		<-headers
	}
	status, body = http.StatusForbidden, "<Error><Code>AccessDenied</Code></Error>"
	if err := c.Upload(context.Background(), "item1", "day.mp3", path, Metadata{Title: "t"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("AccessDenied: %v", err)
	}
	<-headers
}

func TestCheckLimitAndSearch(t *testing.T) {
	limit, scrapeOK := `{"over_limit":1}`, true
	c, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Get("check_limit") == "1":
			if r.URL.Query().Get("bucket") != "item1" {
				t.Error("bucket missing")
			}
			_, _ = w.Write([]byte(limit))
		case r.URL.Path == "/scrape":
			if !scrapeOK {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"identifier":"other-20260301","oasa-start":"2026-03-01T00:00:00Z","oasa-end":"2026-03-02T00:00:00Z","oasa-coverage":"99.5","oasa-audio-md5":"ABC"}]}`))
		case r.URL.Path == "/advancedsearch.php":
			_, _ = w.Write([]byte(`{"response":{"docs":[{"identifier":"adv-1","oasa-start":["2026-03-01T00:00:00Z"]}]}}`))
		}
	})
	if over, err := c.CheckLimit(context.Background(), "item1"); err != nil || !over {
		t.Fatalf("over: %v %v", over, err)
	}
	limit = `{"over_limit":0}`
	if over, err := c.CheckLimit(context.Background(), "item1"); err != nil || over {
		t.Fatalf("not over: %v %v", over, err)
	}
	limit = `not json`
	if over, err := c.CheckLimit(context.Background(), "item1"); err == nil || !over {
		t.Fatalf("invalid answer must fail closed: %v %v", over, err)
	}
	source := strings.Repeat("a", 64)
	hits, err := c.SearchSource(context.Background(), source)
	if err != nil || len(hits) != 1 || hits[0].Identifier != "other-20260301" || hits[0].Coverage != 99.5 || hits[0].AudioMD5 != "abc" ||
		!hits[0].End.Equal(time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("scrape: %+v %v", hits, err)
	}
	scrapeOK = false
	if hits, err := c.SearchSource(context.Background(), source); err != nil || len(hits) != 1 || hits[0].Identifier != "adv-1" {
		t.Fatalf("advancedsearch fallback: %+v %v", hits, err)
	}
	if _, err := c.SearchSource(context.Background(), "x"); err == nil {
		t.Fatal("invalid source accepted")
	}
}
