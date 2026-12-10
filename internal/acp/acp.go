// Package acp is an ACP v1 agent over newline-delimited JSON-RPC on stdio.
// It drives sessions through the Backend and Controller interfaces and adds
// nothing to the agent's tools or loop.
package acp

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/export"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/mcp"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

// MaxBytes bounds one incoming message.
const MaxBytes = 16 * 1024 * 1024

// ImagesMax is how many images one prompt may carry.
const ImagesMax = 8

// OutputMax is how many characters of a command's output are sent while it runs.
const OutputMax = 20000

// Event is one session event: "type" plus its fields (text and reasoning
// deltas, retry, transport_fallback, tool_start, tool_output, tool_end,
// turn_end, ...), as the session's event log emits them.
type Event = map[string]any

// Image is an image attached to a prompt.
type Image struct {
	Name string
	Data []byte
}

// Controller is one open session.
type Controller interface {
	// Dir is the session directory; its base name is the ACP sessionId.
	Dir() string
	// Fresh reports that the session has no turns yet.
	Fresh() bool
	// SetMCP tells the session its MCP server names, and for a reloaded
	// session the context note that replaces the earlier list ("" for none).
	SetMCP(names []string, refresh string)
	// CredentialsProblem is why the session cannot reach its model, or "".
	CredentialsProblem() string
	// Send starts a turn; done is closed when the turn's work has ended.
	Send(text string, images []Image) (done <-chan struct{}, err error)
	// Interrupt stops the running turn, its command included.
	Interrupt()
	// Subscribe delivers every later event to fn until the returned func is called.
	Subscribe(fn func(Event)) (unsubscribe func())
	// History is the session's past events for a replay: user, assistant,
	// thought (with "text" and, for user, "pictures" file names) and tool
	// ("name", "args", "output", "ok").
	History() []Event
	// Close releases the session.
	Close()
}

// Backend creates and opens sessions.
type Backend interface {
	// Create makes a new interactive session in cwd and returns its directory.
	Create(cwd string) (string, error)
	// Open opens the session in dir for cwd. It returns ErrElsewhere when
	// another process runs the session.
	Open(dir, cwd string) (Controller, error)
}

// ErrElsewhere is returned by Backend.Open for a session another process runs.
var ErrElsewhere = errors.New("session is running in another process")

// ErrBusy may be wrapped by a Controller's errors when the session cannot take the request now.
var ErrBusy = errors.New("session is busy")

// RPCError is a JSON-RPC error answered as it is.
type RPCError struct {
	Code    int
	Message string
}

func (e *RPCError) Error() string { return e.Message }

func rpc(code int, msg string) error { return &RPCError{code, msg} }

func str(obj gjson.Result, key string) (string, error) {
	v := obj.Get(key)
	if v.Type != gjson.String || v.Str == "" || strings.Contains(v.Str, "\x00") {
		return "", rpc(-32602, key+" must be a nonempty string.")
	}
	return v.Str, nil
}

