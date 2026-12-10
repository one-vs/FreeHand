package mcp

// Private, lifetime-bound MCP connections supplied by an ACP client. Only
// names and a socket address are persisted; connection details stay in this
// process.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// MaxBytes bounds one message on the session socket.
const MaxBytes = 16 * 1024 * 1024

// Marker is where a session records its ACP-supplied servers, relative to the session directory.
const Marker = ".state/acp-mcp.json"

var (
	serverName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	headerName = regexp.MustCompile(`^[!#$%&'*+.^_` + "`" + `|~0-9A-Za-z-]+$`)
)

// ConfigError is a client-supplied server list that is not acceptable.
type ConfigError struct{ Msg string }

func (e *ConfigError) Error() string { return e.Msg }

func invalid(msg string) error { return &ConfigError{Msg: msg} }

// Validate checks the servers an ACP client supplies for a session. Values are
// literal: ${NAME} is not expanded.
func Validate(raw gjson.Result, cwd string, settings *config.Doc) (map[string]Spec, []string, error) {
	if !raw.IsArray() || len(raw.Array()) > 64 {
		return nil, nil, invalid("mcpServers must be a list of at most 64 servers.")
	}
	out := map[string]Spec{}
	var order []string
	global := Servers(settings)
	for _, item := range raw.Array() {
		if !item.IsObject() {
			return nil, nil, invalid("Each MCP server must be an object.")
		}
		name := item.Get("name")
		if name.Type != gjson.String || !serverName.MatchString(name.Str) {
			return nil, nil, invalid("MCP names must use letters, digits, underscore, dot or hyphen.")
		}
		_, shadow := Find(global, name.Str)
		if _, dup := out[name.Str]; dup || shadow {
			return nil, nil, invalid("MCP server names must be unique and must not shadow global servers.")
		}
		kind := "stdio"
		if k := item.Get("type"); k.Exists() {
			if k.Type != gjson.String {
				return nil, nil, invalid("Only MCP stdio and Streamable HTTP are supported, not legacy SSE.")
			}
			kind = k.Str
		}
		field := "env"
		if kind == "http" {
			field = "headers"
		}
		pairs := item.Get(field)
		if !pairs.IsArray() {
			return nil, nil, invalid("MCP env/headers must be lists of name/value pairs.")
		}
		values := map[string]string{}
		var keys []string
		for _, p := range pairs.Array() {
			n, v := p.Get("name"), p.Get("value")
			if !p.IsObject() || n.Type != gjson.String || n.Str == "" || v.Type != gjson.String ||
				strings.Contains(n.Str+v.Str, "\x00") {
				return nil, nil, invalid("Invalid MCP env/header pair.")
			}
			if _, dup := values[n.Str]; dup {
				return nil, nil, invalid("Invalid MCP env/header pair.")
			}
			if kind == "http" && (!headerName.MatchString(n.Str) || strings.ContainsAny(v.Str, "\r\n")) {
				return nil, nil, invalid("Invalid MCP HTTP header.")
			}
			values[n.Str] = v.Str
			keys = append(keys, n.Str)
		}
		var spec Spec
		switch kind {
		case "http":
			u := item.Get("url")
			if u.Type != gjson.String {
				return nil, nil, invalid("MCP HTTP servers require a URL.")
			}
			if !validURL(u.Str) {
				return nil, nil, invalid("MCP URLs must use HTTP(S), without userinfo or fragments.")
			}
			spec = Spec{URL: u.Str, Headers: values}
		case "stdio":
			command, args := item.Get("command"), item.Get("args")
			ok := command.Type == gjson.String && command.Str != "" && !strings.Contains(command.Str, "\x00") && args.IsArray()
			var list []string
			for _, a := range args.Array() {
				if a.Type != gjson.String || strings.Contains(a.Str, "\x00") {
					ok = false
				}
				list = append(list, a.Str)
			}
			for _, k := range keys {
				if strings.Contains(k, "=") {
					ok = false
				}
			}
			if !ok {
				return nil, nil, invalid("MCP stdio servers require command, args and env.")
			}
			spec = Spec{Command: command.Str, Args: list, Env: values, EnvOrder: keys, Cwd: cwd}
		default:
			return nil, nil, invalid("Only MCP stdio and Streamable HTTP are supported, not legacy SSE.")
		}
		spec.Literal = true
		out[name.Str] = spec
		order = append(order, name.Str)
	}
	return out, order, nil
}

func validURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.Fragment != "" ||
		strings.Contains(s, "#") || u.User != nil {
		return false
	}
	if p := u.Port(); p != "" {
		n := 0
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
			n = n*10 + int(c-'0')
			if n > 65535 {
				return false
			}
		}
		if n == 0 {
			return false
		}
	}
	return true
}

// Binding is what a session records of its ACP-supplied servers.
type Binding struct {
	Socket  string   `json:"socket"`
	Names   []string `json:"names"`
	Removed []string `json:"removed"`
}

var errUnreadable = errorf("The session MCP binding is unreadable; reconnect the ACP client.")

func metadata(dir string) (gjson.Result, error) {
	raw, err := home.ReadFile(filepath.Join(dir, "session.json"))
	if errors.Is(err, os.ErrNotExist) {
		return gjson.Parse("{}"), nil
	}
	if err != nil || !gjson.ValidBytes(raw) || !gjson.ParseBytes(raw).IsObject() {
		return gjson.Result{}, errors.New("bad session.json")
	}
	return gjson.ParseBytes(raw), nil
}

func strs(r gjson.Result) ([]string, bool) {
	if !r.IsArray() {
		return nil, false
	}
	var out []string
	for _, v := range r.Array() {
		if v.Type != gjson.String {
			return nil, false
		}
		out = append(out, v.Str)
	}
	return out, true
}

// ReadBinding reads the session's binding; nil when the session has none.
// With reconnect, a missing marker of a session that had servers reads as all removed.
func ReadBinding(dir string, reconnect bool) (*Binding, error) {
	info, err := metadata(dir)
	if err != nil {
		return nil, errUnreadable
	}
	historic, ok := []string{}, true
	if h := info.Get("acp_mcp_names"); h.Exists() {
		if historic, ok = strs(h); !ok {
			return nil, errUnreadable
		}
	}
	raw, err := home.ReadFile(filepath.Join(dir, Marker))
	var b Binding
	switch {
	case errors.Is(err, os.ErrNotExist):
		if !info.Get("acp_mcp_names").Exists() {
			return nil, nil
		}
		if !reconnect {
			return nil, errUnreadable
		}
		b = Binding{Names: []string{}, Removed: historic}
	case err != nil || !gjson.ValidBytes(raw):
		return nil, errUnreadable
	default:
		m := gjson.ParseBytes(raw)
		names, ok1 := strs(m.Get("names"))
		sock := m.Get("socket")
		if !m.IsObject() || !ok1 || sock.Type != gjson.String {
			return nil, errUnreadable
		}
		removed := []string{}
		if r := m.Get("removed"); r.Exists() {
			var ok2 bool
			if removed, ok2 = strs(r); !ok2 {
				return nil, errUnreadable
			}
		}
		b = Binding{Socket: sock.Str, Names: nonNilS(names), Removed: removed}
	}
	all := append(append(append([]string{}, b.Names...), b.Removed...), historic...)
	for _, n := range all {
		if !serverName.MatchString(n) {
			return nil, errUnreadable
		}
	}
	b.Removed = minus(all, b.Names)
	return &b, nil
}

