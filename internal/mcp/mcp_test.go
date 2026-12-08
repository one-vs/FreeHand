package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/tidwall/gjson"
)

func run(t *testing.T, stdin string, args ...string) (code int, out, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = Command(args, strings.NewReader(stdin), &o, &e)
	return code, o.String(), e.String()
}

// addFake registers the fake stdio server as "files" through the command line.
func addFake(t *testing.T) {
	t.Helper()
	t.Setenv("MY_SECRET", "secret-1")
	code, _, e := run(t, "", "add", "files", "--env", "FH_MCP_HELPER=fake", "--env", "FAKE_TOKEN=${MY_SECRET}",
		"--", os.Args[0], "-test.run=^$")
	if code != 0 {
		t.Fatalf("add: %d %s", code, e)
	}
}

func TestServerIsAddedListedAndRemoved(t *testing.T) {
	isolate(t)
	addFake(t)
	spec := config.LoadSettings().GetPath("mcp_servers.files")
	want := fmt.Sprintf(`{"command":%q,"args":["-test.run=^$"],"env":{"FH_MCP_HELPER":"fake","FAKE_TOKEN":"${MY_SECRET}"}}`, os.Args[0])
	var a, b any
	_ = json.Unmarshal([]byte(spec.Raw), &a)
	_ = json.Unmarshal([]byte(want), &b)
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Fatalf("spec %s", spec.Raw)
	}
	if code, out, _ := run(t, ""); code != 0 || !strings.Contains(out, "files  "+os.Args[0]+" -test.run=^$") {
		t.Fatalf("list: %q", out)
	}
	if code, _, _ := run(t, "", "add", "both", "--url", "http://x", "--", "cmd"); code != 2 {
		t.Fatal("url and command both accepted")
	}
	if code, _, _ := run(t, "", "add", "bad name", "--url", "http://x"); code != 2 {
		t.Fatal("bad name accepted")
	}
	if code, _, _ := run(t, "", "remove", "files"); code != 0 || config.LoadSettings().Get("mcp_servers").Raw != "{}" {
		t.Fatalf("remove: %s", config.LoadSettings().Bytes())
	}
	if code, _, e := run(t, "", "tools", "files"); code != 2 || !strings.Contains(e, "No MCP server is called 'files'") {
		t.Fatalf("tools after remove: %d %q", code, e)
	}
}

func TestToolsAreListedAndCalledOverStdio(t *testing.T) {
	isolate(t)
	addFake(t)
	if code, out, e := run(t, "", "tools", "files"); code != 0 || out != "echo  Say it back.\nfail  Always fails.\n" {
		t.Fatalf("tools: %d %q %q", code, out, e)
	}
	code, out, _ := run(t, "", "tools", "files", "echo")
	if code != 0 || !strings.Contains(out, "Second line.") || !strings.Contains(out, "\"required\": [\n  \"text\"\n ]") {
		t.Fatalf("tool: %q", out)
	}
	if code, _, e := run(t, "", "tools", "files", "nope"); code != 1 || !strings.Contains(e, "it has: echo, fail") {
		t.Fatalf("nope: %q", e)
	}
	// the server's notification is passed over, its own request is declined, its environment has the expanded value
	if code, out, e := run(t, "", "call", "files", "echo", `{"text": "hi"}`); code != 0 || out != "hi | roots: -32601 | token: secret-1\n" {
		t.Fatalf("call: %d %q %q", code, out, e)
	}
	if code, out, _ := run(t, `{"text": "from stdin"}`, "call", "files", "echo", "-"); code != 0 || !strings.Contains(out, "from stdin |") {
		t.Fatalf("stdin: %q", out)
	}
	if code, out, _ := run(t, "", "call", "files", "fail"); code != 1 || out != "it broke\n" {
		t.Fatalf("fail: %q", out)
	}
	if code, _, e := run(t, "", "call", "files", "nope"); code != 1 || !strings.Contains(e, "files: Unknown tool: nope") {
		t.Fatalf("unknown: %q", e)
	}
	for _, bad := range []string{"[1]", "{not json"} {
		if code, _, _ := run(t, "", "call", "files", "echo", bad); code != 2 {
			t.Fatalf("%s accepted", bad)
		}
	}
}