// Content turns prompt blocks into text and images.
func Content(blocks gjson.Result) (string, []Image, error) {
	if !blocks.IsArray() || len(blocks.Array()) == 0 {
		return "", nil, rpc(-32602, "prompt must be a nonempty list of content blocks.")
	}
	var texts []string
	var images []Image
	for _, block := range blocks.Array() {
		if !block.IsObject() {
			return "", nil, rpc(-32602, "Content blocks must be objects.")
		}
		switch kind := block.Get("type").String(); kind {
		case "text":
			t := block.Get("text")
			if t.Type != gjson.String {
				return "", nil, rpc(-32602, "Text content must be a string.")
			}
			texts = append(texts, t.Str)
		case "resource_link":
			name, err := str(block, "name")
			if err != nil {
				return "", nil, err
			}
			uri, err := str(block, "uri")
			if err != nil {
				return "", nil, err
			}
			texts = append(texts, name+": "+uri)
		case "image", "resource":
			res := block
			if kind == "resource" {
				res = block.Get("resource")
			}
			if !res.IsObject() {
				return "", nil, rpc(-32602, "resource must be an object.")
			}
			label := "image"
			if kind == "resource" {
				var err error
				if label, err = str(res, "uri"); err != nil {
					return "", nil, err
				}
				if t := res.Get("text"); t.Type == gjson.String {
					texts = append(texts, label+":\n"+t.Str)
					continue
				}
			}
			field := "data"
			if kind == "resource" {
				field = "blob"
			}
			enc, err := str(res, field)
			if err != nil {
				return "", nil, err
			}
			data, err := base64.StdEncoding.Strict().DecodeString(enc)
			if err != nil {
				return "", nil, rpc(-32602, "Invalid base64 content.")
			}
			mime := res.Get("mimeType")
			switch {
			case mime.Type == gjson.String && strings.HasPrefix(mime.Str, "image/"):
				if export.ImageMime(data) != mime.Str {
					return "", nil, rpc(-32602, "Unsupported image format or mismatched MIME type.")
				}
				images = append(images, Image{label, data})
			case kind == "resource":
				if !utf8Valid(data) {
					return "", nil, rpc(-32602, "Binary resources other than images are not supported.")
				}
				texts = append(texts, label+":\n"+string(data))
			default:
				return "", nil, rpc(-32602, "Image content requires a supported image MIME type.")
			}
		default:
			return "", nil, rpc(-32602, "Unsupported prompt content type.")
		}
	}
	text := strings.Join(texts, "\n\n")
	if len(images) > ImagesMax || (strings.TrimSpace(text) == "" && len(images) == 0) {
		return "", nil, rpc(-32602, "The prompt is empty or contains too many images (maximum 8).")
	}
	return text, images, nil
}

func utf8Valid(b []byte) bool { return bytes.Equal([]byte(strings.ToValidUTF8(string(b), "�")), b) }

// ---- conversation --------------------------------------------------------- //

type conversation struct {
	ctl    Controller
	broker *mcp.Broker
	write  func(any)
	id     string

	mu        sync.Mutex
	active    bool
	cancelled bool
	status    string
	tool      string
	output    string
	unsub     func()
	finished  chan struct{}
}

func newConversation(ctl Controller, broker *mcp.Broker, write func(any)) *conversation {
	c := &conversation{ctl: ctl, broker: broker, write: write, id: filepath.Base(ctl.Dir()), status: "error"}
	c.unsub = ctl.Subscribe(c.event)
	return c
}

func (c *conversation) update(u map[string]any) {
	c.write(map[string]any{"jsonrpc": "2.0", "method": "session/update",
		"params": map[string]any{"sessionId": c.id, "update": u}})
}

func (c *conversation) text(kind, text string) {
	if text != "" {
		c.update(map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text}})
	}
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}

func (c *conversation) startTool(ev Event) {
	c.tool, c.output = newID(), ""
	args, _ := ev["args"].(map[string]any)
	if args == nil {
		args = map[string]any{}
	}
	name, _ := ev["name"].(string)
	if name == "" {
		name = "tool"
	}
	title := name
	if d, ok := args["description"]; ok && d != nil && d != "" {
		title = fmt.Sprint(d)
	}
	kind := "other"
	if name == "bash" {
		kind = "execute"
	}
	c.update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": c.tool, "title": title, "kind": kind,
		"status": "in_progress", "rawInput": args})
}

func (c *conversation) toolUpdate(text, status string) {
	if c.tool != "" {
		c.update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": c.tool, "status": status,
			"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": text}}}})
	}
}

func sval(ev Event, k string) string { s, _ := ev[k].(string); return s }

