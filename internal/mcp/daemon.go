package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/home"
	"github.com/tidwall/gjson"
)

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// pyString is s as a JSON string with non-ASCII characters escaped.
func pyString(s string) string {
	raw, _ := json.Marshal(s)
	var b strings.Builder
	for _, r := range string(raw) {
		switch {
		case r > 0xFFFF:
			r -= 0x10000
			b.WriteString(`\u` + hex4(0xD800+(r>>10)) + `\u` + hex4(0xDC00+(r&0x3FF)))
		case r > 0x7F:
			b.WriteString(`\u` + hex4(r))
		default:
			b.WriteRune(r)
		}
	}
	return strings.NewReplacer(`<`, "<", `>`, ">", `&`, "&").Replace(b.String())
}

func hex4(r rune) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[r>>12&0xF], digits[r>>8&0xF], digits[r>>4&0xF], digits[r&0xF]})
}

// signature is a short hash of what starts the server, so the socket changes when it does.
func signature(spec Spec) string {
	var b strings.Builder
	b.WriteString(`{"args": [`)
	for i, a := range spec.Args {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyString(a))
	}
	b.WriteString(`], "command": `)
	b.WriteString(pyString(spec.Command))
	b.WriteString(`, "cwd": `)
	if spec.Cwd == "" {
		b.WriteString("null")
	} else {
		b.WriteString(pyString(spec.Cwd))
	}
	b.WriteString(`, "env": {`)
	keys := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(pyString(k) + ": " + pyString(Expand(spec.Env[k])))
	}
	b.WriteString("}}")
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])[:12]
}

// tempDir is where a socket goes when the home path is too long; replaced in tests.
var tempDir = os.TempDir

// SocketPath is the stable socket of a persistent stdio server.
func SocketPath(name string, spec Spec) string {
	sig := signature(spec)
	root := home.Path("mcp")
	_ = os.MkdirAll(root, 0o700)
	short := unsafeName.ReplaceAllString(name, "_")
	if len(short) > 20 {
		short = short[:20]
	}
	path := filepath.Join(root, short+"-"+sig+".sock")
	if len(path) > 96 { // socket paths are limited (~104 bytes on macOS)
		path = filepath.Join(tempDir(), "fh-mcp-"+itoa(os.Getuid())+"-"+sig+".sock")
	}
	return path
}

func itoa(n int) string {
	if n < 0 {
		n = 0
	}
	raw, _ := json.Marshal(n)
	return string(raw)
}

// sockCall sends one request line to a socket and reads the whole answer.
func sockCall(path string, payload any, timeout time.Duration) (gjson.Result, error) {
	conn, err := net.DialTimeout("unix", path, timeout)
	if err != nil {
		return gjson.Result{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	raw, err := json.Marshal(payload)
	if err != nil {
		return gjson.Result{}, err
	}
	if _, err := conn.Write(append(raw, '\n')); err != nil {
		return gjson.Result{}, err
	}
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}
	data, err := io.ReadAll(conn)
	if err != nil {
		return gjson.Result{}, err
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return gjson.Result{}, errorf("the persistent MCP proxy closed without answering")
	}
	if !gjson.Valid(text) {
		return gjson.Result{}, errors.New("invalid answer")
	}
	r := gjson.Parse(text)
	if e := r.Get("error"); truthy(e) {
		return gjson.Result{}, &Error{Msg: pyStr(e)}
	}
	return r, nil
}

// ServeDaemon keeps one stdio server alive behind a private socket until it
// is idle for idle.
func ServeDaemon(name string, spec Spec, idle time.Duration) int {
	path := SocketPath(name, spec)
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return 1
	}
	_ = os.Chmod(path, 0o600)
	ul := ln.(*net.UnixListener)
	ul.SetUnlinkOnClose(true)
	defer ul.Close()
	spec.Persistent = false
	c, err := NewClient(context.Background(), name, spec, Timeout)
	if err != nil {
		return 1
	}
	if err := c.Initialize(); err != nil {
		return 1
	}
	defer c.Close()
	last := time.Now()
	for time.Since(last) < idle {
		_ = ul.SetDeadline(time.Now().Add(time.Second))
		conn, err := ul.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return 1
		}
		stop := serveOne(conn, c)
		last = time.Now()
		if stop {
			break
		}
	}
	return 0
}