func TestServerThatDoesNotStartOrDiesSaysWhy(t *testing.T) {
	isolate(t)
	missing := filepath.Join(t.TempDir(), "no-such-command")
	if code, _, _ := run(t, "", "add", "gone", "--", missing); code != 0 {
		t.Fatal("add gone")
	}
	if code, _, e := run(t, "", "tools", "gone"); code != 1 || !strings.Contains(e, "gone: could not start") {
		t.Fatalf("gone: %q", e)
	}
	if code, _, _ := run(t, "", "add", "dies", "--env", "FH_MCP_HELPER=dies", "--", os.Args[0], "-test.run=^$"); code != 0 {
		t.Fatal("add dies")
	}
	code, _, e := run(t, "", "tools", "dies")
	if code != 1 || !strings.Contains(e, "dies: the server stopped") || !strings.Contains(e, "missing API key") {
		t.Fatalf("dies: %q", e)
	}
}

func TestToolsOverHTTPWithJSONAndEventStream(t *testing.T) {
	isolate(t)
	type seen struct{ method, auth, session, version string }
	var mu sync.Mutex
	var log []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m := gjson.ParseBytes(body)
		mu.Lock()
		log = append(log, seen{m.Get("method").String(), r.Header.Get("Authorization"), r.Header.Get("Mcp-Session-Id"),
			r.Header.Get("MCP-Protocol-Version")})
		mu.Unlock()
		answer := func(status int, body, kind string) {
			w.Header().Set("Content-Type", kind)
			w.WriteHeader(status)
			io.WriteString(w, body)
		}
		switch {
		case r.Header.Get("Authorization") != "Bearer tok-9":
			answer(401, `{"error": "no"}`, "application/json")
		case m.Get("method").String() == "initialize":
			w.Header().Set("Mcp-Session-Id", "s-1")
			answer(200, `{"jsonrpc": "2.0", "id": `+m.Get("id").Raw+`, "result": {"protocolVersion": "2025-03-26", "capabilities": {}}}`, "application/json")
		case !m.Get("id").Exists():
			answer(202, "", "application/json")
		case m.Get("method").String() == "tools/list":
			answer(200, `{"jsonrpc": "2.0", "id": `+m.Get("id").Raw+`, "result": {"tools": [{"name": "search", "description": "Search the docs."}]}}`, "application/json")
		default:
			ev := `event: message` + "\n" + `data: {"jsonrpc": "2.0", "method": "notifications/progress", "params": {"progress": 1}}` + "\n\n" +
				`event: message` + "\n" + `data: {"jsonrpc": "2.0", "id": ` + m.Get("id").Raw + `, "result": {"content": [{"type": "text", "text": "found: ` +
				m.Get("params.arguments.q").String() + `"}]}}` + "\n\n"
			answer(200, ev, "text/event-stream")
		}
	}))
	defer srv.Close()
	url := srv.URL + "/mcp"
	if code, _, _ := run(t, "", "add", "docs", "--url", url, "--header", "Authorization=Bearer ${DOCS_TOKEN}"); code != 0 {
		t.Fatal("add")
	}
	t.Setenv("DOCS_TOKEN", "")
	if code, _, e := run(t, "", "tools", "docs"); code != 1 || !strings.Contains(e, "docs: the server answered HTTP 401") {
		t.Fatalf("401: %q", e)
	}
	t.Setenv("DOCS_TOKEN", "tok-9") // read at each call, never stored
	if code, out, e := run(t, "", "tools", "docs"); code != 0 || out != "search  Search the docs.\n" {
		t.Fatalf("tools: %q %q", out, e)
	}
	if code, out, _ := run(t, "", "call", "docs", "search", `{"q": "sandbox"}`); code != 0 || out != "found: sandbox\n" {
		t.Fatalf("call: %q", out)
	}
	if strings.Contains(string(config.LoadSettings().Bytes()), "tok-9") {
		t.Fatal("token stored")
	}
	last := log[len(log)-1]
	if last.method != "tools/call" || last.session != "s-1" || last.version != "2025-03-26" {
		t.Fatalf("last: %+v", last)
	}
}

func TestToolImageIsSavedAndItsPathIsWhatTheModelGets(t *testing.T) {
	dir := t.TempDir()
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	text := ResultText(json.RawMessage(`{"content": [{"type": "text", "text": "a chart"}, {"type": "image", "data": "`+png+`", "mimeType": "image/png"}]}`), dir)
	if want := "a chart\n[image (image/png) saved to " + filepath.Join(dir, "image-2.png") + "]"; text != want {
		t.Fatalf("%q", text)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "image-2.png")); !bytes.HasPrefix(b, []byte("\x89PNG")) {
		t.Fatal("not a png")
	}
	if got := ResultText(json.RawMessage(`{"content": [], "structuredContent": {"n": 1}}`), ""); got != "{\n \"n\": 1\n}" {
		t.Fatalf("%q", got)
	}
}