func (c *conversation) event(ev Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.active {
		return
	}
	switch sval(ev, "type") {
	case "text":
		c.text("agent_message_chunk", sval(ev, "delta"))
	case "reasoning":
		c.text("agent_thought_chunk", sval(ev, "delta"))
	case "retry", "transport_fallback":
		// Chunks cannot be retracted; separate a restarted response from its partial predecessor.
		c.text("agent_message_chunk", "\n\n[Retrying the model request; partial output may repeat.]\n\n")
	case "tool_start":
		c.startTool(ev)
	case "tool_output":
		if c.tool != "" {
			out := []rune(c.output + sval(ev, "delta"))
			if len(out) > OutputMax {
				out = out[:OutputMax]
			}
			c.output = string(out)
			c.toolUpdate(c.output, "in_progress")
		}
	case "tool_end":
		status := "failed"
		if ok, _ := ev["ok"].(bool); ok {
			status = "completed"
		}
		c.toolUpdate(sval(ev, "output"), status)
		c.tool = ""
	case "turn_end":
		c.status = sval(ev, "status")
		if c.status != "replied" && c.status != "interrupted" && c.status != "error" {
			c.text("agent_message_chunk", sval(ev, "summary"))
		}
	}
}

var reasons = map[string]string{"replied": "end_turn", "done": "end_turn", "stopped_refusal": "refusal",
	"stopped_max_turns": "max_turn_requests", "context_full": "max_tokens"}

func (c *conversation) prompt(rid json.RawMessage, blocks gjson.Result, finish func(json.RawMessage, map[string]any)) error {
	text, images, err := Content(blocks)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.active {
		c.mu.Unlock()
		return rpc(-32000, "A prompt is already running in this session.")
	}
	if c.ctl.CredentialsProblem() != "" {
		c.mu.Unlock()
		return rpc(-32000, "Authentication required. Run `freehand login` in a terminal first.")
	}
	c.active, c.cancelled, c.status = true, false, "error"
	c.mu.Unlock()
	done, err := c.ctl.Send(text, images)
	if err != nil {
		c.mu.Lock()
		c.active = false
		c.mu.Unlock()
		return err
	}
	finished := make(chan struct{})
	c.mu.Lock()
	c.finished = finished
	c.mu.Unlock()
	go func() {
		defer close(finished)
		<-done
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.tool != "" {
			c.toolUpdate(c.output, "failed")
			c.tool = ""
		}
		var reply map[string]any
		switch {
		case c.cancelled || c.status == "interrupted":
			reply = map[string]any{"result": map[string]any{"stopReason": "cancelled"}}
		case reasons[c.status] != "":
			reply = map[string]any{"result": map[string]any{"stopReason": reasons[c.status]}}
		default:
			reply = map[string]any{"error": map[string]any{"code": -32603,
				"message": "The Freehand turn failed or reached a usage limit."}}
		}
		c.active = false
		finish(rid, reply)
	}()
	return nil
}

func (c *conversation) cancel() {
	c.mu.Lock()
	if !c.active {
		c.mu.Unlock()
		return
	}
	c.cancelled = true
	c.mu.Unlock()
	c.ctl.Interrupt()
	c.broker.Cancel()
}

func (c *conversation) isActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active
}

func (c *conversation) replay() {
	for _, ev := range c.ctl.History() {
		switch kind := sval(ev, "type"); kind {
		case "user", "assistant", "thought":
			c.text(map[string]string{"user": "user_message_chunk", "assistant": "agent_message_chunk",
				"thought": "agent_thought_chunk"}[kind], sval(ev, "text"))
			pics, _ := ev["pictures"].([]string)
			if pics == nil {
				if list, ok := ev["pictures"].([]any); ok {
					for _, p := range list {
						pics = append(pics, fmt.Sprint(p))
					}
				}
			}
			for _, name := range pics {
				data, err := os.ReadFile(filepath.Join(c.ctl.Dir(), "images", filepath.Base(name)))
				if err != nil {
					continue
				}
				c.update(map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "image",
					"mimeType": export.ImageMime(data), "data": base64.StdEncoding.EncodeToString(data)}})
			}
		case "tool":
			c.startTool(ev)
			status := "failed"
			if ok, _ := ev["ok"].(bool); ok {
				status = "completed"
			}
			c.toolUpdate(sval(ev, "output"), status)
			c.tool = ""
		}
	}
}

