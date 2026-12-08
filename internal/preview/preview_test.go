package preview

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fetch(t *testing.T, method, u, host string) (int, http.Header, []byte) {
	t.Helper()
	var body io.Reader
	if method == "POST" {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

// rawGet sends a request line exactly as written, without client-side cleaning.
func rawGet(t *testing.T, base, path string) int {
	t.Helper()
	u, _ := url.Parse(base)
	req := &http.Request{Method: "GET", URL: &url.URL{Scheme: "http", Host: u.Host, Opaque: path}, Host: u.Host, Header: http.Header{}}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func document(t *testing.T) (*Previews, string, string, string) {
	t.Helper()
	cwd, _ := filepath.EvalSymlinks(t.TempDir())
	folder := filepath.Join(cwd, "site")
	_ = os.Mkdir(folder, 0o755)
	name := "页面 #1 & draft.HTML"
	_ = os.WriteFile(filepath.Join(folder, name), []byte("<!doctype html><h1>Document</h1><script>window.localOnly = true</script>"), 0o644)
	p := New()
	t.Cleanup(p.Close)
	u, err := p.URL(filepath.Join(folder, name))
	if err != nil {
		t.Fatal(err)
	}
	return p, cwd, folder, u
}

func TestHTMLGetsIsolatedOriginWithPolicy(t *testing.T) {
	_, _, folder, u := document(t)
	status, h, body := fetch(t, "GET", u, "")
	want, _ := os.ReadFile(filepath.Join(folder, "页面 #1 & draft.HTML"))
	if status != 200 || !bytes.Equal(body, want) || h.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("%d %q", status, h.Get("Content-Type"))
	}
	policy := h.Get("Content-Security-Policy")
	for _, s := range []string{"sandbox allow-scripts; default-src 'none'", "base-uri 'none'", "form-action 'none'"} {
		if !strings.Contains(policy, s) {
			t.Fatalf("policy %q", policy)
		}
	}
	if strings.Contains(policy, "allow-same-origin") || h.Get("Access-Control-Allow-Origin") != "*" ||
		h.Get("Set-Cookie") != "" || h.Get("Referrer-Policy") != "no-referrer" ||
		h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers %v", h)
	}
	if s, _, _ := fetch(t, "POST", u, ""); s != 501 {
		t.Fatalf("post %d", s)
	}
	if s, _, _ := fetch(t, "GET", u, "foreign.example"); s != 403 {
		t.Fatalf("host %d", s)
	}
}

func TestAssetsAreRelativeBoundedAndNothingElseIsServed(t *testing.T) {
	_, cwd, folder, u := document(t)
	base := u[:strings.LastIndex(u, "/")+1]
	_ = os.Mkdir(filepath.Join(folder, "assets"), 0o755)
	for _, name := range []string{"style.css", "main.js", "module.mjs", "data.json", "picture.png", "font.woff2", "other.htm"} {
		_ = os.WriteFile(filepath.Join(folder, "assets", name), []byte("local resource"), 0o644)
		if s, _, b := fetch(t, "GET", base+"assets/"+name+"?v=2", ""); s != 200 || string(b) != "local resource" {
			t.Fatalf("%s: %d", name, s)
		}
	}
	for _, name := range []string{"private.txt", ".env", "auth.json", "outside.css"} {
		_ = os.WriteFile(filepath.Join(cwd, name), []byte("must not be served"), 0o644)
	}
	links := os.Symlink(filepath.Join(cwd, "outside.css"), filepath.Join(folder, "secret.css")) == nil
	if links {
		_ = os.Symlink(cwd, filepath.Join(folder, "assets", "nested"))
	}
	_ = os.WriteFile(filepath.Join(folder, "private.txt"), []byte("must not be served"), 0o644)
	_ = os.WriteFile(filepath.Join(folder, ".hidden.json"), []byte("{}"), 0o644)
	_ = os.Mkdir(filepath.Join(folder, ".hidden-dir"), 0o755)
	_ = os.WriteFile(filepath.Join(folder, ".hidden-dir", "data.json"), []byte("{}"), 0o644)
	prefix := strings.TrimPrefix(base, "http://")
	prefix = prefix[strings.Index(prefix, "/"):]
	for _, p := range []string{"../outside.css", "%2e%2e/outside.css", "%2fetc/hosts", "secret.css", "private.txt",
		"assets/nested/outside.css", "assets/%2e%2e/%2e%2e/auth.json", "%00.css", "..%5coutside.css",
		"", "assets/", "/etc/hosts", "missing.css", ".hidden.json", ".hidden-dir/data.json"} {
		if s := rawGet(t, base, prefix+p); s != 404 {
			t.Fatalf("%q: %d", p, s)
		}
	}
	if s := rawGet(t, base, "/unknown/index.html"); s != 404 {
		t.Fatal(s)
	}
	if s := rawGet(t, base, "/api/state"); s != 404 {
		t.Fatal(s)
	}
	old := AssetMax
	AssetMax = 2
	defer func() { AssetMax = old }()
	if s, _, _ := fetch(t, "GET", base+"assets/main.js", ""); s != 413 {
		t.Fatal(s)
	}
}

func TestServiceStartsLazilyAndCloses(t *testing.T) {
	if New().Running() {
		t.Fatal("started eagerly")
	}
	p, _, _, u := document(t)
	if !p.Running() {
		t.Fatal("not running")
	}
	p.Close()
	if p.Running() || len(p.roots) != 0 {
		t.Fatal("not closed")
	}
	if _, err := http.Get(u); err == nil {
		t.Fatal("still serving")
	}
}
