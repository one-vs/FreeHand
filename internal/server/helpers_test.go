package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/control/controltest"
	"github.com/one-vs/freehand-go/internal/session"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m, goleak.IgnoreTopFunction("internal/poll.runtime_pollWait"),
		goleak.IgnoreTopFunction("net/http.(*persistConn).writeLoop"),
		goleak.IgnoreTopFunction("net/http.(*persistConn).readLoop"),
		goleak.IgnoreAnyFunction("github.com/one-vs/freehand-go/internal/workbench.(*unixPTY).Release.func1"))
}

// client is a server on a loopback port and the page that holds its token.
type client struct {
	t    *testing.T
	srv  *Server
	http *httptest.Server
	base string
	cwd  string
	// httpc, when set, sends the requests instead of http.DefaultClient.
	httpc *http.Client
}

func (c *client) doer() *http.Client {
	if c.httpc != nil {
		return c.httpc
	}
	return http.DefaultClient
}

// tmpHome makes a temporary folder with $FREEHAND_HOME inside it.
func tmpHome(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("FREEHAND_HOME", filepath.Join(tmp, "home"))
	t.Setenv("OPENAI_API_KEY", "")
	return tmp
}

// newClient starts a server in folder cwd (created).
func newClient(t *testing.T, cwd string) *client {
	t.Helper()
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := New(cwd)
	if err != nil {
		t.Fatal(err)
	}
	h := httptest.NewUnstartedServer(s)
	h.Start()
	s.SetPort(h.Listener.Addr().(*net.TCPAddr).Port)
	c := &client{t: t, srv: s, http: h, base: h.URL, cwd: s.Cwd}
	t.Cleanup(c.stop)
	return c
}

// stop closes the connections, the listener and the server, and lets go of
// them: a stopped client keeps nothing of its server reachable until the test
// ends.
func (c *client) stop() {
	if c.srv == nil {
		return
	}
	c.http.CloseClientConnections()
	c.http.Close()
	c.srv.Close()
	c.srv, c.http = nil, nil
}

// engine points the home's settings at a fake engine with this script.
func engine(t *testing.T, script ...controltest.Step) *controltest.Engine {
	t.Helper()
	e := &controltest.Engine{Script: script}
	if err := e.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

type opts struct {
	noToken bool
	headers map[string]string
}

// request sends GET (body nil) or POST JSON with the token.
func (c *client) request(path string, body any, o ...opts) (int, map[string]any) {
	c.t.Helper()
	var o1 opts
	if len(o) > 0 {
		o1 = o[0]
	}
	method, rd := http.MethodGet, io.Reader(nil)
	if body != nil {
		raw, _ := json.Marshal(body)
		method, rd = http.MethodPost, bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	if !o1.noToken {
		req.Header.Set("Authorization", "Bearer "+c.srv.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range o1.headers {
		if k == "Host" {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.doer().Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	if bytes.HasPrefix(raw, []byte("{")) {
		if err := json.Unmarshal(raw, &out); err != nil {
			c.t.Fatalf("%s: %v: %s", path, err, raw)
		}
	} else {
		out["text"] = string(raw)
	}
	return resp.StatusCode, out
}

func (c *client) raw(path string) (http.Header, []byte, int) {
	c.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.base+path, nil)
	req.Header.Set("Authorization", "Bearer "+c.srv.Token)
	resp, err := c.doer().Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.Header, b, resp.StatusCode
}

// stream reads a session's event stream in the background.
type stream struct {
	mu   sync.Mutex
	seen []map[string]any
	ids  []string
	resp *http.Response
	done chan struct{}
}

func (c *client) events(sid string, lastID string) *stream {
	c.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, c.base+"/api/sessions/"+sid+"/events", nil)
	req.Header.Set("Authorization", "Bearer "+c.srv.Token)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := c.doer().Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		c.t.Fatalf("events: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	st := &stream{resp: resp, done: make(chan struct{})}
	go func() {
		defer close(st.done)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<26)
		id := ""
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "id: "):
				id = line[4:]
			case strings.HasPrefix(line, "data: "):
				var ev map[string]any
				if json.Unmarshal([]byte(line[6:]), &ev) == nil {
					st.mu.Lock()
					st.seen = append(st.seen, ev)
					st.ids = append(st.ids, id)
					st.mu.Unlock()
				}
				id = ""
			}
		}
	}()
	c.t.Cleanup(st.close)
	st.wait(c.t, "hello")
	return st
}

// close ends the stream and lets go of its response (and so of the
// connection it came on); closing it again only waits for the reader.
func (st *stream) close() {
	st.mu.Lock()
	resp := st.resp
	st.resp = nil
	st.mu.Unlock()
	if resp != nil {
		_ = resp.Body.Close()
	}
	<-st.done
}

func (st *stream) events() []map[string]any {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]map[string]any(nil), st.seen...)
}

// wait waits for an event of type kind and returns every event so far.
func (st *stream) wait(t *testing.T, kind string) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		seen := st.events()
		for _, ev := range seen {
			if ev["type"] == kind {
				return seen
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no %s event: %v", kind, kinds(st.events()))
	return nil
}

func kinds(evs []map[string]any) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e["type"].(string))
	}
	return out
}

func trust(t *testing.T, dir string) {
	t.Helper()
	if err := session.SetTrust(dir, true); err != nil {
		t.Fatal(err)
	}
}

// waitAfter waits until an event of type kind comes after the first skip
// events; it reports whether one did within d.
func (st *stream) waitAfter(skip int, kind string, d time.Duration) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		seen := st.events()
		for _, ev := range seen[min(skip, len(seen)):] {
			if ev["type"] == kind {
				return true
			}
		}
	}
	return false
}

// forget drops the events kept so far.
func (st *stream) forget() {
	st.mu.Lock()
	st.seen, st.ids = nil, nil
	st.mu.Unlock()
}
