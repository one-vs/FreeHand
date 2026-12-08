package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/home"
)

// The test binary doubles as the fake MCP servers: FH_MCP_HELPER picks one.
func TestMain(m *testing.M) {
	switch os.Getenv("FH_MCP_HELPER") {
	case "":
		os.Exit(m.Run())
	case "fake":
		fakeServer()
	case "closed-stdout":
		os.Stdout.Close()
		time.Sleep(15 * time.Second)
	case "dies":
		fmt.Fprintln(os.Stderr, "missing API key")
		os.Exit(3)
	case "diag":
		fmt.Println(os.Getenv("FH_MCP_DIAG"))
		echoOK()
	case "pid":
		pidServer()
	case "daemon":
		os.Exit(Command([]string{"_daemon", os.Getenv("FH_MCP_NAME")}, os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(0)
}

func send(v any) {
	raw, _ := json.Marshal(v)
	os.Stdout.Write(append(raw, '\n'))
}

func lines() *bufio.Scanner {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	return sc
}

func echoOK() {
	for sc := lines(); sc.Scan(); {
		var m map[string]any
		_ = json.Unmarshal(sc.Bytes(), &m)
		if id, ok := m["id"]; ok {
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"ok": true}})
		}
	}
}

func pidServer() {
	for sc := lines(); sc.Scan(); {
		var m map[string]any
		_ = json.Unmarshal(sc.Bytes(), &m)
		id, ok := m["id"]
		if !ok {
			continue
		}
		var result any = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}}
		if m["method"] != "initialize" {
			result = map[string]any{"tools": []any{map[string]any{"name": fmt.Sprint(os.Getpid()),
				"inputSchema": map[string]any{"type": "object"}}}}
		}
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
}

func fakeServer() {
	fmt.Fprintln(os.Stderr, "starting up")
	sc := lines()
	for sc.Scan() {
		var m map[string]any
		_ = json.Unmarshal(sc.Bytes(), &m)
		params, _ := m["params"].(map[string]any)
		id := m["id"]
		switch m["method"] {
		case "initialize":
			send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": params["protocolVersion"],
				"capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}})
		case "tools/list":
			if params["cursor"] == nil {
				os.Stdout.WriteString(`{"jsonrpc": "2.0", "id": ` + fmt.Sprint(id) + `, "result": {"nextCursor": "page-2", "tools": [` +
					`{"name": "echo", "description": "Say it back.\nSecond line.", "inputSchema": ` +
					`{"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]}}]}}` + "\n")
			} else {
				send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"tools": []any{
					map[string]any{"name": "fail", "description": "Always fails."}}}})
			}
		case "tools/call":
			send(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{"level": "info", "data": "working"}})
			send(map[string]any{"jsonrpc": "2.0", "id": "srv-1", "method": "roots/list"})
			sc.Scan()
			var answer struct {
				Error struct{ Code int } `json:"error"`
			}
			_ = json.Unmarshal(sc.Bytes(), &answer)
			args, _ := params["arguments"].(map[string]any)
			switch params["name"] {
			case "echo":
				text := fmt.Sprintf("%v | roots: %d | token: %s", args["text"], answer.Error.Code, os.Getenv("FAKE_TOKEN"))
				send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}})
			case "fail":
				send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"isError": true,
					"content": []any{map[string]any{"type": "text", "text": "it broke"}}}})
			default:
				send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": fmt.Sprint("Unknown tool: ", params["name"])}})
			}
		}
	}
}

// helper is a spec that starts the test binary as the named fake server.
func helper(kind string, env ...string) Spec {
	s := Spec{Command: os.Args[0], Args: []string{"-test.run=^$"}, Env: map[string]string{"FH_MCP_HELPER": kind},
		EnvOrder: []string{"FH_MCP_HELPER"}}
	for i := 0; i+1 < len(env); i += 2 {
		s.Env[env[i]] = env[i+1]
		s.EnvOrder = append(s.EnvOrder, env[i])
	}
	return s
}

// isolate gives the test its own Freehand home.
func isolate(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Setenv(home.EnvHome, d)
	t.Setenv("FREEHAND_SESSION", "")
	return d
}

var (
	defaultWriteJSON     = writeJSON
	defaultDaemonCommand = DaemonCommand
)