func (c *conversation) close() {
	c.cancel()
	c.mu.Lock()
	finished := c.finished
	c.mu.Unlock()
	if finished != nil {
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
		}
	}
	c.unsub()
	c.ctl.Close()
	c.broker.Close()
}

// ---- server --------------------------------------------------------------- //

// Server answers one ACP connection.
type Server struct {
	backend     Backend
	write       func(any)
	initialized bool
	sessions    map[string]*conversation
	mu          sync.Mutex
	pending     map[string]bool
}

// NewServer is a server that writes its messages with write.
func NewServer(backend Backend, write func(any)) *Server {
	return &Server{backend: backend, write: write, sessions: map[string]*conversation{}, pending: map[string]bool{}}
}

func (s *Server) finish(rid json.RawMessage, reply map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	msg := map[string]any{"jsonrpc": "2.0", "id": rid}
	for k, v := range reply {
		msg[k] = v
	}
	s.write(msg)
	delete(s.pending, string(rid))
}

func errorReply(code int, msg string) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": msg}}
}

// Receive handles one line from the client.
func (s *Server) Receive(raw []byte) {
	if !gjson.ValidBytes(raw) || !utf8Valid(raw) {
		s.write(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "Parse error"}})
		return
	}
	msg := gjson.ParseBytes(raw)
	id := msg.Get("id")
	if !msg.IsObject() || msg.Get("jsonrpc").String() != "2.0" || msg.Get("jsonrpc").Type != gjson.String ||
		msg.Get("method").Type != gjson.String ||
		(id.Exists() && id.Type != gjson.Number && id.Type != gjson.String && id.Type != gjson.Null) ||
		(id.Type == gjson.Number && strings.ContainsAny(id.Raw, ".eE")) {
		s.write(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32600, "message": "Invalid request"}})
		return
	}
	method := msg.Get("method").Str
	notification := !id.Exists()
	if notification && method != "session/cancel" {
		return
	}
	rid := json.RawMessage(id.Raw)
	if !notification {
		s.mu.Lock()
		if s.pending[id.Raw] {
			// Do not send a second response bearing the id of the still-running request.
			s.write(map[string]any{"jsonrpc": "2.0", "id": nil,
				"error": map[string]any{"code": -32600, "message": "Duplicate outstanding request id"}})
			s.mu.Unlock()
			return
		}
		s.pending[id.Raw] = true
		s.mu.Unlock()
	}
	var reply map[string]any
	params := msg.Get("params")
	if !params.Exists() {
		params = gjson.Parse("{}")
	}
	var result any
	var err error
	if !params.IsObject() {
		err = rpc(-32602, "params must be an object.")
	} else {
		result, err = s.dispatch(method, params, rid)
		if err == nil && method == "session/prompt" {
			return
		}
	}
	var re *RPCError
	var ce *mcp.ConfigError
	switch {
	case err == nil:
		reply = map[string]any{"result": result}
	case errors.As(err, &re):
		reply = errorReply(re.Code, re.Message)
	case errors.As(err, &ce):
		reply = errorReply(-32602, "Invalid session or MCP configuration.")
	case errors.Is(err, ErrBusy):
		reply = errorReply(-32000, "Session is busy or unavailable.")
	default:
		// Client MCP values and provider errors may carry secrets: never echo them.
		reply = errorReply(-32603, "Freehand could not complete the request.")
	}
	if !notification {
		s.finish(rid, reply)
	}
}

