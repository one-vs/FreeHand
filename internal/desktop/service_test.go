package desktop

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tmpHome(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("FREEHAND_HOME", filepath.Join(tmp, "home"))
	t.Setenv("OPENAI_API_KEY", "")
	return tmp
}

func startService(t *testing.T, direct bool) *Service {
	t.Helper()
	svc, err := StartService(tmpHome(t), 0, Bridge("windows", false), direct)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Stop)
	return svc
}

// window sends a request the way the window's AssetServer hands it over.
func window(t *testing.T, h http.Handler, method, path, host string, headers map[string]string, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
	r.Host = host
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// A10 in desktop mode: the window's own origin is answered; a foreign Host or
// Origin, or a form post, is not, and the loopback address still needs the token.
func TestAuthDesktopOriginIsAnsweredAndNothingElse(t *testing.T) {
	svc := startService(t, false)
	h := svc.AssetHandler()
	for _, origin := range WindowOrigins {
		host := strings.SplitN(origin, "://", 2)[1]
		if w := window(t, h, "GET", "/api/state", host, map[string]string{"Origin": origin}, ""); w.Code != 200 {
			t.Fatalf("%s state: %d %s", origin, w.Code, w.Body)
		}
		if w := window(t, h, "POST", "/api/trust", host, map[string]string{"Origin": origin,
			"Content-Type": "application/json"}, `{"trusted":true}`); w.Code != 200 {
			t.Fatalf("%s trust: %d %s", origin, w.Code, w.Body)
		}
	}
	if w := window(t, h, "GET", "/api/state", "evil.example", nil, ""); w.Code != 403 {
		t.Fatalf("foreign host: %d", w.Code)
	}
	if w := window(t, h, "POST", "/api/trust", "wails.localhost", map[string]string{"Origin": "https://evil.example",
		"Content-Type": "application/json"}, `{}`); w.Code != 403 {
		t.Fatalf("foreign origin: %d", w.Code)
	}
	if w := window(t, h, "POST", "/api/trust", "wails.localhost", map[string]string{"Content-Type": "text/plain"},
		`{}`); w.Code != 403 {
		t.Fatalf("text/plain: %d", w.Code)
	}
	// the loopback address is the server's as before: no token, no answer
	resp, err := http.Get(svc.Origin() + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("loopback without token: %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", svc.Origin()+"/api/state", nil)
	req.Header.Set("Authorization", "Bearer "+svc.Server().Token)
	req.Header.Set("Origin", "https://evil.example")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("loopback, foreign origin: %d", resp.StatusCode)
	}
}

func TestThePageCarriesTheBridgeAllowedByItsHash(t *testing.T) {
	svc := startService(t, false)
	w := window(t, svc.AssetHandler(), "GET", "/", "wails.localhost", nil, "")
	page := w.Body.String()
	if w.Code != 200 || !strings.Contains(page, "<head><script>") || !strings.Contains(page, "window.freehandDesktop") {
		t.Fatalf("page: %d %.300s", w.Code, page)
	}
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.HasPrefix(csp, "script-src 'self' 'sha256-") || !strings.Contains(csp, "default-src 'self'") ||
		strings.Contains(csp, "wails.localhost") {
		t.Fatalf("csp: %s", csp)
	}
	if strings.Index(page, "freehandDesktop") > strings.Index(page, "/app.js") {
		t.Fatal("the bridge comes after the page's script")
	}
}

func TestDirectWindowOpensTheLoopbackPageWithTheBridge(t *testing.T) {
	svc := startService(t, true)
	w := window(t, svc.AssetHandler(), "GET", "/", "wails.localhost", nil, "")
	if !strings.Contains(w.Body.String(), `content="0;url=http://127.0.0.1:`) {
		t.Fatalf("start page: %s", w.Body)
	}
	if w := window(t, svc.AssetHandler(), "GET", "/api/state", "wails.localhost", nil, ""); w.Code != 404 {
		t.Fatalf("direct mode serves nothing else: %d", w.Code)
	}
	// the window's way in: the token becomes a cookie on a page that steps on to
	// the page (a step of its own site), then the page
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err := client.Get(svc.Address())
	if err != nil {
		t.Fatal(err)
	}
	step, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(step), `content="0;url=/"`) ||
		len(resp.Cookies()) != 1 || !strings.Contains(resp.Header.Get("Set-Cookie"), "SameSite=Strict") {
		t.Fatalf("sign-in: %d %v %s", resp.StatusCode, resp.Header, step)
	}
	wrong, err := http.Get(svc.Origin() + "/?token=wrong")
	if err != nil {
		t.Fatal(err)
	}
	wrong.Body.Close()
	if wrong.StatusCode != 403 {
		t.Fatal("a wrong token signs in")
	}
	resp, err = client.Get(svc.Origin() + "/")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csp := resp.Header.Get("Content-Security-Policy")
	if resp.StatusCode != 200 || !strings.Contains(string(page), "<head><script>") ||
		!strings.HasPrefix(csp, "script-src 'self' 'sha256-") {
		t.Fatalf("page: %d %s %.200s", resp.StatusCode, csp, page)
	}
}