func TestClosedStdoutReportsTransportError(t *testing.T) {
	s, err := StartStdio(helper("closed-stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.kill()
	_, err = s.receive(time.Second)
	if err == nil || !strings.Contains(err.Error(), "closed its output") {
		t.Fatalf("%v", err)
	}
	if !s.Running() {
		t.Fatal("process exited")
	}
}

func pages(list []string) func(string, any) (json.RawMessage, error) {
	i := 0
	return func(string, any) (json.RawMessage, error) {
		p := list[i]
		i++
		return json.RawMessage(p), nil
	}
}

func TestPagination(t *testing.T) {
	same := make([]string, 50)
	for i := range same {
		same[i] = `{"tools": [{"name": "echo"}], "nextCursor": "same"}`
	}
	if _, err := listTools(pages(same)); err == nil || !strings.Contains(err.Error(), "cursor") {
		t.Fatalf("repeated cursor: %v", err)
	}
	many := make([]string, 50)
	for i := range many {
		many[i] = fmt.Sprintf(`{"tools": [{"name": "tool-%d"}], "nextCursor": "%d"}`, i, i)
	}
	if _, err := listTools(pages(many)); err == nil || !strings.Contains(err.Error(), "page") {
		t.Fatalf("limit: %v", err)
	}
	many[49] = `{"tools": [{"name": "last"}]}`
	if got, err := listTools(pages(many)); err != nil || len(got) != 50 {
		t.Fatalf("final page: %d %v", len(got), err)
	}
}

func TestSocketPaths(t *testing.T) {
	t.Setenv("FREEHAND_HOME", filepath.Join(t.TempDir(), strings.Repeat("用", 30)))
	tempDir = func() string { return "/tmp" }
	defer func() { tempDir = os.TempDir }()
	p := SocketPath("server", Spec{Command: "fake"})
	if filepath.Dir(p) != filepath.Clean("/tmp") || len(p) > 96 {
		t.Fatalf("long: %s", p)
	}
	short := filepath.Join(os.TempDir(), "fh")
	t.Setenv("FREEHAND_HOME", short)
	if p := SocketPath("server", Spec{Command: "fake"}); filepath.Dir(p) != filepath.Join(short, "mcp") {
		t.Fatalf("short: %s", p)
	}
}

func TestHTTPReturnsMatchingReplyBeforeLongLivedStreamCloses(t *testing.T) {
	for _, failed := range []bool{false, true} {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			id := gjson.GetBytes(body, "id").Raw
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			reply := `"result": {"ok": true}`
			if failed {
				reply = `"error": {"code": -32603, "message": "tool failed"}`
			}
			for _, ev := range []string{`{"jsonrpc": "2.0", "method": "notifications/progress"}`,
				`{"jsonrpc": "2.0", "id": 999, "result": {"wrong": true}}`, `{"jsonrpc": "2.0", "id": ` + id + `, ` + reply + `}`} {
				io.WriteString(w, "data: "+ev+"\n\n")
			}
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-time.After(3 * time.Second):
			}
		}))
		c, err := NewClient(context.Background(), "stream", Spec{URL: srv.URL + "/mcp"}, 250*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.Request("tools/call", nil)
		if failed {
			if err == nil || err.Error() != "tool failed" {
				t.Fatalf("failed: %v", err)
			}
		} else if err != nil || string(res) != `{"ok": true}` {
			t.Fatalf("ok: %s %v", res, err)
		}
		close(release)
		srv.Close()
	}
}

func TestJSONDiagnosticsDoNotBreakLaterReply(t *testing.T) {
	for _, diag := range []string{"null", "[]", `"starting"`, "42", "true"} {
		spec := helper("diag", "FH_MCP_DIAG", diag)
		c, err := Open(context.Background(), "diagnostics", spec, time.Second*5)
		if err != nil {
			t.Fatalf("%s: %v", diag, err)
		}
		res, err := c.(*Client).Request("tools/list", nil)
		c.Close()
		if err != nil || string(res) != `{"ok":true}` {
			t.Fatalf("%s: %s %v", diag, res, err)
		}
	}
}
