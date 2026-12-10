package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// The timeline script is public like app.js, carries the same CSP and is
// loaded before app.js; the page has no style attributes, which the CSP
// would block.
func TestTimelineScriptIsServed(t *testing.T) {
	s := New(nil, "", "", false)
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://example.test"+path, nil))
		return w
	}
	w := get("/assets/timeline.js")
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'self'") ||
		w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "OasaTimeline") {
		t.Fatalf("timeline.js: %d %v", w.Code, w.Header())
	}
	page := get("/").Body.String()
	timeline := strings.Index(page, `<script src="/assets/timeline.js" defer></script>`)
	app := strings.Index(page, `<script src="/assets/app.js" defer></script>`)
	if timeline < 0 || app < 0 || timeline > app {
		t.Fatalf("script order: timeline.js at %d, app.js at %d", timeline, app)
	}
	if regexp.MustCompile(`(?i)\sstyle\s*=`).MatchString(page) {
		t.Fatal("index.html has a style attribute, which the CSP blocks")
	}
	for _, id := range []string{`id="tl"`, `id="tl-bar"`, `role="slider"`, `id="segments-details"`, `id="tl-svg"`} {
		if !strings.Contains(page, id) {
			t.Errorf("index.html lacks %s", id)
		}
	}
	script, err := webFiles.ReadFile("web/timeline.js")
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", `setAttribute("style"`, "document.write"} {
		if strings.Contains(string(script), forbidden) {
			t.Errorf("timeline.js uses %s", forbidden)
		}
	}
}

// TestTimelineScriptHelpers runs the node unit test of web/timeline.js.
func TestTimelineScriptHelpers(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	command := exec.Command(node, "testdata/timeline_unit.js")
	command.Env = append(os.Environ(), "TZ=UTC")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("timeline.js: %v\n%s", err, out)
	}
}
