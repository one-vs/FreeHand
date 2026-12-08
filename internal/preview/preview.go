// Package preview serves read-only web documents on a separate loopback
// origin, never on the authenticated application origin.
package preview

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// HTMLFiles are the suffixes a browser opens as documents.
var HTMLFiles = map[string]bool{".html": true, ".htm": true}

// Types are the files a document may load, with their content types.
var Types = map[string]string{".html": "text/html; charset=utf-8", ".htm": "text/html; charset=utf-8",
	".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8",
	".mjs": "text/javascript; charset=utf-8", ".json": "application/json",
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".svg": "image/svg+xml", ".ico": "image/x-icon", ".avif": "image/avif",
	".woff": "font/woff", ".woff2": "font/woff2", ".ttf": "font/ttf", ".otf": "font/otf",
	".mp4": "video/mp4", ".webm": "video/webm", ".mp3": "audio/mpeg", ".wav": "audio/wav"}

// AssetMax is the largest file served.
var AssetMax int64 = 30_000_000

const maxGrants = 128

// Previews hands out URLs for documents and serves them. The listener starts
// on the first URL and stops on Close.
type Previews struct {
	mu     sync.Mutex
	roots  map[string]string // grant -> folder
	order  []string
	ln     net.Listener
	srv    *http.Server
	port   int
	served chan struct{}
}

// New is an idle preview service.
func New() *Previews { return &Previews{roots: map[string]string{}} }

// Running reports whether the listener is up.
func (p *Previews) Running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ln != nil
}

// URL grants the folder holding path and returns the document's URL. Only
// the authenticated file endpoints call it, after resolving the session's
// allowed roots.
func (p *Previews) URL(path string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ln == nil {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", err
		}
		p.ln, p.port = ln, ln.Addr().(*net.TCPAddr).Port
		p.srv = &http.Server{Handler: p}
		p.served = make(chan struct{})
		go func(srv *http.Server, done chan struct{}) {
			_ = srv.Serve(ln)
			close(done)
		}(p.srv, p.served)
	}
	root := filepath.Dir(path)
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	grant := ""
	for _, g := range p.order {
		if p.roots[g] == root {
			grant = g
			break
		}
	}
	if grant == "" {
		b := make([]byte, 24)
		_, _ = rand.Read(b)
		grant = base64.RawURLEncoding.EncodeToString(b)
		if len(p.order) >= maxGrants {
			delete(p.roots, p.order[0])
			p.order = p.order[1:]
		}
		p.roots[grant] = root
		p.order = append(p.order, grant)
	}
	return fmt.Sprintf("http://127.0.0.1:%d/%s/%s", p.port, grant, quote(filepath.Base(path))), nil
}

// Close stops the listener and forgets every grant.
func (p *Previews) Close() {
	p.mu.Lock()
	srv, done := p.srv, p.served
	p.srv, p.ln, p.served = nil, nil, nil
	p.roots, p.order = map[string]string{}, nil
	p.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
		<-done
	}
}

// quote percent-encodes everything but unreserved characters.
func quote(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func (p *Previews) respond(w http.ResponseWriter, status int, body []byte, kind, grant string) {
	h := w.Header()
	h.Set("Content-Type", kind)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// The opaque sandbox can read its own static assets, including ES modules, but carries no app authority.
	h.Set("Access-Control-Allow-Origin", "*")
	source := "'none'"
	if grant != "" {
		source = fmt.Sprintf("http://127.0.0.1:%d/%s/", p.port, grant)
	}
	h.Set("Content-Security-Policy", "sandbox allow-scripts; default-src 'none'; "+
		"script-src 'unsafe-inline' "+source+"; style-src 'unsafe-inline' "+source+"; "+
		"img-src data: blob: "+source+"; font-src data: "+source+"; media-src "+source+"; "+
		"connect-src "+source+"; base-uri 'none'; form-action 'none'; object-src 'none'")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

const textPlain = "text/plain; charset=utf-8"

func (p *Previews) notFound(w http.ResponseWriter) {
	p.respond(w, 404, []byte("Preview file not found."), textPlain, "")
}

// ServeHTTP serves granted folders' files: GET only, by exact loopback Host.
func (p *Previews) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		p.respond(w, 501, []byte("Unsupported method."), textPlain, "")
		return
	}
	p.mu.Lock()
	port := p.port
	p.mu.Unlock()
	if r.Host != fmt.Sprintf("127.0.0.1:%d", port) {
		p.respond(w, 403, []byte("Not a local preview address."), textPlain, "")
		return
	}
	raw, err := url.PathUnescape(r.URL.EscapedPath())
	if err != nil {
		p.notFound(w)
		return
	}
	parts := strings.Split(raw, "/")
	grant := ""
	if len(parts) > 2 {
		grant = parts[1]
	}
	var relative []string
	if len(parts) > 2 {
		relative = parts[2:]
	}
	p.mu.Lock()
	root, ok := p.roots[grant]
	p.mu.Unlock()
	// Hidden folders may hold credentials, not page assets.
	if !ok || len(relative) == 0 {
		p.notFound(w)
		return
	}
	for _, part := range relative {
		if part == "" || strings.HasPrefix(part, ".") || strings.Contains(part, `\`) || strings.ContainsFunc(part, func(c rune) bool { return c < 32 }) {
			p.notFound(w)
			return
		}
	}
	// Recheck links on every request: files change on disk.
	path, err := filepath.EvalSymlinks(filepath.Join(append([]string{root}, relative...)...))
	ext := strings.ToLower(filepath.Ext(path))
	if err != nil || !strings.HasPrefix(path, root+string(filepath.Separator)) || Types[ext] == "" {
		p.notFound(w)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		p.notFound(w)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		p.notFound(w)
		return
	}
	if st.Size() > AssetMax {
		p.respond(w, 413, []byte("This preview asset is too large."), textPlain, "")
		return
	}
	body, err := io.ReadAll(io.LimitReader(f, AssetMax+1))
	if err != nil {
		p.notFound(w)
		return
	}
	if int64(len(body)) > AssetMax {
		p.respond(w, 413, []byte("This preview asset is too large."), textPlain, "")
		return
	}
	p.respond(w, 200, body, Types[ext], grant)
}
