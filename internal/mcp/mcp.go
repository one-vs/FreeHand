// Package mcp reaches MCP servers from the command line: `freehand mcp tools
// <server>`, `freehand mcp call <server> <tool>`.
//
// Freehand gives the model one tool, bash. A session whose person has set up
// MCP servers is told their names and these two commands in its first
// message; the model lists a server's tools when it wants them and calls one
// like any other command.
//
// Servers are named under "mcp_servers" in ~/.freehand/config.json. A server
// with "command" is started for each call and spoken to over its standard
// input and output; one with "url" is spoken to over HTTP (the streamable HTTP
// transport: a POST per message, answered as JSON or as an event stream).
// `${NAME}` in env and headers is taken from the environment. This client asks
// for tools and nothing else: a server's own requests are answered "not
// supported".
package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/agent"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/tidwall/gjson"
)

// Protocol is the MCP protocol version this client asks for.
const Protocol = "2025-06-18"

// Timeout is how long a request waits for its answer by default.
const Timeout = 120 * time.Second

// DaemonIdle is how long a persistent server lives without a request.
const DaemonIdle = 300 * time.Second

var (
	safeExt = regexp.MustCompile(`^[a-z0-9]{1,10}$`)
	envRef  = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
)

// Error is what went wrong with a server, in words for whoever ran the command.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func errorf(format string, a ...any) error { return &Error{Msg: fmt.Sprintf(format, a...)} }

// Spec is one configured server.
type Spec struct {
	Command    string
	Args       []string
	Env        map[string]string
	EnvOrder   []string
	Cwd        string
	URL        string
	Headers    map[string]string
	Persistent bool
	// Literal values are used as given, without ${NAME} expansion.
	Literal bool
	// ACPSocket is set for a server supplied by an ACP client of the session.
	ACPSocket  string
	ACP        bool
	ACPRemoved bool
}

// Expand replaces ${NAME} with the environment's value; a name that is not set becomes nothing.
func Expand(v string) string {
	return envRef.ReplaceAllStringFunc(v, func(m string) string { return os.Getenv(m[2 : len(m)-1]) })
}

func (s Spec) value(v string) string {
	if s.Literal {
		return v
	}
	return Expand(v)
}

func truthy(r gjson.Result) bool {
	switch r.Type {
	case gjson.String:
		return r.Str != ""
	case gjson.Number:
		return r.Num != 0
	case gjson.True:
		return true
	case gjson.JSON:
		return len(r.Array()) > 0 || len(r.Map()) > 0
	}
	return false
}

func text(r gjson.Result) string {
	if r.Type == gjson.String {
		return r.Str
	}
	return r.Raw
}

// ParseSpec reads a server's settings entry.
func ParseSpec(r gjson.Result) Spec {
	s := Spec{Command: text(r.Get("command")), URL: text(r.Get("url")), Cwd: r.Get("cwd").String(),
		Persistent: truthy(r.Get("persistent")), Literal: truthy(r.Get("_literal"))}
	if !truthy(r.Get("command")) {
		s.Command = ""
	}
	if !truthy(r.Get("url")) {
		s.URL = ""
	}
	for _, a := range r.Get("args").Array() {
		s.Args = append(s.Args, text(a))
	}
	pairs := func(key string) (map[string]string, []string) {
		var m map[string]string
		var order []string
		r.Get(key).ForEach(func(k, v gjson.Result) bool {
			if m == nil {
				m = map[string]string{}
			}
			m[k.String()] = text(v)
			order = append(order, k.String())
			return true
		})
		return m, order
	}
	s.Env, s.EnvOrder = pairs("env")
	s.Headers, _ = pairs("headers")
	if sock := r.Get("_acp_socket"); sock.Exists() {
		s.ACP, s.ACPSocket, s.ACPRemoved = true, sock.String(), truthy(r.Get("_acp_removed"))
	}
	return s
}

// Named is a server with its name, in the order the settings give them.
type Named struct {
	Name string
	Spec Spec
}

// Servers is the person's servers that have a command or a URL.
func Servers(settings *config.Doc) []Named {
	var out []Named
	settings.Get("mcp_servers").ForEach(func(k, v gjson.Result) bool {
		if v.IsObject() && (truthy(v.Get("command")) || truthy(v.Get("url"))) {
			out = append(out, Named{k.String(), ParseSpec(v)})
		}
		return true
	})
	return out
}

// Find is the server called name, if any.
func Find(list []Named, name string) (Spec, bool) {
	for _, n := range list {
		if n.Name == name {
			return n.Spec, true
		}
	}
	return Spec{}, false
}

// Describe is how a server is shown in a list.
func Describe(s Spec) string {
	if s.URL != "" {
		return s.URL
	}
	return strings.Join(append([]string{s.Command}, s.Args...), " ")
}

// Session is an opened server: its tools can be listed and called.
type Session interface {
	Tools() ([]json.RawMessage, error)
	Call(tool string, arguments json.RawMessage) (json.RawMessage, error)
	Close() error
}

