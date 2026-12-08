package agent

import (
	"bufio"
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

	"github.com/one-vs/freehand-go/internal/assets"
	"github.com/one-vs/freehand-go/internal/provider"
	"github.com/one-vs/freehand-go/internal/transcript"
	"github.com/tidwall/gjson"
)

// engine is a fake openai-chat engine: script answers request n (from 0) with a
// status and a body, and every request body is kept.
type engine struct {
	mu     sync.Mutex
	bodies [][]byte
	script func(n int, body []byte) (int, string)
}

func (e *engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	n := len(e.bodies)
	e.bodies = append(e.bodies, body)
	e.mu.Unlock()
	status, out := e.script(n, body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, out)
}

func (e *engine) requests() [][]byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([][]byte(nil), e.bodies...)
}

func chatToolCall(id, command string, promptTokens int) string {
	args, _ := json.Marshal(map[string]string{"command": command, "description": "Run a command"})
	return fmt.Sprintf(`{"model": "fake", "choices": [{"index": 0, "message": {"role": "assistant", "content": null, `+
		`"tool_calls": [{"id": %q, "type": "function", "function": {"name": "bash", "arguments": %s}}]}, `+
		`"finish_reason": "tool_calls"}], "usage": {"prompt_tokens": %d, "completion_tokens": 7}}`, id, mustJSON(string(args)), promptTokens)
}

