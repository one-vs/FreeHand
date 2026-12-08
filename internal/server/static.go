package server

import (
	"bytes"
	"io/fs"
	"net/http"
	"path"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/web"
)

// types are the files of the page that are served, by extension.
var types = map[string]string{".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8",
	".css": "text/css; charset=utf-8", ".svg": "image/svg+xml"}

// pageCSP is the policy of the page and its files.
const pageCSP = "default-src 'self'; img-src 'self' data: blob: " +
	// site icons of web links in replies (md.js `webIcon`)
	"https://www.google.com https://*.gstatic.com; " +
	"frame-src 'self' blob: http://localhost:* http://127.0.0.1:*; " +
	"frame-ancestors 'none'"

type asset struct {
	data []byte
	kind string
}

// loadStatic is every file of the page by the address it is asked for at.
func loadStatic() (map[string]asset, error) {
	out := map[string]asset{}
	entries, err := fs.ReadDir(web.FS, "static")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		kind, ok := types[path.Ext(e.Name())]
		if !ok || e.IsDir() {
			continue
		}
		data, err := fs.ReadFile(web.FS, "static/"+e.Name())
		if err != nil {
			return nil, err
		}
		at := "/" + e.Name()
		if e.Name() == "index.html" {
			at = "/"
		}
		out[at] = asset{data, kind}
	}
	return out, nil
}

// themed is the page with the chosen theme already on it: the opening animation
// and the first paint come before the script that asks for the settings.
func themed(page []byte) []byte {
	theme := config.LoadSettings().Get("web_theme").String()
	if theme == "" {
		theme = "dark"
	}
	if theme != "light" && theme != "dark" {
		return page
	}
	return bytes.Replace(page, []byte(`<html lang="en">`), []byte(`<html lang="en" data-theme="`+theme+`">`), 1)
}

func (s *Server) serveStatic(w http.ResponseWriter, at string, a asset) {
	data := a.data
	if at == "/" {
		data = themed(data)
	}
	reply(w, http.StatusOK, data, a.kind, map[string]string{"Content-Security-Policy": pageCSP})
}
