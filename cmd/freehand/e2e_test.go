package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/provider/golden"
	"github.com/tidwall/gjson"
)

func sseText(text string) golden.Reply {
	ev := func(kind, data string) golden.SSEEvent {
		k := kind
		return golden.SSEEvent{Event: &k, Data: json.RawMessage(data)}
	}
	t, _ := json.Marshal(text)
	msg := fmt.Sprintf(`{"type": "message", "id": "m1", "role": "assistant", "status": "completed", "content": [{"type": "output_text", "text": %s, "annotations": []}]}`, t)
	return golden.Reply{Status: 200, ContentType: "text/event-stream", SSE: []golden.SSEEvent{
		ev("response.output_text.delta", `{"type": "response.output_text.delta", "delta": `+string(t)+`}`),
		ev("response.output_item.done", `{"type": "response.output_item.done", "output_index": 0, "item": `+msg+`}`),
		ev("response.completed", `{"type": "response.completed", "response": {"id": "r1", "status": "completed", "model": "fake", "output": [], "usage": {"input_tokens": 10, "output_tokens": 2}}}`),
	}}
}

type env struct {
	home, cwd string
	srv       *golden.Server
}

func newEnv(t *testing.T, replies ...golden.Reply) *env {
	t.Helper()
	e := &env{home: t.TempDir(), cwd: t.TempDir(), srv: golden.NewServer(t, replies...)}
	t.Setenv(home.EnvHome, e.home)
	t.Setenv("OPENAI_API_KEY", "sk-test-not-real")
	return e
}

func (e *env) run(t *testing.T, stdin string, argv ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	a := &app{stdin: strings.NewReader(stdin), stdout: &out, stderr: &errb, cwd: e.cwd}
	full := append([]string{"--api-base", e.srv.URL + "/v1"}, argv...)
	rc := a.main(full)
	return rc, out.String(), errb.String()
}

func TestPrintText(t *testing.T) {
	e := newEnv(t, sseText("hello there"))
	rc, out, errs := e.run(t, "", "-p", "say hi")
	if rc != 0 || !strings.Contains(out, "hello there") {
		t.Fatalf("rc=%d out=%q err=%q", rc, out, errs)
	}
	got := e.srv.Received()
	if len(got) != 1 || !strings.HasSuffix(got[0].Path, "/responses") {
		t.Fatalf("requests %v", got)
	}
	if !strings.Contains(string(got[0].Body), "say hi") {
		t.Fatalf("task not sent: %s", got[0].Body)
	}
	if h := got[0].Header.Get("Authorization"); h != "Bearer sk-test-not-real" {
		t.Fatalf("auth header %q", h)
	}
}

