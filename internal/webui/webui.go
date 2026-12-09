package webui

import (
	"bytes"
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed all:dist
var distFS embed.FS

// Handler returns an http.Handler serving the embedded Telecine SvelteKit SPA.
func Handler() http.Handler {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		panic("webui: embedded dist filesystem missing: " + err.Error())
	}
	indexHTML, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		panic("webui: embedded dist/index.html missing: " + err.Error())
	}
	fileServer := http.FileServer(http.FS(sub))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}

		cleanPath := path.Clean("/" + r.URL.Path)
		relPath := strings.TrimPrefix(cleanPath, "/")

		if relPath == "api" || strings.HasPrefix(relPath, "api/") {
			http.NotFound(w, r)
			return
		}

		if relPath == "" || relPath == "index.html" {
			serveIndexHTML(w, r, indexHTML)
			return
		}

		if info, statErr := fs.Stat(sub, relPath); statErr == nil && !info.IsDir() {
			if strings.HasPrefix(relPath, "_app/immutable/") {
				w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "no-cache")
			}
			fileServer.ServeHTTP(w, r)
			return
		}

		if strings.HasPrefix(relPath, "_app/") {
			http.NotFound(w, r)
			return
		}

		serveIndexHTML(w, r, indexHTML)
	})
}

func serveIndexHTML(w http.ResponseWriter, r *http.Request, indexHTML []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(indexHTML))
}