func nonNilS(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// minus is the sorted, distinct names of a that are not in b.
func minus(a, b []string) []string {
	drop := map[string]bool{}
	for _, n := range b {
		drop[n] = true
	}
	set := map[string]bool{}
	for _, n := range a {
		if !drop[n] {
			set[n] = true
		}
	}
	out := []string{}
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// SessionServers is the person's servers together with those an ACP client
// supplied for the session in dir. Removed client servers stay as tombstones
// so that a global server of the same name never takes their place.
func SessionServers(settings *config.Doc, dir string) ([]Named, error) {
	known := Servers(settings)
	b, err := ReadBinding(dir, false)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return known, nil
	}
	live := map[string]bool{}
	for _, n := range b.Names {
		live[n] = true
	}
	names := minus(append(append([]string{}, b.Names...), b.Removed...), nil)
	for _, n := range names {
		spec := Spec{ACP: true, ACPSocket: b.Socket, ACPRemoved: !live[n]}
		replaced := false
		for i := range known {
			if known[i].Name == n {
				known[i].Spec, replaced = spec, true
			}
		}
		if !replaced {
			known = append(known, Named{n, spec})
		}
	}
	return known, nil
}

// Remote reaches a server through the session's socket.
type Remote struct {
	Name    string
	Spec    Spec
	Timeout time.Duration
}

func (r *Remote) request(method string, extra map[string]any) (gjson.Result, error) {
	if r.Spec.ACPRemoved {
		return gjson.Result{}, errorf("This MCP server is no longer supplied by the ACP client.")
	}
	payload := map[string]any{"name": r.Name, "method": method, "timeout": r.Timeout.Seconds()}
	for k, v := range extra {
		payload[k] = v
	}
	res, err := sockCall(r.Spec.ACPSocket, payload, r.Timeout+2*time.Second)
	if err != nil || !res.Get("result").Exists() {
		return gjson.Result{}, errorf("Session MCP request failed or disconnected; reconnect the ACP client.")
	}
	return res.Get("result"), nil
}

// Tools lists the server's tools.
func (r *Remote) Tools() ([]json.RawMessage, error) {
	res, err := r.request("tools", nil)
	if err != nil {
		return nil, err
	}
	var out []json.RawMessage
	for _, t := range res.Array() {
		out = append(out, json.RawMessage(t.Raw))
	}
	return out, nil
}

// Call calls a tool.
func (r *Remote) Call(tool string, arguments json.RawMessage) (json.RawMessage, error) {
	res, err := r.request("call", map[string]any{"tool": tool, "arguments": arguments})
	if err != nil {
		return nil, err
	}
	return json.RawMessage(res.Raw), nil
}

// Close does nothing: the connection belongs to the ACP process.
func (r *Remote) Close() error { return nil }

// ---- broker ---------------------------------------------------------------- //

// Slot is one client-supplied server, connected on first use.
type Slot struct {
	Name string
	Spec Spec

	busy   sync.Mutex
	guard  sync.Mutex
	client *Client
	active atomic.Bool
}

// Client is the slot's live connection, or nil.
func (s *Slot) Client() *Client {
	s.guard.Lock()
	defer s.guard.Unlock()
	return s.client
}

// stop kills the server and every process it started.
func (s *Slot) stop() {
	s.guard.Lock()
	c := s.client
	s.client = nil
	s.guard.Unlock()
	if c != nil {
		c.Kill()
	}
}

var errFailed = errorf("Session MCP request failed.")

func (s *Slot) request(msg gjson.Result, allowed func() bool) (json.RawMessage, error) {
	// Do not run queued tool calls after their command timed out or its turn was cancelled.
	if !s.busy.TryLock() {
		return nil, errorf("This session MCP server is busy.")
	}
	defer s.busy.Unlock()
	s.guard.Lock()
	if !allowed() {
		s.guard.Unlock()
		return nil, errorf("Session MCP request cancelled.")
	}
	s.active.Store(true)
	defer s.active.Store(false)
	c := s.client
	s.guard.Unlock()
	timeout := 120 * time.Second
	if t := msg.Get("timeout"); t.Type == gjson.Number {
		timeout = time.Duration(max(0.1, min(t.Num, 120)) * float64(time.Second))
	}
	type answer struct {
		res json.RawMessage
		err error
	}
	done := make(chan answer, 1)
	fresh := c == nil
	if fresh {
		var err error
		c, err = NewClient(context.Background(), s.Name, s.Spec, timeout)
		if err != nil {
			return nil, errFailed
		}
		s.guard.Lock()
		s.client = c
		s.guard.Unlock()
	}
	go func() {
		if fresh {
			if err := c.Initialize(); err != nil {
				done <- answer{nil, err}
				return
			}
		}
		if msg.Get("method").String() == "tools" {
			tools, err := c.Tools()
			raw, _ := json.Marshal(nonNil(tools))
			done <- answer{raw, err}
			return
		}
		args := json.RawMessage("{}")
		if a := msg.Get("arguments"); a.IsObject() {
			args = json.RawMessage(a.Raw)
		}
		res, err := c.Call(msg.Get("tool").String(), args)
		done <- answer{res, err}
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case a := <-done:
		if a.err != nil {
			s.stop()
			return nil, errFailed
		}
		return a.res, nil
	case <-t.C:
		s.stop()
		return nil, errFailed
	}
}

// writeJSON writes a session file; replaced in tests.
var writeJSON = session.WriteJSON

// Broker serves a session's client-supplied servers on a private socket for
// as long as the ACP connection lasts.
type Broker struct {
	Dir   string
	Root  string
	Path  string
	Slots map[string]*Slot

	lease    *home.FileLock
	ln       net.Listener
	closed   atomic.Bool
	epoch    atomic.Int64
	capacity chan struct{}
	wg       sync.WaitGroup
	once     sync.Once
}

// ErrConnected is returned when another ACP client holds the session.
var ErrConnected = invalid("This session is already connected to another ACP client.")

// NewBroker binds specs to the session in dir.
func NewBroker(dir string, specs map[string]Spec) (_ *Broker, err error) {
	state := filepath.Join(dir, ".state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		return nil, err
	}
	lease, err := home.TryLock(filepath.Join(state, "acp.lock"))
	if err != nil {
		if errors.Is(err, home.ErrLocked) {
			return nil, ErrConnected
		}
		return nil, err
	}
	b := &Broker{Dir: dir, lease: lease, Slots: map[string]*Slot{}, capacity: make(chan struct{}, 32)}
	for name, spec := range specs {
		b.Slots[name] = &Slot{Name: name, Spec: spec}
	}
	defer func() {
		if err != nil {
			if b.ln != nil {
				b.ln.Close()
			}
			if b.Root != "" {
				os.RemoveAll(b.Root)
			}
			lease.Unlock()
		}
	}()
	old, err := ReadBinding(dir, true)
	if err != nil {
		return nil, err
	}
	if old == nil {
		old = &Binding{}
	}
	tmp := os.TempDir()
	if runtime.GOOS != "windows" {
		tmp = "/tmp"
	}
	if b.Root, err = os.MkdirTemp(tmp, "freehand-acp-"); err != nil {
		return nil, err
	}
	b.Path = filepath.Join(b.Root, "mcp.sock")
	if b.ln, err = net.Listen("unix", b.Path); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(specs))
	for n := range specs {
		names = append(names, n)
	}
	sort.Strings(names)
	removed := minus(append(append([]string{}, old.Names...), old.Removed...), names)
	// Keep names outside transient state too: losing the marker must not enable global fallback.
	info, err := metadata(dir)
	if err != nil {
		return nil, err
	}
	all := minus(append(append([]string{}, removed...), names...), nil)
	raw, err := sjson.SetBytes([]byte(info.Raw), "acp_mcp_names", all)
	if err != nil {
		return nil, err
	}
	if err = writeJSON(filepath.Join(dir, "session.json"), raw); err != nil {
		return nil, err
	}
	marker, _ := json.Marshal(Binding{Socket: b.Path, Names: names, Removed: removed})
	if err = writeJSON(filepath.Join(dir, Marker), marker); err != nil {
		return nil, err
	}
	b.wg.Add(1)
	go b.serve()
	return b, nil
}

