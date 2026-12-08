package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/tidwall/gjson"
)

// message is one JSON-RPC message, parsed, with its raw text.
type message struct {
	raw gjson.Result
}

func (m message) has(key string) bool { return m.raw.Get(escapeKey(key)).Exists() }

func escapeKey(k string) string { return strings.ReplaceAll(k, ".", `\.`) }

type transport interface {
	send(msg []byte, wanted any) error
	receive(timeout time.Duration) (message, error)
	close()
}

// ---- stdio ---------------------------------------------------------------- //

// Stdio is a server started as a process: one JSON message per line, in and out.
type Stdio struct {
	cmd    *exec.Cmd
	p      *proc.Process
	stdin  *os.File
	inbox  chan *message
	exited chan struct{}
	code   int

	mu     sync.Mutex
	errors []string
	closed bool
}

// StartStdio starts the server's command.
func StartStdio(spec Spec) (*Stdio, error) {
	argv := append([]string{spec.Command}, spec.Args...)
	env := os.Environ()
	for _, k := range spec.EnvOrder {
		env = append(env, k+"="+spec.value(spec.Env[k]))
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	cmd := exec.Command(spec.Command, spec.Args...)
	cmd.Env, cmd.Dir = env, spec.Cwd
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	p, err := proc.Start(cmd)
	inR.Close()
	outW.Close()
	errW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		errR.Close()
		return nil, errorf("could not start `%s` (%s)", strings.Join(argv, " "), startError(err))
	}
	s := &Stdio{cmd: cmd, p: p, stdin: inW, inbox: make(chan *message, 1024), exited: make(chan struct{})}
	go func() {
		code, _, _ := p.Wait(context.Background())
		s.code = code
		close(s.exited)
	}()
	go s.read(outR)
	go s.drain(errR)
	return s, nil
}

func startError(err error) string {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return "No such file or directory"
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

func (s *Stdio) note(line string) {
	s.mu.Lock()
	s.errors = append(s.errors, line)
	if len(s.errors) > 40 {
		s.errors = s.errors[len(s.errors)-40:]
	}
	s.mu.Unlock()
}

func (s *Stdio) read(r *os.File) {
	defer r.Close()
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if t := strings.TrimSpace(string(bytes.ToValidUTF8(line, []byte("�")))); t != "" {
			if gjson.Valid(t) && gjson.Parse(t).IsObject() {
				s.inbox <- &message{gjson.Parse(t)}
			} else {
				// a server that prints something else on stdout: not a message
				s.note(t)
			}
		}
		if err != nil {
			break
		}
	}
	s.inbox <- nil
}

func (s *Stdio) drain(r *os.File) {
	defer r.Close()
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			s.note(strings.TrimRight(line, " \t\r\n"))
		}
		if err != nil {
			return
		}
	}
}

func (s *Stdio) said() string {
	s.mu.Lock()
	tail := strings.TrimSpace(strings.Join(s.errors, "\n"))
	s.mu.Unlock()
	if tail == "" {
		return ""
	}
	if r := []rune(tail); len(r) > 2000 {
		tail = string(r[len(r)-2000:])
	}
	return "; it said:\n" + tail
}

func (s *Stdio) send(msg []byte, _ any) error {
	if _, err := s.stdin.Write(append(msg, '\n')); err != nil {
		return errorf("the server stopped%s", s.said())
	}
	return nil
}

func (s *Stdio) receive(timeout time.Duration) (message, error) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case m := <-s.inbox:
		if m != nil {
			return *m, nil
		}
		s.inbox <- nil // later receives see the end as well
		wait := min(timeout, 100*time.Millisecond)
		select {
		case <-s.exited:
		case <-time.After(wait):
			return message{}, errorf("the server closed its output before replying%s", s.said())
		}
		return message{}, errorf("the server stopped (exit status %d)%s", s.code, s.said())
	case <-t.C:
		return message{}, errorf("no answer from the server in %s seconds%s", seconds(timeout), s.said())
	}
}

// Running reports whether the server's process has not exited.
func (s *Stdio) Running() bool {
	select {
	case <-s.exited:
		return false
	default:
		return true
	}
}

// Pid is the server process's id.
func (s *Stdio) Pid() int { return s.p.Pid() }

func (s *Stdio) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	s.stdin.Close()
	select {
	case <-s.exited:
	case <-time.After(3 * time.Second):
		_ = s.p.KillTree()
		<-s.exited
	}
}

// kill stops the server and everything it started at once.
func (s *Stdio) kill() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.stdin.Close()
	_ = s.p.KillTree()
	<-s.exited
}

