package acp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/mcp"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

// turn is what a fake turn does: it emits events and returns its status.
type turn func(emit func(Event), interrupted <-chan struct{}) string

type fakeBackend struct {
	mu      sync.Mutex
	turns   []turn
	creds   string
	prompts []string
	mcp     []string
	history []Event
	open    map[string]bool
}

type fakeCtl struct {
	b       *fakeBackend
	dir     string
	mu      sync.Mutex
	subs    map[int]func(Event)
	next    int
	running chan struct{}
	stop    chan struct{}
}

func (b *fakeBackend) Create(cwd string) (string, error) {
	dir := filepath.Join(session.Dir(), fmt.Sprintf("s%d", time.Now().UnixNano()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	cfg, _ := json.Marshal(map[string]any{"workdir": cwd, "project_instructions": false})
	_ = os.WriteFile(filepath.Join(dir, "config.json"), cfg, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "session.json"), []byte(`{}`), 0o644)
	return dir, nil
}

func (b *fakeBackend) Open(dir, cwd string) (Controller, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.open == nil {
		b.open = map[string]bool{}
	}
	if b.open[dir] {
		return nil, ErrElsewhere
	}
	b.open[dir] = true
	return &fakeCtl{b: b, dir: dir, subs: map[int]func(Event){}}, nil
}

func (c *fakeCtl) Dir() string { return c.dir }
func (c *fakeCtl) Fresh() bool { c.mu.Lock(); defer c.mu.Unlock(); return len(c.b.prompts) == 0 }
func (c *fakeCtl) SetMCP(names []string, refresh string) {
	c.b.mu.Lock()
	c.b.mcp = append(c.b.mcp, refresh)
	c.b.mu.Unlock()
}
func (c *fakeCtl) CredentialsProblem() string { return c.b.creds }
func (c *fakeCtl) History() []Event           { return c.b.history }
func (c *fakeCtl) Close() {
	c.b.mu.Lock()
	delete(c.b.open, c.dir)
	c.b.mu.Unlock()
}

func (c *fakeCtl) Subscribe(fn func(Event)) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.next
	c.next++
	c.subs[id] = fn
	return func() { c.mu.Lock(); delete(c.subs, id); c.mu.Unlock() }
}

func (c *fakeCtl) emit(ev Event) {
	c.mu.Lock()
	subs := make([]func(Event), 0, len(c.subs))
	for _, f := range c.subs {
		subs = append(subs, f)
	}
	c.mu.Unlock()
	for _, f := range subs {
		f(ev)
	}
}

func (c *fakeCtl) Send(text string, images []Image) (<-chan struct{}, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running != nil {
		select {
		case <-c.running:
		default:
			return nil, ErrBusy
		}
	}
	c.b.mu.Lock()
	c.b.prompts = append(c.b.prompts, text)
	t := func(func(Event), <-chan struct{}) string { return "replied" }
	if len(c.b.turns) > 0 {
		t, c.b.turns = c.b.turns[0], c.b.turns[1:]
	}
	c.b.mu.Unlock()
	done, stop := make(chan struct{}), make(chan struct{})
	c.running, c.stop = done, stop
	go func() {
		status := t(c.emit, stop)
		c.emit(Event{"type": "turn_end", "status": status, "summary": ""})
		close(done)
	}()
	return done, nil
}

func (c *fakeCtl) Interrupt() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stop != nil {
		select {
		case <-c.stop:
		default:
			close(c.stop)
		}
	}
}

// peer is a client speaking to Run over pipes.
type peer struct {
	t     *testing.T
	in    *io.PipeWriter
	inbox chan gjson.Result
	seen  []gjson.Result
	n     int
	code  chan int
	once  sync.Once
}

func newPeer(t *testing.T, b Backend) *peer {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &peer{t: t, in: inW, inbox: make(chan gjson.Result, 10000), code: make(chan int, 1)}
	go func() {
		p.code <- Run(b, inR, outW)
		outW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 1<<20), 1<<26)
		for sc.Scan() {
			if !gjson.Valid(sc.Text()) {
				t.Errorf("invalid stdout %q", sc.Text())
			}
			p.inbox <- gjson.Parse(sc.Text())
		}
		close(p.inbox)
	}()
	t.Cleanup(p.close)
	return p
}

func (p *peer) raw(s string) { _, _ = p.in.Write([]byte(s)) }

func (p *peer) send(method string, params any, notification bool) int {
	p.n++
	msg := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if params == nil {
		msg["params"] = map[string]any{}
	}
	if !notification {
		msg["id"] = p.n
	}
	raw, _ := json.Marshal(msg)
	p.raw(string(raw) + "\n")
	return p.n
}