// Open connects to a server: through the ACP session's socket, through a
// persistent daemon, or a fresh client that is initialized here.
func Open(ctx context.Context, name string, spec Spec, timeout time.Duration) (Session, error) {
	if spec.ACP {
		return &Remote{Name: name, Spec: spec, Timeout: timeout}, nil
	}
	if spec.Persistent && spec.URL == "" {
		p := &PersistentClient{Name: name, Spec: spec, Timeout: timeout, sock: SocketPath(name, spec)}
		if err := p.ensure(); err != nil {
			return nil, err
		}
		return p, nil
	}
	c, err := NewClient(ctx, name, spec, timeout)
	if err != nil {
		return nil, err
	}
	if err := c.Initialize(); err != nil {
		return nil, err
	}
	return c, nil
}

// ResultText is a tool's result as text: its text parts, and for anything
// else (an image, a resource) where it was saved or what it is. Images are
// saved in saveDir, or a new temporary folder when it is "".
func ResultText(result json.RawMessage, saveDir string) string {
	r := gjson.ParseBytes(result)
	var out []string
	for _, part := range r.Get("content").Array() {
		if !part.IsObject() {
			continue
		}
		kind := part.Get("type").String()
		switch {
		case kind == "text":
			if t := part.Get("text"); t.Exists() {
				out = append(out, pyStr(t))
			} else {
				out = append(out, "")
			}
		case (kind == "image" || kind == "audio") && truthy(part.Get("data")):
			mime := part.Get("mimeType").String()
			if !truthy(part.Get("mimeType")) {
				mime = "application/octet-stream"
			}
			subtype := mime
			if _, after, ok := strings.Cut(mime, "/"); ok {
				subtype = after
			}
			subtype, _, _ = strings.Cut(subtype, "+")
			subtype, _, _ = strings.Cut(subtype, ";")
			ext := strings.ToLower(strings.TrimSpace(subtype))
			if !safeExt.MatchString(ext) {
				ext = "bin"
			}
			folder := saveDir
			if folder == "" {
				var err error
				if folder, err = os.MkdirTemp("", "freehand-mcp-"); err != nil {
					out = append(out, fmt.Sprintf("[%s (%s) could not be saved: %v]", kind, mime, err))
					continue
				}
			}
			path := filepath.Join(folder, fmt.Sprintf("%s-%d.%s", kind, len(out)+1, ext))
			data, err := base64.StdEncoding.DecodeString(part.Get("data").String())
			if err == nil {
				err = os.WriteFile(path, data, 0o644)
			}
			if err != nil {
				out = append(out, fmt.Sprintf("[%s (%s) could not be saved: %v]", kind, mime, err))
			} else {
				out = append(out, fmt.Sprintf("[%s (%s) saved to %s]", kind, mime, path))
			}
		case kind == "resource" && part.Get("resource").IsObject():
			res := part.Get("resource")
			if t := res.Get("text"); t.Exists() && t.Type != gjson.Null {
				out = append(out, pyStr(t))
			} else {
				out = append(out, "[resource "+pyStr(res.Get("uri"))+"]")
			}
		case kind == "resource_link":
			out = append(out, "[resource "+pyStr(part.Get("uri"))+"]")
		default:
			out = append(out, compactJSON(part.Raw))
		}
	}
	if sc := r.Get("structuredContent"); len(out) == 0 && sc.Exists() && sc.Type != gjson.Null {
		out = append(out, indentJSON(sc.Raw, " "))
	}
	return strings.Join(out, "\n")
}

// pyStr is a JSON value the way str() shows it: strings as they are, null as None.
func pyStr(r gjson.Result) string {
	switch r.Type {
	case gjson.String:
		return r.Str
	case gjson.Null:
		return "None"
	case gjson.True:
		return "True"
	case gjson.False:
		return "False"
	}
	if !r.Exists() {
		return "None"
	}
	return r.Raw
}

// compactJSON is a JSON value on one line with ", " and ": " separators, key
// order and characters kept.
func compactJSON(raw string) string {
	var buf bytes.Buffer
	if json.Compact(&buf, []byte(raw)) != nil {
		return raw
	}
	return spaced(buf.String())
}

// indentJSON is a JSON value indented by step with key order kept.
func indentJSON(raw, step string) string {
	var buf bytes.Buffer
	if json.Indent(&buf, []byte(raw), "", step) != nil {
		return raw
	}
	return buf.String()
}

// spaced turns compact JSON into ", " / ": " separated JSON, leaving strings alone.
func spaced(s string) string {
	var b strings.Builder
	in, esc := false, false
	for _, c := range s {
		b.WriteRune(c)
		switch {
		case in && esc:
			esc = false
		case in && c == '\\':
			esc = true
		case c == '"':
			in = !in
		case !in && (c == ',' || c == ':'):
			b.WriteByte(' ')
		}
	}
	return b.String()
}

func userAgent() string { return "freehand/" + agent.Version }
