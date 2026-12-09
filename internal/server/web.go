package server

import (
	"bytes"
	"embed"
	"net/http"
	"time"
)

//go:embed web/index.html web/app.js web/style.css
var webFiles embed.FS

func serveWeb(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	var path, contentType string
	switch r.URL.Path {
	case "/":
		path, contentType = "web/index.html", "text/html; charset=utf-8"
	case "/assets/app.js":
		path, contentType = "web/app.js", "text/javascript; charset=utf-8"
	case "/assets/style.css":
		path, contentType = "web/style.css", "text/css; charset=utf-8"
	default:
		return false
	}
	content, err := webFiles.ReadFile(path)
	if err != nil {
		http.Error(w, "application assets unavailable", http.StatusInternalServerError)
		return true
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
	http.ServeContent(w, r, path, time.Time{}, bytes.NewReader(content))
	return true
}