func (p *peer) until(pred func(gjson.Result) bool) gjson.Result {
	p.t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case m, ok := <-p.inbox:
			if !ok {
				p.t.Fatal("eof")
			}
			p.seen = append(p.seen, m)
			if pred(m) {
				return m
			}
		case <-deadline:
			p.t.Fatal("ACP response did not arrive")
		}
	}
}

func (p *peer) response(id int) gjson.Result {
	p.t.Helper()
	return p.until(func(m gjson.Result) bool { return m.Get("id").Type == gjson.Number && int(m.Get("id").Int()) == id })
}

func (p *peer) request(method string, params any) gjson.Result {
	p.t.Helper()
	m := p.response(p.send(method, params, false))
	if m.Get("error").Exists() {
		p.t.Fatalf("%s: %s", method, m.Raw)
	}
	return m.Get("result")
}

func (p *peer) initialize() gjson.Result {
	return p.request("initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
}

func (p *peer) newSession(cwd string, servers ...any) string {
	if servers == nil {
		servers = []any{}
	}
	return p.request("session/new", map[string]any{"cwd": cwd, "mcpServers": servers}).Get("sessionId").String()
}

func (p *peer) prompt(sid, text string) int {
	return p.send("session/prompt", map[string]any{"sessionId": sid, "prompt": []any{map[string]any{"type": "text", "text": text}}}, false)
}

func (p *peer) close() { p.once.Do(p.shutdown) }

func (p *peer) shutdown() {
	p.in.Close()
	select {
	case code := <-p.code:
		if code != 0 {
			p.t.Errorf("exit %d", code)
		}
	case <-time.After(10 * time.Second):
		p.t.Error("ACP did not stop on EOF")
	}
}

func (p *peer) updates(kind string) []gjson.Result {
	var out []gjson.Result
	for _, m := range p.seen {
		if m.Get("method").String() == "session/update" && m.Get("params.update.sessionUpdate").String() == kind {
			out = append(out, m.Get("params.update"))
		}
	}
	return out
}

func isolate(t *testing.T) string {
	t.Helper()
	t.Setenv(home.EnvHome, t.TempDir())
	d, _ := filepath.EvalSymlinks(t.TempDir())
	return d
}

func TestInitializeValidation(t *testing.T) {
	cwd := isolate(t)
	p := newPeer(t, &fakeBackend{})
	if c := p.response(p.send("session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}}, false)).Get("error.code").Int(); c != -32600 {
		t.Fatal(c)
	}
	hello := p.initialize()
	if hello.Get("protocolVersion").Int() != 1 || !hello.Get("agentCapabilities.loadSession").Bool() ||
		hello.Get("agentCapabilities.mcpCapabilities").Raw != `{"http":true,"sse":false}` {
		t.Fatal(hello.Raw)
	}
	if c := p.response(p.send("not/a/method", nil, false)).Get("error.code").Int(); c != -32601 {
		t.Fatal(c)
	}
	for _, params := range []map[string]any{{"cwd": ".", "mcpServers": []any{}}, {"cwd": cwd, "mcpServers": []any{map[string]any{}}}} {
		if c := p.response(p.send("session/new", params, false)).Get("error.code").Int(); c != -32602 {
			t.Fatal(c)
		}
	}
	sid := p.newSession(cwd)
	if _, err := os.Stat(filepath.Join(session.Dir(), sid, "config.json")); err != nil {
		t.Fatal(err)
	}
}

func TestPromptStreamAndReload(t *testing.T) {
	cwd := isolate(t)
	b := &fakeBackend{turns: []turn{func(emit func(Event), _ <-chan struct{}) string {
		emit(Event{"type": "tool_start", "name": "bash", "args": map[string]any{"command": "printf x"}})
		emit(Event{"type": "tool_output", "delta": "running"})
		emit(Event{"type": "tool_end", "name": "bash", "output": "running", "ok": true})
		emit(Event{"type": "text", "delta": "Done ✓"})
		return "replied"
	}}}
	p := newPeer(t, b)
	p.initialize()
	sid := p.newSession(cwd)
	if r := p.response(p.prompt(sid, "write a file")).Get("result").Raw; r != `{"stopReason":"end_turn"}` {
		t.Fatal(r)
	}
	var text strings.Builder
	for _, u := range p.updates("agent_message_chunk") {
		text.WriteString(u.Get("content.text").String())
	}
	starts, ends := p.updates("tool_call"), p.updates("tool_call_update")
	if !strings.Contains(text.String(), "Done ✓") || starts[0].Get("kind").String() != "execute" ||
		ends[len(ends)-1].Get("toolCallId").String() != starts[0].Get("toolCallId").String() ||
		ends[len(ends)-1].Get("status").String() != "completed" {
		t.Fatalf("%s %v %v", text.String(), starts, ends)
	}
	p.close()
	b.history = []Event{{"type": "user", "text": "write a file"}, {"type": "tool", "name": "bash", "args": map[string]any{}, "output": "running", "ok": true}}
	q := newPeer(t, b)
	q.initialize()
	q.request("session/load", map[string]any{"sessionId": sid, "cwd": cwd, "mcpServers": []any{}})
	if len(q.updates("user_message_chunk")) == 0 || len(q.updates("tool_call")) == 0 {
		t.Fatal("no replay")
	}
	if r := q.response(q.prompt(sid, "continue")).Get("result.stopReason").String(); r != "end_turn" || len(b.prompts) != 2 {
		t.Fatal(r)
	}
}

func blocking(emit func(Event), stop <-chan struct{}) string {
	emit(Event{"type": "tool_start", "name": "bash", "args": map[string]any{}})
	emit(Event{"type": "tool_output", "delta": "started"})
	select {
	case <-stop:
		return "interrupted"
	case <-time.After(20 * time.Second):
		return "replied"
	}
}

func TestCancelRunningCommandAndContinue(t *testing.T) {
	cwd := isolate(t)
	b := &fakeBackend{turns: []turn{blocking}}
	p := newPeer(t, b)
	p.initialize()
	sid := p.newSession(cwd)
	rid := p.prompt(sid, "wait")
	p.until(func(m gjson.Result) bool {
		return m.Get("params.update.content.0.content.text").String() == "started"
	})
	if busy := p.response(p.prompt(sid, "must not steer")); !busy.Get("error").Exists() {
		t.Fatal(busy.Raw)
	}
	p.send("session/cancel", map[string]any{"sessionId": sid}, true)
	if r := p.response(rid).Get("result").Raw; r != `{"stopReason":"cancelled"}` {
		t.Fatal(r)
	}
	if u := p.updates("tool_call_update"); u[len(u)-1].Get("status").String() != "failed" {
		t.Fatal("tool not closed")
	}
	if r := p.response(p.prompt(sid, "continue")).Get("result.stopReason").String(); r != "end_turn" {
		t.Fatal(r)
	}
}

func TestPromptRejectsBadContentAndLoadRejectsTraversal(t *testing.T) {
	cwd := isolate(t)
	b := &fakeBackend{}
	p := newPeer(t, b)
	p.initialize()
	sid := p.newSession(cwd)
	for _, blocks := range []string{`[]`, `[{"type": "audio", "data": "AA==", "mimeType": "audio/wav"}]`,
		`[{"type": "image", "data": "not base64", "mimeType": "image/png"}]`, `[{"type": "text", "text": 1}]`,
		`[{"type": "resource", "resource": {}}]`} {
		reply := p.response(p.send("session/prompt", map[string]any{"sessionId": sid, "prompt": json.RawMessage(blocks)}, false))
		if reply.Get("error.code").Int() != -32602 {
			t.Fatalf("%s: %s", blocks, reply.Raw)
		}
	}
	other := t.TempDir()
	for _, bad := range []string{"../elsewhere", "..", other, "not-found"} {
		reply := p.response(p.send("session/load", map[string]any{"sessionId": bad, "cwd": cwd, "mcpServers": []any{}}, false))
		if reply.Get("error.code").Int() != -32602 {
			t.Fatalf("%s: %s", bad, reply.Raw)
		}
	}
	reply := p.response(p.send("session/load", map[string]any{"sessionId": sid, "cwd": other, "mcpServers": []any{}}, false))
	if reply.Get("error.code").Int() != -32602 {
		t.Fatal(reply.Raw)
	}
	b.creds = "no key"
	if c := p.response(p.prompt(sid, "no credentials")).Get("error.code").Int(); c != -32000 {
		t.Fatal(c)
	}
}

func TestImageAndEmbeddedContext(t *testing.T) {
	cwd := isolate(t)
	b := &fakeBackend{}
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	var got []Image
	b.turns = []turn{func(func(Event), <-chan struct{}) string { return "replied" }}
	p := newPeer(t, b)
	p.initialize()
	sid := p.newSession(cwd)
	text, images, err := Content(gjson.Parse(`[{"type": "image", "mimeType": "image/png", "data": "` + png + `"},
		{"type": "resource", "resource": {"uri": "file:///demo.py", "text": "print('demo')"}},
		{"type": "resource_link", "uri": "file:///reference.md", "name": "reference"}]`))
	got = images
	if err != nil || len(got) != 1 || !strings.Contains(text, "print('demo')") || !strings.Contains(text, "reference: file:///reference.md") {
		t.Fatalf("%q %v", text, err)
	}
	p.request("session/prompt", map[string]any{"sessionId": sid, "prompt": []any{map[string]any{"type": "image", "mimeType": "image/png", "data": png}}})
	p.close()
	dir := filepath.Join(session.Dir(), sid)
	_ = os.MkdirAll(filepath.Join(dir, "images"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "images", "0001.png"), got[0].Data, 0o644)
	b.history = []Event{{"type": "user", "text": "", "pictures": []string{"0001.png"}}}
	q := newPeer(t, b)
	q.initialize()
	q.request("session/load", map[string]any{"sessionId": sid, "cwd": cwd, "mcpServers": []any{}})
	found := false
	for _, u := range q.updates("user_message_chunk") {
		found = found || u.Get("content.data").String() == png
	}
	if !found {
		t.Fatal("image not replayed")
	}
}

func TestLoadRefreshesOnlySessionMCPNames(t *testing.T) {
	cwd := isolate(t)
	b := &fakeBackend{}
	spec := map[string]any{"name": "old", "command": os.Args[0], "args": []any{}, "env": []any{
		map[string]any{"name": "FAKE_TOKEN", "value": "${LOCAL_VALUE}"}}}
	p := newPeer(t, b)
	p.initialize()
	sid := p.newSession(cwd, spec)
	dir := filepath.Join(session.Dir(), sid)
	marker, _ := os.ReadFile(filepath.Join(dir, mcp.Marker))
	if strings.Contains(string(marker), "FAKE_TOKEN") || !strings.Contains(string(marker), `"old"`) {
		t.Fatal(string(marker))
	}
	p.response(p.prompt(sid, "one"))
	spec["name"] = "new"
	p.request("session/load", map[string]any{"sessionId": sid, "cwd": cwd, "mcpServers": []any{spec}})
	last := b.mcp[len(b.mcp)-1]
	if !strings.Contains(last, "\n- new\n") || strings.Contains(last, "\n- old\n") {
		t.Fatal(last)
	}
	p.request("session/load", map[string]any{"sessionId": sid, "cwd": cwd, "mcpServers": []any{}})
	if last := b.mcp[len(b.mcp)-1]; !strings.Contains(last, "No MCP servers.") {
		t.Fatal(last)
	}
	if _, err := os.Stat(config.SettingsPath()); err == nil {
		t.Fatal("settings written")
	}
}

func TestBadJSONNotificationsAndLargeFrame(t *testing.T) {
	isolate(t)
	p := newPeer(t, &fakeBackend{})
	p.raw("{bad json}\n[]\n")
	if m := p.until(func(m gjson.Result) bool { return m.Get("error.code").Int() == -32700 }); m.Get("id").Type != gjson.Null {
		t.Fatal(m.Raw)
	}
	if m := p.until(func(m gjson.Result) bool { return m.Get("error.code").Int() == -32600 }); m.Get("id").Type != gjson.Null {
		t.Fatal(m.Raw)
	}
	p.initialize()
	p.send("unknown/notification", nil, true)
	p.send("session/cancel", map[string]any{"sessionId": "not-found"}, true)
	before := len(p.seen)
	if c := p.response(p.send("unknown/request", nil, false)).Get("error.code").Int(); c != -32601 || len(p.seen) != before+1 {
		t.Fatal(c, len(p.seen), before)
	}
	go p.raw(strings.Repeat(" ", MaxBytes+1))
	if m := p.until(func(m gjson.Result) bool { return m.Get("error.code").Int() == -32600 }); m.Get("id").Type != gjson.Null {
		t.Fatal(m.Raw)
	}
}

func TestClientThatDoesNotReadCannotHoldAgentOpen(t *testing.T) {
	isolate(t)
	inR, inW := io.Pipe()
	_, outW := io.Pipe()
	code := make(chan int, 1)
	go func() { code <- Run(&fakeBackend{}, inR, outW) }()
	go func() {
		_, _ = inW.Write([]byte(strings.Repeat(`{"jsonrpc":"2.0","id":1,"method":"unknown"}`+"\n", 2000)))
	}()
	select {
	case c := <-code:
		if c != 0 {
			t.Fatal(c)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("held open")
	}
}

func TestRetryNoticeSeparatesPartialTextWithoutEchoingErrors(t *testing.T) {
	for _, kind := range []string{"retry", "transport_fallback"} {
		var msgs []map[string]any
		c := &conversation{id: "x", write: func(m any) { msgs = append(msgs, m.(map[string]any)) }, active: true}
		c.event(Event{"type": "text", "delta": "partial"})
		c.event(Event{"type": kind, "error": "private-provider-credential", "message": "private-provider-credential"})
		c.event(Event{"type": "text", "delta": "replacement"})
		var text strings.Builder
		for _, m := range msgs {
			raw, _ := json.Marshal(m)
			text.WriteString(gjson.GetBytes(raw, "params.update.content.text").String())
		}
		s := text.String()
		if !strings.Contains(strings.ToLower(s), "retry") || strings.Contains(s, "private") ||
			!strings.HasPrefix(s, "partial") || !strings.HasSuffix(s, "replacement") {
			t.Fatal(s)
		}
	}
}