// The event stream reaches the window's handler as it is written, not when it
// ends (WebView2's AssetServer is what holds it back).
func TestEventsStreamThroughTheWindowHandler(t *testing.T) {
	svc := startService(t, false)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "wails.localhost"
		svc.AssetHandler().ServeHTTP(w, r)
	}))
	defer ts.Close()
	window(t, svc.AssetHandler(), "POST", "/api/trust", "wails.localhost",
		map[string]string{"Content-Type": "application/json"}, `{"trusted":true}`)
	made := window(t, svc.AssetHandler(), "POST", "/api/sessions", "wails.localhost",
		map[string]string{"Content-Type": "application/json"}, `{}`)
	var session struct{ ID string }
	if err := json.Unmarshal(made.Body.Bytes(), &session); err != nil || session.ID == "" {
		t.Fatalf("session: %d %s", made.Code, made.Body)
	}
	resp, err := http.Get(ts.URL + "/api/sessions/" + session.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("events: %d", resp.StatusCode)
	}
	line := make(chan string, 1)
	go func() {
		s, _ := bufio.NewReader(resp.Body).ReadString('\n')
		line <- s
	}()
	select {
	case s := <-line:
		if s == "" {
			t.Fatal("empty stream")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nothing streamed in 10 s")
	}
}

func TestRestartKeepsThePortAndChangesTheToken(t *testing.T) {
	svc := startService(t, true)
	port, token := svc.Port(), svc.Server().Token
	if err := svc.Restart(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if svc.Port() != port || svc.Server().Token == token {
		t.Fatalf("port %d→%d", port, svc.Port())
	}
	if busy, err := svc.Busy(); err != nil || busy {
		t.Fatalf("busy %v %v", busy, err)
	}
}

// The bridge's calls and command stream answer the page that holds the
// token, on either origin, and nothing else.
func TestBridgeRoutesAnswerOnlyThePage(t *testing.T) {
	svc := startService(t, false)
	var got []string
	svc.Handle(func(method string, raw []json.RawMessage) (any, error) {
		got = append(got, method)
		if method == "Fail" {
			return nil, ErrUnknownCall
		}
		return map[string]int{"args": len(raw)}, nil
	})
	h := svc.AssetHandler()
	ct := map[string]string{"Content-Type": "application/json", "Origin": "http://wails.localhost"}
	w := window(t, h, "POST", "/desktop/call", "wails.localhost", ct, `{"method":"PickFolder","args":[1,2]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"result":{"args":2}`) {
		t.Fatalf("call: %d %s", w.Code, w.Body)
	}
	if w := window(t, h, "POST", "/desktop/call", "wails.localhost", ct, `{"method":"Fail"}`); w.Code != 400 ||
		!strings.Contains(w.Body.String(), "unknown desktop call") {
		t.Fatalf("refused call: %d %s", w.Code, w.Body)
	}
	if w := window(t, h, "POST", "/desktop/call", "wails.localhost", map[string]string{"Content-Type": "text/plain"},
		`{"method":"PickFolder"}`); w.Code != 403 {
		t.Fatalf("form post: %d", w.Code)
	}
	if w := window(t, h, "POST", "/desktop/call", "wails.localhost", map[string]string{"Content-Type": "application/json",
		"Origin": "https://evil.example"}, `{"method":"PickFolder"}`); w.Code != 403 {
		t.Fatalf("foreign origin: %d", w.Code)
	}
	for _, path := range []string{"/desktop/call", "/desktop/events"} {
		method := map[string]string{"/desktop/call": "POST", "/desktop/events": "GET"}[path]
		req, _ := http.NewRequest(method, svc.Origin()+path, strings.NewReader(`{"method":"PickFolder"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Fatalf("%s without token: %d", path, resp.StatusCode)
		}
	}
	if len(got) != 2 {
		t.Fatalf("calls made: %v", got)
	}

	// commands reach an open stream as they are told
	req, _ := http.NewRequest("GET", svc.Origin()+"/desktop/events", nil)
	req.Header.Set("Authorization", "Bearer "+svc.Server().Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rd := bufio.NewReader(resp.Body)
	if line, _ := rd.ReadString('\n'); line != ": open\n" {
		t.Fatalf("stream: %q", line)
	}
	lines := make(chan string, 4)
	go func() {
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				close(lines)
				return
			}
			if strings.HasPrefix(line, "data: ") {
				lines <- line
			}
		}
	}()
	deadline := time.After(5 * time.Second)
	for {
		svc.Tell("folder", `C:\work`)
		select {
		case line := <-lines:
			if line != `data: ["folder","C:\\work"]`+"\n" {
				t.Fatalf("command: %q", line)
			}
			return
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			t.Fatal("no command in 5 s")
		}
	}
}