func (b *Broker) serve() {
	defer b.wg.Done()
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			return
		}
		select {
		case b.capacity <- struct{}{}:
		default:
			conn.Close()
			continue
		}
		epoch := b.epoch.Load()
		go b.handle(conn, epoch)
	}
}

func (b *Broker) handle(conn net.Conn, epoch int64) {
	defer func() { <-b.capacity }()
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	answer := `{"error": "Session MCP request failed."}`
	line, err := readLine(conn, MaxBytes)
	if b.closed.Load() {
		return
	}
	if err == nil && gjson.ValidBytes(line) {
		msg := gjson.ParseBytes(line)
		if slot, ok := b.Slots[msg.Get("name").String()]; ok {
			// Servers can put authorization headers or URLs in their errors: never echo those.
			res, err := slot.request(msg, func() bool { return !b.closed.Load() && b.epoch.Load() == epoch })
			if err == nil {
				answer = `{"result": ` + string(res) + `}`
			}
		}
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, _ = fmt.Fprintln(conn, answer)
}

// Cancel stops requests in flight; queued ones are refused.
func (b *Broker) Cancel() {
	b.epoch.Add(1)
	for _, s := range b.Slots {
		if s.active.Load() {
			s.stop()
		}
	}
}

// Close stops every server, removes the socket and releases the session.
func (b *Broker) Close() {
	b.once.Do(func() {
		b.closed.Store(true)
		b.ln.Close()
		for _, s := range b.Slots {
			s.stop()
		}
		b.wg.Wait()
		os.RemoveAll(b.Root)
		b.lease.Unlock()
	})
}