func (s *Server) dispatch(method string, params gjson.Result, rid json.RawMessage) (any, error) {
	if method == "initialize" {
		if s.initialized {
			return nil, rpc(-32600, "Already initialized.")
		}
		v := params.Get("protocolVersion")
		if v.Type != gjson.Number || strings.ContainsAny(v.Raw, ".eE") || v.Int() < 1 {
			return nil, rpc(-32602, "protocolVersion must be a positive integer.")
		}
		if c := params.Get("clientCapabilities"); c.Exists() && !c.IsObject() {
			return nil, rpc(-32602, "clientCapabilities must be an object.")
		}
		s.initialized = true
		return map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "freehand", "version": agent.Version},
			"agentCapabilities": map[string]any{"loadSession": true,
				"promptCapabilities": map[string]any{"image": true, "embeddedContext": true},
				"mcpCapabilities":    map[string]any{"http": true, "sse": false}},
			"authMethods": []any{}}, nil
	}
	if !s.initialized {
		return nil, rpc(-32600, "Initialize the connection first.")
	}
	if method == "session/new" || method == "session/load" {
		return s.open(params, method == "session/load")
	}
	if method != "session/prompt" && method != "session/cancel" {
		return nil, rpc(-32601, "Method not found")
	}
	sid, err := str(params, "sessionId")
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	conv := s.sessions[sid]
	s.mu.Unlock()
	if conv == nil {
		return nil, rpc(-32602, "Unknown sessionId; create or load the session first.")
	}
	if method == "session/cancel" {
		conv.cancel()
	} else if err := conv.prompt(rid, params.Get("prompt"), s.finish); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

var sessionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func sameDir(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(filepath.Clean(ra), filepath.Clean(rb)) && (os.PathSeparator == '\\' || ra == rb)
}

func (s *Server) open(params gjson.Result, load bool) (any, error) {
	s.mu.Lock()
	n := len(s.sessions)
	_, known := s.sessions[params.Get("sessionId").String()]
	s.mu.Unlock()
	if n >= 64 && (!load || !known) {
		return nil, rpc(-32001, "Too many open sessions; start another ACP connection.")
	}
	cwd, err := str(params, "cwd")
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(cwd); !filepath.IsAbs(cwd) || err != nil || !st.IsDir() {
		return nil, rpc(-32602, "cwd must be an existing absolute directory.")
	}
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = r
	}
	settings := config.LoadSettings()
	specs, _, err := mcp.Validate(params.Get("mcpServers"), cwd, settings)
	if err != nil {
		return nil, err
	}
	var dir string
	if load {
		sid, err := str(params, "sessionId")
		if err != nil {
			return nil, err
		}
		if !sessionID.MatchString(sid) {
			return nil, rpc(-32602, "Invalid sessionId.")
		}
		dir = filepath.Join(session.Dir(), sid)
		st, lerr := os.Lstat(dir)
		cfgRaw, cerr := home.ReadFile(filepath.Join(dir, "config.json"))
		if lerr != nil || st.Mode()&os.ModeSymlink != 0 || cerr != nil {
			return nil, rpc(-32602, "Session not found.")
		}
		if !sameDir(gjson.GetBytes(cfgRaw, "workdir").String(), cwd) {
			return nil, rpc(-32602, "cwd does not match the saved session directory.")
		}
		s.mu.Lock()
		old := s.sessions[sid]
		s.mu.Unlock()
		if old != nil {
			if old.isActive() {
				return nil, rpc(-32000, "Cannot load a session while a prompt is running.")
			}
			old.close()
			s.mu.Lock()
			delete(s.sessions, sid)
			s.mu.Unlock()
		}
	} else if dir, err = s.backend.Create(cwd); err != nil {
		return nil, err
	}
	broker, err := mcp.NewBroker(dir, specs)
	if err != nil {
		return nil, err
	}
	ctl, err := s.backend.Open(dir, cwd)
	if err != nil {
		broker.Close()
		if errors.Is(err, ErrElsewhere) {
			return nil, rpc(-32000, "Session is running in another Freehand process.")
		}
		return nil, err
	}
	known2, err := mcp.SessionServers(settings, dir)
	if err != nil {
		ctl.Close()
		broker.Close()
		return nil, err
	}
	var names []string
	for _, k := range known2 {
		if !k.Spec.ACPRemoved {
			names = append(names, k.Name)
		}
	}
	refresh := ""
	if load && !ctl.Fresh() {
		list := "No MCP servers."
		if len(names) > 0 {
			list = session.MCPNote(names, session.OwnCommand()+" mcp")
		}
		refresh = "<context>\nMCP connections have been refreshed for this session. " +
			"The current server list replaces the earlier list.\n" + list + "\n</context>"
	}
	ctl.SetMCP(names, refresh)
	conv := newConversation(ctl, broker, s.write)
	if load {
		conv.replay()
	}
	s.mu.Lock()
	s.sessions[filepath.Base(dir)] = conv
	s.mu.Unlock()
	if load {
		return map[string]any{}, nil
	}
	return map[string]any{"sessionId": filepath.Base(dir)}, nil
}