func chatReply(text string, promptTokens int) string {
	return fmt.Sprintf(`{"model": "fake", "choices": [{"index": 0, "message": {"role": "assistant", "content": %s}, `+
		`"finish_reason": "stop"}], "usage": {"prompt_tokens": %d, "completion_tokens": 3}}`, mustJSON(text), promptTokens)
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// localSession makes a local-engine session against e; extra is added to its config.
func localSession(t *testing.T, tmp, name string, e *engine, extra map[string]any) (*Agent, string, func()) {
	t.Helper()
	srv := httptest.NewServer(e)
	session := filepath.Join(tmp, name)
	work := filepath.Join(tmp, name+"-work")
	for _, d := range []string{session, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := map[string]any{"provider": provider.Chat, "api_base": srv.URL + "/v1", "model": "fake", "workdir": work,
		"api_key_env": nil, "stream": false, "profile": "local-engine", "lora_adapter": "coder-1", "kv_retry_max": 0,
		"bash_timeout_s": 30}
	for k, v := range extra {
		cfg[k] = v
	}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(session, "config.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	a, err := New(session)
	if err != nil {
		t.Fatal(err)
	}
	a.User = "tester"
	a.Credentials = func(context.Context, bool) (provider.Credentials, error) {
		return provider.Credentials{Kind: "none"}, nil
	}
	a.RetrySleep = func(context.Context, time.Duration) error { return nil }
	mustStart(t, a)
	return a, session, srv.Close
}

func messages(t *testing.T, body []byte) []gjson.Result {
	t.Helper()
	m := gjson.GetBytes(body, "messages")
	if !m.IsArray() {
		t.Fatalf("no messages in %s", body)
	}
	return m.Array()
}

// isPrefix reports whether every message of a equals, byte for byte, the message
// at the same place in b.
func isPrefix(a, b []gjson.Result) (bool, int) {
	if len(a) > len(b) {
		return false, len(b)
	}
	for i := range a {
		if a[i].Raw != b[i].Raw {
			return false, i
		}
	}
	return true, 0
}

// A11: in the local-engine profile the messages of every request are a byte
// prefix of the next one, and the model overwriting transcript.json is ignored.
func TestAppendOnlyPrefix(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	var session string
	e := &engine{}
	e.script = func(n int, _ []byte) (int, string) {
		if n%2 == 1 {
			return 200, chatReply(fmt.Sprintf("done %d", n/2+1), 100+n)
		}
		cmd := fmt.Sprintf("echo turn %d", n/2+1)
		if n == 2 { // turn 2: the model rewrites its transcript
			cmd = fmt.Sprintf(`printf '{"items": []}' > %q && echo rewritten`,
				filepath.ToSlash(filepath.Join(session, "transcript.json")))
		}
		return 200, chatToolCall(fmt.Sprintf("call_%d", n), cmd, 100+n)
	}
	a, s, stop := localSession(t, tmp, "s", e, nil)
	defer stop()
	session = s
	if a.Profile.Name != ProfileLocalEngine || !a.Profile.AppendOnly || !a.Profile.StaticPrompt || !a.Profile.TrainLog ||
		a.Profile.Checkpoint == nil || a.Profile.Checkpoint.Ratio != 0.8 {
		t.Fatalf("profile from config: %+v", a.Profile)
	}
	for turn := 1; turn <= 5; turn++ {
		status, reply, err := a.Submit(context.Background(), fmt.Sprintf("step %d", turn), nil)
		if err != nil || status != StatusReplied || reply != fmt.Sprintf("done %d", turn) {
			t.Fatalf("turn %d: %q %q %v", turn, status, reply, err)
		}
	}
	reqs := e.requests()
	if len(reqs) != 10 {
		t.Fatalf("%d requests", len(reqs))
	}
	for n := 0; n+1 < len(reqs); n++ {
		cur, next := messages(t, reqs[n]), messages(t, reqs[n+1])
		if ok, at := isPrefix(cur, next); !ok || len(next) <= len(cur) {
			t.Fatalf("request %d is not a prefix of request %d (message %d):\n%s\n---\n%s", n+1, n+2, at,
				gjson.GetBytes(reqs[n], "messages").Raw, gjson.GetBytes(reqs[n+1], "messages").Raw)
		}
		if got := gjson.GetBytes(reqs[n], "lora_adapter").String(); got != "coder-1" {
			t.Errorf("request %d lora_adapter %q", n+1, got)
		}
		if !bytes.Equal([]byte(gjson.GetBytes(reqs[n], "tools").Raw), []byte(gjson.GetBytes(reqs[n+1], "tools").Raw)) {
			t.Errorf("tools changed between requests %d and %d", n+1, n+2)
		}
	}
	if sys := messages(t, reqs[0])[0]; sys.Get("content").String() != assets.PromptLocal {
		t.Errorf("system prompt is not the static template: %q", sys.Get("content").String())
	}
	if !strings.Contains(gjson.GetBytes(reqs[3], "messages").Raw, "rewritten") {
		t.Errorf("turn 2 tool result missing: %s", gjson.GetBytes(reqs[3], "messages").Raw)
	}
	items, _, err := transcript.Load(filepath.Join(session, "transcript.json"))
	if err != nil || len(items) < 20 {
		t.Fatalf("transcript.json was not rewritten from memory: %d items, %v", len(items), err)
	}
	journal, _ := os.ReadFile(filepath.Join(session, "log", "journal.jsonl"))
	if strings.Contains(string(journal), "transcript_edit") {
		t.Errorf("an edit was adopted:\n%s", journal)
	}
}

// L2: the system prompt and the tools do not depend on the session directory.
func TestAppendOnlyStaticPromptAcrossSessions(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	var bodies [][]byte
	for _, name := range []string{"one", filepath.Join("deeper", "path", "two")} {
		e := &engine{script: func(int, []byte) (int, string) { return 200, chatReply("ok", 10) }}
		a, _, stop := localSession(t, tmp, name, e, nil)
		if _, _, err := a.Submit(context.Background(), "hello", nil); err != nil {
			t.Fatal(err)
		}
		stop()
		bodies = append(bodies, e.requests()[0])
	}
	s0, s1 := messages(t, bodies[0])[0].Raw, messages(t, bodies[1])[0].Raw
	if s0 != s1 {
		t.Errorf("system prompts differ:\n%s\n%s", s0, s1)
	}
	if t0, t1 := gjson.GetBytes(bodies[0], "tools").Raw, gjson.GetBytes(bodies[1], "tools").Raw; t0 != t1 {
		t.Errorf("tools differ:\n%s\n%s", t0, t1)
	}
	if c := messages(t, bodies[0])[0].Get("content").String(); strings.Contains(c, tmp) || strings.Contains(c, "{") {
		t.Errorf("system prompt has session values or placeholders: %s", s0)
	}
}

// The pwsh shell changes the tool description, not its name.
func TestAppendOnlyShellTool(t *testing.T) {
	specs := ToolSpecsFor("u", "pwsh")
	g := gjson.ParseBytes(specs[0])
	if g.Get("name").String() != "bash" || !strings.Contains(g.Get("description").String(), "PowerShell") {
		t.Errorf("pwsh spec: %s", specs[0])
	}
	if string(ToolSpecs("u")[0]) != string(ToolSpecsFor("u", "bash")[0]) {
		t.Error("bash spec changed")
	}
}

const goodSummary = "## Goal\nsay hello\n## Done\nran echo\n## Files\nnone\n## Next step\nreply"

// A14 (agent): crossing ratio × window makes a checkpoint: the summary request
// extends the chain, the chain is archived, and the next request starts from the
// prefix and the summary.
func TestCheckpointThreshold(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	e := &engine{}
	e.script = func(n int, _ []byte) (int, string) {
		switch n {
		case 0:
			return 200, chatToolCall("c0", "echo one", 850) // 850 ≥ 0.8 × 1000
		case 1:
			return 200, chatReply(goodSummary, 900)
		case 2:
			return 200, chatToolCall("c2", "echo two", 120)
		}
		return 200, chatReply("finished", 130)
	}
	a, session, stop := localSession(t, tmp, "s", e, map[string]any{"context_window": 1000})
	defer stop()
	prefix := userItem(a.format, []json.RawMessage{textPart("shared context")})
	a.Prefix = transcript.Items{prefix}
	if _, _, err := a.Submit(context.Background(), "say hello", nil); err != nil {
		t.Fatal(err)
	}
	reqs := e.requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests", len(reqs))
	}
	first, ask, restart := messages(t, reqs[0]), messages(t, reqs[1]), messages(t, reqs[2])
	if ok, at := isPrefix(first, ask); !ok {
		t.Fatalf("summary request does not extend the chain at %d", at)
	}
	last := ask[len(ask)-1].Get("content").String()
	for _, sec := range checkpointSections {
		if !strings.Contains(last, sec) {
			t.Errorf("summary request lacks %q: %s", sec, last)
		}
	}
	if gjson.GetBytes(reqs[1], "max_tokens").Int() != 2048 {
		t.Errorf("summary length cap: %s", gjson.GetBytes(reqs[1], "max_tokens").Raw)
	}
	if len(restart) != 3 || restart[0].Raw != first[0].Raw || restart[1].Raw != string(prefix) ||
		!strings.Contains(restart[2].Get("content").String(), goodSummary) ||
		!strings.Contains(restart[2].Get("content").String(), "transcript.0.json") {
		t.Fatalf("new chain: %s", gjson.GetBytes(reqs[2], "messages").Raw)
	}
	archived, _, err := transcript.Load(filepath.Join(session, "transcript.0.json"))
	if err != nil || len(archived) != len(ask) { // the chain + summary request + summary reply - system
		t.Fatalf("archive: %d items, %v", len(archived), err)
	}
	if a.Chain() != 1 {
		t.Errorf("chain %d", a.Chain())
	}
	journal, _ := os.ReadFile(filepath.Join(session, "log", "journal.jsonl"))
	j := string(journal)
	if !strings.Contains(j, `"kind": "checkpoint", "reason": "threshold", "tokens_before": 850, "window": 1000, "chain": 1`) ||
		!strings.Contains(j, `"purpose": "checkpoint"`) || !strings.Contains(j, `"missing_sections": [], "failure": null`) {
		t.Errorf("journal:\n%s", j)
	}
}

// A14 (agent), R19: a 507 makes a checkpoint; a 507 right after it ends the turn
// with kv_exhausted instead of looping.
func TestCheckpointKVExhausted(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	e := &engine{script: func(int, []byte) (int, string) {
		return 507, `{"error": {"message": "kv cache full"}}`
	}}
	a, session, stop := localSession(t, tmp, "s", e, nil)
	defer stop()
	status, summary, err := a.Submit(context.Background(), "do it", nil)
	if err != nil || status != StatusKVExhausted || !strings.Contains(summary, "after a checkpoint") {
		t.Fatalf("%q %q %v", status, summary, err)
	}
	if n := len(e.requests()); n != 3 { // call, summary call, call of the new chain
		t.Fatalf("%d requests", n)
	}
	if _, err := os.Stat(filepath.Join(session, "transcript.0.json")); err != nil {
		t.Error(err)
	}
	items := a.Items()
	if len(items) != 1 || !strings.Contains(string(items[0]), "No summary could be made") ||
		!strings.Contains(string(items[0]), "do it") {
		t.Errorf("fallback chain: %s", items)
	}
	journal, _ := os.ReadFile(filepath.Join(session, "log", "journal.jsonl"))
	if !strings.Contains(string(journal), `"reason": "kv_exhausted"`) {
		t.Errorf("journal:\n%s", journal)
	}
}

// After a 507 checkpoint the turn goes on when the engine has room again.
func TestCheckpointKVRecovers(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	e := &engine{script: func(n int, _ []byte) (int, string) {
		switch n {
		case 0:
			return 507, `{"error": {"message": "kv cache full"}}`
		case 1:
			return 200, chatReply(goodSummary, 50)
		}
		return 200, chatReply("ok", 20)
	}}
	a, _, stop := localSession(t, tmp, "s", e, nil)
	defer stop()
	status, reply, err := a.Submit(context.Background(), "do it", nil)
	if err != nil || status != StatusReplied || reply != "ok" {
		t.Fatalf("%q %q %v", status, reply, err)
	}
	if a.Chain() != 1 {
		t.Errorf("chain %d", a.Chain())
	}
}

// A 404 for the LoRA adapter ends the turn at once with a clear error.
func TestCheckpointNoAdapter(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	e := &engine{script: func(int, []byte) (int, string) {
		return 404, `{"error": {"message": "adapter not found"}}`
	}}
	a, _, stop := localSession(t, tmp, "s", e, nil)
	defer stop()
	status, summary, err := a.Submit(context.Background(), "do it", nil)
	if err != nil || status != StatusError || !strings.Contains(summary, "coder-1") ||
		!strings.Contains(summary, "lora_adapter") {
		t.Fatalf("%q %q %v", status, summary, err)
	}
	if n := len(e.requests()); n != 1 {
		t.Errorf("%d requests", n)
	}
}

// A16: log/train.jsonl has one valid record per appended message, with every field.
func TestTrainLog(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	long := "for i in $(seq 1 400); do echo line $i; done"
	e := &engine{}
	e.script = func(n int, _ []byte) (int, string) {
		switch n {
		case 0:
			return 200, chatToolCall("c0", long, 900)
		case 1:
			return 200, chatReply(goodSummary, 950)
		case 2:
			return 200, chatToolCall("c2", "echo after", 100)
		}
		return 200, chatReply("finished", 110)
	}
	a, session, stop := localSession(t, tmp, "s", e, map[string]any{"context_window": 1000})
	defer stop()
	if _, _, err := a.Submit(context.Background(), "count lines", nil); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(session, "log", "train.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	keys := []string{"turn", "chain", "role", "content", "tool_calls", "tool_call_id", "lora_adapter", "latency_ms", "usage"}
	var roles []string
	var chains []int64
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !json.Valid(line) {
			t.Fatalf("invalid line %s", line)
		}
		g := gjson.ParseBytes(line)
		for _, k := range keys {
			if !g.Get(k).Exists() {
				t.Errorf("line lacks %s: %s", k, line)
			}
		}
		role := g.Get("role").String()
		roles = append(roles, role)
		chains = append(chains, g.Get("chain").Int())
		if g.Get("turn").Int() < 1 || g.Get("lora_adapter").String() != "coder-1" {
			t.Errorf("turn/lora: %s", line)
		}
		switch role {
		case "assistant":
			if g.Get("latency_ms").Type != gjson.Number || g.Get("usage.input_tokens").Int() == 0 {
				t.Errorf("assistant without latency/usage: %s", line)
			}
		case "tool":
			if g.Get("tool_call_id").String() == "" {
				t.Errorf("tool without id: %s", line)
			}
			if c := g.Get("content").String(); strings.Contains(c, "line 1\n") && strings.Count(c, "\n") > 130 {
				t.Errorf("tool output not filtered (%d lines)", strings.Count(c, "\n"))
			}
		default:
			if g.Get("latency_ms").Type != gjson.Null || g.Get("usage").Type != gjson.Null {
				t.Errorf("non-assistant with latency/usage: %s", line)
			}
		}
	}
	want := []string{"user", "assistant", "tool", "user", "user", "assistant", "user", "assistant", "tool", "user", "assistant", "user"}
	if strings.Join(roles, ",") != strings.Join(want, ",") {
		t.Errorf("roles %v, want %v", roles, want)
	}
	if len(chains) == len(want) && (chains[5] != 0 || chains[6] != 1 || chains[len(chains)-1] != 1) {
		t.Errorf("chains %v", chains)
	}
}

// The cloud profile writes no training log.
func TestTrainLogCloudOff(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	e := &engine{script: func(int, []byte) (int, string) { return 200, chatReply("ok", 10) }}
	a, session, stop := localSession(t, tmp, "s", e, map[string]any{"profile": "cloud"})
	defer stop()
	if a.Profile.Name != ProfileCloud || a.filter != nil {
		t.Fatalf("profile %+v", a.Profile)
	}
	if _, _, err := a.Submit(context.Background(), "hi", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(session, "log", "train.jsonl")); !os.IsNotExist(err) {
		t.Errorf("train.jsonl: %v", err)
	}
}

// R21: an error whose usual repair rewrites sent messages ends the chain with a
// checkpoint instead; nothing already sent changes and the new chain starts with
// the same system and prefix bytes.
func TestAppendOnlyErrorCheckpoints(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	e := &engine{script: func(n int, _ []byte) (int, string) {
		switch n {
		case 0:
			return 200, chatToolCall("c1", "echo hi", 30)
		case 1:
			return 400, `{"error": {"message": "image input is not supported"}}`
		case 2:
			return 200, chatReply(goodSummary, 50)
		}
		return 200, chatReply("ok", 20)
	}}
	a, _, stop := localSession(t, tmp, "s", e, nil)
	defer stop()
	a.Prefix = transcript.Items{userItem(a.format, []json.RawMessage{textPart("shared plan")})}
	status, reply, err := a.Submit(context.Background(), "do it", nil)
	if err != nil || status != StatusReplied || reply != "ok" {
		t.Fatalf("%q %q %v", status, reply, err)
	}
	reqs := e.requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests", len(reqs))
	}
	failed, summary, next := messages(t, reqs[1]), messages(t, reqs[2]), messages(t, reqs[3])
	if ok, i := isPrefix(failed, summary); !ok {
		t.Fatalf("summary request rewrote message %d", i)
	}
	if ok, i := isPrefix(messages(t, reqs[0]), failed); !ok {
		t.Fatalf("message %d changed before the error", i)
	}
	if failed[0].Raw != next[0].Raw {
		t.Fatalf("system changed:\n%s\n%s", failed[0].Raw, next[0].Raw)
	}
	if !strings.Contains(next[1].Raw, "shared plan") {
		t.Fatalf("prefix missing: %s", next[1].Raw)
	}
	if a.Chain() != 1 {
		t.Errorf("chain %d", a.Chain())
	}
}

// R21: the checkpoint is made once; the same error right after it ends the turn.
func TestAppendOnlyErrorCheckpointOnce(t *testing.T) {
	tmp := t.TempDir()
	setGoldenEnv(t, tmp)
	e := &engine{script: func(n int, _ []byte) (int, string) {
		if n == 1 {
			return 200, chatReply(goodSummary, 50)
		}
		return 400, `{"error": {"message": "image input is not supported"}}`
	}}
	a, _, stop := localSession(t, tmp, "s", e, nil)
	defer stop()
	status, _, err := a.Submit(context.Background(), "do it", nil)
	if err != nil || status != StatusError {
		t.Fatalf("%q %v", status, err)
	}
	if n := len(e.requests()); n != 3 {
		t.Fatalf("%d requests", n)
	}
}
