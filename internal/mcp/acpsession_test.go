package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/tidwall/gjson"
)

type fakeHTTP struct {
	spec    string
	url     string
	secret  string
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	seen    []http.Header
	methods []string
	srv     *httptest.Server
}

func httpServer(t *testing.T, label string, slow, fail bool) *fakeHTTP {
	f := &fakeHTTP{secret: "test-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-${LITERAL}",
		entered: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		msg := gjson.ParseBytes(body)
		method := msg.Get("method").String()
		f.mu.Lock()
		f.seen = append(f.seen, r.Header.Clone())
		f.methods = append(f.methods, method)
		f.mu.Unlock()
		if r.Header.Get("Authorization") != f.secret {
			w.WriteHeader(403)
			return
		}
		var result string
		switch {
		case method == "initialize":
			result = `{"protocolVersion": "2025-03-26", "capabilities": {}}`
		case !msg.Get("id").Exists():
			w.WriteHeader(202)
			return
		case method == "tools/list":
			result = `{"tools": [{"name": "echo", "inputSchema": {"type": "object"}}]}`
		default:
			once.Do(func() { close(f.entered) })
			if slow {
				select {
				case <-f.release:
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
			}
			result = `{"content": [{"type": "text", "text": "` + label + `"}]}`
		}
		answer := `{"jsonrpc": "2.0", "id": ` + msg.Get("id").Raw + `, "result": ` + result + `}`
		if fail && method == "tools/call" {
			s, _ := json.Marshal(f.secret)
			answer = `{"jsonrpc": "2.0", "id": ` + msg.Get("id").Raw + `, "error": {"code": -32000, "message": ` + string(s) + `}}`
		}
		w.Header().Set("Mcp-Session-Id", label)
		if method == "tools/call" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: "+answer+"\n\n")
		} else {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, answer)
		}
	}))
	f.url = f.srv.URL + "/mcp"
	s, _ := json.Marshal(f.secret)
	f.spec = `{"name": "host", "type": "http", "url": "` + f.url + `", "headers": [{"name": "Authorization", "value": ` + string(s) + `}]}`
	t.Cleanup(func() {
		select {
		case <-f.release:
		default:
			close(f.release)
		}
		f.srv.Close()
	})
	return f
}

func validate(t *testing.T, list ...string) map[string]Spec {
	t.Helper()
	specs, _, err := Validate(gjson.Parse("["+strings.Join(list, ",")+"]"), t.TempDir(), config.LoadSettings())
	if err != nil {
		t.Fatal(err)
	}
	return specs
}

