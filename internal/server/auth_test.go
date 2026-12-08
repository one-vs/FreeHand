package server

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/session"
)

// A10: a foreign Host, a foreign Origin, no token, text/plain → 403.
func TestAuthOnlyThePageThatHoldsTheTokenIsAnswered(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	if st, _ := c.request("/api/state", nil, opts{noToken: true}); st != 403 {
		t.Fatalf("no token: %d", st)
	}
	if st, _ := c.request("/api/state", nil, opts{headers: map[string]string{"Authorization": "Bearer wrong"}}); st != 403 {
		t.Fatalf("wrong token: %d", st)
	}
	if st, _ := c.request("/api/state", nil, opts{headers: map[string]string{"Host": "evil.example:80"}}); st != 403 {
		t.Fatalf("DNS rebinding: %d", st)
	}
	if st, body := c.request("/api/trust", map[string]any{"trusted": true},
		opts{headers: map[string]string{"Origin": "https://evil.example"}}); st != 403 || body["code"] != "forbidden" {
		t.Fatalf("foreign origin: %d %v", st, body)
	}
	if st, _ := c.request("/api/trust", map[string]any{"trusted": true},
		opts{headers: map[string]string{"Content-Type": "text/plain"}}); st != 403 {
		t.Fatalf("text/plain: %d", st)
	}
	if st, _ := c.request("/api/trust", map[string]any{"trusted": true},
		opts{headers: map[string]string{"Origin": c.base}}); st != 200 {
		t.Fatalf("own origin: %d", st)
	}
	if _, ok := session.Trust(c.cwd); !ok {
		t.Fatal("the own page's trust was not kept")
	}
	if st, _ := c.request("/api/state", nil, opts{headers: map[string]string{"Origin": "http://localhost:1"}}); st != 403 {
		t.Fatalf("another port: %d", st)
	}

	// what `freehand web` opens: the token becomes a cookie, then the page goes by it alone
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	resp, err := browser.Get(c.base + "/?token=" + c.srv.Token)
	if err != nil {
		t.Fatal(err)
	}
	html, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Request.URL.String() != c.base+"/" || !strings.Contains(string(html), "<title>Freehand</title>") {
		t.Fatalf("landed on %s", resp.Request.URL)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatal("no CSP")
	}
	for _, p := range []string{"/api/state", "/app.js", "/app.css"} {
		resp, err := browser.Get(c.base + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s by cookie: %d", p, resp.StatusCode)
		}
	}
	resp, err = http.Get(c.base + "/?token=wrong")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("wrong token link: %d", resp.StatusCode)
	}
	cookie := ""
	for _, k := range jar.Cookies(resp.Request.URL) {
		cookie = k.Name
	}
	if cookie != "freehand_token_"+strings.TrimPrefix(c.base[strings.LastIndex(c.base, ":"):], ":") {
		t.Fatalf("cookie name %q", cookie)
	}
}

func TestAuthTwoServersKeepTheirPagesSignedIn(t *testing.T) {
	tmp := tmpHome(t)
	first, second := newClient(t, filepath.Join(tmp, "one")), newClient(t, filepath.Join(tmp, "two"))
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	for _, c := range []*client{first, second} {
		resp, err := browser.Get(c.base + "/?token=" + c.srv.Token)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	for _, c := range []*client{first, second} {
		resp, err := browser.Get(c.base + "/api/state")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", c.base, resp.StatusCode)
		}
	}
}

func TestAuthARefusedPostClosesItsConnection(t *testing.T) {
	c := newClient(t, filepath.Join(tmpHome(t), "work"))
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(c.base, "http://"), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	host := strings.TrimPrefix(c.base, "http://")
	body := `{"text": "hello"}`
	// no token; a second request rides right behind the first body
	_, _ = io.WriteString(conn, "POST /api/sessions HTTP/1.1\r\nHost: "+host+"\r\nContent-Type: application/json\r\n"+
		"Content-Length: "+itoa(len(body))+"\r\n\r\n"+body)
	rd := bufio.NewReader(conn)
	resp, err := http.ReadResponse(rd, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	// ReadResponse moves "Connection: close" into resp.Close
	if resp.StatusCode != 403 || !resp.Close || out["code"] != "forbidden" {
		t.Fatalf("refused post: %d close=%v %s", resp.StatusCode, resp.Close, raw)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := rd.ReadByte(); err != io.EOF {
		t.Fatalf("the connection stayed open: %v", err)
	}
	if st, body := c.request("/api/ping", nil); st != 200 || body["pid"] == nil {
		t.Fatalf("ping on a new connection: %d %v", st, body)
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
