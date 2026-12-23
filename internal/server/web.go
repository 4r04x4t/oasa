package server

import (
	"bytes"
	"embed"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"onlineaudiostreamarchiver/internal/i18n"
)

//go:embed web/index.html web/*.js web/style.css web/favicon.svg web/*.woff2 web/font-OFL.txt
var webFiles embed.FS

// serveWeb serves the embedded interface. The page's lang attribute carries
// the configured default language; /assets/i18n/<lang>.json serves the
// translations, which contain no secrets and are needed before login.
func serveWeb(w http.ResponseWriter, r *http.Request, language string) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	var path, contentType string
	switch r.URL.Path {
	case "/":
		path, contentType = "web/index.html", "text/html; charset=utf-8"
	case "/assets/app.js":
		path, contentType = "web/app.js", "text/javascript; charset=utf-8"
	case "/assets/time.js":
		path, contentType = "web/time.js", "text/javascript; charset=utf-8"
	case "/assets/timeline.js":
		path, contentType = "web/timeline.js", "text/javascript; charset=utf-8"
	case "/assets/observer.js":
		path, contentType = "web/observer.js", "text/javascript; charset=utf-8"
	case "/assets/stats.js":
		path, contentType = "web/stats.js", "text/javascript; charset=utf-8"
	case "/assets/transcription.js":
		path, contentType = "web/transcription.js", "text/javascript; charset=utf-8"
	case "/assets/llm.js":
		path, contentType = "web/llm.js", "text/javascript; charset=utf-8"
	case "/assets/pages.js":
		path, contentType = "web/pages.js", "text/javascript; charset=utf-8"
	case "/assets/stations.js":
		path, contentType = "web/stations.js", "text/javascript; charset=utf-8"
	case "/assets/upload.js":
		path, contentType = "web/upload.js", "text/javascript; charset=utf-8"
	case "/assets/font-latin.woff2", "/assets/font-latin-ext.woff2":
		path, contentType = "web/"+strings.TrimPrefix(r.URL.Path, "/assets/"), "font/woff2"
	case "/assets/font-OFL.txt":
		path, contentType = "web/font-OFL.txt", "text/plain; charset=utf-8"
	case "/assets/usage.js":
		path, contentType = "web/usage.js", "text/javascript; charset=utf-8"
	case "/assets/style.css":
		path, contentType = "web/style.css", "text/css; charset=utf-8"
	case "/favicon.ico", "/assets/favicon.svg":
		// Browsers ask for /favicon.ico before login; it is public like
		// the page, so there is no 401 in the console.
		path, contentType = "web/favicon.svg", "image/svg+xml"
	case "/assets/i18n/" + i18n.Hungarian + ".json":
		content, err := json.Marshal(i18n.Dictionary(i18n.Hungarian))
		if err != nil {
			http.Error(w, "translations unavailable", http.StatusInternalServerError)
			return true
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		http.ServeContent(w, r, "hu.json", time.Time{}, bytes.NewReader(content))
		return true
	default:
		return false
	}
	content, err := webFiles.ReadFile(path)
	if err != nil {
		http.Error(w, "application assets unavailable", http.StatusInternalServerError)
		return true
	}
	if path == "web/index.html" && language == i18n.Hungarian {
		content = bytes.Replace(content, []byte(`<html lang="en">`), []byte(`<html lang="hu">`), 1)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	if contentType == "font/woff2" {
		w.Header().Set("Cache-Control", "public, max-age=604800")
	}
	w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
	http.ServeContent(w, r, path, time.Time{}, bytes.NewReader(content))
	return true
}