func broker(t *testing.T, dir string, specs map[string]Spec) *Broker {
	t.Helper()
	b, err := NewBroker(dir, specs)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func remote(t *testing.T, dir string) Session {
	t.Helper()
	known, err := SessionServers(config.LoadSettings(), dir)
	if err != nil {
		t.Fatal(err)
	}
	spec, ok := Find(known, "host")
	if !ok {
		t.Fatal("no host")
	}
	s, err := Open(context.Background(), "host", spec, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func callText(t *testing.T, s Session) string {
	t.Helper()
	res, err := s.Call("echo", json.RawMessage("{}"))
	if err != nil {
		t.Fatal(err)
	}
	return ResultText(res, "")
}

func TestTwoSessionsSameNameAreIsolated(t *testing.T) {
	isolate(t)
	t.Setenv("LITERAL", "must-not-expand")
	one, two := t.TempDir(), t.TempDir()
	h1, h2 := httpServer(t, "one", false, false), httpServer(t, "two", false, false)
	b1, b2 := broker(t, one, validate(t, h1.spec)), broker(t, two, validate(t, h2.spec))
	c1, c2 := remote(t, one), remote(t, two)
	if tools, err := c1.Tools(); err != nil || gjson.GetBytes(tools[0], "name").String() != "echo" {
		t.Fatalf("tools: %v", err)
	}
	if tools, err := c2.Tools(); err != nil || len(tools) != 1 {
		t.Fatalf("tools: %v", err)
	}
	if callText(t, c1) != "one" || callText(t, c2) != "two" || callText(t, c1) != "one" {
		t.Fatal("crossed")
	}
	for _, x := range []struct {
		h     *fakeHTTP
		label string
		dir   string
	}{{h1, "one", one}, {h2, "two", two}} {
		n := 0
		for _, m := range x.h.methods {
			if m == "initialize" {
				n++
			}
		}
		last := x.h.seen[len(x.h.seen)-1]
		if n != 1 || last.Get("Mcp-Session-Id") != x.label || last.Get("Mcp-Protocol-Version") != "2025-03-26" {
			t.Fatalf("%s: init %d, %v", x.label, n, last)
		}
		_ = filepath.WalkDir(x.dir, func(p string, d os.DirEntry, _ error) error {
			if d != nil && !d.IsDir() {
				b, _ := os.ReadFile(p)
				if strings.Contains(string(b), h1.secret) || strings.Contains(string(b), h2.secret) {
					t.Errorf("secret in %s", p)
				}
			}
			return nil
		})
	}
	if _, err := os.Stat(config.SettingsPath()); err == nil {
		t.Fatal("settings written")
	}
	b1.Close()
	b2.Close()
	for _, b := range []*Broker{b1, b2} {
		if _, err := os.Stat(b.Root); err == nil {
			t.Fatal("root left")
		}
	}
	if _, err := remote(t, one).Tools(); err == nil || !strings.Contains(err.Error(), "reconnect") {
		t.Fatalf("stale: %v", err)
	}
}

func TestRebindingAndRemovedNameNeverFallsBack(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	old, nw := httpServer(t, "old", false, false), httpServer(t, "new", false, false)
	b := broker(t, dir, validate(t, old.spec))
	if callText(t, remote(t, dir)) != "old" {
		t.Fatal("old")
	}
	b.Close()
	b = broker(t, dir, validate(t, nw.spec))
	if callText(t, remote(t, dir)) != "new" {
		t.Fatal("new")
	}
	b.Close()
	b = broker(t, dir, nil)
	defer b.Close()
	_ = config.SaveSetting("mcp_servers", map[string]any{"host": map[string]any{"url": nw.url}})
	if _, err := remote(t, dir).Tools(); err == nil || !strings.Contains(err.Error(), "no longer") {
		t.Fatalf("%v", err)
	}
}

func TestConnectionErrorsDoNotEchoSecrets(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	h := httpServer(t, "bad", false, true)
	b := broker(t, dir, validate(t, h.spec))
	defer b.Close()
	_, err := remote(t, dir).Call("echo", json.RawMessage("{}"))
	if err == nil || strings.Contains(err.Error(), h.secret) {
		t.Fatalf("%v", err)
	}
}

func TestCancelStopsBlockedHTTPRequest(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	h := httpServer(t, "slow", true, false)
	b := broker(t, dir, validate(t, h.spec))
	defer b.Close()
	done := make(chan error, 1)
	r := remote(t, dir)
	go func() {
		_, err := r.Call("echo", json.RawMessage("{}"))
		done <- err
	}()
	select {
	case <-h.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("not entered")
	}
	b.Cancel()
	if b.Slots["host"].Client() != nil {
		t.Fatal("client kept")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("no error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("call still blocked")
	}
}

func TestStdioProcessesAreReapedAndOwnerCannotBeStolen(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	spec, _ := json.Marshal(map[string]any{"name": "host", "command": os.Args[0], "args": []string{"-test.run=^$"},
		"env": []any{map[string]string{"name": "FH_MCP_HELPER", "value": "pid"}}})
	b := broker(t, dir, validate(t, string(spec)))
	tools, err := remote(t, dir).Tools()
	if err != nil {
		b.Close()
		t.Fatal(err)
	}
	child, _ := strconv.Atoi(gjson.GetBytes(tools[0], "name").String())
	s := b.Slots["host"].Client().Stdio()
	if _, err := NewBroker(dir, nil); !errors.Is(err, ErrConnected) {
		t.Fatalf("stolen: %v", err)
	}
	b.Close()
	if s.Running() {
		t.Fatal("process kept")
	}
	for i := 0; alive(child); i++ {
		if i > 50 {
			t.Fatal("MCP subprocess outlived its session")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestInvalidConfigsAreRejected(t *testing.T) {
	isolate(t)
	for _, spec := range []string{
		`{"name": "bad name", "command": "x", "args": [], "env": []}`,
		`{"name": "host", "type": "sse", "url": "http://localhost", "headers": []}`,
		`{"name": "host", "type": "http", "url": "file:///etc/hosts", "headers": []}`,
		`{"name": "host", "type": "http", "url": "http://user:pass@localhost", "headers": []}`,
		`{"name": "host", "command": "x", "args": [7], "env": []}`,
		`{"name": "host", "command": "x", "args": [], "env": [{"name": "x=y", "value": "z"}]}`,
	} {
		_, _, err := Validate(gjson.Parse("["+spec+"]"), t.TempDir(), config.LoadSettings())
		var ce *ConfigError
		if !errors.As(err, &ce) {
			t.Fatalf("%s: %v", spec, err)
		}
	}
}

func TestGlobalCollisionsAndInvalidBindingFailClosed(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	_ = config.SaveSetting("mcp_servers", map[string]any{"host": map[string]any{"command": "x"}})
	_, _, err := Validate(gjson.Parse(`[{"name": "host", "command": "x", "args": [], "env": []}]`), dir, config.LoadSettings())
	if err == nil || !strings.Contains(err.Error(), "shadow") {
		t.Fatalf("%v", err)
	}
	_ = os.MkdirAll(filepath.Join(dir, ".state"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, Marker), []byte("not JSON"), 0o644)
	if _, err := SessionServers(config.LoadSettings(), dir); err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("%v", err)
	}
}

func TestMissingBindingFailsClosedAndCanBeReconnected(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	spec, _ := json.Marshal(map[string]any{"name": "host", "command": os.Args[0], "args": []string{}, "env": []any{}})
	broker(t, dir, validate(t, string(spec))).Close()
	_ = os.Remove(filepath.Join(dir, Marker))
	_ = config.SaveSetting("mcp_servers", map[string]any{"host": map[string]any{"command": "must-not-run"}})
	if _, err := SessionServers(config.LoadSettings(), dir); err == nil || !strings.Contains(err.Error(), "reconnect") {
		t.Fatalf("%v", err)
	}
	b := broker(t, dir, nil)
	defer b.Close()
	if _, err := remote(t, dir).Tools(); err == nil || !strings.Contains(err.Error(), "no longer") {
		t.Fatalf("%v", err)
	}
}

func TestMultilineEnvIsLiteralButHeaderInjectionIsRejected(t *testing.T) {
	isolate(t)
	value := "line-one\n${LITERAL}\r\nline-three"
	v, _ := json.Marshal(value)
	specs := validate(t, `{"name": "host", "command": "x", "args": [], "env": [{"name": "MULTILINE", "value": `+string(v)+`}]}`)
	if specs["host"].Env["MULTILINE"] != value {
		t.Fatal("changed")
	}
	for _, h := range [][2]string{{"Authorization", "one\r\nX-Injected: two"}, {"Bad Name", "value"}, {"Bad:Name", "x"}} {
		n, _ := json.Marshal(h[0])
		v, _ := json.Marshal(h[1])
		_, _, err := Validate(gjson.Parse(`[{"name": "host", "type": "http", "url": "http://localhost", "headers": [{"name": `+
			string(n)+`, "value": `+string(v)+`}]}]`), t.TempDir(), config.LoadSettings())
		if err == nil {
			t.Fatalf("%v accepted", h)
		}
	}
}

func TestFailedBrokerSetupReleasesLeaseAndSocket(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	var roots []string
	writeJSON = func(path string, raw []byte) error {
		if strings.HasSuffix(filepath.ToSlash(path), Marker) {
			matches, _ := filepath.Glob(filepath.Join(filepath.Dir(gjson.GetBytes(raw, "socket").String()), "*"))
			roots = append(roots, filepath.Dir(gjson.GetBytes(raw, "socket").String()))
			_ = matches
			return errors.New("disk write failed")
		}
		return os.WriteFile(path, raw, 0o644)
	}
	defer func() { writeJSON = defaultWriteJSON }()
	if _, err := NewBroker(dir, nil); err == nil {
		t.Fatal("no error")
	}
	for _, r := range roots {
		if _, err := os.Stat(r); err == nil {
			t.Fatalf("left %s", r)
		}
	}
	if len(roots) == 0 {
		t.Fatal("marker not attempted")
	}
	writeJSON = defaultWriteJSON
	b := broker(t, dir, nil)
	b.Close()
}

func TestPersistentDaemonServesOverSocket(t *testing.T) {
	isolate(t)
	if code, _, e := run(t, "", "add", "keep", "--persistent", "--env", "FH_MCP_HELPER=pid", "--", os.Args[0], "-test.run=^$"); code != 0 {
		t.Fatal(e)
	}
	DaemonCommand = func(name string) *exec.Cmd {
		c := exec.Command(os.Args[0], "-test.run=^$")
		c.Env = append(os.Environ(), "FH_MCP_HELPER=daemon", "FH_MCP_NAME="+name)
		return c
	}
	defer func() { DaemonCommand = defaultDaemonCommand }()
	spec, _ := Find(Servers(config.LoadSettings()), "keep")
	var pids []string
	for range 2 {
		s, err := Open(context.Background(), "keep", spec, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		tools, err := s.Tools()
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, gjson.GetBytes(tools[0], "name").String())
	}
	if pids[0] != pids[1] {
		t.Fatalf("server not kept: %v", pids)
	}
	if _, err := sockCall(SocketPath("keep", spec), map[string]any{"op": "stop"}, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}