func serveOne(conn net.Conn, c *Client) (stop bool) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(Timeout))
	line, _ := readLine(conn, 1<<30)
	var reply any
	req := gjson.Parse(string(line))
	if len(strings.TrimSpace(string(line))) == 0 {
		req = gjson.Parse("{}")
	}
	switch op := req.Get("op"); op.String() {
	case "ping":
		reply = map[string]any{"ok": true}
	case "tools":
		tools, err := c.Tools()
		if err != nil {
			reply = map[string]any{"error": err.Error()}
		} else {
			reply = map[string]any{"tools": nonNil(tools)}
		}
	case "call":
		args := json.RawMessage("{}")
		if a := req.Get("arguments"); a.IsObject() {
			args = json.RawMessage(a.Raw)
		}
		res, err := c.Call(req.Get("tool").String(), args)
		if err != nil {
			reply = map[string]any{"error": err.Error()}
		} else {
			reply = map[string]any{"result": res}
		}
	case "stop":
		_, _ = conn.Write([]byte("{\"ok\":true}\n"))
		return true
	default:
		reply = map[string]any{"error": "unknown op " + pyRepr(op)}
	}
	raw, _ := json.Marshal(reply)
	_, _ = conn.Write(append(raw, '\n'))
	return false
}

func pyRepr(r gjson.Result) string {
	if r.Type == gjson.String {
		return "'" + r.Str + "'"
	}
	return pyStr(r)
}

func nonNil(t []json.RawMessage) []json.RawMessage {
	if t == nil {
		return []json.RawMessage{}
	}
	return t
}

// readLine reads up to and including the first newline, at most max bytes.
func readLine(r io.Reader, max int) ([]byte, error) {
	var out []byte
	buf := make([]byte, 65536)
	for len(out) <= max {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if i := indexNL(out); i >= 0 {
			return out[:i+1], nil
		}
		if err != nil {
			return out, err
		}
	}
	return out, errors.New("message too large")
}

func indexNL(b []byte) int {
	for i, c := range b {
		if c == '\n' {
			return i
		}
	}
	return -1
}

// DaemonCommand is the command that starts a persistent server's daemon.
var DaemonCommand = func(name string) *exec.Cmd {
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	return exec.Command(self, "mcp", "_daemon", name)
}

// PersistentClient talks to a persistent stdio daemon, starting it on demand.
type PersistentClient struct {
	Name    string
	Spec    Spec
	Timeout time.Duration
	sock    string
}

var startMu sync.Mutex

func (p *PersistentClient) ensure() error {
	ping := map[string]any{"op": "ping"}
	if _, err := os.Stat(p.sock); err == nil {
		if _, err := sockCall(p.sock, ping, 2*time.Second); err == nil {
			return nil
		}
		_ = os.Remove(p.sock)
	}
	startMu.Lock()
	cmd := DaemonCommand(p.Name)
	detach(cmd)
	err := cmd.Start()
	startMu.Unlock()
	if err == nil {
		go func() { _ = cmd.Wait() }()
	}
	deadline := time.Now().Add(min(15*time.Second, p.Timeout))
	for time.Now().Before(deadline) {
		if _, err := os.Stat(p.sock); err == nil {
			if _, err := sockCall(p.sock, ping, 2*time.Second); err == nil {
				return nil
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return errorf("the persistent server did not start in time")
}

// Tools lists the daemon's server's tools.
func (p *PersistentClient) Tools() ([]json.RawMessage, error) {
	r, err := sockCall(p.sock, map[string]any{"op": "tools"}, p.Timeout)
	if err != nil {
		return nil, err
	}
	var out []json.RawMessage
	for _, t := range r.Get("tools").Array() {
		out = append(out, json.RawMessage(t.Raw))
	}
	return out, nil
}

// Call calls a tool through the daemon.
func (p *PersistentClient) Call(tool string, arguments json.RawMessage) (json.RawMessage, error) {
	r, err := sockCall(p.sock, map[string]any{"op": "call", "tool": tool, "arguments": arguments}, p.Timeout)
	if err != nil {
		return nil, err
	}
	if res := r.Get("result"); res.IsObject() {
		return json.RawMessage(res.Raw), nil
	}
	return json.RawMessage("{}"), nil
}

// Close leaves the daemon running.
func (p *PersistentClient) Close() error { return nil }