// Close cancels every prompt and closes every session.
func (s *Server) Close() {
	s.mu.Lock()
	convs := make([]*conversation, 0, len(s.sessions))
	for _, c := range s.sessions {
		convs = append(convs, c)
	}
	s.mu.Unlock()
	for _, c := range convs {
		c.cancel()
	}
	for _, c := range convs {
		c.close()
	}
}

// ---- stdio ---------------------------------------------------------------- //

// wire is bounded output, so a client that stops reading cannot block
// cancellation or exhaust memory.
type wire struct {
	queue   chan []byte
	stopped chan struct{}
	once    sync.Once
	done    chan struct{}
	ended   chan struct{}
}

func newWire(w io.Writer) *wire {
	x := &wire{queue: make(chan []byte, 128), stopped: make(chan struct{}), done: make(chan struct{}), ended: make(chan struct{})}
	go x.run(w)
	return x
}

func (x *wire) stop() { x.once.Do(func() { close(x.stopped) }) }

func (x *wire) isStopped() bool {
	select {
	case <-x.stopped:
		return true
	default:
		return false
	}
}

func (x *wire) send(msg any) {
	if x.isStopped() {
		return
	}
	raw, err := marshal(msg)
	if err != nil {
		return
	}
	select {
	case x.queue <- append(raw, '\n'):
	default:
		x.stop()
	}
}

func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

func (x *wire) run(w io.Writer) {
	defer close(x.ended)
	for {
		var data []byte
		select {
		case <-x.stopped:
			return
		case data = <-x.queue:
		case <-x.done:
			select {
			case data = <-x.queue:
			default:
				return
			}
		}
		if !x.write(w, data) {
			return
		}
	}
}

// write writes one message, giving up when the client has not taken it in 5 seconds.
func (x *wire) write(w io.Writer, data []byte) bool {
	wrote := make(chan error, 1)
	go func() {
		_, err := w.Write(data)
		wrote <- err
	}()
	select {
	case err := <-wrote:
		if err != nil {
			x.stop()
			return false
		}
		return true
	case <-time.After(5 * time.Second):
		x.stop()
		return false
	case <-x.stopped:
		return false
	}
}

// Run serves ACP on in and out until in ends or the client stops reading.
// It returns the exit status.
func Run(backend Backend, in io.Reader, out io.Writer) int {
	w := newWire(out)
	server := NewServer(backend, w.send)
	chunks := make(chan []byte)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 65536)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				select {
				case chunks <- append([]byte(nil), buf[:n]...):
				case <-w.stopped:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	var buffer []byte
loop:
	for {
		select {
		case <-w.stopped:
			break loop
		case <-readDone:
			break loop
		case chunk := <-chunks:
			buffer = append(buffer, chunk...)
			for {
				i := bytes.IndexByte(buffer, '\n')
				if i < 0 {
					break
				}
				line := buffer[:i]
				buffer = buffer[i+1:]
				if len(line) > MaxBytes {
					w.send(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32600, "message": "ACP message exceeds 16 MiB."}})
					break loop
				}
				server.Receive(line)
			}
			if len(buffer) > MaxBytes {
				w.send(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32600, "message": "ACP message exceeds 16 MiB."}})
				break loop
			}
		}
	}
	server.Close()
	close(w.done)
	select {
	case <-w.ended:
	case <-time.After(6 * time.Second):
	}
	return 0
}