// seconds is a duration the way %g shows a number of seconds.
func seconds(d time.Duration) string {
	return fmt.Sprintf("%g", d.Seconds())
}

// ---- HTTP ----------------------------------------------------------------- //

// HTTP is a server at a URL: each message is a POST; its answer is one JSON
// message, or an event stream of them.
type HTTP struct {
	url     string
	headers map[string]string
	session string
	version string
	inbox   []message
	client  *http.Client
	ctx     context.Context
}

func newHTTP(ctx context.Context, spec Spec, timeout time.Duration) *HTTP {
	h := &HTTP{url: spec.URL, headers: map[string]string{}, client: &http.Client{Timeout: timeout}, ctx: ctx}
	for k, v := range spec.Headers {
		h.headers[k] = spec.value(v)
	}
	return h
}

func (h *HTTP) send(msg []byte, wanted any) error {
	req, err := http.NewRequestWithContext(h.ctx, http.MethodPost, h.url, bytes.NewReader(msg))
	if err != nil {
		return errorf("could not reach %s (%v)", h.url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", userAgent())
	for k, v := range h.headers {
		req.Header.Set(k, v)
	}
	if h.session != "" {
		req.Header.Set("Mcp-Session-Id", h.session)
	}
	if h.version != "" {
		req.Header.Set("MCP-Protocol-Version", h.version)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return errorf("could not reach %s (%s)", h.url, reason(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		detail := strings.TrimSpace(clipRunes(string(bytes.ToValidUTF8(body, []byte("�"))), 500))
		if detail != "" {
			detail = ": " + detail
		}
		return errorf("the server answered HTTP %d%s", resp.StatusCode, detail)
	}
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		h.session = s
	}
	kind, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	if strings.TrimSpace(kind) == "text/event-stream" {
		br := bufio.NewReader(resp.Body)
		var data []string
		for {
			line, rerr := br.ReadString('\n')
			if rerr != nil && line == "" {
				if rerr != io.EOF {
					if len(data) == 0 {
						return errorf("could not reach %s (%s)", h.url, reason(rerr))
					}
				}
				break
			}
			line = strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(line, "data:") {
				data = append(data, strings.TrimLeft(line[5:], " \t"))
			} else if line == "" && len(data) > 0 {
				h.take(strings.Join(data, "\n"))
				data = nil
				if wanted != nil && h.holds(wanted) {
					return nil
				}
			}
			if rerr != nil {
				break
			}
		}
		if len(data) > 0 {
			h.take(strings.Join(data, "\n"))
		}
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return errorf("could not reach %s (%s)", h.url, reason(err))
	}
	if len(bytes.TrimSpace(body)) > 0 {
		h.take(string(body))
	}
	return nil
}

func reason(err error) string {
	var ue interface{ Unwrap() error }
	for errors.As(err, &ue) {
		inner := ue.Unwrap()
		if inner == nil {
			break
		}
		err = inner
	}
	return err.Error()
}

func (h *HTTP) holds(wanted any) bool {
	for _, m := range h.inbox {
		if !m.has("method") && sameID(m.raw.Get("id"), wanted) && (m.has("result") || m.has("error")) {
			return true
		}
	}
	return false
}

func (h *HTTP) take(text string) {
	if !gjson.Valid(text) {
		return
	}
	p := gjson.Parse(text)
	if p.IsArray() {
		for _, m := range p.Array() {
			if m.IsObject() {
				h.inbox = append(h.inbox, message{m})
			}
		}
	} else if p.IsObject() {
		h.inbox = append(h.inbox, message{p})
	}
}

func (h *HTTP) receive(time.Duration) (message, error) {
	if len(h.inbox) == 0 {
		return message{}, errorf("the server's answer did not hold the reply that was asked for")
	}
	m := h.inbox[0]
	h.inbox = h.inbox[1:]
	return m, nil
}

func (h *HTTP) close() {}

// ---- client --------------------------------------------------------------- //

// Client speaks JSON-RPC to one server over its transport.
type Client struct {
	Name    string
	timeout time.Duration
	n       int
	t       transport
	cancel  context.CancelFunc
	once    sync.Once
	// request is replaced in tests of the paging logic.
	request func(method string, params any) (json.RawMessage, error)
}

// NewClient starts or reaches the server; Initialize must be called next.
func NewClient(ctx context.Context, name string, spec Spec, timeout time.Duration) (*Client, error) {
	ctx, cancel := context.WithCancel(ctx)
	c := &Client{Name: name, timeout: timeout, cancel: cancel}
	c.request = c.Request
	if spec.URL != "" {
		c.t = newHTTP(ctx, spec, timeout)
		return c, nil
	}
	s, err := StartStdio(spec)
	if err != nil {
		cancel()
		return nil, err
	}
	c.t = s
	go func() {
		<-ctx.Done()
		s.kill()
	}()
	return c, nil
}

// Stdio is the client's process transport, or nil for an HTTP server.
func (c *Client) Stdio() *Stdio {
	s, _ := c.t.(*Stdio)
	return s
}

// Initialize performs the protocol handshake; the client is closed if it fails.
func (c *Client) Initialize() error {
	hello, err := c.Request("initialize", map[string]any{"protocolVersion": Protocol, "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "freehand", "version": agent.Version}})
	if err == nil {
		if h, ok := c.t.(*HTTP); ok {
			v := gjson.GetBytes(hello, "protocolVersion")
			h.version = Protocol
			if truthy(v) {
				h.version = pyStr(v)
			}
		}
		err = c.t.send([]byte(`{"jsonrpc": "2.0", "method": "notifications/initialized"}`), nil)
	}
	if err != nil {
		c.Close()
	}
	return err
}

// Close ends the conversation and stops a started server.
func (c *Client) Close() error {
	c.once.Do(func() {
		c.t.close()
		c.cancel()
	})
	return nil
}

// Kill stops a started server and its descendants at once and aborts an HTTP request in flight.
func (c *Client) Kill() {
	c.once.Do(func() {
		c.cancel()
		if s, ok := c.t.(*Stdio); ok {
			s.kill()
		}
	})
}

func sameID(id gjson.Result, wanted any) bool {
	switch w := wanted.(type) {
	case int:
		return id.Type == gjson.Number && id.Num == float64(w)
	case string:
		return id.Type == gjson.String && id.Str == w
	}
	return false
}

// Request sends one request and waits for its answer, declining the server's
// own requests meanwhile.
func (c *Client) Request(method string, params any) (json.RawMessage, error) {
	c.n++
	wanted := c.n
	msg := map[string]any{"jsonrpc": "2.0", "id": wanted, "method": method}
	if params != nil && !isEmpty(params) {
		msg["params"] = params
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	if err := c.t.send(raw, wanted); err != nil {
		return nil, err
	}
	for {
		m, err := c.t.receive(c.timeout)
		if err != nil {
			return nil, err
		}
		if m.has("method") {
			if id := m.raw.Get("id"); id.Exists() {
				reply := `"error": {"code": -32601, "message": "not supported by this client"}`
				if m.raw.Get("method").String() == "ping" {
					reply = `"result": {}`
				}
				if err := c.t.send([]byte(`{"jsonrpc": "2.0", "id": `+id.Raw+`, `+reply+`}`), nil); err != nil {
					return nil, err
				}
			}
			continue
		}
		if !sameID(m.raw.Get("id"), wanted) {
			continue
		}
		if e := m.raw.Get("error"); truthy(e) {
			if e.IsObject() {
				return nil, &Error{Msg: pyStr(e.Get("message"))}
			}
			return nil, &Error{Msg: pyStr(e)}
		}
		if r := m.raw.Get("result"); r.IsObject() {
			return json.RawMessage(r.Raw), nil
		}
		return json.RawMessage("{}"), nil
	}
}

func isEmpty(p any) bool {
	switch v := p.(type) {
	case map[string]any:
		return len(v) == 0
	case json.RawMessage:
		return len(v) == 0
	}
	return false
}

// Tools lists every tool, following nextCursor pages.
func (c *Client) Tools() ([]json.RawMessage, error) { return listTools(c.request) }

func listTools(request func(string, any) (json.RawMessage, error)) ([]json.RawMessage, error) {
	var found []json.RawMessage
	var cursor string
	seen := map[string]bool{}
	for range 50 { // pages; no real server has this many
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		page, err := request("tools/list", params)
		if err != nil {
			return nil, err
		}
		p := gjson.ParseBytes(page)
		for _, t := range p.Get("tools").Array() {
			if t.IsObject() && truthy(t.Get("name")) {
				found = append(found, json.RawMessage(t.Raw))
			}
		}
		next := p.Get("nextCursor")
		if !truthy(next) {
			return found, nil
		}
		if next.Type != gjson.String || seen[next.Str] {
			return nil, errorf("the server returned an invalid or repeated tools/list cursor")
		}
		seen[next.Str] = true
		cursor = next.Str
	}
	return nil, errorf("the server's tool list exceeded 50 pages; the list is incomplete")
}

// Call calls one tool.
func (c *Client) Call(tool string, arguments json.RawMessage) (json.RawMessage, error) {
	if len(arguments) == 0 {
		arguments = json.RawMessage("{}")
	}
	return c.Request("tools/call", map[string]any{"name": tool, "arguments": arguments})
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
