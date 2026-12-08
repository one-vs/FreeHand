package export

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/one-vs/freehand-go/internal/home"
)

func sessionDir(t *testing.T, journal ...string) string {
	t.Helper()
	t.Setenv(home.EnvHome, t.TempDir())
	d := t.TempDir()
	_ = os.MkdirAll(filepath.Join(d, "log"), 0o755)
	_ = os.MkdirAll(filepath.Join(d, ".state"), 0o755)
	_ = os.WriteFile(filepath.Join(d, "session.json"), []byte(`{"id": "s1", "cwd": `+jsonString(work)+`, "created": "2026-01-02T03:04:05", "title": "A <title>"}`), 0o644)
	_ = os.WriteFile(filepath.Join(d, "config.json"), []byte(`{"model": "m1", "reasoning_effort": "high"}`), 0o644)
	_ = os.WriteFile(filepath.Join(d, "log", "journal.jsonl"), []byte(strings.Join(journal, "\n")), 0o644)
	return d
}

func kinds(es []Entry) string {
	var k []string
	for _, e := range es {
		k = append(k, e.Kind)
	}
	return strings.Join(k, ",")
}

func TestInterruptedCommandIsClosedAndRewindTakesBack(t *testing.T) {
	d := sessionDir(t,
		`{"kind": "user", "text": "<context>x</context>\n first"}`,
		`{"kind": "tool_call", "tool": "bash", "args": "{\"command\": \"sleep 10\"}"}`,
		`{"kind": "interrupt"}`,
		`{"kind": "assistant", "text": "The command was stopped."}`,
		`{"kind": "user", "text": "second"}`,
		`{"kind": "assistant", "text": "ok"}`,
		`{"kind": "rewind", "users": 1}`,
		`not json`)
	es := Timeline(d)
	if got := kinds(es); got != "user,bash,interrupt,assistant" {
		t.Fatalf("%s", got)
	}
	if es[0].Text != "first" || !es[1].Stopped || es[1].Result != nil || es[1].Args.Get("command").String() != "sleep 10" {
		t.Fatalf("%+v", es[:2])
	}
}

func TestCutArgumentsAreReadAsFarAsTheyGo(t *testing.T) {
	a := args(`{"command": "echo \u00e9 and mo`, nil)
	if a.Get("command").String() != "echo é and mo" || !a.Get("_partial").Bool() {
		t.Fatalf("%s", a.Raw)
	}
	if a := args(`[1`, nil); a.Get("_truncated").String() != "[1" {
		t.Fatalf("%s", a.Raw)
	}
	whole := `{"command": "é"}`
	if a := args(`{"command": "\u00e9"`, map[string]string{`{"command": "\u00e9"`: whole}); a.Get("command").String() != "é" {
		t.Fatalf("%s", a.Raw)
	}
	if got := asciiJSON(whole); got != `{"command": "\u00e9"}` {
		t.Fatalf("%s", got)
	}
}

func TestHTMLExport(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.txt")
	_ = os.WriteFile(out, []byte("$ ls\nfile-a\n<b>\n"), 0o644)
	patch := jsonString(`{"patch": ` + jsonString("*** Begin Patch\n*** Update File: "+filepath.Join(work, "a.go")+"\n+x\n-y\n*** End Patch") + `}`)
	d := sessionDir(t,
		`{"kind": "user", "text": "hello <you>", "images": 1}`,
		`{"kind": "tool_call", "tool": "bash", "args": `+jsonString(`{"command": "ls"}`)+`}`,
		`{"kind": "tool_result", "tool": "bash", "exit_code": 0, "duration_s": 0.12, "output": `+jsonString(out)+`}`,
		`{"kind": "tool_call", "tool": "apply_patch", "args": `+patch+`}`,
		`{"kind": "tool_result", "tool": "apply_patch", "ok": true}`,
		`{"kind": "transcript_edit", "when": "between turns", "items_before": 4, "items_after": 2, "tokens_before": 48200, "tokens_after_est": 9600}`,
		`{"kind": "assistant", "text": `+jsonString("| a | b |\n|---|---|\n| 1 | ~~2~~ |\n\n<script>x</script>")+`}`)
	_ = os.WriteFile(filepath.Join(d, ".state", "meta.json"), []byte(`{"model_calls": 3, "tool_calls": 2, "input_tokens": 12345, "cached_tokens": 6000, "output_tokens": 100, "cost_usd": 0.5}`), 0o644)
	if _, err := StoreImage(d, []byte("\x89PNG\r\n\x1a\nrest")); err != nil {
		t.Fatal(err)
	}
	now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 0, 0, time.Local) }
	defer func() { now = time.Now }()
	h := HTML(d)
	for _, want := range []string{
		`<title>A &lt;title&gt; · Freehand</title>`, `m1 · high · ` + work + ` · started 2026-01-02 03:04`,
		`<div class="stat"><b>12,345</b>Input tokens</div>`, `<div class="stat"><b>49%</b>Cached</div>`, `<b>$0.50</b>Cost`,
		`<div class="you">hello &lt;you&gt;</div><img class="att" alt="0001.png" src="data:image/png;base64,`,
		`<span class="name">Bash</span><span class="arg">ls</span><span class="side">exit 0 · 0.12s</span>`,
		`<pre class="out">file-a` + "\n" + `&lt;b&gt;</pre>`, `<span class="arg">a.go</span><span class="side">+1 −1</span>`,
		`✂ You edited the context: 48.2K → ≈9.6K tokens (-80%)`, `<table>`, `<del>2</del>`,
		`Exported from Freehand `, ` on 2026-01-02 03:04 · session `,
	} {
		if !strings.Contains(h, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(h, "<script>x") {
		t.Error("raw HTML passed through")
	}
}

// work is an absolute folder on every system.
var work, _ = filepath.Abs("/work")

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
func TestStoreImageNumbersAfterTheHighest(t *testing.T) {
	d := t.TempDir()
	_ = os.MkdirAll(filepath.Join(d, "images"), 0o755)
	_ = os.WriteFile(filepath.Join(d, "images", "0007.png"), nil, 0o644)
	p, err := StoreImage(d, []byte("GIF89a..."))
	if err != nil || filepath.Base(p) != "0008.gif" {
		t.Fatalf("%s %v", p, err)
	}
	if got := StoredImages(d); len(got) != 2 || filepath.Base(got[1]) != "0008.gif" {
		t.Fatalf("%v", got)
	}
}