func TestPrintJSON(t *testing.T) {
	e := newEnv(t, sseText("done!"))
	rc, out, errs := e.run(t, "", "-p", "task", "--json")
	if rc != 0 {
		t.Fatalf("rc=%d err=%q", rc, errs)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var types []string
	for _, l := range lines {
		if !gjson.Valid(l) {
			t.Fatalf("not JSON: %q", l)
		}
		types = append(types, gjson.Get(l, "type").String())
	}
	if types[0] != "session" || types[len(types)-1] != "result" {
		t.Fatalf("event types %v", types)
	}
	last := gjson.Parse(lines[len(lines)-1])
	var keys []string
	last.ForEach(func(k, _ gjson.Result) bool { keys = append(keys, k.String()); return true })
	if strings.Join(keys, ",") != "type,status,summary,session,model,usage" {
		t.Fatalf("result keys %v", keys)
	}
	if last.Get("status").String() == "error" || last.Get("usage.input_tokens").Int() != 10 {
		t.Fatalf("result %s", last.Raw)
	}
	if !strings.Contains(lines[len(lines)-1], `"type": "result"`) {
		t.Fatalf("separators: %s", lines[len(lines)-1])
	}
}

func TestPrintContinue(t *testing.T) {
	e := newEnv(t, sseText("first"), sseText("second"))
	if rc, _, errs := e.run(t, "", "-p", "one"); rc != 0 {
		t.Fatal(errs)
	}
	rc, out, errs := e.run(t, "", "-c", "-p", "two")
	if rc != 0 || !strings.Contains(out, "second") {
		t.Fatalf("rc=%d out=%q err=%q", rc, out, errs)
	}
	body := string(e.srv.Received()[1].Body)
	if !strings.Contains(body, "first") || !strings.Contains(body, "two") {
		t.Fatalf("continued request lacks history: %s", body)
	}
}

func TestPrintStdin(t *testing.T) {
	e := newEnv(t, sseText("ok"))
	if rc, _, errs := e.run(t, "from stdin\n", "-p", "-"); rc != 0 {
		t.Fatal(errs)
	}
	if !strings.Contains(string(e.srv.Received()[0].Body), "from stdin") {
		t.Fatal("stdin task not sent")
	}
}

func TestREPLPiped(t *testing.T) {
	e := newEnv(t, sseText("reply one"), sseText("reply two"))
	script := "hello\n/nosuch\n!echo shellout\nsecond\n/usage\n/copy\n/quit\n"
	rc, out, errs := e.run(t, script)
	if rc != 0 {
		t.Fatalf("rc=%d err=%q", rc, errs)
	}
	for _, want := range []string{"reply one", "No command /nosuch", "shellout", "[exit 0]", "reply two",
		"2 model calls", "Session saved"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
	got := e.srv.Received()
	if len(got) != 2 {
		t.Fatalf("%d requests", len(got))
	}
	if !strings.Contains(string(got[1].Body), "I ran this command myself") {
		t.Error("shell output not shared with the model")
	}
	sessions, _ := filepath.Glob(filepath.Join(e.home, "sessions", "*", ".state", "meta.json"))
	if len(sessions) != 1 {
		t.Fatalf("sessions %v", sessions)
	}
}

func TestStubsAndVersion(t *testing.T) {
	e := newEnv(t)
	for _, c := range []string{"trace", "skills", "stats", "update", "check", "swarm"} {
		rc, _, errs := e.run(t, "", c)
		if rc != 2 || !strings.Contains(errs, "not implemented yet") {
			t.Errorf("%s: rc=%d err=%q", c, rc, errs)
		}
	}
	if rc, out, _ := e.run(t, "", "--version"); rc != 0 || !strings.HasPrefix(out, "freehand ") {
		t.Errorf("--version %d %q", rc, out)
	}
	if rc, _, _ := e.run(t, "", "--effort", "bogus", "-p", "x"); rc != 2 {
		t.Errorf("bad --effort rc=%d", rc)
	}
}

func TestSessionsCommands(t *testing.T) {
	e := newEnv(t, sseText("x"))
	if rc, _, errs := e.run(t, "", "-p", "list me"); rc != 0 {
		t.Fatal(errs)
	}
	rc, out, _ := e.run(t, "", "sessions", "list")
	if rc != 0 || !strings.Contains(out, "list me") {
		t.Fatalf("list rc=%d %q", rc, out)
	}
	ids, _ := os.ReadDir(filepath.Join(e.home, "sessions"))
	id := ids[0].Name()
	rc, out, _ = e.run(t, "", "sessions", "export", id)
	if rc != 0 || !strings.Contains(out, "## Model") {
		t.Fatalf("export rc=%d %q", rc, out)
	}
}

func sseBash(command string) golden.Reply {
	k := "response.output_item.done"
	c := "response.completed"
	args, _ := json.Marshal(map[string]string{"command": command})
	a, _ := json.Marshal(string(args))
	item := `{"type": "function_call", "id": "fc1", "call_id": "call_1", "name": "bash", "arguments": ` + string(a) + `}`
	return golden.Reply{Status: 200, ContentType: "text/event-stream", SSE: []golden.SSEEvent{
		{Event: &k, Data: json.RawMessage(`{"type": "response.output_item.done", "output_index": 0, "item": ` + item + `}`)},
		{Event: &c, Data: json.RawMessage(`{"type": "response.completed", "response": {"id": "r1", "status": "completed", "model": "fake", "output": [], "usage": {"input_tokens": 10, "output_tokens": 2}}}`)},
	}}
}

func TestREPLUndo(t *testing.T) {
	e := newEnv(t, sseBash("echo changed > f.txt"), sseText("edited"))
	if err := os.WriteFile(filepath.Join(e.cwd, "f.txt"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out, errs := e.run(t, "edit f.txt\n/diff\n/undo\ny\n")
	if rc != 0 {
		t.Fatalf("rc=%d %s", rc, errs)
	}
	for _, want := range []string{"edited", "f.txt", "Undone: 1 file restored"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s\n%s", want, out, errs)
		}
	}
	b, _ := os.ReadFile(filepath.Join(e.cwd, "f.txt"))
	if strings.ReplaceAll(string(b), "\r", "") != "original\n" {
		t.Fatalf("f.txt = %q", b)
	}
}

func TestMCPAfterGlobalOptions(t *testing.T) {
	e := newEnv(t)
	rc, out, errs := e.run(t, "", "--model", "x", "mcp", "add", "f", "--", "echo", "hi")
	if rc != 0 || !strings.Contains(out, "Added f: echo hi") {
		t.Fatalf("rc=%d out=%q err=%q", rc, out, errs)
	}
	if rc, out, _ = e.run(t, "", "mcp", "list"); rc != 0 || !strings.Contains(out, "f  echo hi") {
		t.Fatalf("list rc=%d out=%q", rc, out)
	}
}

func TestHooksFromSettingsRun(t *testing.T) {
	e := newEnv(t, sseText("ok"))
	marker := filepath.Join(e.cwd, "started.txt")
	if err := config.SaveSetting("hooks", map[string]any{"on_session_start": "echo started > started.txt"}); err != nil {
		t.Fatal(err)
	}
	if rc, _, errs := e.run(t, "", "-p", "hi"); rc != 0 {
		t.Fatalf("rc=%d err=%q", rc, errs)
	}
	if b, err := os.ReadFile(marker); err != nil || !strings.Contains(string(b), "started") {
		t.Fatalf("on_session_start hook did not run: %v", err)
	}
}
